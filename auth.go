package records

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"golang.org/x/crypto/bcrypt"
)

// AllAgentScopes lists all recognized scope strings for revocable agent tokens.
func AllAgentScopes() []string {
	return []string{
		domain.ScopeContextRead,
		domain.ScopeCasesRead,
		domain.ScopeCasesCapture,
		domain.ScopeAttachmentsRead,
		domain.ScopeAttachmentsPreviews,
		domain.ScopeTasksClaim,
		domain.ScopeProposalsWrite,
		domain.ScopeAssetsRead,
		domain.ScopeVendorsWrite,
		domain.ScopeHumanApprove,
	}
}

// DefaultAgentScopes returns safe standard scopes for an external extraction/review agent
// (no human:approve right by default).
func DefaultAgentScopes() []string {
	return []string{
		domain.ScopeContextRead,
		domain.ScopeCasesRead,
		domain.ScopeCasesCapture,
		domain.ScopeAttachmentsRead,
		domain.ScopeTasksClaim,
		domain.ScopeProposalsWrite,
		domain.ScopeAssetsRead,
	}
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomToken(prefix string, byteLen int) (string, error) {
	b := make([]byte, byteLen)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// NeedsBootstrap reports whether the instance has no local accounts yet.
func (s *Records) NeedsBootstrap(ctx context.Context) (bool, error) {
	count, err := s.q.CountAccounts(ctx)
	if err != nil {
		return false, fmt.Errorf("count accounts: %w", err)
	}
	return count == 0, nil
}

type BootstrapInput struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
}

// Bootstrap creates the initial admin account, self-contact, and seeded Personal group.
// It fails with ErrConflict if any account already exists.
func (s *Records) Bootstrap(ctx context.Context, in BootstrapInput) (*domain.Account, error) {
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return nil, domain.ValidationError("invalid_email", "valid email is required", nil)
	}
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_name", "display_name is required", nil)
	}
	if len(in.Password) < 8 {
		return nil, domain.ValidationError("weak_password", "password must be at least 8 characters", nil)
	}

	var acc *domain.Account
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		count, err := q.CountAccounts(ctx)
		if err != nil {
			return err
		}
		if count > 0 {
			return domain.ConflictError("already_bootstrapped", "instance is already bootstrapped", nil)
		}
		acc, err = s.createAccountTx(ctx, q, in.Email, in.DisplayName, in.Password, true)
		return err
	})
	return acc, err
}

// CreateUser creates a new local account (admin-only when called via API; CLI may pass nil actor).
func (s *Records) CreateUser(ctx context.Context, actor *domain.Actor, in BootstrapInput, isAdmin bool) (*domain.Account, error) {
	if actor != nil {
		if err := requireHuman(actor); err != nil {
			return nil, err
		}
		if !actor.IsAdmin {
			return nil, domain.ForbiddenError("admin privileges required to create users")
		}
	}
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return nil, domain.ValidationError("invalid_email", "valid email is required", nil)
	}
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_name", "display_name is required", nil)
	}
	if len(in.Password) < 8 {
		return nil, domain.ValidationError("weak_password", "password must be at least 8 characters", nil)
	}

	var acc *domain.Account
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		existing, err := q.CountAccountsByEmail(ctx, in.Email)
		if err != nil {
			return err
		}
		if existing > 0 {
			return domain.ConflictError("email_exists", "an account with that email already exists", nil)
		}
		acc, err = s.createAccountTx(ctx, q, in.Email, in.DisplayName, in.Password, isAdmin)
		return err
	})
	return acc, err
}

func (s *Records) createAccountTx(ctx context.Context, q *sqlc.Queries, email, displayName, password string, isAdmin bool) (*domain.Account, error) {
	hashBytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	now := nowUTC()
	accountID := id.New()
	selfContactID := id.New()
	personalGroupID := id.New()
	memberID := id.New()

	var adminInt int64
	if isAdmin {
		adminInt = 1
	}

	if err := q.InsertAccount(ctx, sqlc.InsertAccountParams{
		ID:            accountID,
		Email:         email,
		DisplayName:   displayName,
		PasswordHash:  string(hashBytes),
		IsAdmin:       adminInt,
		SelfContactID: selfContactID,
		CreatedAt:     now,
	}); err != nil {
		return nil, fmt.Errorf("insert account: %w", err)
	}

	if err := q.InsertContact(ctx, sqlc.InsertContactParams{
		ID:              selfContactID,
		OwnerAccountID:  accountID,
		LinkedAccountID: nullStr(accountID),
		DisplayName:     displayName,
		Email:           email,
		Phone:           "",
		Notes:           "Self contact",
		Status:          "active",
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		return nil, fmt.Errorf("insert self contact: %w", err)
	}

	if err := q.InsertGroup(ctx, sqlc.InsertGroupParams{
		ID:                 personalGroupID,
		Name:               nullStr("Personal"),
		IsPersonal:         1,
		CreatedByAccountID: accountID,
		ApprovalPolicy:     "single_member",
		DefaultCurrency:    "AUD",
		CreatedAt:          now,
		UpdatedAt:          now,
	}); err != nil {
		return nil, fmt.Errorf("insert personal group: %w", err)
	}

	if err := q.InsertGroupMember(ctx, sqlc.InsertGroupMemberParams{
		ID:          memberID,
		GroupID:     personalGroupID,
		PartyKind:   "member",
		PartyID:     accountID,
		AccountID:   nullStr(accountID),
		DisplayName: displayName,
		Role:        "owner",
		CreatedAt:   now,
	}); err != nil {
		return nil, fmt.Errorf("insert personal group member: %w", err)
	}

	return &domain.Account{
		ID:            accountID,
		Email:         email,
		DisplayName:   displayName,
		IsAdmin:       isAdmin,
		SelfContactID: selfContactID,
		CreatedAt:     now,
	}, nil
}

// Version-bound hashes also prevent pre-version-binding binaries from accepting
// current browser cookies if the installation is rolled back to such a binary.
func (s *Records) hashBrowserSession(rawToken string) string {
	return hashSecret("session\x00" + s.cfg.AppVersion + "\x00" + rawToken)
}

// Login authenticates email + password and returns the raw session token, Session metadata, and Account.
func (s *Records) Login(ctx context.Context, email, password string) (string, *domain.Session, *domain.Account, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	row, err := s.q.GetAccountByEmail(ctx, email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, domain.UnauthorizedError("invalid email or password")
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("lookup account: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)); err != nil {
		return "", nil, nil, domain.UnauthorizedError("invalid email or password")
	}

	rawToken, err := randomToken("recsess_", 32)
	if err != nil {
		return "", nil, nil, err
	}
	csrfToken, err := randomToken("csrf_", 24)
	if err != nil {
		return "", nil, nil, err
	}
	now := time.Now().UTC()
	exp := now.Add(s.cfg.SessionTTL)
	sessID := id.New()

	if err := s.q.InsertSession(ctx, sqlc.InsertSessionParams{
		ID:         sessID,
		AccountID:  row.ID,
		TokenHash:  s.hashBrowserSession(rawToken),
		CsrfToken:  csrfToken,
		AppVersion: s.cfg.AppVersion,
		ExpiresAt:  exp.Format(time.RFC3339Nano),
		CreatedAt:  now.Format(time.RFC3339Nano),
	}); err != nil {
		return "", nil, nil, fmt.Errorf("create session: %w", err)
	}

	acc := &domain.Account{
		ID:            row.ID,
		Email:         row.Email,
		DisplayName:   row.DisplayName,
		IsAdmin:       row.IsAdmin != 0,
		SelfContactID: row.SelfContactID,
		CreatedAt:     row.CreatedAt,
	}
	return rawToken, &domain.Session{
		ID:        sessID,
		AccountID: row.ID,
		CSRFToken: csrfToken,
		ExpiresAt: exp,
	}, acc, nil
}

// Logout invalidates the given raw session token.
func (s *Records) Logout(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	return s.q.DeleteSessionByTokenHash(ctx, s.hashBrowserSession(rawToken))
}

// AuthenticateSession validates a browser session cookie token and returns the Actor and Session.
func (s *Records) AuthenticateSession(ctx context.Context, rawToken string) (*domain.Actor, *domain.Session, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, nil, domain.UnauthorizedError("missing session")
	}
	row, err := s.q.GetSessionWithAccount(ctx, s.hashBrowserSession(rawToken))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.UnauthorizedError("invalid session")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("authenticate session: %w", err)
	}
	exp, err := time.Parse(time.RFC3339Nano, row.ExpiresAt)
	if err != nil || time.Now().UTC().After(exp) {
		_ = s.q.DeleteSessionByID(ctx, row.ID)
		return nil, nil, domain.UnauthorizedError("session expired")
	}
	if row.AppVersion != s.cfg.AppVersion {
		return nil, nil, domain.UnauthorizedError("session invalidated after server version change; please sign in again")
	}

	return &domain.Actor{
			Kind:               domain.ActorHuman,
			AccountID:          row.AccountID,
			DisplayName:        row.DisplayName,
			Email:              row.Email,
			SelfContactID:      row.SelfContactID,
			AllowUncategorized: true,
			IsAdmin:            row.IsAdmin != 0,
			Timezone:           row.Timezone,
		}, &domain.Session{
			ID:        row.ID,
			AccountID: row.AccountID,
			CSRFToken: row.CsrfToken,
			ExpiresAt: exp,
		}, nil
}

// AuthenticateBearerToken validates a revocable scoped agent Bearer token.
func (s *Records) AuthenticateBearerToken(ctx context.Context, rawToken string) (*domain.Actor, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, domain.UnauthorizedError("missing bearer token")
	}
	row, err := s.q.GetAgentTokenWithAccount(ctx, hashSecret(rawToken))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.UnauthorizedError("invalid bearer token")
	}
	if err != nil {
		return nil, fmt.Errorf("authenticate bearer token: %w", err)
	}
	if row.RevokedAt.Valid && row.RevokedAt.String != "" {
		return nil, domain.UnauthorizedError("bearer token has been revoked")
	}

	var scopeList, groupList []string
	decodeJSON(row.ScopesJson, &scopeList)
	decodeJSON(row.AllowedGroupIdsJson, &groupList)

	scopes := make(map[string]bool, len(scopeList))
	for _, sc := range scopeList {
		scopes[sc] = true
	}
	groupAccess := domain.GroupAccessFromStored(groupList)
	allowedGroups := make(map[string]bool, len(groupAccess.IDs))
	for _, gid := range groupAccess.IDs {
		if gid != "" {
			allowedGroups[gid] = true
		}
	}

	_ = s.q.TouchAgentTokenLastUsed(ctx, sqlc.TouchAgentTokenLastUsedParams{
		LastUsedAt: nullStr(nowUTC()),
		ID:         row.ID,
	})

	return &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          row.AccountID,
		DisplayName:        row.DisplayName,
		Email:              row.Email,
		SelfContactID:      row.SelfContactID,
		TokenID:            row.ID,
		Scopes:             scopes,
		AllowedGroupIDs:    allowedGroups,
		HasGroupFilter:     groupAccess.Mode != domain.GroupAccessAll,
		AllowUncategorized: row.AllowUncategorized != 0,
		IsAdmin:            false,
	}, nil
}

type CreateAgentTokenInput struct {
	Name               string   `json:"name"`
	PermissionStories  []string `json:"permission_stories,omitempty"`
	Scopes             []string `json:"scopes"`
	GroupAccessMode    string   `json:"group_access_mode,omitempty"` // "" | "all" | "selected"
	AllowedGroupIDs    []string `json:"allowed_group_ids,omitempty"`
	AllowUncategorized *bool    `json:"allow_uncategorized,omitempty"`
}

// CreateAgentToken issues a new revocable scoped agent token (returned once to the caller).
func (s *Records) CreateAgentToken(ctx context.Context, actor *domain.Actor, in CreateAgentTokenInput) (string, *domain.AgentToken, error) {
	if err := requireHuman(actor); err != nil {
		return "", nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return "", nil, domain.ValidationError("invalid_token_name", "token name is required", nil)
	}
	groupAccess, err := domain.ResolveGroupAccess(in.GroupAccessMode, in.AllowedGroupIDs)
	if err != nil {
		return "", nil, err
	}
	in.Scopes, err = domain.ResolvePermissionScopes(in.PermissionStories, in.Scopes, DefaultAgentScopes())
	if err != nil {
		return "", nil, err
	}
	validScopes := map[string]bool{}
	for _, sc := range AllAgentScopes() {
		validScopes[sc] = true
	}
	for _, sc := range in.Scopes {
		if !validScopes[sc] {
			return "", nil, domain.ValidationError("invalid_scope", fmt.Sprintf("unknown scope %q", sc), nil)
		}
	}
	for _, gid := range groupAccess.IDs {
		if err := requireGroupAccess(ctx, s.q, actor, gid); err != nil {
			return "", nil, domain.ForbiddenError(fmt.Sprintf("cannot bind token to inaccessible group %q", gid))
		}
	}
	allowUncat := true
	if in.AllowUncategorized != nil {
		allowUncat = *in.AllowUncategorized
	}
	var allowUncatInt int64
	if allowUncat {
		allowUncatInt = 1
	}

	rawToken, err := randomToken("rec_tok_", 32)
	if err != nil {
		return "", nil, err
	}
	prefix := rawToken
	if len(prefix) > 14 {
		prefix = prefix[:14]
	}
	now := nowUTC()
	tokID := id.New()

	scopesJSON := encodeJSON(in.Scopes)
	groupIDsJSON := encodeJSON(groupAccess.StoredIDs())

	if err := s.q.InsertAgentToken(ctx, sqlc.InsertAgentTokenParams{
		ID:                  tokID,
		AccountID:           actor.AccountID,
		Name:                in.Name,
		TokenPrefix:         prefix,
		TokenHash:           hashSecret(rawToken),
		ScopesJson:          scopesJSON,
		AllowedGroupIdsJson: groupIDsJSON,
		AllowUncategorized:  allowUncatInt,
		CreatedAt:           now,
	}); err != nil {
		return "", nil, fmt.Errorf("insert agent token: %w", err)
	}

	return rawToken, &domain.AgentToken{
		ID:                 tokID,
		AccountID:          actor.AccountID,
		Name:               in.Name,
		TokenPrefix:        prefix,
		Scopes:             in.Scopes,
		GroupAccessMode:    groupAccess.Mode,
		AllowedGroupIDs:    groupAccess.IDs,
		AllowUncategorized: allowUncat,
		CreatedAt:          now,
	}, nil
}

// CreateAgentTokenByEmail issues a scoped agent token for the specified local account email (used by CLI administration).
func (s *Records) CreateAgentTokenByEmail(ctx context.Context, email string, in CreateAgentTokenInput) (string, *domain.AgentToken, error) {
	cleanEmail := strings.TrimSpace(strings.ToLower(email))
	row, err := s.q.GetAccountLookupByEmail(ctx, cleanEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, domain.NotFoundError(fmt.Sprintf("account %q not found", email))
	}
	if err != nil {
		return "", nil, fmt.Errorf("lookup account %q: %w", email, err)
	}
	actor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          row.ID,
		DisplayName:        row.DisplayName,
		Email:              cleanEmail,
		SelfContactID:      row.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            row.IsAdmin != 0,
	}
	return s.CreateAgentToken(ctx, actor, in)
}

// ListAgentTokens returns all agent tokens belonging to the authenticated human account.
func (s *Records) ListAgentTokens(ctx context.Context, actor *domain.Actor) ([]domain.AgentToken, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	rows, err := s.q.ListAgentTokensByAccount(ctx, actor.AccountID)
	if err != nil {
		return nil, fmt.Errorf("list agent tokens: %w", err)
	}

	out := make([]domain.AgentToken, 0, len(rows))
	for _, r := range rows {
		tok := domain.AgentToken{
			ID:                 r.ID,
			AccountID:          r.AccountID,
			Name:               r.Name,
			TokenPrefix:        r.TokenPrefix,
			AllowUncategorized: r.AllowUncategorized != 0,
			RevokedAt:          r.RevokedAt.String,
			LastUsedAt:         r.LastUsedAt.String,
			CreatedAt:          r.CreatedAt,
		}
		_ = json.Unmarshal([]byte(r.ScopesJson), &tok.Scopes)
		groupAccess := domain.GroupAccessFromStored(parseJSONSlice(r.AllowedGroupIdsJson))
		tok.GroupAccessMode = groupAccess.Mode
		tok.AllowedGroupIDs = groupAccess.IDs
		out = append(out, tok)
	}
	return out, nil
}

// RevokeAgentToken revokes an agent token owned by actor.
func (s *Records) RevokeAgentToken(ctx context.Context, actor *domain.Actor, tokenID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	now := nowUTC()
	n, err := s.q.RevokeAgentToken(ctx, sqlc.RevokeAgentTokenParams{
		RevokedAt: nullStr(now),
		ID:        tokenID,
		AccountID: actor.AccountID,
	})
	if err != nil {
		return fmt.Errorf("revoke agent token: %w", err)
	}
	if n == 0 {
		return domain.NotFoundError("agent token not found")
	}
	_ = s.q.RevokeEvidenceDownloadsByTokenID(ctx, sqlc.RevokeEvidenceDownloadsByTokenIDParams{
		RevokedAt:        nullStr(now),
		CreatedByTokenID: tokenID,
	})
	return nil
}

// RotateAgentToken atomically replaces an active agent token's secret while preserving
// its ID, name, scopes, allowed groups, and uncategorized flag. The new secret is returned once.
func (s *Records) RotateAgentToken(ctx context.Context, actor *domain.Actor, tokenID string) (string, *domain.AgentToken, error) {
	if err := requireHuman(actor); err != nil {
		return "", nil, err
	}
	rawToken, err := randomToken("rec_tok_", 32)
	if err != nil {
		return "", nil, err
	}
	prefix := secretPrefix(rawToken)

	var updated *domain.AgentToken
	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.GetAgentTokenByIDForAccount(ctx, sqlc.GetAgentTokenByIDForAccountParams{
			ID:        tokenID,
			AccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("agent token not found")
		}
		if err != nil {
			return fmt.Errorf("lookup agent token: %w", err)
		}
		if row.RevokedAt.Valid && row.RevokedAt.String != "" {
			return domain.ConflictError("token_revoked", "cannot regenerate a revoked agent token", nil)
		}
		n, err := q.RotateAgentTokenSecret(ctx, sqlc.RotateAgentTokenSecretParams{
			TokenPrefix: prefix,
			TokenHash:   hashSecret(rawToken),
			ID:          tokenID,
			AccountID:   actor.AccountID,
		})
		if err != nil {
			return fmt.Errorf("rotate agent token: %w", err)
		}
		if n == 0 {
			return domain.ConflictError("token_revoked", "cannot regenerate a revoked agent token", nil)
		}
		if err := q.RecordCredentialRotation(ctx, sqlc.RecordCredentialRotationParams{
			ID: id.New(), CredentialKind: "agent_token", CredentialID: tokenID,
			ActorAccountID: nullStr(actor.AccountID), CreatedAt: s.now().Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("record agent token rotation: %w", err)
		}
		tok := &domain.AgentToken{
			ID:                 row.ID,
			AccountID:          row.AccountID,
			Name:               row.Name,
			TokenPrefix:        prefix,
			AllowUncategorized: row.AllowUncategorized != 0,
			LastUsedAt:         row.LastUsedAt.String,
			CreatedAt:          row.CreatedAt,
		}
		_ = json.Unmarshal([]byte(row.ScopesJson), &tok.Scopes)
		groupAccess := domain.GroupAccessFromStored(parseJSONSlice(row.AllowedGroupIdsJson))
		tok.GroupAccessMode = groupAccess.Mode
		tok.AllowedGroupIDs = groupAccess.IDs
		updated = tok
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return rawToken, updated, nil
}

// RotateAgentTokenByEmail regenerates an active agent token for the specified account email (CLI usage).
func (s *Records) RotateAgentTokenByEmail(ctx context.Context, email, tokenID string) (string, *domain.AgentToken, error) {
	cleanEmail := strings.TrimSpace(strings.ToLower(email))
	row, err := s.q.GetAccountLookupByEmail(ctx, cleanEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, domain.NotFoundError(fmt.Sprintf("account %q not found", email))
	}
	if err != nil {
		return "", nil, fmt.Errorf("lookup account %q: %w", email, err)
	}
	actor := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          row.ID,
		DisplayName:        row.DisplayName,
		Email:              cleanEmail,
		SelfContactID:      row.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            row.IsAdmin != 0,
	}
	return s.RotateAgentToken(ctx, actor, tokenID)
}

// ListAccounts returns local accounts visible to an admin user (or self if non-admin).
func (s *Records) ListAccounts(ctx context.Context, actor *domain.Actor) ([]domain.Account, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if actor.IsAdmin {
		rows, err := s.q.ListAllAccounts(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]domain.Account, 0, len(rows))
		for _, r := range rows {
			out = append(out, domain.Account{
				ID:            r.ID,
				Email:         r.Email,
				DisplayName:   r.DisplayName,
				IsAdmin:       r.IsAdmin != 0,
				SelfContactID: r.SelfContactID,
				CreatedAt:     r.CreatedAt,
			})
		}
		return out, nil
	}

	rows, err := s.q.ListSingleAccount(ctx, actor.AccountID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Account, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.Account{
			ID:            r.ID,
			Email:         r.Email,
			DisplayName:   r.DisplayName,
			IsAdmin:       r.IsAdmin != 0,
			SelfContactID: r.SelfContactID,
			CreatedAt:     r.CreatedAt,
		})
	}
	return out, nil
}

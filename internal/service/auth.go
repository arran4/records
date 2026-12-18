package service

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
func (s *Service) NeedsBootstrap(ctx context.Context) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&count); err != nil {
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
func (s *Service) Bootstrap(ctx context.Context, in BootstrapInput) (*domain.Account, error) {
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return domain.ConflictError("already_bootstrapped", "instance is already bootstrapped", nil)
		}
		var err error
		acc, err = s.createAccountTx(ctx, tx, in.Email, in.DisplayName, in.Password, true)
		return err
	})
	return acc, err
}

// CreateUser creates a new local account (admin-only when called via API; CLI may pass admin actor).
func (s *Service) CreateUser(ctx context.Context, actor *domain.Actor, in BootstrapInput, isAdmin bool) (*domain.Account, error) {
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var existing int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE email = ?`, in.Email).Scan(&existing); err != nil {
			return err
		}
		if existing > 0 {
			return domain.ConflictError("email_exists", "an account with that email already exists", nil)
		}
		var err error
		acc, err = s.createAccountTx(ctx, tx, in.Email, in.DisplayName, in.Password, isAdmin)
		return err
	})
	return acc, err
}

func (s *Service) createAccountTx(ctx context.Context, tx *sql.Tx, email, displayName, password string, isAdmin bool) (*domain.Account, error) {
	hashBytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	now := nowUTC()
	accountID := id.New()
	selfContactID := id.New()
	personalGroupID := id.New()
	memberID := id.New()

	adminInt := 0
	if isAdmin {
		adminInt = 1
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO accounts (id, email, display_name, password_hash, is_admin, self_contact_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, accountID, email, displayName, string(hashBytes), adminInt, selfContactID, now); err != nil {
		return nil, fmt.Errorf("insert account: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO contacts (id, owner_account_id, linked_account_id, display_name, email, notes, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'Self contact', ?, ?)
	`, selfContactID, accountID, accountID, displayName, email, now, now); err != nil {
		return nil, fmt.Errorf("insert self contact: %w", err)
	}

	personalName := "Personal"
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO groups (id, parent_id, name, is_personal, created_by_account_id, approval_policy, default_currency, created_at, updated_at)
		VALUES (?, NULL, ?, 1, ?, 'single_member', 'AUD', ?, ?)
	`, personalGroupID, personalName, accountID, now, now); err != nil {
		return nil, fmt.Errorf("insert personal group: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO group_members (id, group_id, party_kind, party_id, account_id, display_name, role, created_at)
		VALUES (?, ?, 'member', ?, ?, ?, 'owner', ?)
	`, memberID, personalGroupID, accountID, accountID, displayName, now); err != nil {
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

// Login authenticates email + password and returns the raw session token, Session metadata, and Account.
func (s *Service) Login(ctx context.Context, email, password string) (string, *domain.Session, *domain.Account, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	var acc domain.Account
	var pwHash string
	var adminInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, email, display_name, password_hash, is_admin, self_contact_id, created_at
		FROM accounts WHERE email = ?
	`, email).Scan(&acc.ID, &acc.Email, &acc.DisplayName, &pwHash, &adminInt, &acc.SelfContactID, &acc.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, domain.UnauthorizedError("invalid email or password")
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("lookup account: %w", err)
	}
	acc.IsAdmin = adminInt != 0

	if err := bcrypt.CompareHashAndPassword([]byte(pwHash), []byte(password)); err != nil {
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

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (id, account_id, token_hash, csrf_token, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, sessID, acc.ID, hashSecret(rawToken), csrfToken, exp.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		return "", nil, nil, fmt.Errorf("create session: %w", err)
	}

	return rawToken, &domain.Session{
		ID:        sessID,
		AccountID: acc.ID,
		CSRFToken: csrfToken,
		ExpiresAt: exp,
	}, &acc, nil
}

// Logout invalidates the given raw session token.
func (s *Service) Logout(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashSecret(rawToken))
	return err
}

// AuthenticateSession validates a browser session cookie token and returns the Actor and Session.
func (s *Service) AuthenticateSession(ctx context.Context, rawToken string) (*domain.Actor, *domain.Session, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, nil, domain.UnauthorizedError("missing session")
	}
	var sess domain.Session
	var expStr string
	var acc domain.Account
	var adminInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.account_id, s.csrf_token, s.expires_at,
		       a.email, a.display_name, a.is_admin, a.self_contact_id, a.created_at
		FROM sessions s
		JOIN accounts a ON a.id = s.account_id
		WHERE s.token_hash = ?
	`, hashSecret(rawToken)).Scan(
		&sess.ID, &sess.AccountID, &sess.CSRFToken, &expStr,
		&acc.Email, &acc.DisplayName, &adminInt, &acc.SelfContactID, &acc.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.UnauthorizedError("invalid session")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("authenticate session: %w", err)
	}
	exp, err := time.Parse(time.RFC3339Nano, expStr)
	if err != nil || time.Now().UTC().After(exp) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sess.ID)
		return nil, nil, domain.UnauthorizedError("session expired")
	}
	sess.ExpiresAt = exp

	return &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          sess.AccountID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            adminInt != 0,
	}, &sess, nil
}

// AuthenticateBearerToken validates a revocable scoped agent Bearer token.
func (s *Service) AuthenticateBearerToken(ctx context.Context, rawToken string) (*domain.Actor, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, domain.UnauthorizedError("missing bearer token")
	}
	var tokenID, accountID, scopesJSON, groupIDsJSON, displayName, email, selfContactID string
	var allowUncatInt, adminInt int
	var revokedAt sql.NullString

	err := s.db.QueryRowContext(ctx, `
		SELECT t.id, t.account_id, t.scopes_json, t.allowed_group_ids_json, t.allow_uncategorized, t.revoked_at,
		       a.display_name, a.email, a.self_contact_id, a.is_admin
		FROM agent_tokens t
		JOIN accounts a ON a.id = t.account_id
		WHERE t.token_hash = ?
	`, hashSecret(rawToken)).Scan(
		&tokenID, &accountID, &scopesJSON, &groupIDsJSON, &allowUncatInt, &revokedAt,
		&displayName, &email, &selfContactID, &adminInt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.UnauthorizedError("invalid bearer token")
	}
	if err != nil {
		return nil, fmt.Errorf("authenticate bearer token: %w", err)
	}
	if revokedAt.Valid && revokedAt.String != "" {
		return nil, domain.UnauthorizedError("bearer token has been revoked")
	}

	var scopeList []string
	var groupList []string
	decodeJSON(scopesJSON, &scopeList)
	decodeJSON(groupIDsJSON, &groupList)

	scopes := make(map[string]bool, len(scopeList))
	for _, sc := range scopeList {
		scopes[sc] = true
	}
	allowedGroups := make(map[string]bool, len(groupList))
	for _, gid := range groupList {
		if gid != "" {
			allowedGroups[gid] = true
		}
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE agent_tokens SET last_used_at = ? WHERE id = ?`, nowUTC(), tokenID)

	return &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          accountID,
		DisplayName:        displayName,
		Email:              email,
		SelfContactID:      selfContactID,
		TokenID:            tokenID,
		Scopes:             scopes,
		AllowedGroupIDs:    allowedGroups,
		HasGroupFilter:     len(allowedGroups) > 0,
		AllowUncategorized: allowUncatInt != 0,
		IsAdmin:            false,
	}, nil
}

type CreateAgentTokenInput struct {
	Name               string   `json:"name"`
	Scopes             []string `json:"scopes"`
	AllowedGroupIDs    []string `json:"allowed_group_ids,omitempty"`
	AllowUncategorized *bool    `json:"allow_uncategorized,omitempty"`
}

// CreateAgentToken issues a new revocable scoped agent token (returned once to the caller).
func (s *Service) CreateAgentToken(ctx context.Context, actor *domain.Actor, in CreateAgentTokenInput) (string, *domain.AgentToken, error) {
	if err := requireHuman(actor); err != nil {
		return "", nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return "", nil, domain.ValidationError("invalid_token_name", "token name is required", nil)
	}
	validScopes := map[string]bool{}
	for _, sc := range AllAgentScopes() {
		validScopes[sc] = true
	}
	if len(in.Scopes) == 0 {
		in.Scopes = DefaultAgentScopes()
	}
	for _, sc := range in.Scopes {
		if !validScopes[sc] {
			return "", nil, domain.ValidationError("invalid_scope", fmt.Sprintf("unknown scope %q", sc), nil)
		}
	}
	for _, gid := range in.AllowedGroupIDs {
		if err := requireGroupAccess(ctx, s.db, actor, gid); err != nil {
			return "", nil, domain.ForbiddenError(fmt.Sprintf("cannot bind token to inaccessible group %q", gid))
		}
	}
	allowUncat := true
	if in.AllowUncategorized != nil {
		allowUncat = *in.AllowUncategorized
	}
	allowUncatInt := 0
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
	groupIDs := in.AllowedGroupIDs
	if groupIDs == nil {
		groupIDs = []string{}
	}
	groupIDsJSON := encodeJSON(groupIDs)

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_tokens (id, account_id, name, token_prefix, token_hash, scopes_json, allowed_group_ids_json, allow_uncategorized, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, tokID, actor.AccountID, in.Name, prefix, hashSecret(rawToken), scopesJSON, groupIDsJSON, allowUncatInt, now); err != nil {
		return "", nil, fmt.Errorf("insert agent token: %w", err)
	}

	return rawToken, &domain.AgentToken{
		ID:                 tokID,
		AccountID:          actor.AccountID,
		Name:               in.Name,
		TokenPrefix:        prefix,
		Scopes:             in.Scopes,
		AllowedGroupIDs:    groupIDs,
		AllowUncategorized: allowUncat,
		CreatedAt:          now,
	}, nil
}

// ListAgentTokens returns all agent tokens belonging to the authenticated human account.
func (s *Service) ListAgentTokens(ctx context.Context, actor *domain.Actor) ([]domain.AgentToken, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, name, token_prefix, scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, last_used_at, created_at
		FROM agent_tokens
		WHERE account_id = ?
		ORDER BY created_at DESC
	`, actor.AccountID)
	if err != nil {
		return nil, fmt.Errorf("list agent tokens: %w", err)
	}
	defer rows.Close()

	var out []domain.AgentToken
	for rows.Next() {
		var tok domain.AgentToken
		var scopesJSON, groupsJSON string
		var allowUncatInt int
		var revokedAt, lastUsedAt sql.NullString
		if err := rows.Scan(&tok.ID, &tok.AccountID, &tok.Name, &tok.TokenPrefix, &scopesJSON, &groupsJSON, &allowUncatInt, &revokedAt, &lastUsedAt, &tok.CreatedAt); err != nil {
			return nil, err
		}
		tok.AllowUncategorized = allowUncatInt != 0
		tok.RevokedAt = revokedAt.String
		tok.LastUsedAt = lastUsedAt.String
		_ = json.Unmarshal([]byte(scopesJSON), &tok.Scopes)
		_ = json.Unmarshal([]byte(groupsJSON), &tok.AllowedGroupIDs)
		if tok.AllowedGroupIDs == nil {
			tok.AllowedGroupIDs = []string{}
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

// RevokeAgentToken revokes an agent token owned by actor.
func (s *Service) RevokeAgentToken(ctx context.Context, actor *domain.Actor, tokenID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_tokens
		SET revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ? AND account_id = ?
	`, nowUTC(), tokenID, actor.AccountID)
	if err != nil {
		return fmt.Errorf("revoke agent token: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.NotFoundError("agent token not found")
	}
	return nil
}

// ListAccounts returns local accounts visible to an admin user (or self if non-admin).
func (s *Service) ListAccounts(ctx context.Context, actor *domain.Actor) ([]domain.Account, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	query := `SELECT id, email, display_name, is_admin, self_contact_id, created_at FROM accounts`
	var args []any
	if !actor.IsAdmin {
		query += ` WHERE id = ?`
		args = append(args, actor.AccountID)
	}
	query += ` ORDER BY created_at ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Account
	for rows.Next() {
		var a domain.Account
		var adminInt int
		if err := rows.Scan(&a.ID, &a.Email, &a.DisplayName, &adminInt, &a.SelfContactID, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.IsAdmin = adminInt != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

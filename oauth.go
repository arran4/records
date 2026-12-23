package records

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

const (
	OAuthAccessTokenPrefix  = "rec_oat_"
	OAuthRefreshTokenPrefix = "rec_ort_"
	OAuthAuthCodePrefix     = "rec_oac_"
	OAuthClientIDPrefix     = "rec_cli_"
	OAuthClientSecretPrefix = "rec_ocs_"

	maxActiveDynamicOAuthClients = 50
	unusedDynamicClientMaxAge    = 24 * time.Hour
)

// OAuthAllowedScopes lists all scopes permitted for OAuth 2.1 grants.
// human:approve and administrative authority are intentionally excluded.
func OAuthAllowedScopes() []string {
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
		domain.ScopeOfflineAccess,
	}
}

// DefaultOAuthScopes returns safe default scopes for remote MCP agents.
func DefaultOAuthScopes() []string {
	return []string{
		domain.ScopeContextRead,
		domain.ScopeCasesRead,
		domain.ScopeCasesCapture,
		domain.ScopeAttachmentsRead,
		domain.ScopeTasksClaim,
		domain.ScopeProposalsWrite,
		domain.ScopeAssetsRead,
		domain.ScopeOfflineAccess,
	}
}

func isOAuthAllowedScope(sc string) bool {
	return slices.Contains(OAuthAllowedScopes(), sc)
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsLoopback()
}

func isPrivateOrReservedNonLoopbackIP(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	if addr.IsLoopback() {
		return false
	}
	return addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified()
}

// ValidatePublicURL normalizes and validates an explicitly configured public base URL.
// HTTPS is required for non-loopback hosts; query strings, fragments, and userinfo are forbidden.
func ValidatePublicURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", domain.ValidationError("invalid_public_url", "public URL must be an absolute http(s) URL", nil)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", domain.ValidationError("invalid_public_url", "public URL scheme must be https (or http on loopback)", nil)
	}
	if u.User != nil {
		return "", domain.ValidationError("invalid_public_url", "public URL must not include userinfo", nil)
	}
	if u.RawQuery != "" || u.Fragment != "" || strings.Contains(s, "#") || strings.Contains(s, "?") {
		return "", domain.ValidationError("invalid_public_url", "public URL must not include query or fragment components", nil)
	}
	if scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", domain.ValidationError("invalid_public_url", "public URL must use https for non-loopback hosts", nil)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/"), nil
}

// ValidateRedirectURI verifies an exact OAuth 2.1 redirect URI.
func ValidateRedirectURI(raw string, strictPublicOnly bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must not be empty", nil)
	}
	if strings.Contains(s, "*") {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must not contain wildcards", nil)
	}
	if strings.Contains(s, "#") {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must not contain a fragment", nil)
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must be an absolute URL", nil)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI scheme must be https (or http for loopback)", nil)
	}
	if u.User != nil {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must not contain userinfo", nil)
	}
	if u.Fragment != "" {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must not contain a fragment", nil)
	}
	hostname := u.Hostname()
	if hostname == "" {
		return "", domain.ValidationError("invalid_redirect_uri", "redirect URI must include a valid host", nil)
	}
	if scheme == "http" && !isLoopbackHost(hostname) {
		return "", domain.ValidationError("invalid_redirect_uri", "non-loopback redirect URIs must use https", nil)
	}
	if strictPublicOnly && isPrivateOrReservedNonLoopbackIP(hostname) {
		return "", domain.ValidationError("invalid_redirect_uri", "dynamic registration redirect URI must not target private or reserved IP addresses", nil)
	}
	return s, nil
}

// ValidateResourceIndicator checks RFC 8707 resource parameter against the server's explicit public URL.
func ValidateResourceIndicator(raw, publicURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	mcpResource := base + "/mcp"
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return mcpResource, nil
	}
	norm := strings.TrimRight(trimmed, "/")
	if norm == mcpResource || norm == base {
		return norm, nil
	}
	return "", domain.ValidationError("invalid_target", "requested resource is not valid for this server", nil)
}

func isValidPKCEToken(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			continue
		}
		return false
	}
	return true
}

func computeS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func dedupeScopes(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func validateOAuthScopes(raw []string, fallback []string) ([]string, error) {
	scopes := dedupeScopes(raw)
	if len(scopes) == 0 {
		scopes = append([]string(nil), fallback...)
	}
	for _, sc := range scopes {
		if sc == domain.ScopeHumanApprove {
			return nil, domain.ValidationError("invalid_scope", "human:approve cannot be granted via OAuth", nil)
		}
		if !isOAuthAllowedScope(sc) {
			return nil, domain.ValidationError("invalid_scope", fmt.Sprintf("unsupported OAuth scope %q", sc), nil)
		}
	}
	return scopes, nil
}

func validateGrantTypes(raw []string, scopes []string) ([]string, error) {
	if len(raw) == 0 {
		gts := []string{"authorization_code"}
		if slices.Contains(scopes, domain.ScopeOfflineAccess) {
			gts = append(gts, "refresh_token")
		}
		return gts, nil
	}
	out := dedupeStrings(raw)
	for _, gt := range out {
		if gt != "authorization_code" && gt != "refresh_token" {
			return nil, domain.ValidationError("invalid_client_metadata", fmt.Sprintf("unsupported grant_type %q", gt), nil)
		}
	}
	if !slices.Contains(out, "authorization_code") {
		return nil, domain.ValidationError("invalid_client_metadata", "authorization_code grant_type is required", nil)
	}
	return out, nil
}

func secretPrefix(raw string) string {
	if len(raw) > 14 {
		return raw[:14]
	}
	return raw
}

func parseJSONSlice(raw string) []string {
	var out []string
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		return []string{}
	}
	return out
}

type CreateOAuthClientInput struct {
	Name                    string   `json:"name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	PermissionStories       []string `json:"permission_stories,omitempty"`
	Scopes                  []string `json:"scopes,omitempty"`
	GroupAccessMode         string   `json:"group_access_mode,omitempty"`
	AllowedGroupIDs         []string `json:"allowed_group_ids,omitempty"`
	AllowUncategorized      *bool    `json:"allow_uncategorized,omitempty"`
}

type DynamicOAuthClientInput struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

// CreateOAuthClient registers a manual OAuth 2.1 client owned by the authenticated human actor.
// For confidential clients, clientSecret is returned once in plaintext and stored strictly as SHA-256 hash.
func (s *Records) CreateOAuthClient(ctx context.Context, actor *domain.Actor, in CreateOAuthClientInput) (*domain.OAuthClient, string, error) {
	if err := requireHuman(actor); err != nil {
		return nil, "", err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, "", domain.ValidationError("invalid_client_metadata", "client name is required", nil)
	}
	if len(in.RedirectURIs) == 0 {
		return nil, "", domain.ValidationError("invalid_redirect_uri", "at least one redirect_uri is required", nil)
	}
	cleanURIs := make([]string, 0, len(in.RedirectURIs))
	for _, u := range dedupeStrings(in.RedirectURIs) {
		valid, err := ValidateRedirectURI(u, false)
		if err != nil {
			return nil, "", err
		}
		cleanURIs = append(cleanURIs, valid)
	}
	authMethod := strings.TrimSpace(in.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "client_secret_basic"
	}
	if authMethod != "client_secret_basic" && authMethod != "client_secret_post" && authMethod != "none" {
		return nil, "", domain.ValidationError("invalid_client_metadata", "unsupported token_endpoint_auth_method", nil)
	}
	groupAccess, err := domain.ResolveGroupAccess(in.GroupAccessMode, in.AllowedGroupIDs)
	if err != nil {
		return nil, "", err
	}
	in.Scopes, err = domain.ResolvePermissionScopes(in.PermissionStories, in.Scopes, DefaultOAuthScopes())
	if err != nil {
		return nil, "", err
	}
	scopes, err := validateOAuthScopes(in.Scopes, DefaultOAuthScopes())
	if err != nil {
		return nil, "", err
	}
	grantTypes, err := validateGrantTypes(in.GrantTypes, scopes)
	if err != nil {
		return nil, "", err
	}
	for _, gid := range groupAccess.IDs {
		if err := requireGroupAccess(ctx, s.q, actor, gid); err != nil {
			return nil, "", domain.ForbiddenError(fmt.Sprintf("cannot bind OAuth client to inaccessible group %q", gid))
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

	clientID, err := randomToken(OAuthClientIDPrefix, 18)
	if err != nil {
		return nil, "", err
	}
	var rawSecret, secPrefix, secHash string
	if authMethod != "none" {
		rawSecret, err = randomToken(OAuthClientSecretPrefix, 32)
		if err != nil {
			return nil, "", err
		}
		secPrefix = secretPrefix(rawSecret)
		secHash = hashSecret(rawSecret)
	}
	now := s.now().Format(time.RFC3339Nano)
	if err := s.q.InsertOAuthClient(ctx, sqlc.InsertOAuthClientParams{
		ID:                      clientID,
		OwnerAccountID:          nullStr(actor.AccountID),
		Name:                    name,
		RegistrationSource:      "manual",
		TokenEndpointAuthMethod: authMethod,
		ClientSecretPrefix:      secPrefix,
		ClientSecretHash:        secHash,
		RedirectUrisJson:        encodeJSON(cleanURIs),
		GrantTypesJson:          encodeJSON(grantTypes),
		ScopesJson:              encodeJSON(scopes),
		AllowedGroupIdsJson:     encodeJSON(groupAccess.StoredIDs()),
		AllowUncategorized:      allowUncatInt,
		CreatedAt:               now,
		UpdatedAt:               now,
	}); err != nil {
		return nil, "", fmt.Errorf("insert oauth client: %w", err)
	}
	return &domain.OAuthClient{
		ID:                      clientID,
		OwnerAccountID:          actor.AccountID,
		Name:                    name,
		RegistrationSource:      "manual",
		TokenEndpointAuthMethod: authMethod,
		ClientSecretPrefix:      secPrefix,
		RedirectURIs:            cleanURIs,
		GrantTypes:              grantTypes,
		Scopes:                  scopes,
		GroupAccessMode:         groupAccess.Mode,
		AllowedGroupIDs:         groupAccess.IDs,
		AllowUncategorized:      allowUncat,
		CreatedAt:               now,
		UpdatedAt:               now,
	}, rawSecret, nil
}

// CreateOAuthClientByEmail registers a manual OAuth client for the specified account email (CLI usage).
func (s *Records) CreateOAuthClientByEmail(ctx context.Context, email string, in CreateOAuthClientInput) (*domain.OAuthClient, string, error) {
	cleanEmail := strings.TrimSpace(strings.ToLower(email))
	row, err := s.q.GetAccountLookupByEmail(ctx, cleanEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", domain.NotFoundError(fmt.Sprintf("account %q not found", email))
	}
	if err != nil {
		return nil, "", fmt.Errorf("lookup account %q: %w", email, err)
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
	return s.CreateOAuthClient(ctx, actor, in)
}

// RegisterDynamicOAuthClient handles hardened opt-in RFC 7591 dynamic client registration.
// Registration alone grants zero data access; every grant requires interactive login and consent.
func (s *Records) RegisterDynamicOAuthClient(ctx context.Context, in DynamicOAuthClientInput) (*domain.OAuthClient, string, error) {
	rawURIs := dedupeStrings(in.RedirectURIs)
	if len(rawURIs) == 0 {
		return nil, "", domain.ValidationError("invalid_redirect_uri", "at least one redirect_uri is required", nil)
	}
	cleanURIs := make([]string, 0, len(rawURIs))
	for _, u := range rawURIs {
		valid, err := ValidateRedirectURI(u, true)
		if err != nil {
			return nil, "", err
		}
		cleanURIs = append(cleanURIs, valid)
	}
	name := strings.TrimSpace(in.ClientName)
	if name == "" {
		// RFC 7591 §2 makes client_name optional; synthesize a safe, non-misleading display label.
		name = "Dynamic MCP client"
		if u, err := url.Parse(cleanURIs[0]); err == nil && u.Hostname() != "" {
			name = "Dynamic MCP client (" + u.Hostname() + ")"
		}
	}
	if len(name) > 120 {
		return nil, "", domain.ValidationError("invalid_client_metadata", "client_name is too long", nil)
	}
	if len(in.ResponseTypes) > 0 {
		for _, rt := range in.ResponseTypes {
			if rt != "code" {
				return nil, "", domain.ValidationError("invalid_client_metadata", "only response_type=code is supported", nil)
			}
		}
	}
	authMethod := strings.TrimSpace(in.TokenEndpointAuthMethod)
	if authMethod == "" {
		// RFC 7591 §2 defaults omitted token_endpoint_auth_method to client_secret_basic.
		authMethod = "client_secret_basic"
	}
	if authMethod != "client_secret_basic" && authMethod != "client_secret_post" && authMethod != "none" {
		return nil, "", domain.ValidationError("invalid_client_metadata", "unsupported token_endpoint_auth_method", nil)
	}
	var reqScopes []string
	if strings.TrimSpace(in.Scope) != "" {
		reqScopes = strings.Fields(in.Scope)
	}
	// Default dynamic client scope ceiling to all OAuth-allowed scopes advertised in
	// scopes_supported (still strictly excluding human:approve).
	scopes, err := validateOAuthScopes(reqScopes, OAuthAllowedScopes())
	if err != nil {
		return nil, "", err
	}
	grantTypes, err := validateGrantTypes(in.GrantTypes, scopes)
	if err != nil {
		return nil, "", err
	}

	nowTime := s.now()
	now := nowTime.Format(time.RFC3339Nano)
	cutoff := nowTime.Add(-unusedDynamicClientMaxAge).Format(time.RFC3339Nano)

	var created *domain.OAuthClient
	var rawSecret string
	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := q.PruneUnusedDynamicOAuthClients(ctx, cutoff); err != nil {
			return fmt.Errorf("prune unused dynamic oauth clients: %w", err)
		}
		count, err := q.CountActiveDynamicOAuthClients(ctx)
		if err != nil {
			return fmt.Errorf("count dynamic oauth clients: %w", err)
		}
		if count >= maxActiveDynamicOAuthClients {
			return domain.ConflictError("registration_limit_reached", "maximum active dynamic OAuth clients reached", nil)
		}
		clientID, err := randomToken(OAuthClientIDPrefix, 18)
		if err != nil {
			return err
		}
		var secPrefix, secHash string
		if authMethod != "none" {
			rawSecret, err = randomToken(OAuthClientSecretPrefix, 32)
			if err != nil {
				return err
			}
			secPrefix = secretPrefix(rawSecret)
			secHash = hashSecret(rawSecret)
		}
		if err := q.InsertOAuthClient(ctx, sqlc.InsertOAuthClientParams{
			ID:                      clientID,
			Name:                    name,
			RegistrationSource:      "dynamic",
			TokenEndpointAuthMethod: authMethod,
			ClientSecretPrefix:      secPrefix,
			ClientSecretHash:        secHash,
			RedirectUrisJson:        encodeJSON(cleanURIs),
			GrantTypesJson:          encodeJSON(grantTypes),
			ScopesJson:              encodeJSON(scopes),
			AllowedGroupIdsJson:     "[]",
			AllowUncategorized:      1,
			CreatedAt:               now,
			UpdatedAt:               now,
		}); err != nil {
			return fmt.Errorf("insert dynamic oauth client: %w", err)
		}
		created = &domain.OAuthClient{
			ID:                      clientID,
			Name:                    name,
			RegistrationSource:      "dynamic",
			TokenEndpointAuthMethod: authMethod,
			ClientSecretPrefix:      secPrefix,
			RedirectURIs:            cleanURIs,
			GrantTypes:              grantTypes,
			Scopes:                  scopes,
			GroupAccessMode:         domain.GroupAccessAll,
			AllowedGroupIDs:         []string{},
			AllowUncategorized:      true,
			CreatedAt:               now,
			UpdatedAt:               now,
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return created, rawSecret, nil
}

// GetOAuthClient loads a registered OAuth client by ID (without secret hash).
func (s *Records) GetOAuthClient(ctx context.Context, clientID string) (*domain.OAuthClient, error) {
	row, err := s.q.GetOAuthClientByID(ctx, strings.TrimSpace(clientID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("OAuth client not found")
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth client: %w", err)
	}
	return mapOAuthClientRow(row), nil
}

func mapOAuthClientRow(row sqlc.OauthClient) *domain.OAuthClient {
	groupAccess := domain.GroupAccessFromStored(parseJSONSlice(row.AllowedGroupIdsJson))
	return &domain.OAuthClient{
		ID:                      row.ID,
		OwnerAccountID:          row.OwnerAccountID.String,
		Name:                    row.Name,
		RegistrationSource:      row.RegistrationSource,
		TokenEndpointAuthMethod: row.TokenEndpointAuthMethod,
		ClientSecretPrefix:      row.ClientSecretPrefix,
		RedirectURIs:            parseJSONSlice(row.RedirectUrisJson),
		GrantTypes:              parseJSONSlice(row.GrantTypesJson),
		Scopes:                  parseJSONSlice(row.ScopesJson),
		GroupAccessMode:         groupAccess.Mode,
		AllowedGroupIDs:         groupAccess.IDs,
		AllowUncategorized:      row.AllowUncategorized != 0,
		RevokedAt:               row.RevokedAt.String,
		CreatedAt:               row.CreatedAt,
		UpdatedAt:               row.UpdatedAt,
	}
}

// ListOAuthClients returns OAuth clients owned by actor (admins see all clients).
func (s *Records) ListOAuthClients(ctx context.Context, actor *domain.Actor) ([]domain.OAuthClient, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if actor.IsAdmin {
		return s.ListAllOAuthClients(ctx)
	}
	rows, err := s.q.ListOAuthClientsByOwner(ctx, nullStr(actor.AccountID))
	if err != nil {
		return nil, fmt.Errorf("list oauth clients: %w", err)
	}
	out := make([]domain.OAuthClient, 0, len(rows))
	for _, r := range rows {
		groupAccess := domain.GroupAccessFromStored(parseJSONSlice(r.AllowedGroupIdsJson))
		out = append(out, domain.OAuthClient{
			ID:                      r.ID,
			OwnerAccountID:          r.OwnerAccountID.String,
			Name:                    r.Name,
			RegistrationSource:      r.RegistrationSource,
			TokenEndpointAuthMethod: r.TokenEndpointAuthMethod,
			ClientSecretPrefix:      r.ClientSecretPrefix,
			RedirectURIs:            parseJSONSlice(r.RedirectUrisJson),
			GrantTypes:              parseJSONSlice(r.GrantTypesJson),
			Scopes:                  parseJSONSlice(r.ScopesJson),
			GroupAccessMode:         groupAccess.Mode,
			AllowedGroupIDs:         groupAccess.IDs,
			AllowUncategorized:      r.AllowUncategorized != 0,
			RevokedAt:               r.RevokedAt.String,
			CreatedAt:               r.CreatedAt,
			UpdatedAt:               r.UpdatedAt,
		})
	}
	return out, nil
}

// ListAllOAuthClients returns all registered OAuth clients (CLI & admin usage).
func (s *Records) ListAllOAuthClients(ctx context.Context) ([]domain.OAuthClient, error) {
	rows, err := s.q.ListAllOAuthClients(ctx)
	if err != nil {
		return nil, fmt.Errorf("list all oauth clients: %w", err)
	}
	out := make([]domain.OAuthClient, 0, len(rows))
	for _, r := range rows {
		groupAccess := domain.GroupAccessFromStored(parseJSONSlice(r.AllowedGroupIdsJson))
		out = append(out, domain.OAuthClient{
			ID:                      r.ID,
			OwnerAccountID:          r.OwnerAccountID.String,
			Name:                    r.Name,
			RegistrationSource:      r.RegistrationSource,
			TokenEndpointAuthMethod: r.TokenEndpointAuthMethod,
			ClientSecretPrefix:      r.ClientSecretPrefix,
			RedirectURIs:            parseJSONSlice(r.RedirectUrisJson),
			GrantTypes:              parseJSONSlice(r.GrantTypesJson),
			Scopes:                  parseJSONSlice(r.ScopesJson),
			GroupAccessMode:         groupAccess.Mode,
			AllowedGroupIDs:         groupAccess.IDs,
			AllowUncategorized:      r.AllowUncategorized != 0,
			RevokedAt:               r.RevokedAt.String,
			CreatedAt:               r.CreatedAt,
			UpdatedAt:               r.UpdatedAt,
		})
	}
	return out, nil
}

type UpdateOAuthClientInput struct {
	Name               *string  `json:"name,omitempty"`
	RedirectURIs       []string `json:"redirect_uris,omitempty"`
	GrantTypes         []string `json:"grant_types,omitempty"`
	PermissionStories  []string `json:"permission_stories,omitempty"`
	Scopes             []string `json:"scopes,omitempty"`
	GroupAccessMode    *string  `json:"group_access_mode,omitempty"`
	AllowedGroupIDs    []string `json:"allowed_group_ids,omitempty"`
	AllowUncategorized *bool    `json:"allow_uncategorized,omitempty"`
	RevokeGrants       bool     `json:"revoke_grants,omitempty"`
}

type UpdateOAuthClientResult struct {
	Client                  *domain.OAuthClient `json:"client"`
	PendingCodesInvalidated bool                `json:"pending_codes_invalidated"`
	GrantsRevoked           bool                `json:"grants_revoked"`
}

func sortedStringsCopy(in []string) []string {
	out := append([]string(nil), in...)
	slices.Sort(out)
	return out
}

func groupAccessNarrowed(oldGA, newGA domain.GroupAccess) bool {
	switch oldGA.Mode {
	case domain.GroupAccessAll:
		return newGA.Mode != domain.GroupAccessAll
	case domain.GroupAccessSelected:
		if newGA.Mode == domain.GroupAccessNone {
			return true
		}
		if newGA.Mode == domain.GroupAccessAll {
			return false
		}
		for _, id := range oldGA.IDs {
			if !slices.Contains(newGA.IDs, id) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// UpdateOAuthClient safely edits an active manual OAuth client owned by actor (or any client for admins).
// Display-name-only edits preserve secrets, pending codes, and active grants.
// Callback or ceiling changes invalidate pending authorization codes.
// Narrowing permission ceilings (or RevokeGrants=true) atomically revokes existing grants and tokens.
// Widening ceilings never silently expands existing grants.
func (s *Records) UpdateOAuthClient(ctx context.Context, actor *domain.Actor, clientID string, in UpdateOAuthClientInput) (*UpdateOAuthClientResult, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	var isAdmin int64
	if actor.IsAdmin {
		isAdmin = 1
	}
	now := s.now().Format(time.RFC3339Nano)
	var result *UpdateOAuthClientResult

	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.GetOAuthClientByID(ctx, strings.TrimSpace(clientID))
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("OAuth client not found")
		}
		if err != nil {
			return fmt.Errorf("lookup oauth client: %w", err)
		}
		if !actor.IsAdmin && (!row.OwnerAccountID.Valid || row.OwnerAccountID.String != actor.AccountID) {
			return domain.NotFoundError("OAuth client not found")
		}
		if row.RevokedAt.Valid && row.RevokedAt.String != "" {
			return domain.ConflictError("client_revoked", "cannot edit a revoked OAuth client", nil)
		}
		if row.RegistrationSource != "manual" {
			return domain.ValidationError("dynamic_client_read_only", "dynamically registered OAuth clients cannot be edited; revoke them instead", nil)
		}

		oldName := row.Name
		oldURIs := parseJSONSlice(row.RedirectUrisJson)
		oldGrantTypes := parseJSONSlice(row.GrantTypesJson)
		oldScopes := parseJSONSlice(row.ScopesJson)
		oldGA := domain.GroupAccessFromStored(parseJSONSlice(row.AllowedGroupIdsJson))
		oldAllowUncat := row.AllowUncategorized != 0

		newName := oldName
		if in.Name != nil {
			newName = strings.TrimSpace(*in.Name)
			if newName == "" {
				return domain.ValidationError("invalid_client_metadata", "client name is required", nil)
			}
		}

		newURIs := oldURIs
		if in.RedirectURIs != nil {
			deduped := dedupeStrings(in.RedirectURIs)
			if len(deduped) == 0 {
				return domain.ValidationError("invalid_redirect_uri", "at least one redirect_uri is required", nil)
			}
			newURIs = make([]string, 0, len(deduped))
			for _, u := range deduped {
				valid, vErr := ValidateRedirectURI(u, false)
				if vErr != nil {
					return vErr
				}
				newURIs = append(newURIs, valid)
			}
		}

		scopesSpecified := in.PermissionStories != nil || in.Scopes != nil
		newScopes := oldScopes
		if scopesSpecified {
			resolved, rErr := domain.ResolvePermissionScopes(in.PermissionStories, in.Scopes, nil)
			if rErr != nil {
				return rErr
			}
			validated, vErr := validateOAuthScopes(resolved, nil)
			if vErr != nil {
				return vErr
			}
			newScopes = validated
		}

		newGrantTypes := append([]string(nil), oldGrantTypes...)
		if in.GrantTypes != nil {
			validated, vErr := validateGrantTypes(in.GrantTypes, newScopes)
			if vErr != nil {
				return vErr
			}
			newGrantTypes = validated
		} else if scopesSpecified {
			if !slices.Contains(newScopes, domain.ScopeOfflineAccess) {
				newGrantTypes = slices.DeleteFunc(newGrantTypes, func(gt string) bool {
					return gt == "refresh_token"
				})
				if !slices.Contains(newGrantTypes, "authorization_code") {
					newGrantTypes = []string{"authorization_code"}
				}
			} else if !slices.Contains(oldScopes, domain.ScopeOfflineAccess) && !slices.Contains(oldGrantTypes, "refresh_token") {
				newGrantTypes = append(newGrantTypes, "refresh_token")
			}
		}

		newGA := oldGA
		if in.GroupAccessMode != nil || in.AllowedGroupIDs != nil {
			mode := ""
			if in.GroupAccessMode != nil {
				mode = *in.GroupAccessMode
			}
			ga, gaErr := domain.ResolveGroupAccess(mode, in.AllowedGroupIDs)
			if gaErr != nil {
				return gaErr
			}
			for _, gid := range ga.IDs {
				if err := requireGroupAccess(ctx, q, actor, gid); err != nil {
					return domain.ForbiddenError(fmt.Sprintf("cannot bind OAuth client to inaccessible group %q", gid))
				}
			}
			newGA = ga
		}

		newAllowUncat := oldAllowUncat
		if in.AllowUncategorized != nil {
			newAllowUncat = *in.AllowUncategorized
		}
		var newAllowUncatInt int64
		if newAllowUncat {
			newAllowUncatInt = 1
		}

		callbacksChanged := !slices.Equal(sortedStringsCopy(oldURIs), sortedStringsCopy(newURIs))
		scopesNarrowed := false
		for _, sc := range oldScopes {
			if !slices.Contains(newScopes, sc) {
				scopesNarrowed = true
				break
			}
		}
		grantTypesNarrowed := slices.Contains(oldGrantTypes, "refresh_token") && !slices.Contains(newGrantTypes, "refresh_token")
		ceilingChanged := !slices.Equal(sortedStringsCopy(oldScopes), sortedStringsCopy(newScopes)) ||
			oldAllowUncat != newAllowUncat ||
			oldGA.Mode != newGA.Mode ||
			!slices.Equal(sortedStringsCopy(oldGA.IDs), sortedStringsCopy(newGA.IDs)) ||
			!slices.Equal(sortedStringsCopy(oldGrantTypes), sortedStringsCopy(newGrantTypes))
		narrowed := scopesNarrowed || grantTypesNarrowed || (oldAllowUncat && !newAllowUncat) || groupAccessNarrowed(oldGA, newGA)

		n, err := q.UpdateOAuthClient(ctx, sqlc.UpdateOAuthClientParams{
			Name:                newName,
			RedirectUrisJson:    encodeJSON(newURIs),
			GrantTypesJson:      encodeJSON(newGrantTypes),
			ScopesJson:          encodeJSON(newScopes),
			AllowedGroupIdsJson: encodeJSON(newGA.StoredIDs()),
			AllowUncategorized:  newAllowUncatInt,
			UpdatedAt:           now,
			ID:                  row.ID,
			OwnerAccountID:      nullStr(actor.AccountID),
			Column10:            isAdmin,
		})
		if err != nil {
			return fmt.Errorf("update oauth client: %w", err)
		}
		if n == 0 {
			return domain.ConflictError("client_update_failed", "OAuth client cannot be updated in its current state", nil)
		}

		var pendingInvalidated, grantsRevoked bool
		if narrowed || in.RevokeGrants {
			if err := revokeClientDependentsTx(ctx, q, row.ID, now); err != nil {
				return err
			}
			pendingInvalidated = true
			grantsRevoked = true
		} else if callbacksChanged || ceilingChanged {
			if err := q.InvalidatePendingOAuthCodes(ctx, sqlc.InvalidatePendingOAuthCodesParams{UsedAt: nullStr(now), ClientID: row.ID}); err != nil {
				return err
			}
			pendingInvalidated = true
		}

		row.Name = newName
		row.RedirectUrisJson = encodeJSON(newURIs)
		row.GrantTypesJson = encodeJSON(newGrantTypes)
		row.ScopesJson = encodeJSON(newScopes)
		row.AllowedGroupIdsJson = encodeJSON(newGA.StoredIDs())
		row.AllowUncategorized = newAllowUncatInt
		row.UpdatedAt = now
		result = &UpdateOAuthClientResult{
			Client:                  mapOAuthClientRow(row),
			PendingCodesInvalidated: pendingInvalidated,
			GrantsRevoked:           grantsRevoked,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// RevokeOAuthClient revokes a client and cascades revocation to all its grants and tokens.
func (s *Records) RevokeOAuthClient(ctx context.Context, actor *domain.Actor, clientID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	var isAdmin int64
	if actor.IsAdmin {
		isAdmin = 1
	}
	now := s.now().Format(time.RFC3339Nano)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		n, err := q.RevokeOAuthClient(ctx, sqlc.RevokeOAuthClientParams{
			RevokedAt:      nullStr(now),
			UpdatedAt:      now,
			ID:             clientID,
			OwnerAccountID: nullStr(actor.AccountID),
			Column5:        isAdmin,
		})
		if err != nil {
			return fmt.Errorf("revoke oauth client: %w", err)
		}
		if n == 0 {
			return domain.NotFoundError("OAuth client not found")
		}
		return revokeClientDependentsTx(ctx, q, clientID, now)
	})
}

// RevokeOAuthClientByID revokes a client and all dependents by ID (CLI administration).
func (s *Records) RevokeOAuthClientByID(ctx context.Context, clientID string) error {
	now := s.now().Format(time.RFC3339Nano)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		n, err := q.RevokeOAuthClientByID(ctx, sqlc.RevokeOAuthClientByIDParams{
			RevokedAt: nullStr(now),
			UpdatedAt: now,
			ID:        clientID,
		})
		if err != nil {
			return fmt.Errorf("revoke oauth client: %w", err)
		}
		if n == 0 {
			return domain.NotFoundError("OAuth client not found")
		}
		return revokeClientDependentsTx(ctx, q, clientID, now)
	})
}

// RotateOAuthClientSecret atomically replaces a confidential OAuth client's secret while keeping
// its client_id, name, redirect URIs, and scope/group ceilings unchanged.
// When revokeGrants is true (default in API/CLI), all derived grants and tokens are revoked atomically.
func (s *Records) RotateOAuthClientSecret(ctx context.Context, actor *domain.Actor, clientID string, revokeGrants bool) (*domain.OAuthClient, string, error) {
	if err := requireHuman(actor); err != nil {
		return nil, "", err
	}
	return s.rotateOAuthClientSecret(ctx, actor.AccountID, actor.IsAdmin, clientID, revokeGrants)
}

// RotateOAuthClientSecretByID rotates a confidential client using local CLI administration authority.
func (s *Records) RotateOAuthClientSecretByID(ctx context.Context, clientID string, revokeGrants bool) (*domain.OAuthClient, string, error) {
	return s.rotateOAuthClientSecret(ctx, "", true, clientID, revokeGrants)
}

func (s *Records) rotateOAuthClientSecret(ctx context.Context, accountID string, admin bool, clientID string, revokeGrants bool) (*domain.OAuthClient, string, error) {
	rawSecret, err := randomToken(OAuthClientSecretPrefix, 32)
	if err != nil {
		return nil, "", err
	}
	secPrefix := secretPrefix(rawSecret)
	secHash := hashSecret(rawSecret)
	now := s.now().Format(time.RFC3339Nano)
	var isAdmin int64
	if admin {
		isAdmin = 1
	}

	var updated *domain.OAuthClient
	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.GetOAuthClientByID(ctx, clientID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("OAuth client not found")
		}
		if err != nil {
			return fmt.Errorf("lookup oauth client: %w", err)
		}
		if !admin && (!row.OwnerAccountID.Valid || row.OwnerAccountID.String != accountID) {
			return domain.NotFoundError("OAuth client not found")
		}
		if row.RevokedAt.Valid && row.RevokedAt.String != "" {
			return domain.ConflictError("client_revoked", "cannot regenerate secret for a revoked OAuth client", nil)
		}
		if row.TokenEndpointAuthMethod == "none" {
			return domain.ValidationError("public_client_no_secret", "public PKCE clients do not have a client secret to regenerate", nil)
		}
		n, err := q.RotateOAuthClientSecret(ctx, sqlc.RotateOAuthClientSecretParams{
			ClientSecretPrefix: secPrefix,
			ClientSecretHash:   secHash,
			UpdatedAt:          now,
			ID:                 clientID,
			OwnerAccountID:     nullStr(accountID),
			Column6:            isAdmin,
		})
		if err != nil {
			return fmt.Errorf("rotate oauth client secret: %w", err)
		}
		if n == 0 {
			return domain.ConflictError("client_rotation_failed", "OAuth client cannot be rotated in its current state", nil)
		}
		var revoked int64
		if revokeGrants {
			revoked = 1
			if err := revokeClientDependentsTx(ctx, q, clientID, now); err != nil {
				return err
			}
		}
		if err := q.RecordCredentialRotation(ctx, sqlc.RecordCredentialRotationParams{
			ID: id.New(), CredentialKind: "oauth_client", CredentialID: clientID,
			ActorAccountID: nullStr(accountID), GrantsRevoked: revoked, CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("record OAuth client rotation: %w", err)
		}
		row.ClientSecretPrefix = secPrefix
		row.UpdatedAt = now
		updated = mapOAuthClientRow(row)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return updated, rawSecret, nil
}

func revokeClientDependentsTx(ctx context.Context, q *sqlc.Queries, clientID, now string) error {
	if err := q.InvalidatePendingOAuthCodes(ctx, sqlc.InvalidatePendingOAuthCodesParams{UsedAt: nullStr(now), ClientID: clientID}); err != nil {
		return err
	}
	if err := q.RevokeOAuthGrantsByClient(ctx, sqlc.RevokeOAuthGrantsByClientParams{RevokedAt: nullStr(now), ClientID: clientID}); err != nil {
		return err
	}
	if err := q.RevokeOAuthAccessTokensByClient(ctx, sqlc.RevokeOAuthAccessTokensByClientParams{RevokedAt: nullStr(now), ClientID: clientID}); err != nil {
		return err
	}
	if err := q.RevokeOAuthRefreshTokensByClient(ctx, sqlc.RevokeOAuthRefreshTokensByClientParams{RevokedAt: nullStr(now), ClientID: clientID}); err != nil {
		return err
	}
	return q.RevokeEvidenceDownloadsByOAuthClient(ctx, sqlc.RevokeEvidenceDownloadsByOAuthClientParams{RevokedAt: nullStr(now), ClientID: clientID})
}

func revokeGrantTx(ctx context.Context, q *sqlc.Queries, grantID, now string) error {
	if _, err := q.RevokeOAuthGrantByID(ctx, sqlc.RevokeOAuthGrantByIDParams{RevokedAt: nullStr(now), ID: grantID}); err != nil {
		return err
	}
	if err := q.RevokeOAuthAccessTokensByGrant(ctx, sqlc.RevokeOAuthAccessTokensByGrantParams{RevokedAt: nullStr(now), GrantID: grantID}); err != nil {
		return err
	}
	if err := q.RevokeOAuthRefreshTokensByGrant(ctx, sqlc.RevokeOAuthRefreshTokensByGrantParams{RevokedAt: nullStr(now), GrantID: grantID}); err != nil {
		return err
	}
	return q.RevokeEvidenceDownloadsByTokenID(ctx, sqlc.RevokeEvidenceDownloadsByTokenIDParams{RevokedAt: nullStr(now), CreatedByTokenID: "oauth:" + grantID})
}

func (s *Records) authenticateOAuthClientTx(ctx context.Context, q *sqlc.Queries, clientID, clientSecret string, usedBasic, usedPost bool) (sqlc.OauthClient, error) {
	if strings.TrimSpace(clientID) == "" {
		return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: missing client_id")
	}
	row, err := q.GetOAuthClientByID(ctx, strings.TrimSpace(clientID))
	if errors.Is(err, sql.ErrNoRows) {
		return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: unknown client")
	}
	if err != nil {
		return sqlc.OauthClient{}, fmt.Errorf("lookup oauth client: %w", err)
	}
	if row.RevokedAt.Valid && row.RevokedAt.String != "" {
		return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: client revoked")
	}
	switch row.TokenEndpointAuthMethod {
	case "none":
		if clientSecret != "" {
			return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: unexpected client secret for public client")
		}
		return row, nil
	case "client_secret_basic", "client_secret_post":
		if usedBasic && usedPost {
			return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: multiple client authentication methods")
		}
		if clientSecret == "" || row.ClientSecretHash == "" {
			return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: client secret required")
		}
		if !constantTimeEqual(hashSecret(clientSecret), row.ClientSecretHash) {
			return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: invalid client credentials")
		}
		return row, nil
	default:
		return sqlc.OauthClient{}, domain.UnauthorizedError("invalid_client: unsupported auth method")
	}
}

type IssueOAuthAuthCodeInput struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	PublicURL           string
	Scopes              []string
	PermissionStories   []string
	RequestedScopes     []string
	GroupAccessMode     string
	AllowedGroupIDs     []string
	AllowUncategorized  bool
}

func oauthCeilingAllows(scopes, clientScopes []string, ga, clientGA domain.GroupAccess, allowUncat, clientAllowUncat bool) (string, bool) {
	for _, sc := range scopes {
		if sc == domain.ScopeHumanApprove || !isOAuthAllowedScope(sc) || !slices.Contains(clientScopes, sc) {
			return fmt.Sprintf("scope %q is not permitted for this client", sc), false
		}
	}
	if ga.Mode == domain.GroupAccessAll && clientGA.Mode != domain.GroupAccessAll {
		return "all groups exceeds client ceiling", false
	}
	for _, gid := range ga.IDs {
		if !clientGA.Allows(gid) {
			return fmt.Sprintf("group %q exceeds client ceiling", gid), false
		}
	}
	if allowUncat && !clientAllowUncat {
		return "uncategorized access exceeds client ceiling", false
	}
	return "", true
}

// IssueOAuthAuthorizationCode persists a short-lived one-time PKCE S256 authorization code.
// Client lookup, ceiling validation, and code insertion are serialized in a single transaction
// so concurrent client edits cannot leave an authorization code issued under stale permissions.
func (s *Records) IssueOAuthAuthorizationCode(ctx context.Context, actor *domain.Actor, in IssueOAuthAuthCodeInput) (string, error) {
	if err := requireHuman(actor); err != nil {
		return "", err
	}
	if in.CodeChallengeMethod != "S256" || !isValidPKCEToken(in.CodeChallenge) {
		return "", domain.ValidationError("invalid_request", "PKCE S256 code_challenge is required", nil)
	}
	resource, err := ValidateResourceIndicator(in.Resource, in.PublicURL)
	if err != nil {
		return "", err
	}
	chosenScopes, err := domain.ExpandPermissionStories(in.PermissionStories, in.Scopes)
	if err != nil {
		return "", err
	}
	if len(chosenScopes) == 0 || !slices.ContainsFunc(chosenScopes, func(scope string) bool { return scope != domain.ScopeOfflineAccess }) {
		return "", domain.ValidationError("invalid_scope", "at least one scope must be approved", nil)
	}
	resolvedGA, err := domain.ResolveGroupAccess(in.GroupAccessMode, in.AllowedGroupIDs)
	if err != nil {
		return "", err
	}
	rawCode, err := randomToken(OAuthAuthCodePrefix, 32)
	if err != nil {
		return "", err
	}

	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		client, err := q.GetOAuthClientByID(ctx, strings.TrimSpace(in.ClientID))
		if errors.Is(err, sql.ErrNoRows) || (err == nil && client.RevokedAt.Valid && client.RevokedAt.String != "") {
			return domain.ValidationError("invalid_client", "OAuth client not found or revoked", nil)
		}
		if err != nil {
			return fmt.Errorf("lookup oauth client: %w", err)
		}
		uris := parseJSONSlice(client.RedirectUrisJson)
		if !slices.Contains(uris, in.RedirectURI) {
			return domain.ValidationError("invalid_redirect_uri", "redirect_uri does not match registered URI", nil)
		}

		clientScopes := parseJSONSlice(client.ScopesJson)
		for _, sc := range chosenScopes {
			if sc == domain.ScopeHumanApprove || !isOAuthAllowedScope(sc) || !slices.Contains(clientScopes, sc) || (in.RequestedScopes != nil && !slices.Contains(in.RequestedScopes, sc)) {
				return domain.ValidationError("invalid_scope", fmt.Sprintf("scope %q is not permitted for this client", sc), nil)
			}
		}

		// Enforce client ceiling for groups & uncategorized access.
		clientGroups := domain.GroupAccessFromStored(parseJSONSlice(client.AllowedGroupIdsJson))
		// Old callers that omit the entire group choice inherit the client ceiling.
		groupAccess := resolvedGA
		if in.GroupAccessMode == "" && len(in.AllowedGroupIDs) == 0 {
			groupAccess = clientGroups
		}
		if groupAccess.Mode == domain.GroupAccessAll && clientGroups.Mode != domain.GroupAccessAll {
			return domain.ForbiddenError("all groups exceeds client ceiling")
		}
		for _, gid := range groupAccess.IDs {
			if !clientGroups.Allows(gid) {
				return domain.ForbiddenError(fmt.Sprintf("group %q exceeds client ceiling", gid))
			}
			if err := requireGroupAccess(ctx, q, actor, gid); err != nil {
				return domain.ForbiddenError(fmt.Sprintf("inaccessible group %q", gid))
			}
		}
		allowUncat := in.AllowUncategorized && client.AllowUncategorized != 0
		var allowUncatInt int64
		if allowUncat {
			allowUncatInt = 1
		}

		now := s.now()
		exp := now.Add(s.cfg.OAuthAuthCodeTTL)
		if err := q.InsertOAuthAuthCode(ctx, sqlc.InsertOAuthAuthCodeParams{
			ID:                  id.New(),
			CodeHash:            hashSecret(rawCode),
			ClientID:            client.ID,
			AccountID:           actor.AccountID,
			RedirectUri:         in.RedirectURI,
			CodeChallenge:       in.CodeChallenge,
			CodeChallengeMethod: "S256",
			Resource:            resource,
			ScopesJson:          encodeJSON(chosenScopes),
			AllowedGroupIdsJson: encodeJSON(groupAccess.StoredIDs()),
			AllowUncategorized:  allowUncatInt,
			ExpiresAt:           exp.Format(time.RFC3339Nano),
			CreatedAt:           now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert oauth auth code: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return rawCode, nil
}

type ExchangeOAuthCodeInput struct {
	Code         string
	RedirectURI  string
	CodeVerifier string
	Resource     string
	PublicURL    string
	ClientID     string
	ClientSecret string
	UsedBasic    bool
	UsedPost     bool
}

// ExchangeOAuthAuthorizationCode exchanges a one-time PKCE code for bounded access (and optional refresh) tokens.
// Replaying a used code revokes its previously created grant and all derived tokens.
func (s *Records) ExchangeOAuthAuthorizationCode(ctx context.Context, in ExchangeOAuthCodeInput) (*domain.OAuthTokenResponse, error) {
	if strings.TrimSpace(in.Code) == "" || strings.TrimSpace(in.CodeVerifier) == "" {
		return nil, domain.ValidationError("invalid_request", "code and code_verifier are required", nil)
	}
	if !isValidPKCEToken(in.CodeVerifier) {
		return nil, domain.ValidationError("invalid_grant", "invalid code_verifier format", nil)
	}

	var resp *domain.OAuthTokenResponse
	var replayErr error
	nowTime := s.now()
	now := nowTime.Format(time.RFC3339Nano)

	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		client, err := s.authenticateOAuthClientTx(ctx, q, in.ClientID, in.ClientSecret, in.UsedBasic, in.UsedPost)
		if err != nil {
			return err
		}
		codeRow, err := q.GetOAuthAuthCodeByHash(ctx, hashSecret(in.Code))
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ValidationError("invalid_grant", "authorization code is invalid", nil)
		}
		if err != nil {
			return fmt.Errorf("lookup auth code: %w", err)
		}
		if codeRow.ClientID != client.ID {
			return domain.ValidationError("invalid_grant", "authorization code does not belong to client", nil)
		}
		if codeRow.UsedAt.Valid && codeRow.UsedAt.String != "" {
			if codeRow.GrantID.Valid && codeRow.GrantID.String != "" {
				_ = revokeGrantTx(ctx, q, codeRow.GrantID.String, now)
			}
			// Commit the replay revocation before returning invalid_grant.
			replayErr = domain.ValidationError("invalid_grant", "authorization code has already been used", nil)
			return nil
		}
		exp, err := time.Parse(time.RFC3339Nano, codeRow.ExpiresAt)
		if err != nil || nowTime.After(exp) {
			return domain.ValidationError("invalid_grant", "authorization code has expired", nil)
		}
		if codeRow.RedirectUri != in.RedirectURI {
			return domain.ValidationError("invalid_grant", "redirect_uri mismatch", nil)
		}
		if codeRow.CodeChallengeMethod != "S256" || !constantTimeEqual(computeS256Challenge(in.CodeVerifier), codeRow.CodeChallenge) {
			return domain.ValidationError("invalid_grant", "PKCE verification failed", nil)
		}
		if strings.TrimSpace(in.Resource) != "" {
			reqRes, err := ValidateResourceIndicator(in.Resource, in.PublicURL)
			if err != nil || reqRes != codeRow.Resource {
				return domain.ValidationError("invalid_target", "resource parameter does not match authorized resource", nil)
			}
		}

		scopes := parseJSONSlice(codeRow.ScopesJson)
		clientURIs := parseJSONSlice(client.RedirectUrisJson)
		if !slices.Contains(clientURIs, codeRow.RedirectUri) {
			return domain.ValidationError("invalid_grant", "authorization code redirect_uri is no longer permitted for this client", nil)
		}
		clientScopes := parseJSONSlice(client.ScopesJson)
		clientGroups := domain.GroupAccessFromStored(parseJSONSlice(client.AllowedGroupIdsJson))
		codeGroups := domain.GroupAccessFromStored(parseJSONSlice(codeRow.AllowedGroupIdsJson))
		if reason, ok := oauthCeilingAllows(scopes, clientScopes, codeGroups, clientGroups, codeRow.AllowUncategorized != 0, client.AllowUncategorized != 0); !ok {
			return domain.ValidationError("invalid_grant", "authorization code exceeds current client permissions: "+reason, nil)
		}
		grantTypes := parseJSONSlice(client.GrantTypesJson)
		grantID := id.New()

		if err := q.InsertOAuthGrant(ctx, sqlc.InsertOAuthGrantParams{
			ID:                  grantID,
			ClientID:            client.ID,
			AccountID:           codeRow.AccountID,
			Resource:            codeRow.Resource,
			ScopesJson:          codeRow.ScopesJson,
			AllowedGroupIdsJson: codeRow.AllowedGroupIdsJson,
			AllowUncategorized:  codeRow.AllowUncategorized,
			CreatedAt:           now,
		}); err != nil {
			return fmt.Errorf("insert oauth grant: %w", err)
		}
		if err := q.MarkOAuthAuthCodeUsed(ctx, sqlc.MarkOAuthAuthCodeUsedParams{
			UsedAt:  nullStr(now),
			GrantID: nullStr(grantID),
			ID:      codeRow.ID,
		}); err != nil {
			return fmt.Errorf("mark auth code used: %w", err)
		}

		accessTok, err := s.issueAccessTokenTx(ctx, q, grantID, client.ID, codeRow.AccountID, codeRow.Resource, codeRow.ScopesJson, nowTime)
		if err != nil {
			return err
		}
		var refreshTok string
		if slices.Contains(scopes, domain.ScopeOfflineAccess) && slices.Contains(grantTypes, "refresh_token") {
			refreshTok, _, err = s.issueRefreshTokenTx(ctx, q, grantID, client.ID, codeRow.AccountID, nowTime)
			if err != nil {
				return err
			}
		}

		resp = &domain.OAuthTokenResponse{
			AccessToken:  accessTok,
			TokenType:    "Bearer",
			ExpiresIn:    int64(s.cfg.OAuthAccessTTL.Seconds()),
			RefreshToken: refreshTok,
			Scope:        strings.Join(scopes, " "),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if replayErr != nil {
		return nil, replayErr
	}
	return resp, nil
}

type RefreshOAuthTokenInput struct {
	RefreshToken string
	Scope        string
	Resource     string
	PublicURL    string
	ClientID     string
	ClientSecret string
	UsedBasic    bool
	UsedPost     bool
}

// RefreshOAuthToken rotates a refresh token and issues a fresh access token.
// Reuse of a rotated refresh token revokes the entire parent grant and all derived tokens.
func (s *Records) RefreshOAuthToken(ctx context.Context, in RefreshOAuthTokenInput) (*domain.OAuthTokenResponse, error) {
	if strings.TrimSpace(in.RefreshToken) == "" {
		return nil, domain.ValidationError("invalid_request", "refresh_token is required", nil)
	}
	var resp *domain.OAuthTokenResponse
	var reuseErr error
	nowTime := s.now()
	now := nowTime.Format(time.RFC3339Nano)

	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		client, err := s.authenticateOAuthClientTx(ctx, q, in.ClientID, in.ClientSecret, in.UsedBasic, in.UsedPost)
		if err != nil {
			return err
		}
		clientGrantTypes := parseJSONSlice(client.GrantTypesJson)
		if !slices.Contains(clientGrantTypes, "refresh_token") {
			return domain.ValidationError("unauthorized_client", "client is not authorized to use refresh_token grant", nil)
		}
		rtRow, err := q.GetOAuthRefreshTokenByHash(ctx, hashSecret(in.RefreshToken))
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ValidationError("invalid_grant", "refresh token is invalid", nil)
		}
		if err != nil {
			return fmt.Errorf("lookup refresh token: %w", err)
		}
		if rtRow.ClientID != client.ID {
			return domain.ValidationError("invalid_grant", "refresh token does not belong to client", nil)
		}
		if rtRow.RotatedAt.Valid && rtRow.RotatedAt.String != "" {
			_ = revokeGrantTx(ctx, q, rtRow.GrantID, now)
			reuseErr = domain.ValidationError("invalid_grant", "refresh token reuse detected; grant revoked", nil)
			return nil
		}
		if (rtRow.RevokedAt.Valid && rtRow.RevokedAt.String != "") ||
			(rtRow.GrantRevokedAt.Valid && rtRow.GrantRevokedAt.String != "") ||
			(rtRow.ClientRevokedAt.Valid && rtRow.ClientRevokedAt.String != "") {
			return domain.ValidationError("invalid_grant", "refresh token has been revoked", nil)
		}
		exp, err := time.Parse(time.RFC3339Nano, rtRow.ExpiresAt)
		if err != nil || nowTime.After(exp) {
			return domain.ValidationError("invalid_grant", "refresh token has expired", nil)
		}
		if strings.TrimSpace(in.Resource) != "" {
			reqRes, err := ValidateResourceIndicator(in.Resource, in.PublicURL)
			if err != nil || reqRes != rtRow.Resource {
				return domain.ValidationError("invalid_target", "resource parameter does not match grant resource", nil)
			}
		}

		grantedScopes := parseJSONSlice(rtRow.ScopesJson)
		activeScopes := grantedScopes
		if strings.TrimSpace(in.Scope) != "" {
			reqScopes := dedupeScopes(strings.Fields(in.Scope))
			for _, sc := range reqScopes {
				if sc == domain.ScopeHumanApprove || !slices.Contains(grantedScopes, sc) {
					return domain.ValidationError("invalid_scope", fmt.Sprintf("requested scope %q exceeds original grant", sc), nil)
				}
			}
			activeScopes = reqScopes
		}
		activeScopesJSON := encodeJSON(activeScopes)

		clientScopes := parseJSONSlice(client.ScopesJson)
		if !slices.Contains(clientScopes, domain.ScopeOfflineAccess) {
			return domain.ValidationError("invalid_grant", "client is no longer permitted offline_access", nil)
		}
		clientGroups := domain.GroupAccessFromStored(parseJSONSlice(client.AllowedGroupIdsJson))
		rtGroups := domain.GroupAccessFromStored(parseJSONSlice(rtRow.AllowedGroupIdsJson))
		if reason, ok := oauthCeilingAllows(activeScopes, clientScopes, rtGroups, clientGroups, rtRow.AllowUncategorized != 0, client.AllowUncategorized != 0); !ok {
			return domain.ValidationError("invalid_grant", "refresh grant exceeds current client permissions: "+reason, nil)
		}

		newRefreshTok, newRefreshID, err := s.issueRefreshTokenTx(ctx, q, rtRow.GrantID, client.ID, rtRow.AccountID, nowTime)
		if err != nil {
			return err
		}
		if err := q.MarkOAuthRefreshTokenRotated(ctx, sqlc.MarkOAuthRefreshTokenRotatedParams{
			RotatedAt:    nullStr(now),
			ReplacedByID: nullStr(newRefreshID),
			ID:           rtRow.ID,
		}); err != nil {
			return fmt.Errorf("mark refresh token rotated: %w", err)
		}
		newAccessTok, err := s.issueAccessTokenTx(ctx, q, rtRow.GrantID, client.ID, rtRow.AccountID, rtRow.Resource, activeScopesJSON, nowTime)
		if err != nil {
			return err
		}
		_ = q.TouchOAuthGrantLastUsed(ctx, sqlc.TouchOAuthGrantLastUsedParams{
			LastUsedAt: nullStr(now),
			ID:         rtRow.GrantID,
		})

		resp = &domain.OAuthTokenResponse{
			AccessToken:  newAccessTok,
			TokenType:    "Bearer",
			ExpiresIn:    int64(s.cfg.OAuthAccessTTL.Seconds()),
			RefreshToken: newRefreshTok,
			Scope:        strings.Join(activeScopes, " "),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if reuseErr != nil {
		return nil, reuseErr
	}
	return resp, nil
}

type RevokeOAuthTokenInput struct {
	Token        string
	ClientID     string
	ClientSecret string
	UsedBasic    bool
	UsedPost     bool
}

// RevokeOAuthToken implements RFC 7009 revocation scoped to the authenticating client.
func (s *Records) RevokeOAuthToken(ctx context.Context, in RevokeOAuthTokenInput) error {
	now := s.now().Format(time.RFC3339Nano)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		client, err := s.authenticateOAuthClientTx(ctx, q, in.ClientID, in.ClientSecret, in.UsedBasic, in.UsedPost)
		if err != nil {
			return err
		}
		tok := strings.TrimSpace(in.Token)
		if tok == "" {
			return nil
		}
		th := hashSecret(tok)
		if atRow, err := q.GetOAuthAccessTokenWithContext(ctx, th); err == nil {
			if atRow.ClientID == client.ID {
				_ = q.RevokeOAuthAccessTokenByID(ctx, sqlc.RevokeOAuthAccessTokenByIDParams{RevokedAt: nullStr(now), ID: atRow.ID})
			}
			return nil
		}
		if rtRow, err := q.GetOAuthRefreshTokenByHash(ctx, th); err == nil {
			if rtRow.ClientID == client.ID {
				_ = revokeGrantTx(ctx, q, rtRow.GrantID, now)
			}
			return nil
		}
		return nil
	})
}

func (s *Records) issueAccessTokenTx(ctx context.Context, q *sqlc.Queries, grantID, clientID, accountID, resource, scopesJSON string, now time.Time) (string, error) {
	raw, err := randomToken(OAuthAccessTokenPrefix, 32)
	if err != nil {
		return "", err
	}
	if err := q.InsertOAuthAccessToken(ctx, sqlc.InsertOAuthAccessTokenParams{
		ID:          id.New(),
		GrantID:     grantID,
		ClientID:    clientID,
		AccountID:   accountID,
		TokenPrefix: secretPrefix(raw),
		TokenHash:   hashSecret(raw),
		Resource:    resource,
		ScopesJson:  scopesJSON,
		ExpiresAt:   now.Add(s.cfg.OAuthAccessTTL).Format(time.RFC3339Nano),
		CreatedAt:   now.Format(time.RFC3339Nano),
	}); err != nil {
		return "", fmt.Errorf("insert oauth access token: %w", err)
	}
	return raw, nil
}

func (s *Records) issueRefreshTokenTx(ctx context.Context, q *sqlc.Queries, grantID, clientID, accountID string, now time.Time) (string, string, error) {
	raw, err := randomToken(OAuthRefreshTokenPrefix, 32)
	if err != nil {
		return "", "", err
	}
	rid := id.New()
	if err := q.InsertOAuthRefreshToken(ctx, sqlc.InsertOAuthRefreshTokenParams{
		ID:          rid,
		GrantID:     grantID,
		ClientID:    clientID,
		AccountID:   accountID,
		TokenPrefix: secretPrefix(raw),
		TokenHash:   hashSecret(raw),
		ExpiresAt:   now.Add(s.cfg.OAuthRefreshTTL).Format(time.RFC3339Nano),
		CreatedAt:   now.Format(time.RFC3339Nano),
	}); err != nil {
		return "", "", fmt.Errorf("insert oauth refresh token: %w", err)
	}
	return raw, rid, nil
}

// AuthenticateOAuthAccessToken verifies a bounded OAuth access token, audience binding, and revocation status.
// It always maps to ActorAgent with IsAdmin=false and strips human:approve defensively.
func (s *Records) AuthenticateOAuthAccessToken(ctx context.Context, rawToken, expectedPublicURL string) (*domain.Actor, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, domain.UnauthorizedError("missing bearer token")
	}
	row, err := s.q.GetOAuthAccessTokenWithContext(ctx, hashSecret(rawToken))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.UnauthorizedError("invalid access token")
	}
	if err != nil {
		return nil, fmt.Errorf("authenticate oauth access token: %w", err)
	}
	if (row.RevokedAt.Valid && row.RevokedAt.String != "") ||
		(row.GrantRevokedAt.Valid && row.GrantRevokedAt.String != "") ||
		(row.ClientRevokedAt.Valid && row.ClientRevokedAt.String != "") {
		return nil, domain.UnauthorizedError("access token has been revoked")
	}
	now := s.now()
	exp, err := time.Parse(time.RFC3339Nano, row.ExpiresAt)
	if err != nil || now.After(exp) {
		return nil, domain.UnauthorizedError("access token has expired")
	}
	if base := strings.TrimRight(strings.TrimSpace(expectedPublicURL), "/"); base != "" {
		tokRes := strings.TrimRight(strings.TrimSpace(row.Resource), "/")
		if tokRes != base+"/mcp" && tokRes != base {
			return nil, domain.UnauthorizedError("access token audience mismatch")
		}
	}

	scopes := make(map[string]bool)
	for _, sc := range parseJSONSlice(row.ScopesJson) {
		if sc == domain.ScopeHumanApprove || sc == domain.ScopeOfflineAccess || !isOAuthAllowedScope(sc) {
			continue
		}
		scopes[sc] = true
	}
	groupList := parseJSONSlice(row.AllowedGroupIdsJson)
	groupAccess := domain.GroupAccessFromStored(groupList)
	allowedGroups := make(map[string]bool, len(groupAccess.IDs))
	for _, gid := range groupAccess.IDs {
		if gid != "" {
			allowedGroups[gid] = true
		}
	}

	nowStr := now.Format(time.RFC3339Nano)
	_ = s.q.TouchOAuthAccessTokenLastUsed(ctx, sqlc.TouchOAuthAccessTokenLastUsedParams{
		LastUsedAt: nullStr(nowStr),
		ID:         row.ID,
	})
	_ = s.q.TouchOAuthGrantLastUsed(ctx, sqlc.TouchOAuthGrantLastUsedParams{
		LastUsedAt: nullStr(nowStr),
		ID:         row.GrantID,
	})

	return &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          row.AccountID,
		DisplayName:        row.DisplayName,
		Email:              row.Email,
		SelfContactID:      row.SelfContactID,
		TokenID:            "oauth:" + row.GrantID,
		Scopes:             scopes,
		AllowedGroupIDs:    allowedGroups,
		HasGroupFilter:     groupAccess.Mode != domain.GroupAccessAll,
		AllowUncategorized: row.AllowUncategorized != 0,
		IsAdmin:            false,
	}, nil
}

// ListOAuthGrants returns active and revoked OAuth grants for the authenticated human account.
func (s *Records) ListOAuthGrants(ctx context.Context, actor *domain.Actor) ([]domain.OAuthGrant, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	return s.listOAuthGrantsForAccountID(ctx, actor.AccountID)
}

// ListOAuthGrantsByEmail lists OAuth grants for the specified account email (CLI usage).
func (s *Records) ListOAuthGrantsByEmail(ctx context.Context, email string) ([]domain.OAuthGrant, error) {
	cleanEmail := strings.TrimSpace(strings.ToLower(email))
	row, err := s.q.GetAccountLookupByEmail(ctx, cleanEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError(fmt.Sprintf("account %q not found", email))
	}
	if err != nil {
		return nil, fmt.Errorf("lookup account %q: %w", email, err)
	}
	return s.listOAuthGrantsForAccountID(ctx, row.ID)
}

func (s *Records) listOAuthGrantsForAccountID(ctx context.Context, accountID string) ([]domain.OAuthGrant, error) {
	rows, err := s.q.ListOAuthGrantsByAccount(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("list oauth grants: %w", err)
	}
	out := make([]domain.OAuthGrant, 0, len(rows))
	for _, r := range rows {
		groupAccess := domain.GroupAccessFromStored(parseJSONSlice(r.AllowedGroupIdsJson))
		out = append(out, domain.OAuthGrant{
			ID:                       r.ID,
			ClientID:                 r.ClientID,
			ClientName:               r.ClientName,
			ClientRegistrationSource: r.ClientRegistrationSource,
			AccountID:                r.AccountID,
			Resource:                 r.Resource,
			Scopes:                   parseJSONSlice(r.ScopesJson),
			GroupAccessMode:          groupAccess.Mode,
			AllowedGroupIDs:          groupAccess.IDs,
			AllowUncategorized:       r.AllowUncategorized != 0,
			LastUsedAt:               r.LastUsedAt.String,
			RevokedAt:                r.RevokedAt.String,
			CreatedAt:                r.CreatedAt,
		})
	}
	return out, nil
}

// RevokeOAuthGrant revokes a grant owned by actor and cascades revocation to its tokens.
func (s *Records) RevokeOAuthGrant(ctx context.Context, actor *domain.Actor, grantID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	now := s.now().Format(time.RFC3339Nano)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		n, err := q.RevokeOAuthGrantForAccount(ctx, sqlc.RevokeOAuthGrantForAccountParams{
			RevokedAt: nullStr(now),
			ID:        grantID,
			AccountID: actor.AccountID,
		})
		if err != nil {
			return fmt.Errorf("revoke oauth grant: %w", err)
		}
		if n == 0 {
			return domain.NotFoundError("OAuth grant not found")
		}
		return revokeGrantTx(ctx, q, grantID, now)
	})
}

// RevokeOAuthGrantByID revokes a grant and all tokens by ID (CLI usage).
func (s *Records) RevokeOAuthGrantByID(ctx context.Context, grantID string) error {
	now := s.now().Format(time.RFC3339Nano)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		n, err := q.RevokeOAuthGrantByID(ctx, sqlc.RevokeOAuthGrantByIDParams{
			RevokedAt: nullStr(now),
			ID:        grantID,
		})
		if err != nil {
			return fmt.Errorf("revoke oauth grant: %w", err)
		}
		if n == 0 {
			return domain.NotFoundError("OAuth grant not found")
		}
		return revokeGrantTx(ctx, q, grantID, now)
	})
}

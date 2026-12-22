package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

//go:embed templates/*.gohtml
var oauthTemplatesFS embed.FS

var (
	oauthLoginTmpl   = template.Must(template.ParseFS(oauthTemplatesFS, "templates/oauth_login.gohtml"))
	oauthConsentTmpl = template.Must(template.ParseFS(oauthTemplatesFS, "templates/oauth_consent.gohtml"))
)

const (
	oauthLoginCSRFCookie = "records_oauth_login_csrf"
	dcrRateLimitMax      = 20
	dcrRateLimitWindow   = time.Hour
	oauthCIMDSupported   = false
)

type oauthScopeOption struct {
	Name  string
	Label string
}

type oauthGroupOption struct {
	ID          string
	DisplayName string
}

var oauthScopeDescriptions = map[string]string{
	domain.ScopeContextRead:         "Read authorized groups, contacts, vendors, notes, and rules",
	domain.ScopeCasesRead:           "Read eligible cases and history (excludes human_only / unreleased human_first)",
	domain.ScopeCasesCapture:        "Capture new cases and upload attachments",
	domain.ScopeAttachmentsRead:     "Read original and preview attachments (including REST >5 MiB fallback)",
	domain.ScopeAttachmentsPreviews: "Read preview attachments only",
	domain.ScopeTasksClaim:          "List and claim eligible AI processing tasks",
	domain.ScopeProposalsWrite:      "Submit extraction/allocation/asset proposals (never auto-approves)",
	domain.ScopeAssetsRead:          "Read authorized inventory and warranty records",
	domain.ScopeVendorsWrite:        "Independently create canonical vendors and branch locations",
	domain.ScopeOfflineAccess:       "Issue rotating refresh tokens for unattended sessions",
}

type dcrRateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func newDCRRateLimiter() *dcrRateLimiter {
	return &dcrRateLimiter{buckets: make(map[string][]time.Time)}
}

func (l *dcrRateLimiter) allow(remoteAddr string, now time.Time) bool {
	ip := remoteAddr
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		ip = host
	}
	cutoff := now.Add(-dcrRateLimitWindow)

	l.mu.Lock()
	defer l.mu.Unlock()
	prev := l.buckets[ip]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= dcrRateLimitMax {
		l.buckets[ip] = kept
		return false
	}
	l.buckets[ip] = append(kept, now)
	return true
}

func (s *Server) oauthResourceURL() string {
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/mcp"
}

func (s *Server) oauthResourceMetadataURL() string {
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/.well-known/oauth-protected-resource/mcp"
}

func (s *Server) setWWWAuthenticateChallenge(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PublicURL == "" {
		return
	}
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	challenge := fmt.Sprintf(`Bearer resource_metadata="%s"`, s.oauthResourceMetadataURL())
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		challenge += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
}

func setOAuthNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
}

func setDiscoveryCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

func (s *Server) registerOAuthRoutes() {
	// Human REST API for OAuth client & grant management (always available to authenticated humans).
	s.mux.HandleFunc("GET /api/v1/oauth/clients", s.withAuth(s.handleListOAuthClients))
	s.mux.HandleFunc("POST /api/v1/oauth/clients", s.withAuth(s.handleCreateOAuthClient))
	s.mux.HandleFunc("PATCH /api/v1/oauth/clients/{client_id}", s.withAuth(s.handleUpdateOAuthClient))
	s.mux.HandleFunc("DELETE /api/v1/oauth/clients/{client_id}", s.withAuth(s.handleRevokeOAuthClient))
	s.mux.HandleFunc("POST /api/v1/oauth/clients/{client_id}/rotate-secret", s.withAuth(s.handleRotateOAuthClientSecret))
	s.mux.HandleFunc("GET /api/v1/oauth/grants", s.withAuth(s.handleListOAuthGrants))
	s.mux.HandleFunc("DELETE /api/v1/oauth/grants/{grant_id}", s.withAuth(s.handleRevokeOAuthGrant))

	if s.cfg.PublicURL == "" {
		return
	}

	prmHandler := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.oauthResourceURL(),
		AuthorizationServers:   []string{s.cfg.PublicURL},
		ScopesSupported:        records.OAuthAllowedScopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Records",
	})
	s.mux.Handle("/.well-known/oauth-protected-resource", prmHandler)
	s.mux.Handle("/.well-known/oauth-protected-resource/mcp", prmHandler)

	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleOAuthASMetadata)
	s.mux.HandleFunc("OPTIONS /.well-known/oauth-authorization-server", s.handleOAuthASMetadata)
	s.mux.HandleFunc("GET /.well-known/openid-configuration", s.handleOAuthASMetadata)
	s.mux.HandleFunc("OPTIONS /.well-known/openid-configuration", s.handleOAuthASMetadata)

	s.mux.HandleFunc("GET /oauth/login", s.handleOAuthLoginGet)
	s.mux.HandleFunc("POST /oauth/login", s.handleOAuthLoginPost)
	s.mux.HandleFunc("GET /oauth/authorize", s.handleOAuthAuthorizeGet)
	s.mux.HandleFunc("POST /oauth/authorize", s.handleOAuthAuthorizePost)
	s.mux.HandleFunc("POST /oauth/token", s.handleOAuthToken)
	s.mux.HandleFunc("POST /oauth/revoke", s.handleOAuthRevoke)
	if s.cfg.OAuthAllowDCR {
		s.mux.HandleFunc("POST /oauth/register", s.handleOAuthRegister)
		s.mux.HandleFunc("OPTIONS /oauth/register", s.handleOAuthRegisterOptions)
	}
}

func (s *Server) handleOAuthRegisterOptions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleOAuthASMetadata(w http.ResponseWriter, r *http.Request) {
	setDiscoveryCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	base := strings.TrimRight(s.cfg.PublicURL, "/")
	meta := map[string]any{
		"issuer":                                     base,
		"authorization_endpoint":                     base + "/oauth/authorize",
		"token_endpoint":                             base + "/oauth/token",
		"revocation_endpoint":                        base + "/oauth/revoke",
		"response_types_supported":                   []string{"code"},
		"response_modes_supported":                   []string{"query"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":      []string{"client_secret_basic", "client_secret_post", "none"},
		"revocation_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none"},
		"code_challenge_methods_supported":           []string{"S256"},
		"scopes_supported":                           records.OAuthAllowedScopes(),
		"client_id_metadata_document_supported":      oauthCIMDSupported,
	}
	if s.cfg.OAuthAllowDCR {
		meta["registration_endpoint"] = base + "/oauth/register"
	}
	s.logStage(r, slog.LevelDebug, "oauth.discovery", "kind", "authorization_server", "dcr_enabled", s.cfg.OAuthAllowDCR)
	writeJSON(w, http.StatusOK, meta)
}

func randomOAuthCSRF() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func safeOAuthNext(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "/oauth/authorize?") && !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return ""
}

func constantTimeStrEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Server) ensureLoginCSRFCookie(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(oauthLoginCSRFCookie); err == nil && len(c.Value) >= 24 {
		return c.Value, nil
	}
	tok, err := randomOAuthCSRF()
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oauthLoginCSRFCookie,
		Value:    tok,
		Path:     "/oauth/login",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	})
	return tok, nil
}

func (s *Server) handleOAuthLoginGet(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	next := safeOAuthNext(r.URL.Query().Get("next"))
	if next == "" {
		http.Error(w, "invalid authorization continuation target", http.StatusBadRequest)
		return
	}
	csrf, err := s.ensureLoginCSRFCookie(w, r)
	if err != nil {
		http.Error(w, "failed to initialize sign-in form", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = oauthLoginTmpl.Execute(w, map[string]any{
		"Version":   s.svc.AppVersion(),
		"CSRFToken": csrf,
		"Next":      next,
	})
}

func (s *Server) handleOAuthLoginPost(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	next := safeOAuthNext(r.FormValue("next"))
	if next == "" {
		http.Error(w, "invalid authorization continuation target", http.StatusBadRequest)
		return
	}
	cookieCSRF, err := r.Cookie(oauthLoginCSRFCookie)
	if err != nil || !constantTimeStrEqual(cookieCSRF.Value, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	rawTok, sess, _, err := s.svc.Login(r.Context(), email, password)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = oauthLoginTmpl.Execute(w, map[string]any{
			"Version":   s.svc.AppVersion(),
			"CSRFToken": cookieCSRF.Value,
			"Next":      next,
			"Email":     email,
			"Error":     "Invalid email or password.",
		})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oauthLoginCSRFCookie,
		Value:    "",
		Path:     "/oauth/login",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	})
	s.setSessionCookie(w, rawTok, sess.ExpiresAt)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func writeOAuthRedirectError(w http.ResponseWriter, r *http.Request, redirectURI, code, desc, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, desc, http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) currentHumanSession(r *http.Request) (*domain.Actor, *domain.Session) {
	cookie, err := r.Cookie("records_session")
	if err != nil || cookie.Value == "" {
		return nil, nil
	}
	actor, sess, err := s.svc.AuthenticateSession(r.Context(), cookie.Value)
	if err != nil || actor == nil || sess == nil || actor.Kind != domain.ActorHuman {
		return nil, nil
	}
	return actor, sess
}

// consentProof authenticates the rendered request using the HTTP-only browser
// session token. A submitted form cannot substitute a wider requested scope ceiling.
func consentProof(r *http.Request, fields ...string) string {
	cookie, err := r.Cookie("records_session")
	if err != nil {
		return ""
	}
	payload, _ := json.Marshal(fields)
	mac := hmac.New(sha256.New, []byte(cookie.Value))
	_, _ = mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) renderConsentPage(w http.ResponseWriter, r *http.Request, actor *domain.Actor, sess *domain.Session, client *domain.OAuthClient, redirectURI, resource, state, codeChallenge, codeChallengeMethod string, reqScopes []string, errMsg string, status int) {
	groups, _ := s.svc.ListGroups(r.Context(), actor)
	boundary := domain.GroupAccess{Mode: client.GroupAccessMode, IDs: client.AllowedGroupIDs}
	var groupOpts []oauthGroupOption
	for _, g := range groups {
		if boundary.Allows(g.ID) {
			groupOpts = append(groupOpts, oauthGroupOption{ID: g.ID, DisplayName: g.DisplayName})
		}
	}
	var stories []domain.PermissionStory
	for _, story := range domain.PermissionStories() {
		if story.Implemented && !slices.ContainsFunc(story.Scopes, func(scope string) bool { return !slices.Contains(reqScopes, scope) }) {
			stories = append(stories, story)
		}
	}
	var scopeOpts []oauthScopeOption
	for _, scope := range reqScopes {
		if scope == domain.ScopeOfflineAccess {
			continue
		}
		scopeOpts = append(scopeOpts, oauthScopeOption{Name: scope, Label: oauthScopeDescriptions[scope]})
	}
	requestedScope := strings.Join(reqScopes, " ")
	proof := consentProof(r, client.ID, redirectURI, resource, state, codeChallenge, codeChallengeMethod, requestedScope)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = oauthConsentTmpl.Execute(w, map[string]any{
		"Version": s.svc.AppVersion(), "AccountName": actor.DisplayName, "AccountEmail": actor.Email,
		"ClientID": client.ID, "ClientName": client.Name, "IsDynamic": client.RegistrationSource == "dynamic",
		"RedirectURI": redirectURI, "Resource": resource, "State": state, "CodeChallenge": codeChallenge,
		"CodeChallengeMethod": codeChallengeMethod, "CSRFToken": sess.CSRFToken, "RequestedScope": requestedScope,
		"ConsentProof": proof, "Stories": stories, "Scopes": scopeOpts,
		"OfflineAvailable": slices.Contains(reqScopes, domain.ScopeOfflineAccess) && slices.Contains(client.GrantTypes, "refresh_token"),
		"AllowUncatOption": client.AllowUncategorized, "Groups": groupOpts,
		"AllowAllGroups":       boundary.Mode == domain.GroupAccessAll,
		"SimplifiedDataAccess": boundary.Mode == domain.GroupAccessAll && client.AllowUncategorized,
		"Error":                errMsg,
	})
}

func (s *Server) validateAuthorizeParams(r *http.Request, clientID, redirectURI, responseType, codeChallenge, codeChallengeMethod, resourceParam, scopeParam string) (*domain.OAuthClient, string, []string, string, string) {
	client, err := s.svc.GetOAuthClient(r.Context(), clientID)
	if err != nil || client.RevokedAt != "" {
		return nil, "", nil, "invalid_client", "OAuth client is unknown or revoked"
	}
	if !slices.Contains(client.RedirectURIs, redirectURI) {
		return nil, "", nil, "invalid_redirect_uri", "redirect_uri does not exactly match a registered URI"
	}
	// From here onward redirectURI is strictly verified.
	if responseType != "code" {
		return client, "", nil, "unsupported_response_type", "only response_type=code is supported"
	}
	if codeChallengeMethod != "S256" || len(codeChallenge) < 43 || len(codeChallenge) > 128 {
		return client, "", nil, "invalid_request", "PKCE S256 code_challenge is required"
	}
	resource, err := records.ValidateResourceIndicator(resourceParam, s.cfg.PublicURL)
	if err != nil {
		return client, "", nil, "invalid_target", "requested resource indicator is not valid for this server"
	}
	var reqScopes []string
	if strings.TrimSpace(scopeParam) != "" {
		reqScopes = strings.Fields(scopeParam)
		for _, sc := range reqScopes {
			if sc == domain.ScopeHumanApprove || !slices.Contains(client.Scopes, sc) {
				return client, resource, nil, "invalid_scope", fmt.Sprintf("scope %q is not allowed for this client", sc)
			}
		}
	} else {
		reqScopes = append([]string(nil), client.Scopes...)
	}
	return client, resource, reqScopes, "", ""
}

func (s *Server) handleOAuthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	responseType := q.Get("response_type")
	state := q.Get("state")
	codeChallenge := q.Get("code_challenge")
	codeChallengeMethod := q.Get("code_challenge_method")
	resourceParam := q.Get("resource")
	scopeParam := q.Get("scope")

	client, resource, reqScopes, errCode, errDesc := s.validateAuthorizeParams(
		r, clientID, redirectURI, responseType, codeChallenge, codeChallengeMethod, resourceParam, scopeParam,
	)
	if errCode == "invalid_client" || errCode == "invalid_redirect_uri" {
		s.logStage(r, slog.LevelWarn, "oauth.authorize",
			"result", "rejected",
			"reason", classifyOAuthReason(errCode, errDesc),
			"has_client_id", clientID != "",
			"has_redirect_uri", redirectURI != "",
		)
		http.Error(w, errDesc, http.StatusBadRequest)
		return
	}
	if errCode != "" {
		s.logStage(r, slog.LevelWarn, "oauth.authorize",
			"result", "redirect_error",
			"reason", classifyOAuthReason(errCode, errDesc),
			"has_pkce", codeChallenge != "",
			"has_resource", resourceParam != "",
		)
		writeOAuthRedirectError(w, r, redirectURI, errCode, errDesc, state)
		return
	}
	if len(q["resource"]) > 1 {
		s.logStage(r, slog.LevelWarn, "oauth.authorize",
			"result", "redirect_error",
			"reason", "repeated_resource",
			"has_resource", true,
		)
		writeOAuthRedirectError(w, r, redirectURI, "invalid_request", "repeated resource parameter is not allowed", state)
		return
	}
	if q.Has("resource") && strings.TrimSpace(q.Get("resource")) == "" {
		s.logStage(r, slog.LevelWarn, "oauth.authorize",
			"result", "redirect_error",
			"reason", "invalid_resource",
			"has_resource", true,
		)
		writeOAuthRedirectError(w, r, redirectURI, "invalid_target", "resource parameter must not be empty", state)
		return
	}

	actor, sess := s.currentHumanSession(r)
	if actor == nil || sess == nil {
		s.logStage(r, slog.LevelInfo, "oauth.authorize", "result", "login_required")
		next := "/oauth/authorize?" + r.URL.RawQuery
		http.Redirect(w, r, "/oauth/login?next="+url.QueryEscape(next), http.StatusFound)
		return
	}
	s.logStage(r, slog.LevelInfo, "oauth.authorize", "result", "consent_rendered", "requested_scope_count", len(reqScopes))
	s.renderConsentPage(w, r, actor, sess, client, redirectURI, resource, state, codeChallenge, codeChallengeMethod, reqScopes, "", http.StatusOK)
}

func (s *Server) handleOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	responseType := r.FormValue("response_type")
	state := r.FormValue("state")
	codeChallenge := r.FormValue("code_challenge")
	codeChallengeMethod := r.FormValue("code_challenge_method")
	resourceParam := r.FormValue("resource")

	client, resource, requestedScopes, errCode, errDesc := s.validateAuthorizeParams(
		r, clientID, redirectURI, responseType, codeChallenge, codeChallengeMethod, resourceParam, r.FormValue("requested_scope"),
	)
	if errCode == "invalid_client" || errCode == "invalid_redirect_uri" {
		http.Error(w, errDesc, http.StatusBadRequest)
		return
	}
	if errCode != "" {
		writeOAuthRedirectError(w, r, redirectURI, errCode, errDesc, state)
		return
	}

	actor, sess := s.currentHumanSession(r)
	if actor == nil || sess == nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if !constantTimeStrEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		s.logStage(r, slog.LevelWarn, "oauth.consent", "result", "rejected", "reason", "csrf_failed")
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	proof := consentProof(r, clientID, redirectURI, resource, state, codeChallenge, codeChallengeMethod, strings.Join(requestedScopes, " "))
	if proof == "" || !constantTimeStrEqual(proof, r.FormValue("consent_proof")) {
		http.Error(w, "authorization request changed; restart the connection", http.StatusForbidden)
		return
	}
	if r.FormValue("action") == "deny" {
		s.logStage(r, slog.LevelInfo, "oauth.consent", "result", "denied", "reason", "access_denied")
		writeOAuthRedirectError(w, r, redirectURI, "access_denied", "user denied authorization", state)
		return
	}

	chosenScopes := slices.DeleteFunc(r.Form["scope"], func(scope string) bool { return scope == domain.ScopeOfflineAccess })
	if r.FormValue("offline_access") == "true" {
		chosenScopes = append(chosenScopes, domain.ScopeOfflineAccess)
	}
	allowUncat := r.FormValue("allow_uncategorized") == "true"
	groupAccessMode := r.FormValue("group_access_mode")
	groupIDs := r.Form["group_id"]
	if r.FormValue("data_access") == "all" {
		groupAccessMode = domain.GroupAccessAll
		allowUncat = true
		groupIDs = nil
	}

	code, err := s.svc.IssueOAuthAuthorizationCode(r.Context(), actor, records.IssueOAuthAuthCodeInput{
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: codeChallengeMethod,
		Resource:            resource,
		PublicURL:           s.cfg.PublicURL,
		Scopes:              chosenScopes,
		PermissionStories:   r.Form["story"],
		RequestedScopes:     requestedScopes,
		GroupAccessMode:     groupAccessMode,
		AllowedGroupIDs:     groupIDs,
		AllowUncategorized:  allowUncat,
	})
	if err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.consent", "result", "rejected", "reason", classifyOAuthReason("", err.Error()))
		s.renderConsentPage(w, r, actor, sess, client, redirectURI, resource, state, codeChallenge, codeChallengeMethod, requestedScopes, err.Error(), http.StatusBadRequest)
		return
	}
	// Report the effective approved scopes (stories expanded), not the explicitly submitted ones.
	effectiveScopes, _ := domain.ExpandPermissionStories(r.Form["story"], chosenScopes)
	s.logStage(r, slog.LevelInfo, "oauth.consent",
		"result", "approved",
		"scope_count", len(effectiveScopes),
		"story_count", len(r.Form["story"]),
		"group_count", len(groupIDs),
		"allow_uncategorized", allowUncat,
	)
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func extractOAuthClientAuth(r *http.Request) (clientID, clientSecret string, usedBasic, usedPost bool, err error) {
	if authHdr := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(strings.TrimSpace(authHdr)), "basic ") {
		usedBasic = true
		encoded := strings.TrimSpace(authHdr[6:])
		decoded, decErr := base64.StdEncoding.DecodeString(encoded)
		if decErr != nil {
			return "", "", true, false, domain.UnauthorizedError("invalid_client: malformed basic auth")
		}
		rawID, rawSecret, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return "", "", true, false, domain.UnauthorizedError("invalid_client: malformed basic auth credentials")
		}
		cid, err1 := url.QueryUnescape(rawID)
		csec, err2 := url.QueryUnescape(rawSecret)
		if err1 != nil || err2 != nil {
			return "", "", true, false, domain.UnauthorizedError("invalid_client: malformed urlencoded basic credentials")
		}
		clientID = cid
		clientSecret = csec
	}
	postID := r.PostFormValue("client_id")
	postSecret := r.PostFormValue("client_secret")
	if postSecret != "" {
		usedPost = true
		if usedBasic {
			return "", "", true, true, domain.UnauthorizedError("invalid_client: multiple client authentication methods")
		}
		clientSecret = postSecret
	}
	if postID != "" {
		if usedBasic && postID != clientID {
			return "", "", true, true, domain.UnauthorizedError("invalid_client: conflicting client_id values")
		}
		if clientID == "" {
			clientID = postID
		}
	}
	return clientID, clientSecret, usedBasic, usedPost, nil
}

func writeOAuthError(w http.ResponseWriter, status int, errCode, errDesc string) {
	setOAuthNoStoreHeaders(w)
	if status == http.StatusUnauthorized && errCode == "invalid_client" {
		w.Header().Set("WWW-Authenticate", `Basic realm="records"`)
	}
	writeJSON(w, status, map[string]string{
		"error":             errCode,
		"error_description": errDesc,
	})
}

func mapServiceOAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrUnauthorized) {
		msg := err.Error()
		var apiErr *domain.APIError
		if errors.As(err, &apiErr) {
			msg = apiErr.Message
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", strings.TrimPrefix(msg, "invalid_client: "))
		return
	}
	var apiErr *domain.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.Code
		switch code {
		case "invalid_request", "invalid_client", "invalid_grant", "invalid_scope", "invalid_target", "unsupported_grant_type", "unauthorized_client":
			writeOAuthError(w, http.StatusBadRequest, code, apiErr.Message)
			return
		}
	}
	writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
}

func extractOAuthResourceParam(r *http.Request) (string, error) {
	qVals := r.URL.Query()["resource"]
	fVals := r.PostForm["resource"]
	if len(qVals) > 1 || len(fVals) > 1 {
		return "", domain.ValidationError("invalid_request", "repeated resource parameter is not allowed", nil)
	}
	if len(qVals) == 1 && strings.TrimSpace(qVals[0]) == "" {
		return "", domain.ValidationError("invalid_target", "resource parameter must not be empty", nil)
	}
	if len(fVals) == 1 && strings.TrimSpace(fVals[0]) == "" {
		return "", domain.ValidationError("invalid_target", "resource parameter must not be empty", nil)
	}
	if len(qVals) == 1 && len(fVals) == 1 {
		qNorm := strings.TrimRight(strings.TrimSpace(qVals[0]), "/")
		fNorm := strings.TrimRight(strings.TrimSpace(fVals[0]), "/")
		if qNorm != fNorm {
			return "", domain.ValidationError("invalid_request", "conflicting resource parameters in query and form", nil)
		}
		return strings.TrimSpace(fVals[0]), nil
	}
	if len(qVals) == 1 {
		return strings.TrimSpace(qVals[0]), nil
	}
	if len(fVals) == 1 {
		return strings.TrimSpace(fVals[0]), nil
	}
	return "", nil
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if err := r.ParseForm(); err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.token", "result", "rejected", "reason", "malformed_request")
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	clientID, clientSecret, usedBasic, usedPost, err := extractOAuthClientAuth(r)
	if err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.token", "result", "rejected", "reason", "invalid_client")
		mapServiceOAuthError(w, err)
		return
	}
	resourceParam, err := extractOAuthResourceParam(r)
	if err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.token", "result", "rejected", "reason", classifyOAuthReason("", err.Error()))
		mapServiceOAuthError(w, err)
		return
	}

	grantType := r.PostFormValue("grant_type")
	switch grantType {
	case "authorization_code":
		tok, err := s.svc.ExchangeOAuthAuthorizationCode(r.Context(), records.ExchangeOAuthCodeInput{
			Code:         r.PostFormValue("code"),
			RedirectURI:  r.PostFormValue("redirect_uri"),
			CodeVerifier: r.PostFormValue("code_verifier"),
			Resource:     resourceParam,
			PublicURL:    s.cfg.PublicURL,
			ClientID:     clientID,
			ClientSecret: clientSecret,
			UsedBasic:    usedBasic,
			UsedPost:     usedPost,
		})
		if err != nil {
			s.logStage(r, slog.LevelWarn, "oauth.token", "grant_type", "authorization_code", "result", "rejected", "reason", classifyOAuthReason("", err.Error()))
			mapServiceOAuthError(w, err)
			return
		}
		s.logStage(r, slog.LevelInfo, "oauth.token", "grant_type", "authorization_code", "result", "issued", "has_refresh_token", tok.RefreshToken != "")
		writeJSON(w, http.StatusOK, tok)
	case "refresh_token":
		tok, err := s.svc.RefreshOAuthToken(r.Context(), records.RefreshOAuthTokenInput{
			RefreshToken: r.PostFormValue("refresh_token"),
			Scope:        r.PostFormValue("scope"),
			Resource:     resourceParam,
			PublicURL:    s.cfg.PublicURL,
			ClientID:     clientID,
			ClientSecret: clientSecret,
			UsedBasic:    usedBasic,
			UsedPost:     usedPost,
		})
		if err != nil {
			s.logStage(r, slog.LevelWarn, "oauth.refresh", "result", "rejected", "reason", classifyOAuthReason("", err.Error()))
			mapServiceOAuthError(w, err)
			return
		}
		s.logStage(r, slog.LevelInfo, "oauth.refresh", "result", "rotated")
		writeJSON(w, http.StatusOK, tok)
	default:
		s.logStage(r, slog.LevelWarn, "oauth.token", "result", "rejected", "reason", "unsupported_grant_type")
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

func (s *Server) handleOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	clientID, clientSecret, usedBasic, usedPost, err := extractOAuthClientAuth(r)
	if err != nil {
		mapServiceOAuthError(w, err)
		return
	}
	if err := s.svc.RevokeOAuthToken(r.Context(), records.RevokeOAuthTokenInput{
		Token:        r.PostFormValue("token"),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		UsedBasic:    usedBasic,
		UsedPost:     usedPost,
	}); err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.revoke", "result", "rejected", "reason", classifyOAuthReason("", err.Error()))
		mapServiceOAuthError(w, err)
		return
	}
	s.logStage(r, slog.LevelInfo, "oauth.revoke", "result", "ok")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	setOAuthNoStoreHeaders(w)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if !s.cfg.OAuthAllowDCR {
		s.logStage(r, slog.LevelWarn, "oauth.dcr", "result", "rejected", "reason", "dcr_disabled")
		http.NotFound(w, r)
		return
	}
	if !s.dcrLimiter.allow(r.RemoteAddr, time.Now().UTC()) {
		s.logStage(r, slog.LevelWarn, "oauth.dcr", "result", "rejected", "reason", "rate_limited")
		writeOAuthError(w, http.StatusTooManyRequests, "invalid_request", "dynamic client registration rate limit exceeded")
		return
	}
	var in records.DynamicOAuthClientInput
	if err := decodeJSONBody(r, &in, 64<<10); err != nil {
		s.logStage(r, slog.LevelWarn, "oauth.dcr", "result", "rejected", "reason", "malformed_request")
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	hasClientName := strings.TrimSpace(in.ClientName) != ""
	hasAuthMethod := strings.TrimSpace(in.TokenEndpointAuthMethod) != ""
	hasScope := strings.TrimSpace(in.Scope) != ""
	redirectCount := len(in.RedirectURIs)
	client, secret, err := s.svc.RegisterDynamicOAuthClient(r.Context(), in)
	if err != nil {
		var apiErr *domain.APIError
		if errors.As(err, &apiErr) {
			status := http.StatusBadRequest
			if errors.Is(err, domain.ErrConflict) {
				status = http.StatusTooManyRequests
			}
			s.logStage(r, slog.LevelWarn, "oauth.dcr",
				"result", "rejected",
				"reason", classifyOAuthReason(apiErr.Code, apiErr.Message),
				"error_code", apiErr.Code,
				"has_client_name", hasClientName,
				"has_auth_method", hasAuthMethod,
				"has_scope", hasScope,
				"redirect_uri_count", redirectCount,
			)
			writeOAuthError(w, status, apiErr.Code, apiErr.Message)
			return
		}
		s.logStage(r, slog.LevelError, "oauth.dcr", "result", "error", "reason", "internal_error")
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to register client")
		return
	}
	s.logStage(r, slog.LevelInfo, "oauth.dcr",
		"result", "registered",
		"auth_method", client.TokenEndpointAuthMethod,
		"has_client_name", hasClientName,
		"has_auth_method", hasAuthMethod,
		"has_scope", hasScope,
		"redirect_uri_count", len(client.RedirectURIs),
		"scope_count", len(client.Scopes),
	)
	resp := map[string]any{
		"client_id":                  client.ID,
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                client.GrantTypes,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
		"scope":                      strings.Join(client.Scopes, " "),
		"client_id_issued_at":        time.Now().UTC().Unix(),
	}
	if secret != "" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

// --- Human REST management handlers ---

func (s *Server) handleListOAuthClients(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	clients, err := s.svc.ListOAuthClients(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": clients})
}

func (s *Server) handleCreateOAuthClient(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateOAuthClientInput
	if err := decodeJSONBody(r, &in, 128<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	client, secret, err := s.svc.CreateOAuthClient(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	resp := map[string]any{"client": client}
	if secret != "" {
		resp["client_secret"] = secret
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleUpdateOAuthClient(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.UpdateOAuthClientInput
	if err := decodeJSONBody(r, &in, 128<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	res, err := s.svc.UpdateOAuthClient(r.Context(), actor, r.PathValue("client_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRevokeOAuthClient(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.RevokeOAuthClient(r.Context(), actor, r.PathValue("client_id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

func (s *Server) handleRotateOAuthClientSecret(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	revokeGrants := true
	if r.Body != nil && r.ContentLength != 0 {
		var in struct {
			RevokeGrants *bool `json:"revoke_grants,omitempty"`
		}
		if err := decodeJSONBody(r, &in, 16<<10); err != nil {
			writeServiceError(w, err)
			return
		}
		if in.RevokeGrants != nil {
			revokeGrants = *in.RevokeGrants
		}
	}
	client, secret, err := s.svc.RotateOAuthClientSecret(r.Context(), actor, r.PathValue("client_id"), revokeGrants)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"client":         client,
		"client_secret":  secret,
		"grants_revoked": revokeGrants,
	})
}

func (s *Server) handleListOAuthGrants(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	grants, err := s.svc.ListOAuthGrants(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": grants})
}

func (s *Server) handleRevokeOAuthGrant(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.RevokeOAuthGrant(r.Context(), actor, r.PathValue("grant_id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// Keep json import explicitly used if refactored later.
var _ = json.Marshal

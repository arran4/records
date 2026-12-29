package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type oauthTestEnv struct {
	t         *testing.T
	svc       *records.Records
	db        *sql.DB
	srv       *httptest.Server
	publicURL string
	nowMu     sync.Mutex
	now       time.Time
	admin     *domain.Account
	human     *domain.Actor
	groupA    *domain.Group
	groupB    *domain.Group
	manualTok string
}

func newOAuthTestEnv(t *testing.T, publicURL string, allowDCR bool) *oauthTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 64<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}

	env := &oauthTestEnv{
		t:   t,
		db:  sqlDB,
		now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{
		OAuthAccessTTL:   time.Hour,
		OAuthRefreshTTL:  24 * time.Hour,
		OAuthAuthCodeTTL: 5 * time.Minute,
		Now: func() time.Time {
			env.nowMu.Lock()
			defer env.nowMu.Unlock()
			return env.now
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	env.svc = svc

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "correct-horse-battery",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	env.admin = acc
	env.human = &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	nameA, nameB := "Household", "Work"
	gA, err := svc.CreateGroup(ctx, env.human, records.CreateGroupInput{Name: &nameA, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatalf("create group A: %v", err)
	}
	gB, err := svc.CreateGroup(ctx, env.human, records.CreateGroupInput{Name: &nameB, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatalf("create group B: %v", err)
	}
	env.groupA = gA
	env.groupB = gB

	manualRaw, _, err := svc.CreateAgentToken(ctx, env.human, records.CreateAgentTokenInput{
		Name: "manual-cli",
	})
	if err != nil {
		t.Fatalf("create manual token: %v", err)
	}
	env.manualTok = manualRaw

	// Capture server after httptest gives us a loopback URL if publicURL == "SELF".
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	resolvedPublic := publicURL
	if publicURL == "SELF" {
		resolvedPublic = srv.URL
	}
	apiSrv := api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes: 64 << 20,
		CookieSecure:   false,
		PublicURL:      resolvedPublic,
		OAuthAllowDCR:  allowDCR,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
	})
	handler = apiSrv
	env.srv = srv
	env.publicURL = resolvedPublic
	return env
}

func (e *oauthTestEnv) advance(d time.Duration) {
	e.nowMu.Lock()
	defer e.nowMu.Unlock()
	e.now = e.now.Add(d)
}

func makePKCE(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func noRedirectClient(jar http.CookieJar) *http.Client {
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func extractHiddenInput(t *testing.T, htmlBody, name string) string {
	t.Helper()
	marker := fmt.Sprintf(`name="%s" value="`, name)
	idx := strings.Index(htmlBody, marker)
	if idx < 0 {
		t.Fatalf("hidden input %q not found in HTML:\n%s", name, htmlBody)
	}
	rest := htmlBody[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		t.Fatalf("unterminated hidden input %q", name)
	}
	return rest[:end]
}

func (e *oauthTestEnv) runLoginAndAuthorize(t *testing.T, clientID, redirectURI, verifier, state, scope, resource string, approve bool, groupIDs []string, allowUncat bool) (code string, returnedState string, redirectErr string, jar http.CookieJar) {
	t.Helper()
	jar, _ = cookiejar.New(nil)
	hc := noRedirectClient(jar)

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", makePKCE(verifier))
	q.Set("code_challenge_method", "S256")
	if scope != "" {
		q.Set("scope", scope)
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	authURL := e.srv.URL + "/oauth/authorize?" + q.Encode()
	resp, err := hc.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 to login, got %d", resp.StatusCode)
	}
	loginURL := e.srv.URL + resp.Header.Get("Location")
	if !strings.HasPrefix(resp.Header.Get("Location"), "/oauth/login?next=") {
		t.Fatalf("unexpected login redirect: %s", resp.Header.Get("Location"))
	}

	// Fetch login form and extract double-submit CSRF token.
	resp, err = hc.Get(loginURL)
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), "<footer>Records "+e.svc.AppVersion()+"</footer>") {
		t.Fatal("OAuth login footer must show the running version")
	}
	if !strings.Contains(string(body), `<link rel="icon" type="image/svg+xml" href="/favicon.svg">`) {
		t.Fatal("OAuth login lacks Records favicon")
	}
	loginCSRF := extractHiddenInput(t, string(body), "csrf_token")
	nextVal := html.UnescapeString(extractHiddenInput(t, string(body), "next"))

	// Wrong password fails 401.
	badForm := url.Values{"csrf_token": {loginCSRF}, "next": {nextVal}, "email": {"owner@example.test"}, "password": {"wrong-pass"}}
	resp, err = hc.PostForm(e.srv.URL+"/oauth/login", badForm)
	if err != nil {
		t.Fatalf("POST bad login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", resp.StatusCode)
	}

	// Valid login succeeds 303 back to authorize.
	okForm := url.Values{"csrf_token": {loginCSRF}, "next": {nextVal}, "email": {"owner@example.test"}, "password": {"correct-horse-battery"}}
	resp, err = hc.PostForm(e.srv.URL+"/oauth/login", okForm)
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 from login, got %d", resp.StatusCode)
	}

	// Fetch consent page.
	resp, err = hc.Get(e.srv.URL + resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET consent: %v", err)
	}
	consentBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	consentHTML := string(consentBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 consent page, got %d: %s", resp.StatusCode, consentHTML)
	}
	if !strings.Contains(consentHTML, "<footer>Records "+e.svc.AppVersion()+"</footer>") {
		t.Fatal("OAuth consent footer must show the running version")
	}
	if !strings.Contains(consentHTML, `<link rel="icon" type="image/svg+xml" href="/favicon.svg">`) {
		t.Fatal("OAuth consent lacks Records favicon")
	}
	if strings.Contains(consentHTML, `value="human:approve"`) {
		t.Fatalf("consent page must never expose human:approve checkbox")
	}
	csrf := extractHiddenInput(t, consentHTML, "csrf_token")

	// Invalid CSRF on POST /oauth/authorize must fail 403.
	badCSRF := url.Values{
		"csrf_token":            {"forged-csrf"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {state},
		"code_challenge":        {makePKCE(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
		"action":                {"approve"},
		"scope":                 strings.Fields(scope),
	}
	resp, err = hc.PostForm(e.srv.URL+"/oauth/authorize", badCSRF)
	if err != nil {
		t.Fatalf("POST bad csrf consent: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for forged CSRF, got %d", resp.StatusCode)
	}

	// Submit real consent decision.
	form := url.Values{
		"csrf_token":            {csrf},
		"requested_scope":       {html.UnescapeString(extractHiddenInput(t, consentHTML, "requested_scope"))},
		"consent_proof":         {extractHiddenInput(t, consentHTML, "consent_proof")},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {state},
		"code_challenge":        {makePKCE(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
	}
	if approve {
		form.Set("action", "approve")
	} else {
		form.Set("action", "deny")
	}
	for _, sc := range strings.Fields(scope) {
		if sc == domain.ScopeOfflineAccess {
			form.Set("offline_access", "true")
		} else {
			form.Add("scope", sc)
		}
	}
	if scope == "" {
		form.Add("scope", domain.ScopeContextRead)
	}
	if allowUncat {
		form.Set("allow_uncategorized", "true")
	}
	for _, gid := range groupIDs {
		form.Add("group_id", gid)
	}
	resp, err = hc.PostForm(e.srv.URL+"/oauth/authorize", form)
	if err != nil {
		t.Fatalf("POST consent: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 callback redirect, got %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect location: %v", err)
	}
	return loc.Query().Get("code"), loc.Query().Get("state"), loc.Query().Get("error"), jar
}

func postTokenForm(t *testing.T, serverURL string, form url.Values, basicID, basicSecret string) (int, map[string]any, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, serverURL+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicID != "" || basicSecret != "" {
		req.SetBasicAuth(url.QueryEscape(basicID), url.QueryEscape(basicSecret))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /oauth/token: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, resp.Header
}

type staticBearerRT struct {
	token string
	base  http.RoundTripper
}

func (b *staticBearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(c)
}

func TestOAuthDisabledWhenPublicURLUnset(t *testing.T) {
	env := newOAuthTestEnv(t, "", false)

	resp, err := http.Get(env.srv.URL + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("GET prm: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when OAuth disabled, got %d", resp.StatusCode)
	}

	resp, err = http.Get(env.srv.URL + "/api/v1/auth/status")
	if err != nil {
		t.Fatalf("GET auth status: %v", err)
	}
	var st struct {
		OAuth struct {
			Enabled bool `json:"enabled"`
		} `json:"oauth"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()
	if st.OAuth.Enabled {
		t.Fatalf("expected oauth.enabled=false when PublicURL is empty")
	}

	// Unauthenticated /mcp still rejects with 401 and manual Bearer token still works.
	req, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/mcp", strings.NewReader("{}"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("unexpected WWW-Authenticate when PublicURL unset: %s", resp.Header.Get("WWW-Authenticate"))
	}
}

func TestOAuthDiscoveryAndSpoofedHeaderProtection(t *testing.T) {
	env := newOAuthTestEnv(t, "https://records.arran.net.au", false)

	// Unauthenticated /mcp returns 401 + RFC 9728 WWW-Authenticate pointing strictly to configured PublicURL.
	req, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/mcp", strings.NewReader("{}"))
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "http")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	wantChal := `Bearer resource_metadata="https://records.arran.net.au/.well-known/oauth-protected-resource/mcp"`
	if got := resp.Header.Get("WWW-Authenticate"); got != wantChal {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, wantChal)
	}

	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		req, _ = http.NewRequest(http.MethodGet, env.srv.URL+p, nil)
		req.Header.Set("X-Forwarded-Host", "evil.example")
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", p, resp.StatusCode)
		}
		if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("missing CORS header on %s", p)
		}
		var prm map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&prm)
		_ = resp.Body.Close()
		if prm["resource"] != "https://records.arran.net.au/mcp" {
			t.Fatalf("unexpected PRM resource: %v", prm["resource"])
		}
	}

	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		resp, err = http.Get(env.srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		var meta map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&meta)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", p, resp.StatusCode)
		}
		if meta["issuer"] != "https://records.arran.net.au" {
			t.Fatalf("issuer = %v", meta["issuer"])
		}
		if _, hasReg := meta["registration_endpoint"]; hasReg {
			t.Fatalf("registration_endpoint must be omitted when DCR disabled")
		}
		if meta["client_id_metadata_document_supported"] != false {
			t.Fatalf("expected client_id_metadata_document_supported=false")
		}
	}

	// Open redirect attempt on /oauth/login rejected.
	resp, err = http.Get(env.srv.URL + "/oauth/login?next=https://evil.example/steal")
	if err != nil {
		t.Fatalf("GET open redirect login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for open redirect next, got %d", resp.StatusCode)
	}
}

func TestOAuthAuthorizationCodePKCEAndSecurityGuards(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	geminiCallback := "https://oauth-redirect.googleusercontent.com/r/records-synthetic-id"

	// Reject human:approve during manual registration.
	if _, _, err := env.svc.CreateOAuthClient(context.Background(), env.human, records.CreateOAuthClientInput{
		Name:         "Bad",
		RedirectURIs: []string{geminiCallback},
		Scopes:       []string{domain.ScopeHumanApprove},
	}); err == nil {
		t.Fatalf("expected error registering client with human:approve")
	}

	// Register confidential client matching Gemini's exact callback URI.
	client, secret, err := env.svc.CreateOAuthClient(context.Background(), env.human, records.CreateOAuthClientInput{
		Name:                    "Gemini Connected App",
		RedirectURIs:            []string{geminiCallback},
		TokenEndpointAuthMethod: "client_secret_basic",
	})
	if err != nil {
		t.Fatalf("create oauth client: %v", err)
	}
	if secret == "" {
		t.Fatalf("expected client secret for confidential client")
	}

	// Unregistered redirect URI must return 400 directly without redirecting.
	hc := noRedirectClient(nil)
	resp, err := hc.Get(env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ID) + "&redirect_uri=https://evil.example/cb&code_challenge=" + makePKCE("a-very-long-valid-pkce-verifier-string-1234567890") + "&code_challenge_method=S256")
	if err != nil {
		t.Fatalf("GET bad redirect: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Fatalf("expected direct 400 without redirect, got status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Missing / plain PKCE rejected via redirect to registered URI.
	resp, err = hc.Get(env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ID) + "&redirect_uri=" + url.QueryEscape(geminiCallback) + "&code_challenge=plainchallenge12345678901234567890123456789012&code_challenge_method=plain&state=s1")
	if err != nil {
		t.Fatalf("GET plain pkce: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_request") {
		t.Fatalf("expected invalid_request redirect for plain PKCE, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Foreign resource parameter rejected.
	resp, err = hc.Get(env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ID) + "&redirect_uri=" + url.QueryEscape(geminiCallback) + "&code_challenge=" + makePKCE("a-very-long-valid-pkce-verifier-string-1234567890") + "&code_challenge_method=S256&resource=https://other.example/mcp&state=s2")
	if err != nil {
		t.Fatalf("GET foreign resource: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_target") {
		t.Fatalf("expected invalid_target redirect, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Deny flow redirects with access_denied.
	verifier := "pkce-verifier-synthetic-value-0123456789abcdef-xyz"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeTasksClaim, domain.ScopeProposalsWrite, domain.ScopeAttachmentsRead, domain.ScopeOfflineAccess}, " ")
	_, st, rErr, _ := env.runLoginAndAuthorize(t, client.ID, geminiCallback, verifier, "deny-state", scope, env.publicURL+"/mcp", false, nil, false)
	if rErr != "access_denied" || st != "deny-state" {
		t.Fatalf("expected access_denied + deny-state, got err=%q state=%q", rErr, st)
	}

	// Happy path authorization code + exchange with wrong secret / wrong verifier rejected first.
	code, st, rErr, _ := env.runLoginAndAuthorize(t, client.ID, geminiCallback, verifier, "ok-state", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)
	if rErr != "" || code == "" || st != "ok-state" {
		t.Fatalf("authorize failed: code=%q state=%q err=%q", code, st, rErr)
	}

	exForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {geminiCallback},
		"code_verifier": {verifier},
		"resource":      {env.publicURL + "/mcp"},
	}

	// Wrong secret -> 401 invalid_client.
	status, body, hdr := postTokenForm(t, env.srv.URL, exForm, client.ID, "wrong-secret")
	if status != http.StatusUnauthorized || body["error"] != "invalid_client" || hdr.Get("WWW-Authenticate") == "" {
		t.Fatalf("expected 401 invalid_client, got %d %v", status, body)
	}

	// Wrong PKCE verifier -> 400 invalid_grant.
	badPKCEForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {geminiCallback},
		"code_verifier": {"wrong-pkce-verifier-value-0123456789abcdef-123456"},
	}
	status, body, _ = postTokenForm(t, env.srv.URL, badPKCEForm, client.ID, secret)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("expected 400 invalid_grant for bad verifier, got %d %v", status, body)
	}

	// Valid exchange via client_secret_basic.
	status, tokResp, _ := postTokenForm(t, env.srv.URL, exForm, client.ID, secret)
	if status != http.StatusOK {
		t.Fatalf("token exchange failed: %d %v", status, tokResp)
	}
	accessTok1 := tokResp["access_token"].(string)
	refreshTok1 := tokResp["refresh_token"].(string)
	if !strings.HasPrefix(accessTok1, "rec_oat_") || !strings.HasPrefix(refreshTok1, "rec_ort_") {
		t.Fatalf("unexpected token prefixes: %v", tokResp)
	}

	// Verify access token works, then test auth code replay revokes the grant!
	req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	req.Header.Set("Authorization", "Bearer "+accessTok1)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET context with accessTok1: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 context with accessTok1, got %d", resp.StatusCode)
	}

	status, body, _ = postTokenForm(t, env.srv.URL, exForm, client.ID, secret)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("expected invalid_grant on auth code replay, got %d %v", status, body)
	}
	// Grant revoked by code replay -> accessTok1 now rejected 401.
	req, _ = http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	req.Header.Set("Authorization", "Bearer "+accessTok1)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET context after replay revocation: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after auth code replay revocation, got %d", resp.StatusCode)
	}

	// Second flow via client_secret_post + refresh rotation + reuse detection + expiry.
	postClient, postSecret, err := env.svc.CreateOAuthClient(context.Background(), env.human, records.CreateOAuthClientInput{
		Name:                    "Post Client",
		RedirectURIs:            []string{geminiCallback},
		TokenEndpointAuthMethod: "client_secret_post",
	})
	if err != nil {
		t.Fatalf("create post client: %v", err)
	}
	code2, _, rErr, _ := env.runLoginAndAuthorize(t, postClient.ID, geminiCallback, verifier, "s2", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)
	if rErr != "" || code2 == "" {
		t.Fatalf("authorize 2 failed: %q", rErr)
	}
	postForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {geminiCallback},
		"code_verifier": {verifier},
		"client_id":     {postClient.ID},
		"client_secret": {postSecret},
	}
	status, tok2, _ := postTokenForm(t, env.srv.URL, postForm, "", "")
	if status != http.StatusOK {
		t.Fatalf("post auth exchange failed: %d %v", status, tok2)
	}
	at2 := tok2["access_token"].(string)
	rt2 := tok2["refresh_token"].(string)

	// Advance clock past access TTL (1h): access token expired, refresh still valid.
	env.advance(65 * time.Minute)
	req, _ = http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	req.Header.Set("Authorization", "Bearer "+at2)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET expired context: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired access token, got %d", resp.StatusCode)
	}

	// Refresh succeeds and rotates refresh token.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt2},
		"client_id":     {postClient.ID},
		"client_secret": {postSecret},
	}
	status, tok3, _ := postTokenForm(t, env.srv.URL, refForm, "", "")
	if status != http.StatusOK {
		t.Fatalf("refresh failed: %d %v", status, tok3)
	}
	at3 := tok3["access_token"].(string)
	rt3 := tok3["refresh_token"].(string)
	if rt3 == rt2 {
		t.Fatalf("expected rotated refresh token")
	}

	// Reusing rotated rt2 triggers reuse detection and revokes at3 + grant.
	status, body, _ = postTokenForm(t, env.srv.URL, refForm, "", "")
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("expected invalid_grant on refresh reuse, got %d %v", status, body)
	}
	req, _ = http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	req.Header.Set("Authorization", "Bearer "+at3)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET context after refresh reuse: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after refresh reuse revocation, got %d", resp.StatusCode)
	}

	// Public client (auth method "none") + RFC 7009 revocation.
	pubClient, pubSecret, err := env.svc.CreateOAuthClient(context.Background(), env.human, records.CreateOAuthClientInput{
		Name:                    "Public Client",
		RedirectURIs:            []string{"http://127.0.0.1:43210/callback"},
		TokenEndpointAuthMethod: "none",
	})
	if err != nil || pubSecret != "" {
		t.Fatalf("create public client failed: err=%v secret=%q", err, pubSecret)
	}
	code3, _, _, _ := env.runLoginAndAuthorize(t, pubClient.ID, "http://127.0.0.1:43210/callback", verifier, "pub", scope, env.publicURL+"/mcp", true, nil, true)
	status, pubTok, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code3},
		"redirect_uri":  {"http://127.0.0.1:43210/callback"},
		"code_verifier": {verifier},
		"client_id":     {pubClient.ID},
	}, "", "")
	if status != http.StatusOK {
		t.Fatalf("public exchange failed: %d %v", status, pubTok)
	}
	pubAT := pubTok["access_token"].(string)
	revForm := url.Values{"token": {pubAT}, "client_id": {pubClient.ID}}
	revReq, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/oauth/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err = http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatalf("POST /oauth/revoke: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on revoke, got %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	req.Header.Set("Authorization", "Bearer "+pubAT)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET context after revoke: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after /oauth/revoke, got %d", resp.StatusCode)
	}
}

func TestOAuthMCPEndToEndPrivacyAndManualTokenCoexistence(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	ctx := context.Background()

	// Seed cases: groupA normal (with >5 MiB attachment), groupA human_only, groupA unreleased human_first, groupB normal, uncategorized normal.
	bigBytes := bytes.Repeat([]byte("A"), (5<<20)+1024)
	cNormA, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Bunnings receipt in Household",
		Files: []records.CaptureFileInput{
			{Filename: "big-photo.bin", DeclaredMime: "application/octet-stream", Reader: bytes.NewReader(bigBytes), Source: "upload"},
		},
	})
	if err != nil {
		t.Fatalf("capture groupA normal: %v", err)
	}
	cHumanOnlyA, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private medical",
	})
	cHumanFirstA, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Hold before AI",
	})
	cGroupB, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupB.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Work expense",
	})
	cUncat, _ := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Private uncategorized",
	})

	cb := "https://oauth-redirect.googleusercontent.com/r/records-e2e"
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:               "Gemini E2E",
		RedirectURIs:       []string{cb},
		AllowedGroupIDs:    []string{env.groupA.ID},
		AllowUncategorized: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create oauth client: %v", err)
	}
	verifier := "e2e-pkce-verifier-string-abcdefghijklmnopqrstuvwxyz"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeAttachmentsRead, domain.ScopeTasksClaim, domain.ScopeProposalsWrite}, " ")
	code, _, rErr, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "e2e", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, false)
	if rErr != "" || code == "" {
		t.Fatalf("authorize e2e failed: %q", rErr)
	}
	status, tokResp, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
		"resource":      {env.publicURL + "/mcp"},
	}, client.ID, secret)
	if status != http.StatusOK {
		t.Fatalf("token exchange e2e failed: %d %v", status, tokResp)
	}
	oauthAT := tokResp["access_token"].(string)

	// Connect real MCP Streamable HTTP client with OAuth access token.
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "gemini-sim", Version: "1.0.0"}, nil)
	sess, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   env.srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &staticBearerRT{token: oauthAT, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect with OAuth token: %v", err)
	}
	defer sess.Close()

	tools, err := sess.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) == 0 {
		t.Fatalf("list tools failed: %v", err)
	}

	// Queue contains ONLY cNormA (not human_only, not unreleased human_first, not groupB, not uncat).
	qRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_list_ai_tasks", Arguments: map[string]any{}})
	if err != nil || qRes.IsError {
		t.Fatalf("list tasks failed: err=%v res=%+v", err, qRes)
	}
	var qPayload struct {
		Items []struct {
			Task struct {
				ID             string `json:"id"`
				CaseID         string `json:"case_id"`
				BaseRevisionID string `json:"base_revision_id"`
			} `json:"task"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(qRes.Content[0].(*mcp.TextContent).Text), &qPayload)
	if len(qPayload.Items) != 1 || qPayload.Items[0].Task.CaseID != cNormA[0].ID {
		t.Fatalf("expected strictly 1 visible task (%s), got %+v", cNormA[0].ID, qPayload.Items)
	}

	// Direct retrieval of protected / out-of-scope cases must fail.
	for _, hiddenID := range []string{cHumanOnlyA[0].ID, cHumanFirstA[0].ID, cGroupB[0].ID, cUncat[0].ID} {
		gr, gErr := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_get_case", Arguments: map[string]any{"case_id": hiddenID}})
		if gErr == nil && !gr.IsError {
			t.Fatalf("OAuth agent must not access hidden case %s", hiddenID)
		}
	}

	// Claim task + submit proposal.
	task := qPayload.Items[0].Task
	clRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_claim_ai_task", Arguments: map[string]any{
		"task_id":          task.ID,
		"base_revision_id": task.BaseRevisionID,
	}})
	if err != nil || clRes.IsError {
		t.Fatalf("claim failed: err=%v res=%+v", err, clRes)
	}
	var clPayload struct {
		Task struct {
			LeaseID string `json:"lease_id"`
		} `json:"task"`
		Case struct {
			RevisionID string `json:"revision_id"`
		} `json:"case"`
	}
	_ = json.Unmarshal([]byte(clRes.Content[0].(*mcp.TextContent).Text), &clPayload)

	subRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_submit_proposal", Arguments: map[string]any{
		"case_id":          cNormA[0].ID,
		"base_revision_id": clPayload.Case.RevisionID,
		"lease_id":         clPayload.Task.LeaseID,
		"model":            "gemini-oauth-sim",
		"facts": map[string]any{
			"document_kind":  "receipt",
			"vendor_name":    "Bunnings",
			"record_date":    "2026-12-19",
			"payment_status": "paid",
			"currency":       "AUD",
			"total_minor":    4200,
		},
	}})
	if err != nil || subRes.IsError {
		t.Fatalf("submit proposal failed: err=%v res=%+v", err, subRes)
	}

	// >5 MiB REST attachment fallback succeeds with OAuth access token.
	attID := cNormA[0].Attachments[0].ID
	attReq, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/cases/"+cNormA[0].ID+"/attachments/"+attID+"/content", nil)
	attReq.Header.Set("Authorization", "Bearer "+oauthAT)
	attResp, err := http.DefaultClient.Do(attReq)
	if err != nil {
		t.Fatalf("GET large attachment with OAuth token: %v", err)
	}
	gotBig, _ := io.ReadAll(attResp.Body)
	_ = attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK || !bytes.Equal(gotBig, bigBytes) {
		t.Fatalf("large attachment mismatch: status=%d len=%d", attResp.StatusCode, len(gotBig))
	}

	// OAuth agent cannot access human/admin endpoints or approve revisions.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/auth/users", ""},
		{http.MethodGet, "/api/v1/oauth/clients", ""},
		{http.MethodPost, "/api/v1/cases/" + cNormA[0].ID + "/approve", `{"base_revision_id":"x"}`},
	} {
		r, _ := http.NewRequest(tc.method, env.srv.URL+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+oauthAT)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("request %s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for OAuth agent on %s %s, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Manual rec_tok_ Bearer token continues working concurrently!
	manReq, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/context", nil)
	manReq.Header.Set("Authorization", "Bearer "+env.manualTok)
	manResp, err := http.DefaultClient.Do(manReq)
	if err != nil {
		t.Fatalf("GET context with manual token: %v", err)
	}
	_ = manResp.Body.Close()
	if manResp.StatusCode != http.StatusOK {
		t.Fatalf("expected manual Bearer token to keep working, got %d", manResp.StatusCode)
	}

	// Audience check rejects OAuth token when server PublicURL differs.
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, oauthAT, "https://other.example.test"); err == nil {
		t.Fatalf("expected audience mismatch error")
	}
}

func TestOAuthDynamicClientRegistrationOptInAndHardening(t *testing.T) {
	disabledEnv := newOAuthTestEnv(t, "SELF", false)
	resp, err := http.Post(disabledEnv.srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"client_name":"Test","redirect_uris":["https://example.com/cb"]}`))
	if err != nil {
		t.Fatalf("POST register disabled: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when DCR disabled, got %d", resp.StatusCode)
	}

	env := newOAuthTestEnv(t, "SELF", true)
	// Discovery advertises registration_endpoint when enabled.
	resp, err = http.Get(env.srv.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("GET AS meta: %v", err)
	}
	var meta map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	_ = resp.Body.Close()
	if meta["registration_endpoint"] != env.publicURL+"/oauth/register" {
		t.Fatalf("unexpected registration_endpoint: %v", meta["registration_endpoint"])
	}

	// Reject dangerous/private redirect URIs and human:approve.
	for _, bad := range []string{
		`{"client_name":"BadIP","redirect_uris":["https://192.168.1.10/cb"]}`,
		`{"client_name":"Wildcard","redirect_uris":["https://example.com/*"]}`,
		`{"client_name":"Fragment","redirect_uris":["https://example.com/cb#x"]}`,
		`{"client_name":"JS","redirect_uris":["javascript:alert(1)"]}`,
		`{"client_name":"Scope","redirect_uris":["https://example.com/cb"],"scope":"human:approve"}`,
	} {
		r, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(bad))
		if err != nil {
			t.Fatalf("POST bad DCR: %v", err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", bad, r.StatusCode)
		}
	}

	// Minimal RFC 7591 registration: only redirect_uris provided (client_name and token_endpoint_auth_method omitted).
	minReq := `{"redirect_uris":["https://oauth-redirect.googleusercontent.com/r/minimal-synth-test"]}`
	rMin, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(minReq))
	if err != nil {
		t.Fatalf("POST minimal DCR: %v", err)
	}
	var regMin map[string]any
	_ = json.NewDecoder(rMin.Body).Decode(&regMin)
	_ = rMin.Body.Close()
	if rMin.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for minimal RFC 7591 DCR, got %d %v", rMin.StatusCode, regMin)
	}
	if regMin["token_endpoint_auth_method"] != "client_secret_basic" {
		t.Fatalf("expected RFC 7591 default auth method client_secret_basic, got %v", regMin["token_endpoint_auth_method"])
	}
	if sec, _ := regMin["client_secret"].(string); sec == "" {
		t.Fatalf("expected client_secret for defaulted confidential client, got %v", regMin)
	}
	if !strings.Contains(regMin["client_name"].(string), "oauth-redirect.googleusercontent.com") {
		t.Fatalf("expected safe host-based fallback client_name, got %v", regMin["client_name"])
	}
	if !strings.Contains(regMin["scope"].(string), domain.ScopeAttachmentsPreviews) {
		t.Fatalf("expected default DCR scope ceiling to include advertised scopes_supported, got %v", regMin["scope"])
	}

	// Valid explicit public client registration succeeds; client_id alone grants zero data access.
	r, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"client_name":"Dynamic MCP Client","redirect_uris":["https://client.example.org/oauth/cb"],"token_endpoint_auth_method":"none"}`))
	if err != nil {
		t.Fatalf("POST valid DCR: %v", err)
	}
	var reg map[string]any
	_ = json.NewDecoder(r.Body).Decode(&reg)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for valid DCR, got %d %v", r.StatusCode, reg)
	}
	cid := reg["client_id"].(string)
	mcpReq, _ := http.NewRequest(http.MethodPost, env.srv.URL+"/mcp", strings.NewReader("{}"))
	mcpReq.Header.Set("Authorization", "Bearer "+cid)
	mcpResp, err := http.DefaultClient.Do(mcpReq)
	if err != nil {
		t.Fatalf("POST /mcp with client_id: %v", err)
	}
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when presenting client_id as bearer token, got %d", mcpResp.StatusCode)
	}

	// CORS preflight OPTIONS works on /oauth/register.
	optReq, _ := http.NewRequest(http.MethodOptions, env.srv.URL+"/oauth/register", nil)
	optResp, err := http.DefaultClient.Do(optReq)
	if err != nil {
		t.Fatalf("OPTIONS /oauth/register: %v", err)
	}
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusNoContent || optResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("unexpected OPTIONS /oauth/register response: %d", optResp.StatusCode)
	}

	// Rate limit kicks in after 20 requests/hour from same peer.
	hit429 := false
	for i := 0; i < 25; i++ {
		rr, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(fmt.Sprintf(`{"client_name":"Client %d","redirect_uris":["https://client%d.example.org/cb"]}`, i, i)))
		if err != nil {
			t.Fatalf("POST rate limit DCR: %v", err)
		}
		_ = rr.Body.Close()
		if rr.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected DCR rate limit (429)")
	}
}

func TestDynamicRegistrationRedirectURIsAndValidation(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)

	// 6, 10, and 20 distinct HTTPS redirect URIs must all succeed (no arbitrary count cap).
	for _, n := range []int{6, 10, 20} {
		uris := make([]string, n)
		for i := range uris {
			uris[i] = fmt.Sprintf("https://oauth-redirect.example.test/r/app-%d-%02d", n, i+1)
		}
		payload, err := json.Marshal(map[string]any{
			"client_name":                "Google",
			"redirect_uris":              uris,
			"token_endpoint_auth_method": "none",
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(env.srv.URL+"/oauth/register", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("POST /oauth/register (%d URIs): %v", n, err)
		}
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201 for %d redirect URIs, got %d: %v", n, resp.StatusCode, body)
		}
		gotURIs, ok := body["redirect_uris"].([]any)
		if !ok || len(gotURIs) != n {
			t.Fatalf("expected %d redirect URIs echoed back, got %v", n, body["redirect_uris"])
		}
	}

	// Duplicate redirect URIs are deduplicated.
	dupPayload := `{"client_name":"Dup","redirect_uris":["https://oauth-redirect.example.test/r/dup","https://oauth-redirect.example.test/r/dup","https://oauth-redirect.example.test/r/dup2"],"token_endpoint_auth_method":"none"}`
	resp, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(dupPayload))
	if err != nil {
		t.Fatal(err)
	}
	var dupBody map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&dupBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for deduped DCR, got %d: %v", resp.StatusCode, dupBody)
	}
	if got := dupBody["redirect_uris"].([]any); len(got) != 2 {
		t.Fatalf("expected 2 deduplicated URIs, got %v", got)
	}

	// Empty redirect_uris and invalid URI shapes are rejected.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty_list", `{"client_name":"Empty","redirect_uris":[]}`},
		{"syntax", `{"client_name":"Syntax","redirect_uris":["/relative/path"]}`},
		{"scheme_http_non_loopback", `{"client_name":"HTTP","redirect_uris":["http://example.com/cb"]}`},
		{"userinfo", `{"client_name":"UserInfo","redirect_uris":["https://user:pass@example.com/cb"]}`},
		{"wildcard", `{"client_name":"Wildcard","redirect_uris":["https://example.com/*"]}`},
		{"fragment", `{"client_name":"Fragment","redirect_uris":["https://example.com/cb#frag"]}`},
		{"private_ip", `{"client_name":"PrivIP","redirect_uris":["https://10.0.0.5/cb"]}`},
	} {
		r, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var errBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&errBody)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest || errBody["error"] != "invalid_redirect_uri" {
			t.Fatalf("%s: expected 400 invalid_redirect_uri, got %d %v", tc.name, r.StatusCode, errBody)
		}
	}

	// Oversized request body (> 64 KiB) is rejected.
	huge := `{"client_name":"Huge","redirect_uris":["https://example.com/` + strings.Repeat("a", 70<<10) + `"]}`
	rHuge, err := http.Post(env.srv.URL+"/oauth/register", "application/json", strings.NewReader(huge))
	if err != nil {
		t.Fatal(err)
	}
	_ = rHuge.Body.Close()
	if rHuge.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized DCR body, got %d", rHuge.StatusCode)
	}
}

func TestOAuthTokenAndRefreshResourceParameterHandling(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", false)
	ctx := context.Background()
	cb := "https://oauth-redirect.example.test/r/resource-test"
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:         "Resource Test",
		RedirectURIs: []string{cb},
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpRes := env.publicURL + "/mcp"
	wrongRes := "https://other.example.test/mcp"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess}, " ")
	verifier := "resource-test-pkce-verifier-0123456789abcdef-ghij"

	postTokenAt := func(rawQuery string, form url.Values) (int, map[string]any) {
		t.Helper()
		target := env.srv.URL + "/oauth/token"
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(url.QueryEscape(client.ID), url.QueryEscape(secret))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Authorize repeated / empty resource checks.
	hc := noRedirectClient(nil)
	qBase := url.Values{
		"response_type":         {"code"},
		"client_id":             {client.ID},
		"redirect_uri":          {cb},
		"code_challenge":        {makePKCE(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {"res-authz"},
	}
	qRep := url.Values{}
	for k, vs := range qBase {
		qRep[k] = vs
	}
	qRep.Add("resource", mcpRes)
	qRep.Add("resource", mcpRes)
	resp, err := hc.Get(env.srv.URL + "/oauth/authorize?" + qRep.Encode())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_request") {
		t.Fatalf("expected repeated authorize resource rejection, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	qEmpty := url.Values{}
	for k, vs := range qBase {
		qEmpty[k] = vs
	}
	qEmpty.Set("resource", "   ")
	resp, err = hc.Get(env.srv.URL + "/oauth/authorize?" + qEmpty.Encode())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_target") {
		t.Fatalf("expected empty authorize resource rejection, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Test exchange cases: query-only, form-only, matching query+form, omitted, and error cases.
	for _, tc := range []struct {
		name      string
		query     string
		formRes   []string
		wantCode  int
		wantError string
	}{
		{"query_only", "resource=" + url.QueryEscape(mcpRes), nil, http.StatusOK, ""},
		{"form_only", "", []string{mcpRes}, http.StatusOK, ""},
		{"matching_query_and_form", "resource=" + url.QueryEscape(mcpRes+"/"), []string{mcpRes}, http.StatusOK, ""},
		{"omitted", "", nil, http.StatusOK, ""},
		{"conflicting_query_and_form", "resource=" + url.QueryEscape(mcpRes), []string{wrongRes}, http.StatusBadRequest, "invalid_request"},
		{"repeated_query", "resource=" + url.QueryEscape(mcpRes) + "&resource=" + url.QueryEscape(mcpRes), nil, http.StatusBadRequest, "invalid_request"},
		{"repeated_form", "", []string{mcpRes, mcpRes}, http.StatusBadRequest, "invalid_request"},
		{"empty_query", "resource=", nil, http.StatusBadRequest, "invalid_target"},
		{"empty_form", "", []string{""}, http.StatusBadRequest, "invalid_target"},
		{"wrong_audience_query", "resource=" + url.QueryEscape(wrongRes), nil, http.StatusBadRequest, "invalid_target"},
		{"wrong_audience_form", "", []string{wrongRes}, http.StatusBadRequest, "invalid_target"},
		{"mismatched_base_vs_mcp_resource", "resource=" + url.QueryEscape(env.publicURL), nil, http.StatusBadRequest, "invalid_target"},
	} {
		t.Run("exchange_"+tc.name, func(t *testing.T) {
			code, _, rErr, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "s-"+tc.name, scope, mcpRes, true, []string{env.groupA.ID}, false)
			if rErr != "" || code == "" {
				t.Fatalf("authorize failed: %q", rErr)
			}
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {cb},
				"code_verifier": {verifier},
			}
			for _, v := range tc.formRes {
				form.Add("resource", v)
			}
			status, body := postTokenAt(tc.query, form)
			if status != tc.wantCode {
				t.Fatalf("status=%d want=%d body=%v", status, tc.wantCode, body)
			}
			if tc.wantError != "" {
				if body["error"] != tc.wantError {
					t.Fatalf("error=%v want=%q body=%v", body["error"], tc.wantError, body)
				}
				return
			}
			// Also test refresh_token for this exact resource combination!
			rt := body["refresh_token"].(string)
			refForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}
			for _, v := range tc.formRes {
				refForm.Add("resource", v)
			}
			rStatus, rBody := postTokenAt(tc.query, refForm)
			if rStatus != http.StatusOK {
				t.Fatalf("refresh %s failed: %d %v", tc.name, rStatus, rBody)
			}
			if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, rBody["access_token"].(string), env.publicURL); err != nil {
				t.Fatalf("refreshed token failed audience check: %v", err)
			}
			if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, rBody["access_token"].(string), "https://other.example.test"); err == nil {
				t.Fatalf("refreshed token unexpectedly passed wrong audience check")
			}
		})
	}

	// Explicit refresh rejection cases (conflicting, repeated, wrong audience, empty).
	code, _, rErr, _ := env.runLoginAndAuthorize(t, client.ID, cb, verifier, "s-ref-neg", scope, mcpRes, true, []string{env.groupA.ID}, false)
	if rErr != "" || code == "" {
		t.Fatalf("authorize failed: %q", rErr)
	}
	status, tok := postTokenAt("resource="+url.QueryEscape(mcpRes), url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("setup exchange failed: %d %v", status, tok)
	}
	rt := tok["refresh_token"].(string)
	for _, tc := range []struct {
		name      string
		query     string
		formRes   []string
		wantError string
	}{
		{"conflicting", "resource=" + url.QueryEscape(mcpRes), []string{wrongRes}, "invalid_request"},
		{"repeated_query", "resource=" + url.QueryEscape(mcpRes) + "&resource=" + url.QueryEscape(mcpRes), nil, "invalid_request"},
		{"empty_query", "resource=", nil, "invalid_target"},
		{"wrong_query", "resource=" + url.QueryEscape(wrongRes), nil, "invalid_target"},
		{"wrong_form", "", []string{wrongRes}, "invalid_target"},
	} {
		t.Run("refresh_reject_"+tc.name, func(t *testing.T) {
			f := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}
			for _, v := range tc.formRes {
				f.Add("resource", v)
			}
			st, b := postTokenAt(tc.query, f)
			if st != http.StatusBadRequest || b["error"] != tc.wantError {
				t.Fatalf("refresh %s: got %d %v, want 400 %s", tc.name, st, b, tc.wantError)
			}
		})
	}
}

func TestUpdateOAuthClientSafeEditing(t *testing.T) {
	env := newOAuthTestEnv(t, "SELF", true)
	ctx := context.Background()

	// Create a second non-admin user for cross-user authorization check.
	otherAcc, err := env.svc.CreateUser(ctx, env.human, records.BootstrapInput{
		Email:       "other@example.test",
		DisplayName: "Other",
		Password:    "other-pass-12345",
	}, false)
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	otherHuman := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          otherAcc.ID,
		DisplayName:        otherAcc.DisplayName,
		Email:              otherAcc.Email,
		SelfContactID:      otherAcc.SelfContactID,
		AllowUncategorized: true,
	}

	// Login as admin human in cookie jar for REST PATCH tests.
	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)
	loginResp, _ := doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/auth/login", "", "", "", map[string]string{
		"email":    "owner@example.test",
		"password": "correct-horse-battery",
	})
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: %d", loginResp.StatusCode)
	}

	// Obtain CSRF token from /api/v1/auth/status.
	_, stBody := doJSON(t, hc, http.MethodGet, env.srv.URL+"/api/v1/auth/status", "", "", "", nil)
	csrfTok, _ := stBody["csrf_token"].(string)

	// Create a manual confidential client scoped to GroupA with find_records + offline_access.
	cb1 := "https://oauth-redirect.example.test/r/edit-cb1"
	cb2 := "https://oauth-redirect.example.test/r/edit-cb2"
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Initial Name",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "client_secret_basic",
		PermissionStories:       []string{"find_records"},
		Scopes:                  []string{domain.ScopeOfflineAccess},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Issue a valid grant + access token.
	verifier := "edit-client-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeAttachmentsRead, domain.ScopeAssetsRead, domain.ScopeOfflineAccess}, " ")
	code, _, rErr, _ := env.runLoginAndAuthorize(t, client.ID, cb1, verifier, "e1", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if rErr != "" || code == "" {
		t.Fatalf("authorize failed: %q", rErr)
	}
	tokStatus, tokBody, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb1},
		"code_verifier": {verifier},
	}, client.ID, secret)
	if tokStatus != http.StatusOK {
		t.Fatalf("exchange failed: %d %v", tokStatus, tokBody)
	}
	at1 := tokBody["access_token"].(string)

	// 1. Harmless display-name-only edit keeps active grant, secret, and pending codes intact.
	pendingCode, _, rErr, _ := env.runLoginAndAuthorize(t, client.ID, cb1, verifier, "e-pend", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if rErr != "" || pendingCode == "" {
		t.Fatalf("pending authorize failed: %q", rErr)
	}
	patchResp, patchRes := doJSON(t, hc, http.MethodPatch, env.srv.URL+"/api/v1/oauth/clients/"+client.ID, csrfTok, "", "", map[string]any{
		"name": "Renamed App",
	})
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("name-only patch failed: %d %v", patchResp.StatusCode, patchRes)
	}
	clientMap, _ := patchRes["client"].(map[string]any)
	if clientMap["name"] != "Renamed App" || patchRes["pending_codes_invalidated"] != false || patchRes["grants_revoked"] != false {
		t.Fatalf("unexpected name-only patch result: %+v", patchRes)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err != nil {
		t.Fatalf("name-only edit must not invalidate active access token: %v", err)
	}

	// 2. Redirect URI change invalidates pending code, rejects old callback, accepts new callback.
	updRes, err := env.svc.UpdateOAuthClient(ctx, env.human, client.ID, records.UpdateOAuthClientInput{
		RedirectURIs: []string{cb2},
	})
	if err != nil {
		t.Fatalf("redirect update failed: %v", err)
	}
	if !updRes.PendingCodesInvalidated || updRes.GrantsRevoked {
		t.Fatalf("expected pending codes invalidated only on callback change, got %+v", updRes)
	}
	// Pending code issued before callback edit must fail.
	st, b, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {pendingCode},
		"redirect_uri":  {cb1},
		"code_verifier": {verifier},
	}, client.ID, secret)
	if st != http.StatusBadRequest || b["error"] != "invalid_grant" {
		t.Fatalf("expected invalidated pending code after redirect edit, got %d %v", st, b)
	}
	// Old callback rejected on /oauth/authorize.
	noRedir := noRedirectClient(nil)
	badCBResp, err := noRedir.Get(env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ID) + "&redirect_uri=" + url.QueryEscape(cb1) + "&code_challenge=" + makePKCE(verifier) + "&code_challenge_method=S256")
	if err != nil {
		t.Fatal(err)
	}
	_ = badCBResp.Body.Close()
	if badCBResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected old callback rejected 400, got %d", badCBResp.StatusCode)
	}
	// New callback works.
	cb2Code, _, cb2Err, _ := env.runLoginAndAuthorize(t, client.ID, cb2, verifier, "e2", scope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if cb2Err != "" || cb2Code == "" {
		t.Fatalf("new callback authorize failed: %q", cb2Err)
	}

	// 3. Widening ceiling NEVER silently expands existing grant.
	widenMode := "all"
	widenRes, err := env.svc.UpdateOAuthClient(ctx, env.human, client.ID, records.UpdateOAuthClientInput{
		PermissionStories: []string{"find_records", "upload_receipts"},
		Scopes:            []string{domain.ScopeOfflineAccess},
		GroupAccessMode:   &widenMode,
	})
	if err != nil {
		t.Fatalf("widen update failed: %v", err)
	}
	if widenRes.GrantsRevoked {
		t.Fatalf("widening should not revoke grants: %+v", widenRes)
	}
	actorAfterWiden, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL)
	if err != nil {
		t.Fatalf("existing token should remain valid on widen: %v", err)
	}
	if actorAfterWiden.HasScope(domain.ScopeCasesCapture) || actorAfterWiden.CanAccessGroup(env.groupB.ID) {
		t.Fatalf("widening client ceiling silently expanded existing grant! scopes=%v groupB=%v", actorAfterWiden.Scopes, actorAfterWiden.CanAccessGroup(env.groupB.ID))
	}

	// 4. Narrowing ceiling (e.g. allow_uncategorized true->false) revokes existing grants & tokens atomically.
	narrowRes, err := env.svc.UpdateOAuthClient(ctx, env.human, client.ID, records.UpdateOAuthClientInput{
		AllowUncategorized: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("narrow update failed: %v", err)
	}
	if !narrowRes.GrantsRevoked || !narrowRes.PendingCodesInvalidated {
		t.Fatalf("expected grants revoked on narrowing, got %+v", narrowRes)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err == nil {
		t.Fatal("expected old access token revoked after ceiling narrowing")
	}

	// 5. Cross-user edit denied (404), agent edit denied (403), DCR client edit denied (400).
	newName := "Hijack"
	if _, err := env.svc.UpdateOAuthClient(ctx, otherHuman, client.ID, records.UpdateOAuthClientInput{Name: &newName}); err == nil {
		t.Fatal("cross-user client edit must be denied")
	} else {
		otherJar, _ := cookiejar.New(nil)
		otherHC := noRedirectClient(otherJar)
		doJSON(t, otherHC, http.MethodPost, env.srv.URL+"/api/v1/auth/login", "", "", "", map[string]string{"email": "other@example.test", "password": "other-pass-12345"})
		_, ostBody := doJSON(t, otherHC, http.MethodGet, env.srv.URL+"/api/v1/auth/status", "", "", "", nil)
		otherCSRF, _ := ostBody["csrf_token"].(string)
		xr, _ := doJSON(t, otherHC, http.MethodPatch, env.srv.URL+"/api/v1/oauth/clients/"+client.ID, otherCSRF, "", "", map[string]any{"name": "Hijack"})
		if xr.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for cross-user PATCH, got %d", xr.StatusCode)
		}
	}

	// Agent PATCH denied (403).
	ar, _ := doJSON(t, hc, http.MethodPatch, env.srv.URL+"/api/v1/oauth/clients/"+client.ID, "", env.manualTok, "", map[string]any{"name": "AgentEdit"})
	if ar.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent PATCH, got %d", ar.StatusCode)
	}

	// Dynamic client edit denied (400).
	dynClient, _, err := env.svc.RegisterDynamicOAuthClient(ctx, records.DynamicOAuthClientInput{
		ClientName:              "Dynamic",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	dr, _ := doJSON(t, hc, http.MethodPatch, env.srv.URL+"/api/v1/oauth/clients/"+dynClient.ID, csrfTok, "", "", map[string]any{"name": "Mutated"})
	if dr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for dynamic client PATCH, got %d", dr.StatusCode)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestConcurrentOAuthClientEditAndCodeIssuance(t *testing.T) {
	ctx := context.Background()
	env := newOAuthTestEnv(t, "SELF", false)
	cb1 := "https://oauth-redirect.example.test/r/race-cb1"
	cb2 := "https://oauth-redirect.example.test/r/race-cb2"
	verifier := "concurrent-oauth-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	challenge := makePKCE(verifier)

	// 1. Real concurrent race between IssueOAuthAuthorizationCode and UpdateOAuthClient.
	for i := 0; i < 20; i++ {
		client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
			Name:                    fmt.Sprintf("Race Client %d", i),
			RedirectURIs:            []string{cb1},
			TokenEndpointAuthMethod: "client_secret_basic",
			PermissionStories:       []string{"find_records", "upload_receipts"},
			Scopes:                  []string{domain.ScopeOfflineAccess},
			GroupAccessMode:         "all",
			AllowUncategorized:      boolPtr(true),
		})
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var code string
		var issueErr, editErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			code, issueErr = env.svc.IssueOAuthAuthorizationCode(ctx, env.human, records.IssueOAuthAuthCodeInput{
				ClientID:            client.ID,
				RedirectURI:         cb1,
				CodeChallenge:       challenge,
				CodeChallengeMethod: "S256",
				Resource:            env.publicURL + "/mcp",
				PublicURL:           env.publicURL,
				Scopes:              []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeCasesCapture},
				GroupAccessMode:     "all",
				AllowUncategorized:  true,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			mode := "selected"
			_, editErr = env.svc.UpdateOAuthClient(ctx, env.human, client.ID, records.UpdateOAuthClientInput{
				RedirectURIs:       []string{cb2},
				PermissionStories:  []string{"find_records"},
				GroupAccessMode:    &mode,
				AllowedGroupIDs:    []string{env.groupA.ID},
				AllowUncategorized: boolPtr(false),
			})
		}()
		close(start)
		wg.Wait()

		if editErr != nil {
			t.Fatalf("round %d edit failed: %v", i, editErr)
		}
		if issueErr != nil && strings.Contains(issueErr.Error(), "resource") {
			t.Fatalf("round %d unexpected resource error: %v", i, issueErr)
		}
		// Regardless of serialization order, a code issued under the old callback/permissions
		// must NEVER exchange successfully after the edit committed.
		if issueErr == nil && code != "" {
			st, body, _ := postTokenForm(t, env.srv.URL, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {cb1},
				"code_verifier": {verifier},
			}, client.ID, secret)
			if st != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Fatalf("round %d stale code exchanged after concurrent edit: status=%d body=%v", i, st, body)
			}
			var grantCnt int
			if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_grants WHERE client_id = ?`, client.ID).Scan(&grantCnt); err != nil {
				t.Fatal(err)
			}
			if grantCnt != 0 {
				t.Fatalf("round %d expected 0 grants created, got %d", i, grantCnt)
			}
		}
	}

	// 2. Defensive redemption check: even if pending code invalidation were bypassed via direct SQLite mutation,
	// ExchangeOAuthAuthorizationCode must still reject codes that exceed the current client row.
	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "removed callback",
			query: `UPDATE oauth_clients SET redirect_uris_json = ? WHERE id = ?`,
			args:  []any{`["` + cb2 + `"]`},
		},
		{
			name:  "narrowed scope",
			query: `UPDATE oauth_clients SET scopes_json = ? WHERE id = ?`,
			args:  []any{`["context:read","cases:read"]`},
		},
		{
			name:  "narrowed group ceiling",
			query: `UPDATE oauth_clients SET allowed_group_ids_json = ? WHERE id = ?`,
			args:  []any{`["` + env.groupA.ID + `"]`},
		},
		{
			name:  "revoked uncategorized",
			query: `UPDATE oauth_clients SET allow_uncategorized = 0 WHERE id = ?`,
			args:  []any{},
		},
	}
	for _, tc := range cases {
		t.Run("defensive_"+tc.name, func(t *testing.T) {
			client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
				Name:                    "Def Client " + tc.name,
				RedirectURIs:            []string{cb1},
				TokenEndpointAuthMethod: "client_secret_basic",
				Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeCasesCapture},
				GroupAccessMode:         "all",
				AllowUncategorized:      boolPtr(true),
			})
			if err != nil {
				t.Fatal(err)
			}
			code, err := env.svc.IssueOAuthAuthorizationCode(ctx, env.human, records.IssueOAuthAuthCodeInput{
				ClientID:            client.ID,
				RedirectURI:         cb1,
				CodeChallenge:       challenge,
				CodeChallengeMethod: "S256",
				Resource:            env.publicURL + "/mcp",
				PublicURL:           env.publicURL,
				Scopes:              []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeCasesCapture},
				GroupAccessMode:     "all",
				AllowUncategorized:  true,
			})
			if err != nil {
				t.Fatal(err)
			}
			args := append(append([]any(nil), tc.args...), client.ID)
			if _, err := env.db.ExecContext(ctx, tc.query, args...); err != nil {
				t.Fatal(err)
			}
			st, body, _ := postTokenForm(t, env.srv.URL, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {cb1},
				"code_verifier": {verifier},
			}, client.ID, secret)
			if st != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Fatalf("expected 400 invalid_grant for %s, got %d %v", tc.name, st, body)
			}
			var grantCnt int
			if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_grants WHERE client_id = ?`, client.ID).Scan(&grantCnt); err != nil {
				t.Fatal(err)
			}
			if grantCnt != 0 {
				t.Fatalf("expected 0 grants for %s, got %d", tc.name, grantCnt)
			}
		})
	}
}

func TestOAuthRefreshGrantTypeConfigurationAndNarrowing(t *testing.T) {
	ctx := context.Background()
	env := newOAuthTestEnv(t, "SELF", false)
	cb1 := "https://oauth-redirect.example.test/r/rt-cb1"
	cb2 := "https://oauth-redirect.example.test/r/rt-cb2"

	// 1. Client with offline_access in scope ceiling but explicit grant_types=["authorization_code"].
	// Unrelated edits must NOT re-add refresh_token.
	noRTClient, _, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "No Refresh Client",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(noRTClient.GrantTypes, []string{"authorization_code"}) {
		t.Fatalf("expected explicit grant_types [authorization_code], got %v", noRTClient.GrantTypes)
	}

	renamed := "No Refresh Renamed"
	upd, err := env.svc.UpdateOAuthClient(ctx, env.human, noRTClient.ID, records.UpdateOAuthClientInput{Name: &renamed})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(upd.Client.GrantTypes, []string{"authorization_code"}) {
		t.Fatalf("name-only edit silently added refresh_token: %v", upd.Client.GrantTypes)
	}

	upd, err = env.svc.UpdateOAuthClient(ctx, env.human, noRTClient.ID, records.UpdateOAuthClientInput{RedirectURIs: []string{cb2}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(upd.Client.GrantTypes, []string{"authorization_code"}) {
		t.Fatalf("redirect-only edit silently added refresh_token: %v", upd.Client.GrantTypes)
	}

	upd, err = env.svc.UpdateOAuthClient(ctx, env.human, noRTClient.ID, records.UpdateOAuthClientInput{
		Scopes: []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeAssetsRead, domain.ScopeOfflineAccess},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(upd.Client.GrantTypes, []string{"authorization_code"}) {
		t.Fatalf("unrelated scope edit silently added refresh_token when offline_access was already present: %v", upd.Client.GrantTypes)
	}

	// 2. Client with refresh_token enabled: authorize, exchange, verify name-only keeps refresh working,
	// then remove refresh_token and verify narrowing revokes grants & blocks refresh with unauthorized_client.
	rtClient, rtSecret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Refresh Client",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier := "refresh-grant-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	scopeStr := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess}, " ")
	code, _, rErr, _ := env.runLoginAndAuthorize(t, rtClient.ID, cb1, verifier, "rt1", scopeStr, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if rErr != "" || code == "" {
		t.Fatalf("authorize failed: %q", rErr)
	}
	st, tokBody, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb1},
		"code_verifier": {verifier},
	}, rtClient.ID, rtSecret)
	if st != http.StatusOK {
		t.Fatalf("token exchange failed: %d %v", st, tokBody)
	}
	at1, _ := tokBody["access_token"].(string)
	rt1, _ := tokBody["refresh_token"].(string)
	if at1 == "" || rt1 == "" {
		t.Fatalf("expected access_token and refresh_token, got %v", tokBody)
	}

	// Name-only edit preserves refresh_token and active grant.
	rtRenamed := "Refresh Client Renamed"
	upd, err = env.svc.UpdateOAuthClient(ctx, env.human, rtClient.ID, records.UpdateOAuthClientInput{Name: &rtRenamed})
	if err != nil {
		t.Fatal(err)
	}
	if upd.GrantsRevoked || upd.PendingCodesInvalidated || !slices.Equal(upd.Client.GrantTypes, []string{"authorization_code", "refresh_token"}) {
		t.Fatalf("unexpected name-only edit result: %+v", upd)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err != nil {
		t.Fatalf("expected access token still valid after name-only edit: %v", err)
	}

	// Removing refresh_token counts as narrowing: revokes grants/tokens and invalidates pending codes.
	upd, err = env.svc.UpdateOAuthClient(ctx, env.human, rtClient.ID, records.UpdateOAuthClientInput{
		GrantTypes: []string{"authorization_code"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !upd.GrantsRevoked || !upd.PendingCodesInvalidated {
		t.Fatalf("removing refresh_token must revoke grants and invalidate pending codes: %+v", upd)
	}
	if _, err := env.svc.AuthenticateOAuthAccessToken(ctx, at1, env.publicURL); err == nil {
		t.Fatal("expected old access token revoked after removing refresh_token")
	}
	st, body, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt1},
	}, rtClient.ID, rtSecret)
	if st != http.StatusBadRequest || body["error"] != "unauthorized_client" {
		t.Fatalf("expected 400 unauthorized_client after removing refresh_token, got %d %v", st, body)
	}

	// 3. Direct SQLite enforcement: even if an active refresh token were NOT revoked,
	// stripping refresh_token from grant_types_json rejects refresh with 400 unauthorized_client,
	// and stripping offline_access from scopes_json rejects refresh with 400 invalid_grant.
	directClient, directSecret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Direct RT Check",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	code2, _, rErr2, _ := env.runLoginAndAuthorize(t, directClient.ID, cb1, verifier, "rt2", scopeStr, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if rErr2 != "" || code2 == "" {
		t.Fatalf("authorize2 failed: %q", rErr2)
	}
	st, tokBody2, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {cb1},
		"code_verifier": {verifier},
	}, directClient.ID, directSecret)
	if st != http.StatusOK {
		t.Fatalf("exchange2 failed: %d %v", st, tokBody2)
	}
	rt2, _ := tokBody2["refresh_token"].(string)

	if _, err := env.db.ExecContext(ctx, `UPDATE oauth_clients SET grant_types_json = ? WHERE id = ?`, `["authorization_code"]`, directClient.ID); err != nil {
		t.Fatal(err)
	}
	st, body, _ = postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt2},
	}, directClient.ID, directSecret)
	if st != http.StatusBadRequest || body["error"] != "unauthorized_client" {
		t.Fatalf("expected 400 unauthorized_client for unrevoked token when grant_type stripped, got %d %v", st, body)
	}

	if _, err := env.db.ExecContext(ctx, `UPDATE oauth_clients SET grant_types_json = ?, scopes_json = ? WHERE id = ?`, `["authorization_code","refresh_token"]`, `["context:read","cases:read"]`, directClient.ID); err != nil {
		t.Fatal(err)
	}
	st, body, _ = postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt2},
	}, directClient.ID, directSecret)
	if st != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("expected 400 invalid_grant when offline_access stripped from client, got %d %v", st, body)
	}

	// 4. Widening grant_types to add refresh_token does NOT retroactively widen existing non-offline grants.
	noOfflineGrantClient, noOfflineSecret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "No Offline Grant",
		RedirectURIs:            []string{cb1},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	shortScope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead}, " ")
	code3, _, rErr3, _ := env.runLoginAndAuthorize(t, noOfflineGrantClient.ID, cb1, verifier, "rt3", shortScope, env.publicURL+"/mcp", true, []string{env.groupA.ID}, true)
	if rErr3 != "" || code3 == "" {
		t.Fatalf("authorize3 failed: %q", rErr3)
	}
	st, tokBody3, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code3},
		"redirect_uri":  {cb1},
		"code_verifier": {verifier},
	}, noOfflineGrantClient.ID, noOfflineSecret)
	if st != http.StatusOK || tokBody3["refresh_token"] != nil {
		t.Fatalf("expected no refresh_token on non-offline grant, got %d %v", st, tokBody3)
	}
	at3, _ := tokBody3["access_token"].(string)
	upd, err = env.svc.UpdateOAuthClient(ctx, env.human, noOfflineGrantClient.ID, records.UpdateOAuthClientInput{
		Scopes:     []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GrantTypes: []string{"authorization_code", "refresh_token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if upd.GrantsRevoked {
		t.Fatalf("widening grant_types must not revoke existing grants: %+v", upd)
	}
	actorAfter, err := env.svc.AuthenticateOAuthAccessToken(ctx, at3, env.publicURL)
	if err != nil {
		t.Fatalf("existing access token should remain valid after widening: %v", err)
	}
	if actorAfter.HasScope(domain.ScopeOfflineAccess) {
		t.Fatalf("widening client grant_types silently added offline_access to existing grant: %v", actorAfter.Scopes)
	}
}

func TestOAuthConsentPersistentAccessDefaultAndTwoTabCSRFRecovery(t *testing.T) {
	ctx := context.Background()
	env := newOAuthTestEnv(t, "SELF", false)
	cb := "https://oauth-redirect.example.test/r/consent-default"

	// 1. Client permitting offline_access + refresh_token: consent defaults offline_access checked,
	// and unchecking it on submit yields no offline_access scope and no refresh_token.
	rtClient, rtSecret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Persistent Default Client",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GroupAccessMode:         "selected",
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}

	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)
	doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/auth/login", "", "", "", map[string]string{
		"email": "owner@example.test", "password": "correct-horse-battery",
	})
	_, stBefore := doJSON(t, hc, http.MethodGet, env.srv.URL+"/api/v1/auth/status", "", "", "", nil)
	oldCSRF, _ := stBefore["csrf_token"].(string)
	if oldCSRF == "" {
		t.Fatal("expected initial csrf_token")
	}

	// Simulate second tab logging in through /oauth/login -> replaces records_session cookie.
	verifier := "consent-default-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	authURL := env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(rtClient.ID) +
		"&redirect_uri=" + url.QueryEscape(cb) +
		"&code_challenge=" + makePKCE(verifier) + "&code_challenge_method=S256" +
		"&resource=" + url.QueryEscape(env.publicURL+"/mcp")
	loginPageResp, err := hc.Get(env.srv.URL + "/oauth/login?next=" + url.QueryEscape(strings.TrimPrefix(authURL, env.srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ := io.ReadAll(loginPageResp.Body)
	_ = loginPageResp.Body.Close()
	loginPostResp, err := hc.PostForm(env.srv.URL+"/oauth/login", url.Values{
		"csrf_token": {extractHiddenInput(t, string(loginBody), "csrf_token")},
		"next":       {extractHiddenInput(t, string(loginBody), "next")},
		"email":      {"owner@example.test"},
		"password":   {"correct-horse-battery"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = loginPostResp.Body.Close()
	if loginPostResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /oauth/login status=%d, want 303", loginPostResp.StatusCode)
	}

	// Tab 1 submits manual OAuth client creation using the stale CSRF token -> 403 csrf_invalid.
	staleResp, staleBody := doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/oauth/clients", oldCSRF, "", "", map[string]any{
		"name":          "Should Fail Stale CSRF",
		"redirect_uris": []string{cb},
	})
	if staleResp.StatusCode != http.StatusForbidden || staleBody["code"] != "csrf_invalid" {
		t.Fatalf("expected 403 csrf_invalid for stale tab CSRF token, got %d %v", staleResp.StatusCode, staleBody)
	}

	// Tab 1 refreshes /api/v1/auth/status to obtain the new CSRF token, then resubmits cleanly -> 201.
	_, stAfter := doJSON(t, hc, http.MethodGet, env.srv.URL+"/api/v1/auth/status", "", "", "", nil)
	newCSRF, _ := stAfter["csrf_token"].(string)
	if newCSRF == "" || newCSRF == oldCSRF {
		t.Fatalf("expected fresh csrf_token after /oauth/login replacement")
	}
	okResp, okBody := doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/oauth/clients", newCSRF, "", "", map[string]any{
		"name":          "Recovered Tab Client",
		"redirect_uris": []string{cb},
	})
	if okResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 after CSRF refresh, got %d %v", okResp.StatusCode, okBody)
	}

	// Consent page rendered for rtClient must default offline_access checked.
	consentResp, err := hc.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	consentBytes, _ := io.ReadAll(consentResp.Body)
	_ = consentResp.Body.Close()
	consentHTML := string(consentBytes)
	if !strings.Contains(consentHTML, `<input type="checkbox" name="offline_access" value="true" checked>`) {
		t.Fatalf("expected offline_access checkbox to default checked on consent page")
	}
	if !strings.Contains(consentHTML, `new BroadcastChannel('records_auth')`) {
		t.Fatalf("expected consent page to notify other tabs via BroadcastChannel")
	}

	// User unchecks offline_access and approves -> no offline_access scope, no refresh_token issued.
	form := url.Values{}
	for _, f := range []string{"csrf_token", "client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "requested_scope", "consent_proof"} {
		form.Set(f, html.UnescapeString(extractHiddenInput(t, consentHTML, f)))
	}
	form.Set("action", "approve")
	form.Add("scope", domain.ScopeContextRead)
	form.Add("scope", domain.ScopeCasesRead)
	form.Set("group_access_mode", "selected")
	form.Add("group_id", env.groupA.ID)
	approveResp, err := hc.PostForm(env.srv.URL+"/oauth/authorize", form)
	if err != nil {
		t.Fatal(err)
	}
	_ = approveResp.Body.Close()
	cbURL, _ := url.Parse(approveResp.Header.Get("Location"))
	code := cbURL.Query().Get("code")
	if code == "" {
		t.Fatalf("expected authorization code, got location %q", approveResp.Header.Get("Location"))
	}
	st, tokBody, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	}, rtClient.ID, rtSecret)
	if st != http.StatusOK || tokBody["refresh_token"] != nil || strings.Contains(fmt.Sprint(tokBody["scope"]), domain.ScopeOfflineAccess) {
		t.Fatalf("unchecking offline_access must omit refresh_token and scope, got %d %v", st, tokBody)
	}

	// 2. Client without refresh_token grant_type must NOT render offline_access option.
	noRTClient, _, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "No Refresh Consent",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	noRTURL := env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(noRTClient.ID) +
		"&redirect_uri=" + url.QueryEscape(cb) +
		"&code_challenge=" + makePKCE(verifier) + "&code_challenge_method=S256" +
		"&resource=" + url.QueryEscape(env.publicURL+"/mcp")
	noRTResp, err := hc.Get(noRTURL)
	if err != nil {
		t.Fatal(err)
	}
	noRTBytes, _ := io.ReadAll(noRTResp.Body)
	_ = noRTResp.Body.Close()
	if strings.Contains(string(noRTBytes), `name="offline_access"`) {
		t.Fatal("client without refresh_token must not render offline_access checkbox")
	}
}

func TestSimplifiedDataAccessConsentAndRestrictedGrantPreservation(t *testing.T) {
	ctx := context.Background()
	env := newOAuthTestEnv(t, "SELF", false)
	jar, _ := cookiejar.New(nil)
	hc := noRedirectClient(jar)
	doJSON(t, hc, http.MethodPost, env.srv.URL+"/api/v1/auth/login", "", "", "", map[string]string{
		"email": "owner@example.test", "password": "correct-horse-battery",
	})

	ownPrivCases, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
	})
	if err != nil {
		t.Fatal(err)
	}
	grpCases, err := env.svc.CaptureCases(ctx, env.human, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: env.groupA.ID},
	})
	if err != nil {
		t.Fatal(err)
	}

	cb := "https://oauth-redirect.googleusercontent.com/r/simple-consent"
	client, secret, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Simple Consent App",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeOfflineAccess},
		GroupAccessMode:         domain.GroupAccessAll,
		AllowUncategorized:      boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}

	verifier := "simple-data-access-verifier-012345678901234567890"
	authURL := env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ID) +
		"&redirect_uri=" + url.QueryEscape(cb) +
		"&code_challenge=" + makePKCE(verifier) + "&code_challenge_method=S256" +
		"&resource=" + url.QueryEscape(env.publicURL+"/mcp")

	// 1. Standard client renders single "Access all my groups, contacts and merchants" checkbox without granular radios.
	resp, err := hc.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	page := string(raw)
	if !strings.Contains(page, "Access all my groups, contacts and merchants") || !strings.Contains(page, `name="data_access" value="all" checked`) {
		t.Fatalf("expected simplified data_access checkbox on consent page")
	}
	if strings.Contains(page, `name="group_access_mode"`) || strings.Contains(page, `name="group_id"`) {
		t.Fatalf("simplified consent page must omit granular group radios/checkboxes")
	}

	// 2. Submitting data_access=all grants own private + group access, still excluding other users' private records & unjoined groups.
	form := url.Values{}
	for _, f := range []string{"csrf_token", "client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "requested_scope", "consent_proof"} {
		form.Set(f, html.UnescapeString(extractHiddenInput(t, page, f)))
	}
	form.Set("action", "approve")
	form.Set("data_access", "all")
	form.Add("scope", domain.ScopeContextRead)
	form.Add("scope", domain.ScopeCasesRead)
	approveResp, err := hc.PostForm(env.srv.URL+"/oauth/authorize", form)
	if err != nil {
		t.Fatal(err)
	}
	_ = approveResp.Body.Close()
	cbURL, _ := url.Parse(approveResp.Header.Get("Location"))
	code := cbURL.Query().Get("code")
	if code == "" {
		t.Fatalf("expected code, got %q", approveResp.Header.Get("Location"))
	}
	st, tokBody, _ := postTokenForm(t, env.srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cb},
		"code_verifier": {verifier},
	}, client.ID, secret)
	if st != http.StatusOK {
		t.Fatalf("token exchange failed: %d %v", st, tokBody)
	}
	accessTok := tokBody["access_token"].(string)

	// Allowed: own private record & joined group.
	ownPrivResp, _ := doJSON(t, http.DefaultClient, http.MethodGet, env.srv.URL+"/api/v1/cases/"+ownPrivCases[0].ID, "", accessTok, "", nil)
	if ownPrivResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on own private record, got %d", ownPrivResp.StatusCode)
	}
	grpResp, _ := doJSON(t, http.DefaultClient, http.MethodGet, env.srv.URL+"/api/v1/cases/"+grpCases[0].ID, "", accessTok, "", nil)
	if grpResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on joined group record, got %d", grpResp.StatusCode)
	}

	// Denied: another user's private record.
	otherUser, err := env.svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       "other@example.test",
		DisplayName: "Other",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	otherCases, err := env.svc.CaptureCases(ctx, &domain.Actor{AccountID: otherUser.ID, DisplayName: "Other", Kind: domain.ActorHuman}, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherResp, _ := doJSON(t, http.DefaultClient, http.MethodGet, env.srv.URL+"/api/v1/cases/"+otherCases[0].ID, "", accessTok, "", nil)
	if otherResp.StatusCode != http.StatusForbidden && otherResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 403/404 on another user's private record, got %d", otherResp.StatusCode)
	}

	// 3. Existing restricted client keeps restricted ceiling and omits data_access=all.
	restClient, _, err := env.svc.CreateOAuthClient(ctx, env.human, records.CreateOAuthClientInput{
		Name:                    "Restricted Legacy App",
		RedirectURIs:            []string{cb},
		TokenEndpointAuthMethod: "client_secret_basic",
		GrantTypes:              []string{"authorization_code"},
		Scopes:                  []string{domain.ScopeContextRead, domain.ScopeCasesRead},
		GroupAccessMode:         domain.GroupAccessSelected,
		AllowedGroupIDs:         []string{env.groupA.ID},
		AllowUncategorized:      boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	restURL := env.srv.URL + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(restClient.ID) +
		"&redirect_uri=" + url.QueryEscape(cb) +
		"&code_challenge=" + makePKCE(verifier) + "&code_challenge_method=S256" +
		"&resource=" + url.QueryEscape(env.publicURL+"/mcp")
	restResp, err := hc.Get(restURL)
	if err != nil {
		t.Fatal(err)
	}
	restRaw, _ := io.ReadAll(restResp.Body)
	_ = restResp.Body.Close()
	restPage := string(restRaw)
	if strings.Contains(restPage, `name="data_access"`) {
		t.Fatalf("restricted client must not render data_access=all option")
	}
	if !strings.Contains(restPage, "restricted access ceiling") {
		t.Fatalf("restricted client must explain its restricted access ceiling")
	}
}

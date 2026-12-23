package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStructuredLoggingFullOAuthAndMCPNoSecrets(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 16<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	const sentinelPassword = "SUPER-SECRET-PASSWORD-9991"
	const sentinelReceipt = "CONFIDENTIAL-MEDICAL-RECEIPT-8842"
	const sentinelCallback = "https://oauth-redirect.googleusercontent.com/r/sentinel-cb-7731"

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "logtest@example.test",
		DisplayName: "Log Owner",
		Password:    sentinelPassword,
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	if _, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    sentinelReceipt,
	}); err != nil {
		t.Fatalf("capture case: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	prevDefault := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	handler = api.NewServer(svc, api.ServerConfig{
		PublicURL:     srv.URL,
		OAuthAllowDCR: true,
		Logger:        logger,
		MCPHandler:    mcpserver.NewHTTPHandler(svc),
	})

	// 1. Health check is quiet at info level.
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	rid := resp.Header.Get("X-Request-Id")
	_ = resp.Body.Close()
	if rid == "" {
		t.Fatalf("expected X-Request-Id header")
	}
	if strings.Contains(logBuf.String(), "/healthz") {
		t.Fatalf("healthz 200 should be quiet at info level, got:\n%s", logBuf.String())
	}

	// 2. Unauthenticated /mcp logs oauth.challenge with missing_credentials.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader("{}"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauth mcp: %v", err)
	}
	_ = resp.Body.Close()

	// 3. DCR failure (missing client_name on baseline main, invalid scheme).
	resp, err = http.Post(srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["http://not-loopback.example/cb"]}`))
	if err != nil {
		t.Fatalf("dcr bad scheme: %v", err)
	}
	_ = resp.Body.Close()

	// 4. Successful DCR + full OAuth + MCP initialize/list/call + refresh + revoke.
	resp, err = http.Post(srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"client_name":"SynthMCP","redirect_uris":["`+sentinelCallback+`"],"token_endpoint_auth_method":"client_secret_basic"}`))
	if err != nil {
		t.Fatalf("dcr ok: %v", err)
	}
	var reg map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	_ = resp.Body.Close()
	clientID := reg["client_id"].(string)
	clientSecret := reg["client_secret"].(string)

	verifier := "log-test-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	scope := strings.Join([]string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeTasksClaim, domain.ScopeOfflineAccess}, " ")
	code, err := svc.IssueOAuthAuthorizationCode(ctx, human, records.IssueOAuthAuthCodeInput{
		ClientID:            clientID,
		RedirectURI:         sentinelCallback,
		CodeChallenge:       makePKCE(verifier),
		CodeChallengeMethod: "S256",
		Resource:            srv.URL + "/mcp",
		PublicURL:           srv.URL,
		Scopes:              strings.Fields(scope),
		AllowUncategorized:  true,
	})
	if err != nil {
		t.Fatalf("issue code: %v", err)
	}

	status, tok, _ := postTokenForm(t, srv.URL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {sentinelCallback},
		"code_verifier": {verifier},
		"resource":      {srv.URL + "/mcp"},
	}, clientID, clientSecret)
	if status != http.StatusOK {
		t.Fatalf("token exchange: %d %v", status, tok)
	}
	accessTok := tok["access_token"].(string)
	refreshTok := tok["refresh_token"].(string)

	// Connect real MCP client and invoke a tool.
	mc := mcp.NewClient(&mcp.Implementation{Name: "log-verify", Version: "1.0.0"}, nil)
	sess, err := mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &staticBearerRT{token: accessTok, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	if _, err := sess.ListTools(ctx, nil); err != nil {
		t.Fatalf("mcp list tools: %v", err)
	}
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "records_get_context", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("mcp call context: %v", err)
	}
	_ = sess.Close()

	// Refresh and revoke.
	status, refTok, _ := postTokenForm(t, srv.URL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshTok},
	}, clientID, clientSecret)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, refTok)
	}
	newAT := refTok["access_token"].(string)
	newRT := refTok["refresh_token"].(string)

	revReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/oauth/revoke", strings.NewReader(url.Values{"token": {newAT}}.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revReq.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	resp, err = http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_ = resp.Body.Close()

	logs := logBuf.String()
	for _, want := range []string{
		"stage=oauth.challenge",
		"reason=missing_credentials",
		"stage=oauth.dcr",
		"result=registered",
		"stage=oauth.token",
		"result=issued",
		"stage=mcp.request",
		"tool=records_get_context",
		"stage=oauth.refresh",
		"result=rotated",
		"stage=oauth.revoke",
		"result=ok",
		"request_id=req_",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected log substring %q not found in logs:\n%s", want, logs)
		}
	}

	// Assert zero credential or private content leakage.
	for _, secret := range []string{
		sentinelPassword,
		sentinelReceipt,
		sentinelCallback,
		clientSecret,
		code,
		accessTok,
		refreshTok,
		newAT,
		newRT,
		verifier,
	} {
		if strings.Contains(logs, secret) {
			t.Fatalf("SECURITY FAILURE: sensitive value leaked into logs (%q)", secret)
		}
	}
}

func TestWebRouteLoggingReportsPatternAndSafeErrorCategory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 16<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "web-log@example.test",
		DisplayName: "Web Owner",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	created, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "PRIVATE-NOTE-SHOULD-NOT-LOG",
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	rid := created[0].ID

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	apiSrv := api.NewServer(svc, api.ServerConfig{
		Logger:     logger,
		WebHandler: web.NewAppHandler(svc, web.Config{}),
	})

	// Fetch login page to obtain CSRF cookie + form token, then login in-process.
	loginGetReq := httptest.NewRequest(http.MethodGet, "/login", nil)
	loginGetRec := httptest.NewRecorder()
	apiSrv.ServeHTTP(loginGetRec, loginGetReq)
	var loginCSRFCookie, loginCSRFToken string
	for _, ck := range loginGetRec.Result().Cookies() {
		if ck.Name == "records_web_csrf" {
			loginCSRFCookie = ck.Name + "=" + ck.Value
			loginCSRFToken = ck.Value
		}
	}
	form := url.Values{
		"email":      {"web-log@example.test"},
		"password":   {"StrongPass-1234!"},
		"csrf_token": {loginCSRFToken},
	}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", loginCSRFCookie)
	rec := httptest.NewRecorder()
	apiSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var sessionCookie string
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == "records_session" {
			sessionCookie = ck.Name + "=" + ck.Value
		}
	}
	// Fetch record detail to read the session-bound CSRF token from the rendered form.
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/records/"+rid, nil)
	getReq.Header.Set("Cookie", sessionCookie)
	apiSrv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get record: %d", getRec.Code)
	}
	const csrfMarker = `name="csrf_token" value="`
	idx := strings.Index(getRec.Body.String(), csrfMarker)
	if idx < 0 {
		t.Fatalf("csrf_token not found in record page")
	}
	rest := getRec.Body.String()[idx+len(csrfMarker):]
	csrfToken := rest[:strings.Index(rest, `"`)]

	// Trigger a 400 validation error on POST /records/{id}/draft with a secret form value.
	badForm := url.Values{
		"csrf_token":    {csrfToken},
		"title":         {"SECRET-RECEIPT-TITLE-7721"},
		"submit_action": {"add_split_parties"},
	}
	dReq := httptest.NewRequest(http.MethodPost, "/records/"+rid+"/draft", strings.NewReader(badForm.Encode()))
	dReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	dReq.Header.Set("Cookie", sessionCookie)
	dReq.Header.Set("X-Records-Fragment", "main")
	dRec := httptest.NewRecorder()
	apiSrv.ServeHTTP(dRec, dReq)
	if dRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", dRec.Code)
	}
	if !strings.Contains(dRec.Body.String(), "Select at least one person or contact to add.") {
		t.Fatalf("expected actionable inline error in fragment HTML")
	}

	logs := logBuf.String()
	for _, want := range []string{
		`route="POST /records/{id}/draft"`,
		"status=400",
		"error_category=validation_error",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected log substring %q in:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "SECRET-RECEIPT-TITLE-7721") || strings.Contains(logs, "PRIVATE-NOTE-SHOULD-NOT-LOG") {
		t.Fatalf("private form/receipt data leaked into logs:\n%s", logs)
	}
}

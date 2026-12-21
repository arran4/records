package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOAuthDiagnosticsAreOptInAndRedacted(t *testing.T) {
	const secret = "never-log-canary"
	req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/token?resource="+secret+"&redirect_uri="+secret, nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.PostForm = url.Values{"code_verifier": {secret}, "code": {secret}}
	outHeaders := http.Header{"Www-Authenticate": {`Bearer resource_metadata="` + secret + `"`}}
	var logs bytes.Buffer
	s := &Server{cfg: ServerConfig{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}}
	s.logOAuthDiagnostics(req, outHeaders, http.StatusUnauthorized)
	if logs.Len() != 0 {
		t.Fatal("OAuth diagnostics enabled by default")
	}
	s.cfg.OAuthDiagnostics = true
	s.logOAuthDiagnostics(req, outHeaders, http.StatusUnauthorized)
	line := logs.String()
	for _, want := range []string{
		`"stage":"oauth.diagnostics"`,
		`"endpoint":"token"`,
		`"method":"POST"`,
		`"status":401`,
		`"redirect_uri_present":true`,
		`"authorization_present":true`,
		`"resource_present":true`,
		`"resource_in_query":true`,
		`"resource_in_form":false`,
		`"has_mcp_session_header":false`,
		`"has_mcp_protocol_header":false`,
		`"metadata_challenge":true`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("missing safe diagnostic %s", want)
		}
	}
	if strings.Contains(line, secret) {
		t.Fatal("request or response value leaked in OAuth diagnostics")
	}

	// Verify openid_configuration, login, and MCP header flags are tracked safely without leaking values.
	logs.Reset()
	mcpReq := httptest.NewRequest(http.MethodPost, "https://example.test/mcp", nil)
	mcpReq.Header.Set("Content-Type", "application/json; charset=utf-8; evil="+secret)
	mcpReq.Header.Set("Accept", "application/json; q=0.9; leak="+secret+", text/event-stream; charset=utf-8")
	mcpReq.Header.Set("Cookie", "records_session="+secret)
	mcpReq.Header.Set("Mcp-Session-Id", secret)
	mcpReq.Header.Set("MCP-Protocol-Version", "2025-11-25")
	s.logOAuthDiagnostics(mcpReq, http.Header{}, http.StatusUnsupportedMediaType)
	got := logs.String()
	for _, want := range []string{
		`"has_mcp_session_header":true`,
		`"has_mcp_protocol_header":true`,
		`"content_type_media":"application/json"`,
		`"content_type_has_params":true`,
		`"accept_json":true`,
		`"accept_sse":true`,
		`"mcp_protocol_version":"2025-11-25"`,
		`"rejection_reason":"unsupported_media_type"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing safe MCP diagnostic %s in %s", want, got)
		}
	}
	if strings.Contains(got, secret) {
		t.Fatalf("canary leaked in MCP diagnostic line: %s", got)
	}

	// Verify unknown protocol version and GET/POST 400 classifications never leak raw values.
	logs.Reset()
	getReq := httptest.NewRequest(http.MethodGet, "https://example.test/mcp", nil)
	getReq.Header.Set("Accept", "application/json; x="+secret)
	getReq.Header.Set("MCP-Protocol-Version", secret)
	s.logOAuthDiagnostics(getReq, http.Header{}, http.StatusBadRequest)
	got = logs.String()
	if strings.Contains(got, secret) || !strings.Contains(got, `"mcp_protocol_version":"other"`) || !strings.Contains(got, `"rejection_reason":"bad_request_missing_session"`) {
		t.Fatalf("unexpected GET /mcp diagnostic line: %s", got)
	}

	logs.Reset()
	postBadAcc := httptest.NewRequest(http.MethodPost, "https://example.test/mcp", nil)
	postBadAcc.Header.Set("Accept", "application/json")
	s.logOAuthDiagnostics(postBadAcc, http.Header{}, http.StatusBadRequest)
	if g := logs.String(); !strings.Contains(g, `"rejection_reason":"bad_request_accept"`) {
		t.Fatalf("expected bad_request_accept, got %s", g)
	}

	for ep, want := range map[string]string{
		"/.well-known/openid-configuration": "openid_configuration",
		"/oauth/login":                      "login",
	} {
		logs.Reset()
		s.logOAuthDiagnostics(httptest.NewRequest(http.MethodGet, "https://example.test"+ep, nil), http.Header{}, http.StatusOK)
		if !strings.Contains(logs.String(), `"endpoint":"`+want+`"`) {
			t.Fatalf("expected endpoint %q for %s, got %s", want, ep, logs.String())
		}
	}
	for _, path := range []string{"/oauth/" + secret, "/.well-known/" + secret} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if strings.Contains(safeRouteLabel(r), secret) {
			t.Fatal("unmatched OAuth path leaked in access log")
		}
	}
}

func TestClassifyOAuthReasonCategories(t *testing.T) {
	cases := []struct {
		code, msg, want string
	}{
		{"invalid_redirect_uri", "at least one redirect_uri is required", "missing_redirect_uri"},
		{"invalid_redirect_uri", "redirect URI must not be empty", "missing_redirect_uri"},
		{"invalid_redirect_uri", "redirect URI must be an absolute URL", "invalid_redirect_syntax"},
		{"invalid_redirect_uri", "redirect URI must include a valid host", "invalid_redirect_syntax"},
		{"invalid_redirect_uri", "non-loopback redirect URIs must use https", "invalid_redirect_scheme"},
		{"invalid_redirect_uri", "redirect_uri does not exactly match a registered URI", "redirect_mismatch"},
		{"invalid_request", "conflicting resource parameters in query and form", "conflicting_resource"},
		{"invalid_request", "repeated resource parameter is not allowed", "repeated_resource"},
		{"invalid_target", "requested resource is not valid for this server", "invalid_resource"},
	}
	for _, tc := range cases {
		if got := classifyOAuthReason(tc.code, tc.msg); got != tc.want {
			t.Errorf("classifyOAuthReason(%q, %q) = %q, want %q", tc.code, tc.msg, got, tc.want)
		}
	}
}

func TestOAuthDiagnosticsTrackMatchedSuccessAndUnmatchedFailure(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{cfg: ServerConfig{
		OAuthDiagnostics: true,
		Logger:           slog.New(slog.NewJSONHandler(&logs, nil)),
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := s.requestLoggingMiddleware(mux)
	sr := httptest.NewRecorder()
	h.ServeHTTP(sr, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if sr.Code != http.StatusOK || sr.Header().Get("X-Request-Id") == "" {
		t.Fatalf("response %d without correlation header", sr.Code)
	}
	found := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, `"stage":"oauth.diagnostics"`) &&
			strings.Contains(line, `"endpoint":"authorization_server_metadata"`) &&
			strings.Contains(line, sr.Header().Get("X-Request-Id")) {
			found = true
		}
	}
	if !found {
		t.Fatal("known successful request not correlated with OAuth diagnostics")
	}
	logs.Reset()
	sr = httptest.NewRecorder()
	h.ServeHTTP(sr, httptest.NewRequest(http.MethodGet, "/oauth/private-canary", nil))
	if sr.Code != http.StatusNotFound || strings.Contains(logs.String(), "private-canary") || strings.Contains(logs.String(), "oauth.diagnostics") {
		t.Fatal("unmatched OAuth route incorrectly logged as a diagnostic or leaked its path")
	}
}

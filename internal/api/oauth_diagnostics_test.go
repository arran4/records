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
	for _, want := range []string{`"stage":"oauth.diagnostics"`, `"endpoint":"token"`, `"status":401`, `"redirect_uri_present":true`, `"authorization_present":true`, `"resource_present":true`, `"metadata_challenge":true`} {
		if !strings.Contains(line, want) {
			t.Errorf("missing safe diagnostic %s", want)
		}
	}
	if strings.Contains(line, secret) {
		t.Fatal("request or response value leaked in OAuth diagnostics")
	}
	for _, path := range []string{"/oauth/" + secret, "/.well-known/" + secret} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if strings.Contains(safeRouteLabel(r), secret) {
			t.Fatal("unmatched OAuth path leaked in access log")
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

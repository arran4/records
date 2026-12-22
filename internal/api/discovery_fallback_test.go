package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
)

func TestWellKnownNeverFallsBackToHTML(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 8<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	srv := httptest.NewServer(api.NewServer(svc, api.ServerConfig{
		WebHandler: web.NewAppHandler(svc, web.Config{}),
	}))
	t.Cleanup(srv.Close)

	for _, p := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/.well-known/openid-configuration",
		"/oauth/register",
	} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		ct := resp.Header.Get("Content-Type")
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404 (must not fall back to SPA HTML)", p, resp.StatusCode)
		}
		if strings.Contains(strings.ToLower(ct), "text/html") {
			t.Fatalf("GET %s returned unexpected text/html Content-Type: %s", p, ct)
		}
	}
}

func TestConnectionStatusMatchesDiscoveryConfiguration(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatal(err)
	}
	const public = "https://records.example.test"
	for _, tc := range []struct {
		name, publicURL string
		dcr             bool
	}{
		{name: "disabled", dcr: true},
		{name: "manual OAuth", publicURL: public},
		{name: "automatic DCR", publicURL: public, dcr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(api.NewServer(svc, api.ServerConfig{PublicURL: tc.publicURL, OAuthAllowDCR: tc.dcr, WebHandler: web.NewAppHandler(svc, web.Config{PublicURL: tc.publicURL, OAuthAllowDCR: tc.dcr}), MCPHandler: mcpserver.NewHTTPHandler(svc)}))
			defer srv.Close()
			get := func(method, path string) (*http.Response, []byte) {
				t.Helper()
				req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Forwarded-Host", "untrusted.example.test")
				req.Header.Set("X-Forwarded-Proto", "https")
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				return resp, body
			}
			enabled := tc.publicURL != ""
			resp, body := get(http.MethodGet, "/api/v1/auth/status")
			var payload struct {
				OAuth map[string]any `json:"oauth"`
			}
			if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &payload) != nil {
				t.Fatal("auth status response failed")
			}
			oauth := payload.OAuth
			if oauth["enabled"] != enabled || oauth["allow_dcr"] != (enabled && tc.dcr) || oauth["cimd_supported"] != false {
				t.Fatal("auth status differs from configuration")
			}
			if enabled {
				if oauth["public_url"] != public || oauth["mcp_url"] != public+"/mcp" {
					t.Fatal("OAuth URL did not use configured public URL")
				}
			} else if oauth["public_url"] != nil || oauth["mcp_url"] != nil {
				t.Fatal("unconfigured OAuth advertised an issuer from request headers")
			}
			for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
				resp, body := get(http.MethodGet, path)
				if strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
					t.Fatalf("%s fell back to web UI", path)
				}
				if !enabled {
					if resp.StatusCode != http.StatusNotFound {
						t.Fatalf("disabled discovery %s: %d", path, resp.StatusCode)
					}
					continue
				}
				var metadata map[string]any
				if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &metadata) != nil {
					t.Fatalf("enabled discovery %s did not return JSON", path)
				}
				if strings.HasPrefix(path, "/.well-known/oauth-protected-resource") {
					if metadata["resource"] != public+"/mcp" {
						t.Fatal("resource metadata does not identify MCP endpoint")
					}
				} else {
					if metadata["issuer"] != public || metadata["client_id_metadata_document_supported"] != false {
						t.Fatal("issuer or CIMD status differs from configuration")
					}
					if (metadata["registration_endpoint"] != nil) != tc.dcr {
						t.Fatal("registration endpoint advertised incorrectly")
					}
				}
			}
			resp, _ = get(http.MethodGet, "/.well-known/unknown")
			if resp.StatusCode != http.StatusNotFound || strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
				t.Fatal("unknown discovery path fell back to UI")
			}
			resp, _ = get(http.MethodPost, "/mcp")
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthenticated MCP request: %d", resp.StatusCode)
			}
			challenge := resp.Header.Get("WWW-Authenticate")
			if enabled && !strings.Contains(challenge, `resource_metadata="`+public+`/.well-known/oauth-protected-resource/mcp"`) {
				t.Fatal("MCP challenge omitted configured metadata URL")
			}
			if !enabled && strings.Contains(challenge, "resource_metadata") {
				t.Fatal("disabled OAuth advertised resource metadata")
			}
			resp, _ = get(http.MethodOptions, "/oauth/register")
			if enabled && tc.dcr {
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("enabled DCR OPTIONS: %d", resp.StatusCode)
				}
			} else if resp.StatusCode < 400 || strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
				t.Fatal("disabled DCR returned successful or HTML response")
			}
		})
	}
}

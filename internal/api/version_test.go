package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/arran4/records/internal/version"
)

func TestVersionHeaderHealthAndAuthStatus(t *testing.T) {
	env := newOAuthTestEnv(t, "", false)

	for _, path := range []string{"/healthz", "/api/v1/auth/status"} {
		resp, err := http.Get(env.srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if path == "/api/v1/auth/status" && !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
			t.Fatal("auth status must not be cached across upgrades")
		}
		if got := resp.Header.Get("X-Records-Version"); got != version.String() {
			_ = resp.Body.Close()
			t.Fatalf("%s X-Records-Version = %q, want %q", path, got, version.String())
		}
		var payload map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if payload["version"] != version.String() {
			t.Fatalf("%s version = %v, want %q", path, payload["version"], version.String())
		}
	}
}

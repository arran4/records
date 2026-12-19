package api_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/service"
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
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	srv := httptest.NewServer(api.NewServer(svc, api.ServerConfig{
		WebHandler: web.NewHandler(),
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

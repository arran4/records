package api_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/arran4/records/internal/api"
)

func TestSuccessfulHealthChecksAreSummarized(t *testing.T) {
	_, svc := newTestHTTPServer(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	server := api.NewServer(svc, api.ServerConfig{Logger: logger})
	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < 20; i++ {
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if w.Code != http.StatusOK || w.Header().Get("X-Request-Id") == "" {
				t.Fatalf("health check response: %d %v", w.Code, w.Header())
			}
			time.Sleep(15 * time.Second)
		}
		if logs.Len() != 0 {
			t.Fatalf("healthy probes should not log individually: %s", logs.String())
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/healthz", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("HEAD /healthz status = %d", w.Code)
		}
		if got := logs.String(); strings.Count(got, "msg=http.health_checks") != 1 || !strings.Contains(got, "count=21") || strings.Contains(got, "msg=http.request") {
			t.Fatalf("expected one aggregate of 21 successful probes: %s", got)
		}
		logs.Reset()
		server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if logs.Len() != 0 {
			t.Fatalf("next window should start quietly: %s", logs.String())
		}
		// Non-health requests still receive request logs, even after the summary.
		server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/auth/status", nil))
		if got := logs.String(); !strings.Contains(got, "msg=http.request") || !strings.Contains(got, "/api/v1/auth/status") {
			t.Fatalf("non-health request missing from logs: %s", got)
		}
	})
}

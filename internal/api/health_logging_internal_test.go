package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestHealthCheckFailuresNotAggregated(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{cfg: ServerConfig{Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}}
	mux := http.NewServeMux()
	status := http.StatusServiceUnavailable
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	})
	handler := s.requestLoggingMiddleware(mux)
	synctest.Test(t, func(t *testing.T) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if got := logs.String(); w.Code != status || !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "status=503") || !strings.Contains(got, w.Header().Get("X-Request-Id")) {
			t.Fatalf("failed probe must log immediately with its request ID: %s", got)
		}
		logs.Reset()
		status = http.StatusOK
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		time.Sleep(healthCheckLogInterval)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if got := logs.String(); !strings.Contains(got, "count=2") || strings.Contains(got, "msg=http.request") {
			t.Fatalf("only successful probes should be counted: %s", got)
		}
		logs.Reset()
		status = http.StatusNotFound
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "status=404") {
			t.Fatalf("non-200 probe must remain visible: %s", got)
		}
	})
}

func TestHealthCheckLogConcurrentWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var h healthCheckLog
		var wg sync.WaitGroup
		for i := 0; i < 100; i++ {
			wg.Go(func() {
				if count, _ := h.record(); count != 0 {
					t.Errorf("unexpected early summary: %d", count)
				}
			})
		}
		wg.Wait()
		time.Sleep(healthCheckLogInterval)
		if count, elapsed := h.record(); count != 101 || elapsed != healthCheckLogInterval {
			t.Fatalf("first window = %d, %s; want 101, %s", count, elapsed, healthCheckLogInterval)
		}
		time.Sleep(healthCheckLogInterval)
		if count, elapsed := h.record(); count != 1 || elapsed != healthCheckLogInterval {
			t.Fatalf("second window = %d, %s; want 1, %s", count, elapsed, healthCheckLogInterval)
		}
	})
}

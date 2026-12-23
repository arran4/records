package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arran4/records/internal/domain"
)

const requestIDContextKey contextKey = "records_request_id"

// RequestIDFromContext returns the correlation ID attached to ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDContextKey).(string); ok {
		return v
	}
	return ""
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_unknown"
	}
	return "req_" + hex.EncodeToString(b[:])
}

type statusRecorder struct {
	http.ResponseWriter
	status       int
	wrote        bool
	routePattern string
	errCategory  string
}

// SetRouteInfo records a low-cardinality route pattern and optional safe error
// category emitted by downstream sub-routers (such as internal/web).
func (sr *statusRecorder) SetRouteInfo(pattern, errCategory string) {
	if pattern != "" {
		sr.routePattern = pattern
	}
	if errCategory != "" && sr.errCategory == "" {
		sr.errCategory = errCategory
	}
}

// Unwrap exposes the underlying ResponseWriter for http.ResponseController.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wrote {
		sr.status = code
		sr.wrote = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if !sr.wrote {
		sr.status = http.StatusOK
		sr.wrote = true
	}
	return sr.ResponseWriter.Write(p)
}

// Flush preserves streaming behavior for Streamable HTTP MCP responses.
func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) logger() *slog.Logger {
	if s.cfg.Logger != nil {
		return s.cfg.Logger
	}
	return slog.Default()
}

func (s *Server) logStage(r *http.Request, level slog.Level, stage string, attrs ...any) {
	base := make([]any, 0, len(attrs)+4)
	if rid := RequestIDFromContext(r.Context()); rid != "" {
		base = append(base, "request_id", rid)
	}
	base = append(base, "stage", stage)
	base = append(base, attrs...)
	s.logger().Log(r.Context(), level, "records.event", base...)
}

func safeRouteLabel(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	p := r.URL.Path
	switch {
	case p == "/healthz", p == "/openapi.yaml", p == "/mcp", p == "/":
		return p
	case strings.HasPrefix(p, "/.well-known/"):
		return "/.well-known/*"
	case strings.HasPrefix(p, "/oauth/"):
		return "/oauth/*"
	case strings.HasPrefix(p, "/api/"):
		return "/api/*"
	default:
		return "static_or_spa"
	}
}

const healthCheckLogInterval = 5 * time.Minute

// healthCheckLog counts successful probes in memory, per server. The next
// successful probe after the interval reports the window; no timer is needed.
type healthCheckLog struct {
	mu      sync.Mutex
	started time.Time
	count   uint64
}

func (h *healthCheckLog) record() (uint64, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := time.Now()
	if h.started.IsZero() {
		h.started = now
	}
	h.count++
	elapsed := now.Sub(h.started)
	if elapsed < healthCheckLogInterval {
		return 0, 0
	}
	count := h.count
	h.started, h.count = now, 0
	return count, elapsed
}

func isQuietSuccess(route string, status int) bool {
	if status < 200 || status >= 400 {
		return false
	}
	return route == "/" || route == "static_or_spa"
}

func (s *Server) requestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := newRequestID()
		w.Header().Set("X-Request-Id", rid)
		req := r.WithContext(context.WithValue(r.Context(), requestIDContextKey, rid))
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()

		next.ServeHTTP(sr, req)

		durMs := time.Since(start).Milliseconds()
		route := sr.routePattern
		if route == "" {
			route = safeRouteLabel(req)
		}
		if route == "GET /healthz" && sr.status == http.StatusOK {
			if count, elapsed := s.healthChecks.record(); count != 0 {
				s.logger().DebugContext(req.Context(), "http.health_checks",
					"route", route,
					"status", http.StatusOK,
					"count", count,
					"window_ms", elapsed.Milliseconds(),
				)
			}
			return
		}
		level := slog.LevelInfo
		if isQuietSuccess(route, sr.status) {
			level = slog.LevelDebug
		} else if sr.status >= 500 {
			level = slog.LevelError
		} else if sr.status >= 400 && sr.status != http.StatusUnauthorized {
			level = slog.LevelWarn
		}
		attrs := []any{
			"request_id", rid,
			"method", req.Method,
			"route", route,
			"status", sr.status,
			"duration_ms", durMs,
		}
		if sr.errCategory != "" {
			attrs = append(attrs, "error_category", sr.errCategory)
		}
		s.logger().Log(req.Context(), level, "http.request", attrs...)
		s.logOAuthDiagnostics(req, sr.Header(), sr.status)
	})
}

// classifyOAuthReason maps OAuth error codes/messages to concise safe reason codes
// without echoing attacker-controlled values, secrets, or full callback URIs.
func classifyOAuthReason(code, msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "client_name"):
		return "missing_optional_metadata"
	case strings.Contains(lower, "at least one redirect_uri") || strings.Contains(lower, "redirect uri must not be empty"):
		return "missing_redirect_uri"
	case strings.Contains(lower, "absolute url") || strings.Contains(lower, "valid host"):
		return "invalid_redirect_syntax"
	case strings.Contains(lower, "scheme") || strings.Contains(lower, "must use https"):
		return "invalid_redirect_scheme"
	case strings.Contains(lower, "wildcard"):
		return "invalid_redirect_wildcard"
	case strings.Contains(lower, "fragment"):
		return "invalid_redirect_fragment"
	case strings.Contains(lower, "private or reserved"):
		return "invalid_redirect_private_ip"
	case strings.Contains(lower, "userinfo"):
		return "invalid_redirect_userinfo"
	case strings.Contains(lower, "does not exactly match") || strings.Contains(lower, "does not match registered") || strings.Contains(lower, "redirect_uri mismatch"):
		return "redirect_mismatch"
	case strings.Contains(lower, "auth_method"):
		return "unsupported_auth_method"
	case strings.Contains(lower, "grant_type"):
		return "unsupported_grant_type"
	case strings.Contains(lower, "rate limit"):
		return "rate_limited"
	case strings.Contains(lower, "maximum active dynamic"):
		return "registration_limit"
	case strings.Contains(lower, "human:approve") || strings.Contains(lower, "scope"):
		return "unsupported_scope"
	case strings.Contains(lower, "pkce"):
		return "invalid_pkce"
	case strings.Contains(lower, "conflicting resource"):
		return "conflicting_resource"
	case strings.Contains(lower, "repeated resource"):
		return "repeated_resource"
	case strings.Contains(lower, "resource"):
		return "invalid_resource"
	case strings.Contains(lower, "expired") || strings.Contains(lower, "revoked") || strings.Contains(lower, "already been used") || strings.Contains(lower, "reuse"):
		return "expired_or_revoked"
	case strings.Contains(lower, "malformed") || strings.Contains(lower, "invalid_json") || strings.Contains(lower, "empty_body"):
		return "malformed_request"
	case code == "unauthorized_client" || strings.Contains(lower, "not authorized to use refresh_token"):
		return "unauthorized_client"
	case code == "invalid_client":
		return "invalid_client"
	case code == "invalid_redirect_uri":
		return "invalid_redirect_uri"
	case code == "invalid_target":
		return "invalid_resource"
	case code == "access_denied":
		return "access_denied"
	case code == "server_error":
		return "internal_error"
	default:
		if code != "" {
			return code
		}
		return "unknown"
	}
}

func classifyServiceErrReason(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, domain.ErrUnauthorized):
		var apiErr *domain.APIError
		if errors.As(err, &apiErr) {
			l := strings.ToLower(apiErr.Message)
			switch {
			case strings.Contains(l, "expired"):
				return "token_expired"
			case strings.Contains(l, "revoked"):
				return "token_revoked"
			case strings.Contains(l, "audience"):
				return "audience_mismatch"
			case strings.Contains(l, "missing") || strings.Contains(l, "authentication required"):
				return "missing_credentials"
			}
		}
		return "invalid_credentials"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrConflict), errors.Is(err, domain.ErrIdempotencyConflict):
		return "conflict"
	case errors.Is(err, domain.ErrValidation):
		return "validation_error"
	default:
		return "internal_error"
	}
}

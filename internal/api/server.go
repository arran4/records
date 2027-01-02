package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

type contextKey string

const actorContextKey contextKey = "records_actor"

// ActorFromContext retrieves the authenticated Actor from ctx.
func ActorFromContext(ctx context.Context) *domain.Actor {
	if a, ok := ctx.Value(actorContextKey).(*domain.Actor); ok {
		return a
	}
	return nil
}

// WithActor attaches an authenticated Actor to ctx (also used by stdio MCP transport).
func WithActor(ctx context.Context, actor *domain.Actor) context.Context {
	return context.WithValue(ctx, actorContextKey, actor)
}

type ServerConfig struct {
	MaxUploadBytes   int64
	CookieSecure     bool
	PublicURL        string
	OAuthAllowDCR    bool
	OAuthDiagnostics bool
	Logger           *slog.Logger
	OpenAPISpec      []byte
	MCPHandler       http.Handler
	WebHandler       http.Handler
}

type Server struct {
	svc          *records.Records
	cfg          ServerConfig
	dcrLimiter   *dcrRateLimiter
	mux          *http.ServeMux
	handler      http.Handler
	healthChecks healthCheckLog
}

func NewServer(svc *records.Records, cfg ServerConfig) *Server {
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = 50 << 20
	}
	if cfg.PublicURL != "" {
		cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	}
	s := &Server{
		svc:        svc,
		cfg:        cfg,
		dcrLimiter: newDCRRateLimiter(),
		mux:        http.NewServeMux(),
	}
	s.registerRoutes()
	s.handler = s.requestLoggingMiddleware(s.securityHeadersMiddleware(s.mux))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Records-Version", s.svc.AppVersion())
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /openapi.yaml", s.handleOpenAPI)

	// Auth & tokens
	s.mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/v1/auth/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.withAuth(s.handleLogout))
	s.mux.HandleFunc("GET /api/v1/auth/preferences", s.withAuth(s.handleGetPreferences))
	s.mux.HandleFunc("PUT /api/v1/auth/preferences", s.withAuth(s.handleUpdatePreferences))
	s.mux.HandleFunc("GET /api/v1/auth/users", s.withAuth(s.handleListUsers))
	s.mux.HandleFunc("POST /api/v1/auth/users", s.withAuth(s.handleCreateUser))
	s.mux.HandleFunc("GET /api/v1/tokens", s.withAuth(s.handleListTokens))
	s.mux.HandleFunc("POST /api/v1/tokens", s.withAuth(s.handleCreateToken))
	s.mux.HandleFunc("DELETE /api/v1/tokens/{token_id}", s.withAuth(s.handleRevokeToken))
	s.mux.HandleFunc("GET /api/v1/permissions", s.withAuth(s.handleListPermissions))
	s.mux.HandleFunc("POST /api/v1/tokens/{token_id}/rotate", s.withAuth(s.handleRotateToken))
	s.registerOAuthRoutes()

	// Context, groups, contacts, vendors, notes, rules
	s.mux.HandleFunc("GET /api/v1/context", s.withAuth(s.handleGetContext))
	s.mux.HandleFunc("GET /api/v1/groups", s.withAuth(s.handleListGroups))
	s.mux.HandleFunc("POST /api/v1/groups", s.withAuth(s.handleCreateGroup))
	s.mux.HandleFunc("GET /api/v1/groups/{group_id}", s.withAuth(s.handleGetGroup))
	s.mux.HandleFunc("PATCH /api/v1/groups/{group_id}", s.withAuth(s.handleUpdateGroup))
	s.mux.HandleFunc("POST /api/v1/groups/{group_id}/members", s.withAuth(s.handleAddGroupMember))
	s.mux.HandleFunc("GET /api/v1/groups/{group_id}/ledger", s.withAuth(s.handleGetLedger))
	s.mux.HandleFunc("POST /api/v1/allocations/preview", s.withAuth(s.handleAllocationPreview))
	s.mux.HandleFunc("GET /api/v1/balances", s.withAuth(s.handleGetBalances))
	s.mux.HandleFunc("POST /api/v1/groups/{group_id}/repayments", s.withAuth(s.handleRecordRepayment))

	s.mux.HandleFunc("GET /api/v1/contacts", s.withAuth(s.handleListContacts))
	s.mux.HandleFunc("POST /api/v1/contacts", s.withAuth(s.handleCreateContact))
	s.mux.HandleFunc("POST /api/v1/contacts/{id}/link", s.withAuth(s.handleLinkContact))
	s.mux.HandleFunc("POST /api/v1/contacts/{id}/match", s.withAuth(s.handleMatchContact))
	s.mux.HandleFunc("POST /api/v1/contacts/{id}/promote", s.withAuth(s.handlePromoteContact))
	s.mux.HandleFunc("DELETE /api/v1/contacts/{id}", s.withAuth(s.handleDeleteContact))

	s.mux.HandleFunc("GET /api/v1/vendors", s.withAuth(s.handleListVendors))
	s.mux.HandleFunc("POST /api/v1/vendors", s.withAuth(s.handleCreateVendor))
	s.mux.HandleFunc("POST /api/v1/vendors/{vendor_id}/promote", s.withAuth(s.handlePromoteVendor))
	s.mux.HandleFunc("DELETE /api/v1/vendors/{vendor_id}", s.withAuth(s.handleDeleteVendor))
	s.mux.HandleFunc("GET /api/v1/vendors/{vendor_id}/locations", s.withAuth(s.handleListVendorLocations))
	s.mux.HandleFunc("POST /api/v1/vendors/{vendor_id}/locations", s.withAuth(s.handleCreateVendorLocation))
	s.mux.HandleFunc("POST /api/v1/vendors/{vendor_id}/locations/{location_id}/promote", s.withAuth(s.handlePromoteVendorLocation))
	s.mux.HandleFunc("DELETE /api/v1/vendors/{vendor_id}/locations/{location_id}", s.withAuth(s.handleDeleteVendorLocation))

	s.mux.HandleFunc("GET /api/v1/notes", s.withAuth(s.handleListNotes))
	s.mux.HandleFunc("GET /api/v1/notes/{id}", s.withAuth(s.handleGetNote))
	s.mux.HandleFunc("POST /api/v1/notes", s.withAuth(s.handleUpsertNote))
	s.mux.HandleFunc("GET /api/v1/guides", s.withAuth(s.handleGetGuide))
	s.mux.HandleFunc("PUT /api/v1/guides", s.withAuth(s.handleSaveGuide))
	s.mux.HandleFunc("POST /api/v1/guides/{id}/restore", s.withAuth(s.handleRestoreGuideVersion))
	s.mux.HandleFunc("POST /api/v1/guides/{id}/proposals", s.withAuth(s.handleProposeGuideEdit))
	s.mux.HandleFunc("POST /api/v1/guide-proposals/{id}/accept", s.withAuth(s.handleAcceptGuideProposal))
	s.mux.HandleFunc("POST /api/v1/guide-proposals/{id}/reject", s.withAuth(s.handleRejectGuideProposal))
	s.mux.HandleFunc("GET /api/v1/prompt-templates", s.withAuth(s.handleListPromptTemplates))
	s.mux.HandleFunc("POST /api/v1/prompt-templates", s.withAuth(s.handleUpsertPromptTemplate))
	s.mux.HandleFunc("DELETE /api/v1/prompt-templates/{id}", s.withAuth(s.handleDeletePromptTemplate))
	s.mux.HandleFunc("GET /api/v1/events", s.handleEventsSSE)
	s.mux.HandleFunc("GET /api/v1/notifications", s.withAuth(s.handleListNotifications))
	s.mux.HandleFunc("POST /api/v1/notifications/{id}/read", s.withAuth(s.handleMarkNotificationRead))
	s.mux.HandleFunc("POST /api/v1/notifications/read-all", s.withAuth(s.handleMarkAllNotificationsRead))
	s.mux.HandleFunc("GET /api/v1/rules", s.withAuth(s.handleListRules))
	s.mux.HandleFunc("POST /api/v1/rules", s.withAuth(s.handleUpsertRule))

	// Cases, attachments, workflow, tasks, assets
	s.mux.HandleFunc("GET /api/v1/cases", s.withAuth(s.handleListCases))
	s.mux.HandleFunc("POST /api/v1/cases", s.withAuth(s.handleCaptureCases))
	s.mux.HandleFunc("POST /api/v1/cases/batch-reprocess", s.withAuth(s.handleBatchReprocess))
	s.mux.HandleFunc("GET /api/v1/cases/{case_id}", s.withAuth(s.handleGetCase))
	s.mux.HandleFunc("GET /api/v1/cases/{case_id}/history", s.withAuth(s.handleCaseHistory))
	s.mux.HandleFunc("GET /api/v1/cases/{case_id}/revisions", s.withAuth(s.handleCaseRevisions))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/attachments", s.withAuth(s.handleAttachFile))
	s.mux.HandleFunc("GET /api/v1/cases/{case_id}/attachments/{attachment_id}/content", s.withAuthChallenge(s.handleReadAttachment))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/attachments/{attachment_id}/download-link", s.withAuth(s.handlePrepareDownload))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/attachments/{attachment_id}/preferred", s.withAuth(s.handleSelectPreferredAttachment))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/attachments/{attachment_id}/derive-preview", s.withAuth(s.handleDerivePreview))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/comments", s.withAuth(s.handleAddComment))
	s.mux.HandleFunc("PATCH /api/v1/cases/{case_id}/draft", s.withAuth(s.handleSaveDraft))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/scope", s.withAuth(s.handleMoveScope))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/processing-mode", s.withAuth(s.handleSetProcessingMode))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/queue-ai", s.withAuth(s.handleQueueAI))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/prepare-ai", s.withAuth(s.handlePrepareRecordAI))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/needs-information", s.withAuth(s.handleNeedsInfo))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/information-requests", s.withAuth(s.handleCreateInfoRequest))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/information-requests/{request_id}", s.withAuth(s.handleResolveInfoRequest))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/proposals", s.withAuth(s.handleSubmitProposal))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/approve", s.withAuth(s.handleApprove))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/archive", s.withAuth(s.handleArchive))

	s.mux.HandleFunc("GET /api/v1/tasks/ai", s.withAuth(s.handleListAITasks))
	s.mux.HandleFunc("POST /api/v1/tasks/ai/next", s.withAuth(s.handlePrepareNextAITask))
	s.mux.HandleFunc("POST /api/v1/tasks/ai/{task_id}/claim", s.withAuth(s.handleClaimAITask))
	s.mux.HandleFunc("POST /api/v1/tasks/ai/{task_id}/defer", s.withAuth(s.handleDeferAITask))
	s.mux.HandleFunc("POST /api/v1/records/{record_id}/dismiss", s.withAuth(s.handleDismissRecord))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/dismiss", s.withAuth(s.handleDismissRecord))
	s.mux.HandleFunc("POST /api/v1/records/{record_id}/restore", s.withAuth(s.handleRestoreRecord))
	s.mux.HandleFunc("POST /api/v1/cases/{case_id}/restore", s.withAuth(s.handleRestoreRecord))

	s.mux.HandleFunc("GET /api/v1/assets", s.withAuth(s.handleListAssets))
	s.mux.HandleFunc("POST /api/v1/assets", s.withAuth(s.handleCreateAsset))

	// Short-lived scoped evidence upload URLs (direct binary PUT or multipart POST).
	s.mux.HandleFunc("POST /api/v1/uploads", s.withAuth(s.handlePrepareUpload))
	s.mux.HandleFunc("GET /api/v1/uploads/{upload_id}", s.withAuth(s.handleGetUpload))
	s.mux.HandleFunc("PUT /api/v1/uploads/{upload_id}", s.handleCompleteUpload)
	s.mux.HandleFunc("POST /api/v1/uploads/{upload_id}", s.handleCompleteUpload)
	s.mux.HandleFunc("GET /api/v1/downloads/{download_id}", s.handleDownloadEvidence)

	if s.cfg.MCPHandler != nil {
		s.mux.Handle("/mcp", s.mcpAuthMiddleware(s.cfg.MCPHandler))
	}
	if s.cfg.WebHandler != nil {
		s.mux.Handle("/", s.cfg.WebHandler)
	}
}

type authedHandler func(w http.ResponseWriter, r *http.Request, actor *domain.Actor)

func (s *Server) authenticateRequest(r *http.Request) (*domain.Actor, *domain.Session, error) {
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		raw := strings.TrimSpace(authHdr[7:])
		if strings.HasPrefix(raw, records.OAuthAccessTokenPrefix) {
			actor, err := s.svc.AuthenticateOAuthAccessToken(r.Context(), raw, s.cfg.PublicURL)
			return actor, nil, err
		}
		actor, err := s.svc.AuthenticateBearerToken(r.Context(), raw)
		return actor, nil, err
	}
	cookie, err := r.Cookie("records_session")
	if err == nil && cookie.Value != "" {
		actor, sess, err := s.svc.AuthenticateSession(r.Context(), cookie.Value)
		if err != nil {
			return nil, nil, err
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			csrf := r.Header.Get("X-CSRF-Token")
			if csrf == "" || csrf != sess.CSRFToken {
				return nil, nil, domain.NewError(domain.ErrForbidden, "csrf_invalid", "invalid or missing CSRF token", nil)
			}
		}
		return actor, sess, nil
	}
	return nil, nil, domain.UnauthorizedError("authentication required")
}

func (s *Server) withAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, _, err := s.authenticateRequest(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		req := r.WithContext(records.WithProvenance(r.Context(), domain.Provenance{Channel: "rest"}))
		next(w, req, actor)
	}
}

func (s *Server) withAuthChallenge(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, _, err := s.authenticateRequest(r)
		if err != nil {
			if errors.Is(err, domain.ErrUnauthorized) {
				s.setWWWAuthenticateChallenge(w, r)
			}
			writeServiceError(w, err)
			return
		}
		next(w, r, actor)
	}
}

func (s *Server) mcpAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Accel-Buffering", "no")
		actor, _, err := s.authenticateRequest(r)
		if err != nil {
			if errors.Is(err, domain.ErrUnauthorized) {
				s.setWWWAuthenticateChallenge(w, r)
				reason := classifyServiceErrReason(err)
				level := slog.LevelInfo
				if reason != "missing_credentials" {
					level = slog.LevelWarn
				}
				s.logStage(r, level, "oauth.challenge",
					"reason", reason,
					"oauth_enabled", s.cfg.PublicURL != "",
					"has_bearer", strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Authorization"))), "bearer "),
				)
			}
			writeServiceError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
	})
}

func decodeJSONBody(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	b, err := io.ReadAll(limited)
	if err != nil {
		return domain.ValidationError("invalid_body", "failed to read request body", nil)
	}
	if int64(len(b)) > maxBytes {
		return domain.ValidationError("body_too_large", "request body exceeds limit", nil)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return domain.ValidationError("empty_body", "request body is required", nil)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return domain.ValidationError("invalid_json", "malformed JSON request body", map[string]any{"detail": err.Error()})
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeServiceError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "internal_error"
	msg := "internal server error"
	var details map[string]any

	var apiErr *domain.APIError
	if errors.As(err, &apiErr) {
		code = apiErr.Code
		msg = apiErr.Message
		details = apiErr.Details
	}

	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		status = http.StatusUnauthorized
		if code == "internal_error" {
			code = "unauthenticated"
		}
	case errors.Is(err, domain.ErrForbidden):
		status = http.StatusForbidden
		if code == "internal_error" {
			code = "forbidden"
		}
	case errors.Is(err, domain.ErrNotFound):
		status = http.StatusNotFound
		if code == "internal_error" {
			code = "not_found"
		}
	case errors.Is(err, domain.ErrIdempotencyConflict), errors.Is(err, domain.ErrConflict):
		status = http.StatusConflict
		if code == "internal_error" {
			code = "conflict"
		}
	case errors.Is(err, domain.ErrValidation):
		status = http.StatusBadRequest
		if code == "internal_error" {
			code = "invalid_input"
		}
	}

	writeJSON(w, status, map[string]any{
		"code":    code,
		"message": msg,
		"details": details,
	})
}

func runIdempotent(w http.ResponseWriter, r *http.Request, svc *records.Records, actor *domain.Actor, operation string, reqPayload any, statusCode int, fn func() (any, error)) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key != "" && actor != nil {
		reqHash := records.HashIdempotencyPayload(reqPayload)
		hit, code, respJSON, err := svc.ClaimIdempotency(r.Context(), actor.AccountID, operation, key, reqHash)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if hit {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(code)
			_, _ = w.Write([]byte(respJSON))
			return
		}
		res, err := fn()
		if err != nil {
			svc.AbortIdempotency(r.Context(), actor.AccountID, operation, key)
			writeServiceError(w, err)
			return
		}
		if cErr := svc.CompleteIdempotency(r.Context(), actor.AccountID, operation, key, reqHash, statusCode, res); cErr != nil {
			svc.AbortIdempotency(r.Context(), actor.AccountID, operation, key)
			writeServiceError(w, cErr)
			return
		}
		writeJSON(w, statusCode, res)
		return
	}

	res, err := fn()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, statusCode, res)
}

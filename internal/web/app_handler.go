package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/money"
)

const (
	webSessionCookie = "records_session"
	webCSRFCookie    = "records_web_csrf"
	fragmentHeader   = "X-Records-Fragment"
	fragmentTarget   = "main"
)

// Config configures the server-rendered Records web application handler.
type Config struct {
	CookieSecure   bool
	PublicURL      string
	OAuthAllowDCR  bool
	MaxUploadBytes int64
}

type appHandler struct {
	svc      *records.Records
	cfg      Config
	assets   *assetRegistry
	renderer *Renderer
	mux      *http.ServeMux
}

// NewAppHandler returns the resource-oriented GoHTML SSR web handler backed
// directly by the root Records application service, retaining fingerprinted
// immutable static assets.
func NewAppHandler(svc *records.Records, cfg Config) http.Handler {
	return newAppHandlerWithDeps(svc, cfg, defaultAssets, mustDefaultRenderer(defaultAssets))
}

func newAppHandlerWithDeps(svc *records.Records, cfg Config, assets *assetRegistry, renderer *Renderer) http.Handler {
	h := &appHandler{
		svc:      svc,
		cfg:      cfg,
		assets:   assets,
		renderer: renderer,
		mux:      http.NewServeMux(),
	}
	h.registerRoutes()
	return h
}

type routeInfoSetter interface {
	SetRouteInfo(pattern, errCategory string)
}

func setWebErrorCategory(w http.ResponseWriter, category string) {
	if s, ok := w.(routeInfoSetter); ok && category != "" {
		s.SetRouteInfo("", category)
	}
}

func classifyWebErrorCategory(status int, err error) string {
	switch {
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, domain.ErrValidation):
		return "validation_error"
	case status >= 500:
		return "internal_error"
	case status == http.StatusConflict:
		return "conflict"
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusForbidden:
		return "forbidden"
	case status == http.StatusUnauthorized:
		return "unauthorized"
	case status >= 400:
		return "bad_request"
	default:
		return ""
	}
}

func (h *appHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req := r.WithContext(records.WithProvenance(r.Context(), domain.Provenance{Channel: "web"}))
	h.mux.ServeHTTP(w, req)
	if s, ok := w.(routeInfoSetter); ok && req.Pattern != "" {
		s.SetRouteInfo(req.Pattern, "")
	}
}

// The conventional and OAuth-page icon URLs always point to the current
// fingerprinted asset rather than caching mutable bytes at a stable URL.
func (h *appHandler) handleFavicon(w http.ResponseWriter, req *http.Request) {
	u, err := h.assets.AssetURL("favicon.svg")
	if err != nil {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, req, u, http.StatusTemporaryRedirect)
}

func (h *appHandler) registerRoutes() {
	h.mux.HandleFunc("GET /assets/{path...}", h.assets.ServeHTTP)
	h.mux.HandleFunc("GET /favicon.svg", h.handleFavicon)
	h.mux.HandleFunc("GET /favicon.ico", h.handleFavicon)

	h.mux.HandleFunc("GET /{$}", h.handleRoot)

	h.mux.HandleFunc("GET /login", h.handleLoginGet)
	h.mux.HandleFunc("POST /login", h.handleLoginPost)
	h.mux.HandleFunc("GET /bootstrap", h.handleBootstrapGet)
	h.mux.HandleFunc("POST /bootstrap", h.handleBootstrapPost)
	h.mux.HandleFunc("POST /logout", h.handleLogoutPost)

	h.mux.HandleFunc("GET /inbox", h.handleInbox)
	h.mux.HandleFunc("GET /trash", h.handleTrashGet)
	h.mux.HandleFunc("GET /records", h.handleRecords)
	h.mux.HandleFunc("GET /records/new", h.handleRecordNewGet)
	h.mux.HandleFunc("POST /records/new", h.handleRecordNewPost)
	h.mux.HandleFunc("GET /records/{id}", h.handleRecordDetail)
	h.mux.HandleFunc("GET /records/{id}/review", h.handleRecordDetail)
	h.mux.HandleFunc("GET /records/{id}/evidence", h.handleRecordDetail)
	h.mux.HandleFunc("POST /records/{id}/draft", h.handleRecordDraftPost)
	h.mux.HandleFunc("POST /records/{id}/attachments", h.handleRecordAttachPost)
	h.mux.HandleFunc("POST /records/{id}/attachments/{att_id}/preferred", h.handleRecordPreferredAttachmentPost)
	h.mux.HandleFunc("POST /records/{id}/attachments/{att_id}/rotate", h.handleRecordRotateAttachmentPost)
	h.mux.HandleFunc("POST /records/{id}/scope", h.handleRecordScopePost)
	h.mux.HandleFunc("POST /records/{id}/processing-mode", h.handleRecordModePost)
	h.mux.HandleFunc("POST /records/{id}/comments", h.handleRecordCommentPost)
	h.mux.HandleFunc("POST /records/{id}/information-requests", h.handleRecordInfoRequestPost)
	h.mux.HandleFunc("POST /records/{id}/information-requests/{req_id}", h.handleRecordInfoResolvePost)
	h.mux.HandleFunc("POST /records/{id}/archive", h.handleRecordArchivePost)
	h.mux.HandleFunc("POST /records/{id}/dismiss", h.handleRecordDismissPost)
	h.mux.HandleFunc("POST /records/{id}/restore", h.handleRecordRestorePost)
	h.mux.HandleFunc("GET /uncategorized", h.handleUncategorized)

	h.mux.HandleFunc("GET /inventory", h.handleInventoryGet)
	h.mux.HandleFunc("POST /inventory", h.handleInventoryPost)

	h.mux.HandleFunc("GET /groups/{id}", h.handleGroupGet)
	h.mux.HandleFunc("GET /groups/{id}/records", h.handleGroupRecordsGet)
	h.mux.HandleFunc("GET /groups/{id}/inventory", h.handleGroupInventoryGet)
	h.mux.HandleFunc("GET /groups/{id}/rules", h.handleGroupRulesGet)
	h.mux.HandleFunc("POST /groups/{id}/members", h.handleGroupAddMemberPost)
	h.mux.HandleFunc("GET /groups/{id}/ledger", h.handleLedgerGet)
	h.mux.HandleFunc("POST /groups/{id}/repayments", h.handleRepaymentPost)

	h.mux.HandleFunc("GET /contacts", h.handleContactsGet)
	h.mux.HandleFunc("POST /contacts", h.handleContactsPost)
	h.mux.HandleFunc("POST /contacts/{id}/promote", h.handleContactPromotePost)
	h.mux.HandleFunc("POST /contacts/{id}/match", h.handleContactMatchPost)
	h.mux.HandleFunc("POST /contacts/{id}/link", h.handleContactLinkPost)
	h.mux.HandleFunc("POST /contacts/{id}/delete", h.handleContactDeletePost)

	h.mux.HandleFunc("GET /merchants", h.handleMerchantsGet)
	h.mux.HandleFunc("POST /merchants", h.handleMerchantsPost)
	h.mux.HandleFunc("GET /merchants/{id}", h.handleMerchantDetailGet)
	h.mux.HandleFunc("POST /merchants/{id}/promote", h.handleMerchantPromotePost)
	h.mux.HandleFunc("POST /merchants/{id}/delete", h.handleMerchantDeletePost)
	h.mux.HandleFunc("POST /merchants/{id}/locations", h.handleMerchantLocationPost)
	h.mux.HandleFunc("POST /merchants/{id}/locations/{loc_id}/promote", h.handleMerchantLocationPromotePost)
	h.mux.HandleFunc("POST /merchants/{id}/locations/{loc_id}/delete", h.handleMerchantLocationDeletePost)

	h.mux.HandleFunc("GET /rules", h.handleRulesGet)
	h.mux.HandleFunc("POST /notes/save", h.handleNoteUpsertPost)
	h.mux.HandleFunc("POST /rules/notes", h.handleNoteUpsertPost)
	h.mux.HandleFunc("POST /rules/standing", h.handleRuleUpsertPost)
	h.mux.HandleFunc("POST /rules/prompt-templates", h.handlePromptTemplateUpsertPost)
	h.mux.HandleFunc("POST /rules/prompt-templates/{id}/delete", h.handlePromptTemplateDeletePost)
	h.mux.HandleFunc("POST /guides/save", h.handleGuideSavePost)
	h.mux.HandleFunc("POST /guides/template", h.handleGuideTemplatePost)
	h.mux.HandleFunc("POST /guides/{id}/restore", h.handleGuideRestorePost)
	h.mux.HandleFunc("POST /guide-proposals/{id}/accept", h.handleGuideProposalAcceptPost)
	h.mux.HandleFunc("POST /guide-proposals/{id}/reject", h.handleGuideProposalRejectPost)
	h.mux.HandleFunc("GET /notifications", h.handleNotificationsGet)
	h.mux.HandleFunc("POST /notifications/{id}/read", h.handleNotificationReadPost)
	h.mux.HandleFunc("POST /notifications/read-all", h.handleNotificationsReadAllPost)

	h.mux.HandleFunc("GET /connections", h.handleConnectionsGet)
	h.mux.HandleFunc("POST /connections/tokens", h.handleTokenCreatePost)
	h.mux.HandleFunc("POST /connections/tokens/{id}/revoke", h.handleTokenRevokePost)
	h.mux.HandleFunc("POST /connections/tokens/{id}/rotate", h.handleTokenRotatePost)
	h.mux.HandleFunc("POST /connections/oauth-clients", h.handleOAuthClientCreatePost)
	h.mux.HandleFunc("POST /connections/oauth-clients/{id}/revoke", h.handleOAuthClientRevokePost)
	h.mux.HandleFunc("POST /connections/oauth-clients/{id}/rotate", h.handleOAuthClientRotatePost)
	h.mux.HandleFunc("POST /connections/oauth-grants/{id}/revoke", h.handleOAuthGrantRevokePost)

	h.mux.HandleFunc("GET /settings", h.handleSettingsGet)
	h.mux.HandleFunc("POST /settings/preferences", h.handleSettingsPreferencesPost)
	h.mux.HandleFunc("POST /settings/groups", h.handleSettingsGroupPost)
	h.mux.HandleFunc("POST /settings/users", h.handleSettingsUserPost)

	h.mux.HandleFunc("/", h.handleNotFound)
}

func setPrivateNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Add("Vary", "Cookie")
	w.Header().Add("Vary", fragmentHeader)
}

func isFragmentRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get(fragmentHeader)) == fragmentTarget
}

func (h *appHandler) render(w http.ResponseWriter, r *http.Request, status int, page string, data PageData) {
	if status >= 400 {
		setWebErrorCategory(w, classifyWebErrorCategory(status, nil))
	}
	setPrivateNoStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if isFragmentRequest(r) && page != "auth" {
		w.Header().Set(fragmentHeader, fragmentTarget)
		w.WriteHeader(status)
		_ = h.renderer.RenderFragment(w, page, data)
		return
	}
	w.WriteHeader(status)
	_ = h.renderer.RenderPage(w, page, data)
}

func (h *appHandler) currentSession(r *http.Request) (*domain.Actor, *domain.Session) {
	cookie, err := r.Cookie(webSessionCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return nil, nil
	}
	actor, sess, err := h.svc.AuthenticateSession(r.Context(), cookie.Value)
	if err != nil || actor == nil || sess == nil || actor.Kind != domain.ActorHuman {
		return nil, nil
	}
	return actor, sess
}

func (h *appHandler) requireHuman(w http.ResponseWriter, r *http.Request) (*domain.Actor, *domain.Session, bool) {
	actor, sess := h.currentSession(r)
	if actor != nil && sess != nil {
		return actor, sess, true
	}
	needs, err := h.svc.NeedsBootstrap(r.Context())
	if err == nil && needs {
		http.Redirect(w, r, "/bootstrap", http.StatusSeeOther)
		return nil, nil, false
	}
	next := sanitizeNextURL(r.URL.RequestURI())
	target := "/login"
	if next != "" && next != "/" && next != "/inbox" {
		target = "/login?next=" + url.QueryEscape(next)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
	return nil, nil, false
}

func sanitizeNextURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\r\n\\") {
		return ""
	}
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return ""
	}
	clean := path.Clean(u.Path)
	if strings.HasPrefix(clean, "/api/") || strings.HasPrefix(clean, "/oauth/") || clean == "/login" || clean == "/bootstrap" || clean == "/logout" {
		return ""
	}
	return u.RequestURI()
}

func randomCSRFToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (h *appHandler) ensureFormCSRF(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(webCSRFCookie); err == nil && len(c.Value) >= 24 {
		return c.Value, nil
	}
	tok, err := randomCSRFToken()
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     webCSRFCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
	return tok, nil
}

func (h *appHandler) clearFormCSRF(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     webCSRFCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *appHandler) setSessionCookie(w http.ResponseWriter, rawTok string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookie,
		Value:    rawTok,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *appHandler) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *appHandler) handleRoot(w http.ResponseWriter, r *http.Request) {
	// Migrate existing /?case=<id>[&action=attach] deep links cleanly to /records/{id}[?attach=1].
	if cid := strings.TrimSpace(r.URL.Query().Get("case")); cid != "" {
		if _, _, ok := h.requireHuman(w, r); !ok {
			return
		}
		target := "/records/" + url.PathEscape(cid)
		if r.URL.Query().Get("action") == "attach" {
			target += "?attach=1"
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	needs, err := h.svc.NeedsBootstrap(r.Context())
	if err == nil && needs {
		http.Redirect(w, r, "/bootstrap", http.StatusSeeOther)
		return
	}
	if actor, sess := h.currentSession(r); actor != nil && sess != nil {
		http.Redirect(w, r, "/inbox", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (h *appHandler) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	needs, err := h.svc.NeedsBootstrap(r.Context())
	if err == nil && needs {
		http.Redirect(w, r, "/bootstrap", http.StatusSeeOther)
		return
	}
	if actor, sess := h.currentSession(r); actor != nil && sess != nil {
		next := sanitizeNextURL(r.URL.Query().Get("next"))
		if next == "" {
			next = "/inbox"
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	csrf, err := h.ensureFormCSRF(w, r)
	if err != nil {
		http.Error(w, "failed to initialize sign-in form", http.StatusInternalServerError)
		return
	}
	h.render(w, r, http.StatusOK, "auth", PageData{
		Title:   "Sign in",
		Version: h.svc.AppVersion(),
		Auth: &AuthView{
			IsBootstrap: false,
			ActionURL:   "/login",
			CSRFToken:   csrf,
			Next:        sanitizeNextURL(r.URL.Query().Get("next")),
		},
	})
}

func (h *appHandler) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	cookieCSRF, err := r.Cookie(webCSRFCookie)
	if err != nil || !constantTimeEqual(cookieCSRF.Value, r.FormValue("csrf_token")) {
		h.render(w, r, http.StatusForbidden, "auth", PageData{
			Title:   "Sign in",
			Version: h.svc.AppVersion(),
			Auth: &AuthView{
				IsBootstrap: false,
				ActionURL:   "/login",
				CSRFToken:   "",
				Next:        sanitizeNextURL(r.FormValue("next")),
				Email:       strings.TrimSpace(r.FormValue("email")),
				Error:       "Invalid or expired form token. Reload and try again.",
			},
		})
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	next := sanitizeNextURL(r.FormValue("next"))
	rawTok, sess, _, err := h.svc.Login(r.Context(), email, password)
	if err != nil {
		h.render(w, r, http.StatusUnauthorized, "auth", PageData{
			Title:   "Sign in",
			Version: h.svc.AppVersion(),
			Auth: &AuthView{
				IsBootstrap: false,
				ActionURL:   "/login",
				CSRFToken:   cookieCSRF.Value,
				Next:        next,
				Email:       email,
				Error:       "Invalid email or password.",
			},
		})
		return
	}
	h.clearFormCSRF(w)
	h.setSessionCookie(w, rawTok, sess.ExpiresAt)
	if next == "" {
		next = "/inbox"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *appHandler) handleBootstrapGet(w http.ResponseWriter, r *http.Request) {
	needs, err := h.svc.NeedsBootstrap(r.Context())
	if err != nil {
		http.Error(w, "failed to check installation status", http.StatusInternalServerError)
		return
	}
	if !needs {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	csrf, err := h.ensureFormCSRF(w, r)
	if err != nil {
		http.Error(w, "failed to initialize setup form", http.StatusInternalServerError)
		return
	}
	h.render(w, r, http.StatusOK, "auth", PageData{
		Title:   "Initial setup",
		Version: h.svc.AppVersion(),
		Auth: &AuthView{
			IsBootstrap: true,
			ActionURL:   "/bootstrap",
			CSRFToken:   csrf,
		},
	})
}

func (h *appHandler) handleBootstrapPost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	cookieCSRF, err := r.Cookie(webCSRFCookie)
	if err != nil || !constantTimeEqual(cookieCSRF.Value, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	if _, err := h.svc.Bootstrap(r.Context(), records.BootstrapInput{
		DisplayName: displayName,
		Email:       email,
		Password:    password,
	}); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, domain.ErrConflict) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h.render(w, r, status, "auth", PageData{
			Title:   "Initial setup",
			Version: h.svc.AppVersion(),
			Auth: &AuthView{
				IsBootstrap: true,
				ActionURL:   "/bootstrap",
				CSRFToken:   cookieCSRF.Value,
				DisplayName: displayName,
				Email:       email,
				Error:       err.Error(),
			},
		})
		return
	}
	rawTok, sess, _, err := h.svc.Login(r.Context(), email, password)
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	h.clearFormCSRF(w)
	h.setSessionCookie(w, rawTok, sess.ExpiresAt)
	http.Redirect(w, r, "/inbox", http.StatusSeeOther)
}

func (h *appHandler) handleLogoutPost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if actor, sess := h.currentSession(r); actor != nil && sess != nil {
		if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
			http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
			return
		}
		if c, err := r.Cookie(webSessionCookie); err == nil && c.Value != "" {
			_ = h.svc.Logout(r.Context(), c.Value)
		}
	}
	h.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (h *appHandler) basePageData(r *http.Request, actor *domain.Actor, sess *domain.Session, title, activeNav string, activeCount int) PageData {
	var groups []GroupNavRow
	if ctxPayload, err := h.svc.GetContext(r.Context(), actor, "", ""); err == nil && ctxPayload != nil {
		groups = buildGroupNavRows(ctxPayload.Groups)
	}
	unread, _ := h.svc.UnreadNotificationCount(r.Context(), actor)
	trashCount, _ := h.svc.CountDismissedCases(r.Context(), actor)
	return PageData{
		Title:               title,
		ActiveNav:           activeNav,
		Version:             h.svc.AppVersion(),
		CSRFToken:           sess.CSRFToken,
		ActiveCount:         activeCount,
		TrashCount:          trashCount,
		UnreadNotifications: unread,
		Actor: &ActorView{
			AccountID:   actor.AccountID,
			DisplayName: actor.DisplayName,
			Email:       actor.Email,
			IsAdmin:     actor.IsAdmin,
		},
		Groups: groups,
	}
}

func buildGroupNavRows(groups []domain.Group) []GroupNavRow {
	var personal, shared []domain.Group
	for _, g := range groups {
		if g.IsPersonal {
			personal = append(personal, g)
		} else {
			shared = append(shared, g)
		}
	}
	sort.Slice(personal, func(i, j int) bool { return personal[i].DisplayName < personal[j].DisplayName })
	var out []GroupNavRow
	for _, g := range personal {
		out = append(out, GroupNavRow{
			ID:          g.ID,
			DisplayName: g.DisplayName,
			URL:         "/groups/" + url.PathEscape(g.ID),
		})
	}
	var walk func(parentID string, depth int)
	walk = func(parentID string, depth int) {
		for _, g := range shared {
			pid := ""
			if g.ParentID != nil {
				pid = *g.ParentID
			}
			if pid != parentID {
				continue
			}
			dc := ""
			if depth > 0 {
				if depth > 3 {
					depth = 3
				}
				dc = fmt.Sprintf("d%d", depth)
			}
			out = append(out, GroupNavRow{
				ID:          g.ID,
				DisplayName: g.DisplayName,
				DepthClass:  dc,
				URL:         "/groups/" + url.PathEscape(g.ID),
			})
			walk(g.ID, depth+1)
		}
	}
	walk("", 0)
	return out
}

func buildCopyAIPrompt(c *domain.Case) string {
	if !records.CanOfferAIPrompt(c) {
		return ""
	}
	return fmt.Sprintf("Process Records record %s: call records_prepare_record_processing with record_id=%q, inspect all attached evidence with records_read_attachment, choose a short memorable content-based title (do not repeat merchant/branch/date unless a contextual note requests it), extract merchant/date/totals/all legible line items in integer minor units, and submit a pending_review proposal with records_submit_proposal (do not approve or invent missing facts).", c.ID, c.ID)
}

func formatMerchantLocation(vendor, loc string) string {
	v := strings.TrimSpace(vendor)
	l := strings.TrimSpace(loc)
	if v != "" && l != "" {
		return v + " — " + l
	}
	if v != "" {
		return v
	}
	return l
}

func lifecycleLabel(stage string) string {
	switch stage {
	case domain.LifecycleAwaitingPopulation:
		return "Awaiting population"
	case domain.LifecycleAIQueued:
		return "AI queued"
	case domain.LifecycleProcessing:
		return "Processing"
	case domain.LifecycleReadyForReview:
		return "Ready for review"
	case domain.LifecycleApproved:
		return "Approved"
	case domain.LifecycleApprovedWithDiscrepancy:
		return "Approved (discrepancy)"
	case domain.LifecycleArchived:
		return "Archived"
	default:
		if stage == "" {
			return "Draft"
		}
		return strings.ReplaceAll(stage, "_", " ")
	}
}

func toRecordRows(items []domain.Case) []RecordRowView {
	rows := make([]RecordRowView, 0, len(items))
	for _, c := range items {
		title := strings.TrimSpace(c.Facts.Title)
		if title == "" {
			title = strings.TrimSpace(c.Facts.VendorName)
		}
		if title == "" {
			title = strings.TrimSpace(c.CaptureNote)
		}
		if title == "" {
			title = "Untitled record"
		}
		subParts := []string{}
		if c.Facts.Reference != "" {
			subParts = append(subParts, c.Facts.Reference)
		}
		subtitle := strings.Join(subParts, " · ")
		merchantLoc := formatMerchantLocation(c.Facts.VendorName, c.Facts.VendorLocationName)
		cur := c.Facts.Currency
		if cur == "" {
			cur = "AUD"
		}
		amt := "—"
		if c.Facts.TotalMinor != nil {
			amt = cur + " " + money.FormatMinor(*c.Facts.TotalMinor, cur)
		}
		docKind := string(c.Facts.DocumentKind)
		if docKind == "" {
			docKind = "document"
		}
		rows = append(rows, RecordRowView{
			ID:               c.ID,
			URL:              "/records/" + url.PathEscape(c.ID),
			Title:            title,
			MerchantLocation: merchantLoc,
			Subtitle:         subtitle,
			ScopeDisplayName: c.ScopeDisplayName,
			DocumentKind:     docKind,
			RecordDate:       c.Facts.RecordDate,
			CreatedDate:      shortDate(c.CreatedAt),
			ApprovedDate:     shortDate(c.ApprovedAt),
			AmountDisplay:    amt,
			ApprovalState:    string(c.ApprovalState),
			ApprovalLabel:    strings.ReplaceAll(string(c.ApprovalState), "_", " "),
			LifecycleStage:   c.LifecycleStage,
			LifecycleLabel:   lifecycleLabel(c.LifecycleStage),
			OpenInfoRequests: c.OpenInfoRequestCount,
			QueueTags:        c.QueueMemberships,
			Labels:           c.Facts.Labels,
			SystemLabels:     toSystemLabelViews(c.SystemLabels),
			AttachmentCount:  len(c.Attachments),
			SplitEnabled:     c.Facts.SplitEnabled,
			CopyAIPrompt:     buildCopyAIPrompt(&c),
		})
	}
	return rows
}

func toSystemLabelViews(keys []string) []SystemLabelView {
	if len(keys) == 0 {
		return nil
	}
	out := make([]SystemLabelView, 0, len(keys))
	for _, k := range keys {
		v := SystemLabelView{Key: k, Label: k, TagClass: ""}
		switch k {
		case "sys:ai-evaluation":
			v.Label = "AI evaluation"
			v.TagClass = "ai_processing"
		case "sys:human-review":
			v.Label = "Human review"
			v.TagClass = "pending_review"
		case "sys:needs-info":
			v.Label = "Needs info"
			v.TagClass = "needs_information"
		case "sys:approved":
			v.Label = "Approved"
			v.TagClass = "approved"
		case "sys:archived":
			v.Label = "Archived"
		case "sys:trashed":
			v.Label = "Trashed"
			v.TagClass = "needs_information"
		case "sys:human-only":
			v.Label = "Human only"
		}
		out = append(out, v)
	}
	return out
}

func shortDate(ts string) string {
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}

func intPtr(v int) *int { return &v }

func buildQueueTabs(basePath string, extra url.Values, active string, counts domain.QueueCounts) []TabItem {
	defs := []struct {
		key   string
		label string
		count int
	}{
		{"all_active", "All active", counts.AllActive},
		{"human_triage", "Triage", counts.HumanTriage},
		{"human_review", "Review", counts.HumanReview},
		{"ai_processing", "AI Queue", counts.AIProcessing},
		{"needs_information", "Needs info", counts.NeedsInformation},
		{"history", "History", counts.History},
	}
	out := make([]TabItem, 0, len(defs))
	for _, d := range defs {
		q := url.Values{}
		for k, vs := range extra {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		q.Set("queue", d.key)
		out = append(out, TabItem{
			Label:  d.label,
			URL:    basePath + "?" + q.Encode(),
			Count:  intPtr(d.count),
			Active: d.key == active,
		})
	}
	return out
}

func (h *appHandler) handleInbox(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	queue := strings.TrimSpace(r.URL.Query().Get("queue"))
	if queue == "" {
		queue = "all_active"
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	filterExpr := strings.TrimSpace(r.URL.Query().Get("filter"))
	sortBy := strings.TrimSpace(r.URL.Query().Get("sort_by"))
	sortDir := strings.TrimSpace(r.URL.Query().Get("sort_dir"))
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))

	filterError := ""
	res, err := h.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
		View:       "all",
		Queue:      queue,
		Query:      query,
		FilterExpr: filterExpr,
		SortBy:     sortBy,
		SortDir:    sortDir,
		Cursor:     cursor,
		Limit:      50,
	})
	if err != nil {
		var apiErr *domain.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "invalid_search_expression" {
			filterError = apiErr.Message
			res, err = h.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
				View:  "all",
				Queue: queue,
				Limit: 1,
			})
			if err == nil {
				res.Items = nil
				res.NextCursor = nil
			}
		}
		if err != nil {
			h.renderError(w, r, actor, sess, http.StatusInternalServerError, "Failed to load inbox", err.Error())
			return
		}
	}
	extra := url.Values{}
	if query != "" {
		extra.Set("q", query)
	}
	if filterExpr != "" {
		extra.Set("filter", filterExpr)
	}
	if sortBy != "" {
		extra.Set("sort_by", sortBy)
	}
	if sortDir != "" {
		extra.Set("sort_dir", sortDir)
	}
	refreshQ := url.Values{}
	for k, vs := range extra {
		for _, v := range vs {
			refreshQ.Add(k, v)
		}
	}
	refreshQ.Set("queue", queue)
	nextURL := ""
	if res.NextCursor != nil && *res.NextCursor != "" {
		nq := url.Values{}
		nq.Set("queue", queue)
		if query != "" {
			nq.Set("q", query)
		}
		if filterExpr != "" {
			nq.Set("filter", filterExpr)
		}
		if sortBy != "" {
			nq.Set("sort_by", sortBy)
		}
		if sortDir != "" {
			nq.Set("sort_dir", sortDir)
		}
		nq.Set("cursor", *res.NextCursor)
		nextURL = "/inbox?" + nq.Encode()
	}
	inboxReturn := "/inbox?queue=" + url.QueryEscape(queue)
	guideView := h.buildGuideEditorView(
		r, actor, sess, "queue", "",
		"Inbox processing guide",
		"Living Markdown instructions returned to assistants when triaging your inbox. Separate from built-in protocol instructions.",
		inboxReturn,
	)
	var ctxNotes []ContextualNoteView
	if notes, nErr := h.svc.ResolveContextualNotes(r.Context(), actor, string(domain.ScopeUncategorized), "", "", "", true); nErr == nil {
		activeGuideID := ""
		if guideView != nil {
			activeGuideID = guideView.NoteID
		}
		filtered := make([]domain.ContextNote, 0, len(notes))
		for _, n := range notes {
			if (activeGuideID != "" && n.ID == activeGuideID) || (n.ContextKind == "queue" && strings.TrimSpace(n.Title) == "") {
				continue
			}
			filtered = append(filtered, n)
		}
		ctxNotes = toContextualNoteViews(filtered)
	}
	status := http.StatusOK
	if filterError != "" {
		status = http.StatusBadRequest
	}
	data := h.basePageData(r, actor, sess, "Inbox", "inbox", res.Counts.AllActive)
	data.Inbox = &InboxView{
		ActiveQueue:     queue,
		Query:           query,
		Filter:          filterExpr,
		FilterError:     filterError,
		SortBy:          sortBy,
		SortDir:         sortDir,
		SearchURL:       "/inbox",
		RefreshURL:      "/inbox?" + refreshQ.Encode(),
		Tabs:            buildQueueTabs("/inbox", extra, queue, res.Counts),
		Rows:            toRecordRows(res.Items),
		NextURL:         nextURL,
		AllActive:       res.Counts.AllActive,
		Notice:          r.URL.Query().Get("notice"),
		UndoRecordID:    r.URL.Query().Get("undo"),
		ContextualNotes: ctxNotes,
		Guide:           guideView,
	}
	h.render(w, r, status, "inbox", data)
}

func (h *appHandler) handleRecords(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	qv := r.URL.Query()
	query := strings.TrimSpace(qv.Get("q"))
	filterExpr := strings.TrimSpace(qv.Get("filter"))
	docKind := strings.TrimSpace(qv.Get("document_kind"))
	splitStr := strings.TrimSpace(qv.Get("split"))
	labelsRaw := strings.TrimSpace(qv.Get("labels"))
	labelMatch := strings.TrimSpace(qv.Get("label_match"))
	sortBy := strings.TrimSpace(qv.Get("sort_by"))
	sortDir := strings.TrimSpace(qv.Get("sort_dir"))
	warranty := qv.Get("warranty") == "true"
	cursor := strings.TrimSpace(qv.Get("cursor"))

	var splitPtr *bool
	if splitStr == "true" {
		b := true
		splitPtr = &b
	} else if splitStr == "false" {
		b := false
		splitPtr = &b
	}
	var labelList []string
	if labelsRaw != "" {
		labelList = []string{labelsRaw}
	}

	filterError := ""
	res, err := h.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
		View:          "all",
		ApprovalState: "filed",
		DocumentKind:  docKind,
		Split:         splitPtr,
		HasWarranty:   warranty,
		Labels:        labelList,
		LabelMatch:    labelMatch,
		SortBy:        sortBy,
		SortDir:       sortDir,
		Query:         query,
		FilterExpr:    filterExpr,
		Cursor:        cursor,
		Limit:         50,
	})
	if err != nil {
		var apiErr *domain.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "invalid_search_expression" {
			filterError = apiErr.Message
			res, err = h.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
				View:          "all",
				ApprovalState: "filed",
				Limit:         1,
			})
			if err == nil {
				res.Items = nil
				res.NextCursor = nil
			}
		}
		if err != nil {
			h.renderError(w, r, actor, sess, http.StatusInternalServerError, "Failed to load records", err.Error())
			return
		}
	}
	baseQ := url.Values{}
	if query != "" {
		baseQ.Set("q", query)
	}
	if filterExpr != "" {
		baseQ.Set("filter", filterExpr)
	}
	if docKind != "" {
		baseQ.Set("document_kind", docKind)
	}
	if splitStr != "" {
		baseQ.Set("split", splitStr)
	}
	if labelsRaw != "" {
		baseQ.Set("labels", labelsRaw)
	}
	if labelMatch != "" {
		baseQ.Set("label_match", labelMatch)
	}
	if sortBy != "" {
		baseQ.Set("sort_by", sortBy)
	}
	if sortDir != "" {
		baseQ.Set("sort_dir", sortDir)
	}
	if warranty {
		baseQ.Set("warranty", "true")
	}
	refreshURL := "/records"
	if enc := baseQ.Encode(); enc != "" {
		refreshURL = "/records?" + enc
	}
	nextURL := ""
	if res.NextCursor != nil && *res.NextCursor != "" {
		nq := url.Values{}
		for k, vs := range baseQ {
			for _, v := range vs {
				nq.Add(k, v)
			}
		}
		nq.Set("cursor", *res.NextCursor)
		nextURL = "/records?" + nq.Encode()
	}
	status := http.StatusOK
	if filterError != "" {
		status = http.StatusBadRequest
	}
	data := h.basePageData(r, actor, sess, "All Records", "records", res.Counts.AllActive)
	data.Records = &RecordsView{
		Query:        query,
		Filter:       filterExpr,
		FilterError:  filterError,
		DocumentKind: docKind,
		Split:        splitStr,
		Labels:       labelsRaw,
		LabelMatch:   labelMatch,
		SortBy:       sortBy,
		SortDir:      sortDir,
		Warranty:     warranty,
		SearchURL:    "/records",
		RefreshURL:   refreshURL,
		ResetURL:     "/records",
		Rows:         toRecordRows(res.Items),
		NextURL:      nextURL,
	}
	h.render(w, r, status, "records", data)
}

func (h *appHandler) handleUncategorized(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	qv := r.URL.Query()
	tab := strings.TrimSpace(qv.Get("tab"))
	if tab != "records" {
		tab = "inbox"
	}
	queue := strings.TrimSpace(qv.Get("queue"))
	if queue == "" {
		queue = "all_active"
	}
	query := strings.TrimSpace(qv.Get("q"))
	cursor := strings.TrimSpace(qv.Get("cursor"))

	filter := records.ListCasesFilter{
		View:   "uncategorized",
		Query:  query,
		Cursor: cursor,
		Limit:  50,
	}
	if tab == "inbox" {
		filter.Queue = queue
	} else {
		filter.ApprovalState = "filed"
	}
	res, err := h.svc.ListCases(r.Context(), actor, filter)
	if err != nil {
		h.renderError(w, r, actor, sess, http.StatusInternalServerError, "Failed to load uncategorized records", err.Error())
		return
	}
	extra := url.Values{"tab": {tab}}
	if query != "" {
		extra.Set("q", query)
	}
	nextURL := ""
	if res.NextCursor != nil && *res.NextCursor != "" {
		nq := url.Values{"tab": {tab}, "cursor": {*res.NextCursor}}
		if tab == "inbox" {
			nq.Set("queue", queue)
		}
		if query != "" {
			nq.Set("q", query)
		}
		nextURL = "/uncategorized?" + nq.Encode()
	}
	data := h.basePageData(r, actor, sess, "Uncategorized", "uncategorized", res.Counts.AllActive)
	data.Uncategorized = &UncategorizedView{
		SubTab:      tab,
		ActiveQueue: queue,
		Query:       query,
		SearchURL:   "/uncategorized",
		SubTabs: []TabItem{
			{Label: "Inbox", URL: "/uncategorized?tab=inbox", Active: tab == "inbox"},
			{Label: "Records", URL: "/uncategorized?tab=records", Active: tab == "records"},
		},
		QueueTabs: buildQueueTabs("/uncategorized", extra, queue, res.Counts),
		Rows:      toRecordRows(res.Items),
		NextURL:   nextURL,
	}
	h.render(w, r, http.StatusOK, "uncategorized", data)
}

func (h *appHandler) renderError(w http.ResponseWriter, r *http.Request, actor *domain.Actor, sess *domain.Session, status int, heading, msg string) {
	if actor == nil || sess == nil {
		setPrivateNoStore(w)
		http.Error(w, heading+": "+msg, status)
		return
	}
	data := h.basePageData(r, actor, sess, heading, "", 0)
	data.Error = &ErrorView{
		StatusCode: status,
		Heading:    heading,
		Message:    msg,
		BackURL:    "/inbox",
		BackLabel:  "Back to Inbox",
	}
	h.render(w, r, status, "error", data)
}

func (h *appHandler) handleNotFound(w http.ResponseWriter, r *http.Request) {
	p := path.Clean(r.URL.Path)
	if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") || strings.HasPrefix(p, "/assets/") || p == "/mcp" || p == "/openapi.yaml" || p == "/healthz" {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(path.Ext(p))
	if ext == ".js" || ext == ".css" || ext == ".mjs" {
		http.NotFound(w, r)
		return
	}
	actor, sess := h.currentSession(r)
	h.renderError(w, r, actor, sess, http.StatusNotFound, "Page not found", "The requested page does not exist.")
}

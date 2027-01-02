package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"instance_id": s.svc.InstanceID(),
		"version":     s.svc.AppVersion(),
	})
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	if len(s.cfg.OpenAPISpec) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.cfg.OpenAPISpec)
}

func (s *Server) oauthStatusPayload() map[string]any {
	enabled := s.cfg.PublicURL != ""
	out := map[string]any{
		"enabled":        enabled,
		"allow_dcr":      enabled && s.cfg.OAuthAllowDCR,
		"cimd_supported": enabled && oauthCIMDSupported,
	}
	if enabled {
		out["public_url"] = s.cfg.PublicURL
		out["mcp_url"] = s.oauthResourceURL()
	}
	return out
}

func (s *Server) handleGetPreferences(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	tz, err := s.svc.GetAccountTimezone(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"timezone": tz})
}

func (s *Server) handleUpdatePreferences(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var req struct {
		Timezone string `json:"timezone"`
	}
	if err := decodeJSONBody(r, &req, 16<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	tz, err := s.svc.SetAccountTimezone(r.Context(), actor, req.Timezone)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"timezone": tz})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	needs, err := s.svc.NeedsBootstrap(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	actor, sess, err := s.authenticateRequest(r)
	if err != nil || actor == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"needs_bootstrap": needs,
			"authenticated":   false,
			"instance_id":     s.svc.InstanceID(),
			"version":         s.svc.AppVersion(),
			"oauth":           s.oauthStatusPayload(),
		})
		return
	}
	csrf := ""
	if sess != nil {
		csrf = sess.CSRFToken
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"needs_bootstrap": needs,
		"authenticated":   true,
		"instance_id":     s.svc.InstanceID(),
		"version":         s.svc.AppVersion(),
		"csrf_token":      csrf,
		"oauth":           s.oauthStatusPayload(),
		"actor": map[string]any{
			"account_id":      actor.AccountID,
			"kind":            actor.Kind,
			"display_name":    actor.DisplayName,
			"email":           actor.Email,
			"self_contact_id": actor.SelfContactID,
			"is_admin":        actor.IsAdmin,
		},
	})
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	var in records.BootstrapInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	acc, err := s.svc.Bootstrap(r.Context(), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	rawTok, sess, _, err := s.svc.Login(r.Context(), in.Email, in.Password)
	if err != nil {
		writeJSON(w, http.StatusCreated, map[string]any{"account": acc})
		return
	}
	s.setSessionCookie(w, rawTok, sess.ExpiresAt)
	writeJSON(w, http.StatusCreated, map[string]any{
		"account":    acc,
		"csrf_token": sess.CSRFToken,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	rawTok, sess, acc, err := s.svc.Login(r.Context(), in.Email, in.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	s.setSessionCookie(w, rawTok, sess.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":    acc,
		"csrf_token": sess.CSRFToken,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if cookie, err := r.Cookie("records_session"); err == nil && cookie.Value != "" {
		_ = s.svc.Logout(r.Context(), cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "records_session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	})
	writeJSON(w, http.StatusOK, map[string]any{"logged_out": true})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, rawTok string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     "records_session",
		Value:    rawTok,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	})
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	users, err := s.svc.ListAccounts(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": users})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
		IsAdmin     bool   `json:"is_admin"`
	}
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	acc, err := s.svc.CreateUser(r.Context(), actor, records.BootstrapInput{
		Email:       in.Email,
		DisplayName: in.DisplayName,
		Password:    in.Password,
	}, in.IsAdmin)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, acc)
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	toks, err := s.svc.ListAgentTokens(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if toks == nil {
		toks = []domain.AgentToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":            toks,
		"available_scopes": records.AllAgentScopes(),
	})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateAgentTokenInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	raw, tok, err := s.svc.CreateAgentToken(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":       raw,
		"agent_token": tok,
	})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	tokID := r.PathValue("token_id")
	if err := s.svc.RevokeAgentToken(r.Context(), actor, tokID); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "id": tokID})
}

func (s *Server) handleListPermissions(w http.ResponseWriter, _ *http.Request, _ *domain.Actor) {
	writeJSON(w, http.StatusOK, map[string]any{
		"stories":        domain.PermissionStories(),
		"agent_scopes":   records.AllAgentScopes(),
		"oauth_scopes":   records.OAuthAllowedScopes(),
		"default_scopes": records.DefaultOAuthScopes(),
	})
}

func (s *Server) handleRotateToken(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	tokID := r.PathValue("token_id")
	raw, tok, err := s.svc.RotateAgentToken(r.Context(), actor, tokID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"token": raw, "agent_token": tok})
}

func (s *Server) handleGetContext(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	ctxPayload, err := s.svc.GetContext(r.Context(), actor, q.Get("group_id"), q.Get("case_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ctxPayload)
}

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	groups, err := s.svc.ListGroups(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if groups == nil {
		groups = []domain.Group{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": groups})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateGroupInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	runIdempotent(w, r, s.svc, actor, "createGroup", in, http.StatusCreated, func() (any, error) {
		return s.svc.CreateGroup(r.Context(), actor, in)
	})
}

func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	g, err := s.svc.GetGroup(r.Context(), actor, r.PathValue("group_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleUpdateGroup(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.UpdateGroupInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	g, err := s.svc.UpdateGroup(r.Context(), actor, r.PathValue("group_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleAddGroupMember(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.GroupMemberInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	g, err := s.svc.AddGroupMember(r.Context(), actor, r.PathValue("group_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleGetLedger(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	l, err := s.svc.GetGroupLedger(r.Context(), actor, r.PathValue("group_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (s *Server) handleRecordRepayment(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.RecordRepaymentInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	gid := r.PathValue("group_id")
	runIdempotent(w, r, s.svc, actor, "recordRepayment:"+gid, in, http.StatusCreated, func() (any, error) {
		return s.svc.RecordRepayment(r.Context(), actor, gid, in)
	})
}

func (s *Server) handleListContacts(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	c, err := s.svc.ListContacts(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if c == nil {
		c = []domain.Contact{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": c})
}

func (s *Server) handleCreateContact(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateContactInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	c, err := s.svc.CreateContact(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) handleLinkContact(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var req struct {
		LinkedAccountID string `json:"linked_account_id"`
	}
	if err := decodeJSONBody(r, &req, 64<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	c, err := s.svc.LinkContactToAccount(r.Context(), actor, r.PathValue("id"), req.LinkedAccountID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleMatchContact(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var req struct {
		TargetContactID string `json:"target_contact_id"`
	}
	if err := decodeJSONBody(r, &req, 64<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	c, err := s.svc.MatchProvisionalContact(r.Context(), actor, r.PathValue("id"), req.TargetContactID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handlePromoteContact(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	c, err := s.svc.PromoteProvisionalContact(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleDeleteContact(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.DeleteProvisionalContact(r.Context(), actor, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (s *Server) handleListVendors(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	v, err := s.svc.ListVendors(r.Context(), actor, q.Get("q"), q.Get("group_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if v == nil {
		v = []domain.Vendor{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": v})
}

func (s *Server) handleCreateVendor(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateVendorInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	v, err := s.svc.CreateVendor(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleListVendorLocations(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	locs, err := s.svc.ListVendorLocations(r.Context(), actor, r.PathValue("vendor_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if locs == nil {
		locs = []domain.VendorLocation{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": locs})
}

func (s *Server) handleCreateVendorLocation(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateVendorLocationInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	loc, err := s.svc.CreateVendorLocation(r.Context(), actor, r.PathValue("vendor_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, loc)
}

func (s *Server) handlePromoteVendor(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	v, err := s.svc.PromoteProvisionalVendor(r.Context(), actor, r.PathValue("vendor_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleDeleteVendor(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.DeleteProvisionalVendor(r.Context(), actor, r.PathValue("vendor_id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (s *Server) handlePromoteVendorLocation(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	loc, err := s.svc.PromoteProvisionalVendorLocation(r.Context(), actor, r.PathValue("vendor_id"), r.PathValue("location_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, loc)
}

func (s *Server) handleDeleteVendorLocation(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.DeleteProvisionalVendorLocation(r.Context(), actor, r.PathValue("vendor_id"), r.PathValue("location_id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (s *Server) handleListNotes(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	notes, err := s.svc.ListNotesFiltered(r.Context(), actor, records.ListNotesFilter{
		GroupID:     q.Get("group_id"),
		ContextKind: q.Get("context_kind"),
		TargetID:    q.Get("target_id"),
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if notes == nil {
		notes = []domain.ContextNote{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": notes})
}

func (s *Server) handleGetNote(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	n, err := s.svc.GetNote(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) handleUpsertNote(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.UpsertNoteInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	n, err := s.svc.UpsertNote(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	rules, err := s.svc.ListRules(r.Context(), actor, r.URL.Query().Get("group_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if rules == nil {
		rules = []domain.StandingRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rules})
}

func (s *Server) handleUpsertRule(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.UpsertRuleInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	rule, err := s.svc.UpsertRule(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleListCases(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	var splitPtr *bool
	if sv := q.Get("split"); sv == "true" || sv == "1" {
		b := true
		splitPtr = &b
	} else if sv == "false" || sv == "0" {
		b := false
		splitPtr = &b
	}
	var labels []string
	labels = append(labels, q["labels"]...)
	labels = append(labels, q["label"]...)
	res, err := s.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
		View:             q.Get("view"),
		GroupID:          q.Get("group_id"),
		Queue:            q.Get("queue"),
		ApprovalState:    q.Get("approval_state"),
		DocumentKind:     q.Get("document_kind"),
		Split:            splitPtr,
		HasWarranty:      q.Get("warranty") == "true" || q.Get("warranty") == "1",
		VendorID:         q.Get("vendor_id"),
		VendorLocationID: q.Get("vendor_location_id"),
		Labels:           labels,
		LabelMatch:       q.Get("label_match"),
		Currency:         q.Get("currency"),
		DateFrom:         q.Get("date_from"),
		DateTo:           q.Get("date_to"),
		Query:            q.Get("q"),
		FilterExpr:       q.Get("filter"),
		SortBy:           q.Get("sort_by"),
		SortDir:          q.Get("sort_dir"),
		Cursor:           q.Get("cursor"),
		Limit:            limit,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCaptureCases(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes*4)
		mr, err := r.MultipartReader()
		if err != nil {
			writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
			return
		}
		var in records.CaptureCaseInput
		type memFile struct {
			name string
			mime string
			data []byte
		}
		var files []memFile
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
				return
			}
			fn := part.FileName()
			if fn != "" {
				limited := io.LimitReader(part, s.cfg.MaxUploadBytes+1)
				b, rErr := io.ReadAll(limited)
				_ = part.Close()
				if rErr != nil {
					writeServiceError(w, domain.ValidationError("upload_read_failed", rErr.Error(), nil))
					return
				}
				if int64(len(b)) > s.cfg.MaxUploadBytes {
					writeServiceError(w, domain.ValidationError("file_too_large", "uploaded file exceeds max size", nil))
					return
				}
				files = append(files, memFile{
					name: fn,
					mime: part.Header.Get("Content-Type"),
					data: b,
				})
				continue
			}
			valBytes, _ := io.ReadAll(io.LimitReader(part, 1<<20))
			_ = part.Close()
			val := string(valBytes)
			switch part.FormName() {
			case "scope_kind":
				in.Scope.Kind = domain.ScopeKind(strings.TrimSpace(val))
			case "group_id":
				in.Scope.GroupID = strings.TrimSpace(val)
			case "processing_mode":
				in.ProcessingMode = domain.ProcessingMode(strings.TrimSpace(val))
			case "capture_note":
				in.CaptureNote = val
			case "separate_cases":
				in.SeparateCases = val == "true" || val == "1"
			case "facts":
				if strings.TrimSpace(val) != "" {
					var f domain.RecordFacts
					if err := json.Unmarshal([]byte(val), &f); err != nil {
						writeServiceError(w, domain.ValidationError("invalid_facts_json", err.Error(), nil))
						return
					}
					in.Facts = &f
				}
			}
		}
		for _, mf := range files {
			in.Files = append(in.Files, records.CaptureFileInput{
				Filename:     mf.name,
				DeclaredMime: mf.mime,
				Reader:       bytes.NewReader(mf.data),
				Role:         storage.RoleOriginal,
				Source:       "upload",
			})
		}
		created, err := s.svc.CaptureCases(r.Context(), actor, in)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if len(created) == 1 && !in.SeparateCases {
			writeJSON(w, http.StatusCreated, created[0])
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"items": created})
		return
	}

	var in records.CaptureCaseInput
	if err := decodeJSONBody(r, &in, 2<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	runIdempotent(w, r, s.svc, actor, "captureCase", in, http.StatusCreated, func() (any, error) {
		created, err := s.svc.CaptureCases(r.Context(), actor, in)
		if err != nil {
			return nil, err
		}
		var shas []string
		for _, c := range created {
			for _, a := range c.Attachments {
				shas = append(shas, a.SHA256)
			}
		}
		var dupes []domain.PotentialDuplicate
		if len(created) > 0 {
			dupes, _ = s.svc.FindPotentialDuplicates(r.Context(), actor, created[0].ID, &created[0].Facts, shas)
		}
		if len(created) == 1 && !in.SeparateCases {
			if len(dupes) == 0 {
				return created[0], nil
			}
			raw, _ := json.Marshal(created[0])
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err == nil {
				obj["potential_duplicates"] = dupes
				return obj, nil
			}
			return created[0], nil
		}
		resp := map[string]any{"items": created}
		if len(dupes) > 0 {
			resp["potential_duplicates"] = dupes
		}
		return resp, nil
	})
}

func (s *Server) handleGetCase(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	c, err := s.svc.GetCase(r.Context(), actor, r.PathValue("case_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleCaseHistory(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	ev, err := s.svc.GetCaseHistory(r.Context(), actor, r.PathValue("case_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": ev})
}

func (s *Server) handleCaseRevisions(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	revs, err := s.svc.ListCaseRevisions(r.Context(), actor, r.PathValue("case_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": revs})
}

func (s *Server) handleAttachFile(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes+1024*1024)
	mr, err := r.MultipartReader()
	if err != nil {
		writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
		return
	}
	in := records.AttachFileInput{
		CaseID: r.PathValue("case_id"),
		Role:   storage.RoleOriginal,
	}
	var fileBytes []byte
	hasFile := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
			return
		}
		if part.FileName() != "" || part.FormName() == "file" {
			limited := io.LimitReader(part, s.cfg.MaxUploadBytes+1)
			b, rErr := io.ReadAll(limited)
			_ = part.Close()
			if rErr != nil {
				writeServiceError(w, domain.ValidationError("upload_read_failed", rErr.Error(), nil))
				return
			}
			if int64(len(b)) > s.cfg.MaxUploadBytes {
				writeServiceError(w, domain.ValidationError("file_too_large", "uploaded file exceeds max size", nil))
				return
			}
			fileBytes = b
			in.Filename = part.FileName()
			in.DeclaredMime = part.Header.Get("Content-Type")
			hasFile = true
			continue
		}
		vb, _ := io.ReadAll(io.LimitReader(part, 64*1024))
		_ = part.Close()
		val := strings.TrimSpace(string(vb))
		switch part.FormName() {
		case "role":
			in.Role = storage.Role(val)
		case "derived_from":
			in.DerivedFromID = val
		case "supersedes_attachment_id":
			in.SupersedesAttachmentID = val
		case "base_revision_id":
			in.BaseRevisionID = val
		case "source":
			in.Source = val
		}
	}
	if !hasFile {
		writeServiceError(w, domain.ValidationError("missing_file", "multipart file field is required", nil))
		return
	}
	in.Reader = bytes.NewReader(fileBytes)
	att, err := s.svc.AttachFile(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, att)
}

func (s *Server) handlePrepareUpload(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in struct {
		RecordID       string       `json:"record_id,omitempty"`
		CaseID         string       `json:"case_id,omitempty"`
		BaseRevisionID string       `json:"base_revision_id,omitempty"`
		Scope          domain.Scope `json:"scope,omitempty"`
		Role           storage.Role `json:"role,omitempty"`
		DerivedFromID  string       `json:"derived_from_id,omitempty"`
		Filename       string       `json:"filename"`
		MimeType       string       `json:"mime_type,omitempty"`
		ExpectedSHA256 string       `json:"expected_sha256,omitempty"`
		MaxBytes       int64        `json:"max_bytes,omitempty"`
	}
	if err := decodeJSONBody(r, &in, 128<<10); err != nil {
		writeServiceError(w, err)
		return
	}
	recordID := strings.TrimSpace(in.RecordID)
	if recordID == "" {
		recordID = strings.TrimSpace(in.CaseID)
	}
	up, err := s.svc.PrepareEvidenceUpload(r.Context(), actor, records.PrepareEvidenceUploadInput{
		RecordID:       recordID,
		BaseRevisionID: in.BaseRevisionID,
		Scope:          in.Scope,
		Role:           in.Role,
		DerivedFromID:  in.DerivedFromID,
		Filename:       in.Filename,
		DeclaredMime:   in.MimeType,
		ExpectedSHA256: in.ExpectedSHA256,
		MaxBytes:       in.MaxBytes,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, up)
}

func (s *Server) handleGetUpload(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	up, err := s.svc.GetEvidenceUpload(r.Context(), actor, r.PathValue("upload_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, up)
}

// handleCompleteUpload accepts either a direct binary PUT body or a multipart/form-data
// POST with a "file" field. Authentication uses either the presigned ?sig= token or
// standard Bearer/session+CSRF authentication. Query values are never logged.
func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	sig := strings.TrimSpace(r.URL.Query().Get("sig"))
	var actor *domain.Actor
	if sig == "" {
		var err error
		actor, _, err = s.authenticateRequest(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
	}

	maxBody := s.cfg.MaxUploadBytes
	if maxBody <= 0 {
		maxBody = s.svc.MaxUploadBytes()
	}
	if maxBody <= 0 {
		maxBody = 50 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody+1024*1024)

	in := records.CompleteEvidenceUploadInput{
		ArtifactID:     r.PathValue("upload_id"),
		Signature:      sig,
		Actor:          actor,
		ExpectedSHA256: r.Header.Get("X-Content-SHA256"),
		Source:         "upload_url",
	}

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if r.Method == http.MethodPost && strings.HasPrefix(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
			return
		}
		var fileBytes []byte
		hasFile := false
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				writeServiceError(w, domain.ValidationError("invalid_multipart", err.Error(), nil))
				return
			}
			if part.FileName() != "" || part.FormName() == "file" {
				b, rErr := io.ReadAll(io.LimitReader(part, maxBody+1))
				_ = part.Close()
				if rErr != nil {
					writeServiceError(w, domain.ValidationError("upload_read_failed", rErr.Error(), nil))
					return
				}
				if int64(len(b)) > maxBody {
					writeServiceError(w, domain.ValidationError("file_too_large", "uploaded file exceeds max size", nil))
					return
				}
				fileBytes = b
				in.Filename = part.FileName()
				in.DeclaredMime = part.Header.Get("Content-Type")
				hasFile = true
				continue
			}
			vb, _ := io.ReadAll(io.LimitReader(part, 1024))
			_ = part.Close()
			if part.FormName() == "expected_sha256" && in.ExpectedSHA256 == "" {
				in.ExpectedSHA256 = strings.TrimSpace(string(vb))
			}
		}
		if !hasFile {
			writeServiceError(w, domain.ValidationError("missing_file", "multipart file field is required", nil))
			return
		}
		in.Reader = bytes.NewReader(fileBytes)
	} else {
		in.DeclaredMime = r.Header.Get("Content-Type")
		in.Reader = r.Body
	}

	up, err := s.svc.CompleteEvidenceUpload(r.Context(), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, up)
}

func (s *Server) handleSelectPreferredAttachment(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	att, err := s.svc.SelectPreferredAttachment(r.Context(), actor, r.PathValue("case_id"), r.PathValue("attachment_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, att)
}

func (s *Server) handleDerivePreview(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.DerivedImageTransformInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	att, err := s.svc.CreateDerivedImagePreview(r.Context(), actor, r.PathValue("case_id"), r.PathValue("attachment_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, att)
}

func (s *Server) handleReadAttachment(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	att, f, err := s.svc.OpenAttachment(r.Context(), actor, r.PathValue("case_id"), r.PathValue("attachment_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	defer f.Close()

	forceDownload := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("download") == "true"
	storage.SetContentHeaders(w, att.MimeType, att.Name, forceDownload)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *Server) handlePrepareDownload(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	dl, err := s.svc.PrepareEvidenceDownload(r.Context(), actor, r.PathValue("case_id"), r.PathValue("attachment_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dl)
}

// handleDownloadEvidence serves verbatim attachment bytes authorized solely by a
// short-lived signed ?sig= token. Query parameters are never logged by requestLoggingMiddleware.
func (s *Server) handleDownloadEvidence(w http.ResponseWriter, r *http.Request) {
	sig := strings.TrimSpace(r.URL.Query().Get("sig"))
	att, f, err := s.svc.OpenEvidenceDownload(r.Context(), r.PathValue("download_id"), sig)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	defer f.Close()

	forceDownload := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("download") == "true"
	storage.SetContentHeaders(w, att.MimeType, att.Name, forceDownload)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("ETag", `"`+att.SHA256+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in struct {
		Comment string `json:"comment"`
	}
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "addComment:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.AddComment(r.Context(), actor, cid, in.Comment)
	})
}

func (s *Server) handleSaveDraft(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.RevisionActionInput
	if err := decodeJSONBody(r, &in, 2<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	c, err := s.svc.SaveDraft(r.Context(), actor, r.PathValue("case_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleMoveScope(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.MoveCaseScopeInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "moveCase:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.MoveCaseScope(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleSetProcessingMode(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in struct {
		ProcessingMode domain.ProcessingMode `json:"processing_mode"`
	}
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	c, err := s.svc.SetProcessingMode(r.Context(), actor, r.PathValue("case_id"), in.ProcessingMode)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleQueueAI(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.RevisionActionInput
	if err := decodeJSONBody(r, &in, 2<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "queueAI:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.QueueAI(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleNeedsInfo(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.RevisionActionInput
	if err := decodeJSONBody(r, &in, 2<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "needsInfo:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.NeedsInformation(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleSubmitProposal(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.SubmitProposalInput
	if err := decodeJSONBody(r, &in, 4<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "submitProposal:"+cid, in, http.StatusCreated, func() (any, error) {
		return s.svc.SubmitProposal(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.ApproveInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "approve:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.ApproveRevision(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.ArchiveOrRejectInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	cid := r.PathValue("case_id")
	runIdempotent(w, r, s.svc, actor, "archive:"+cid, in, http.StatusOK, func() (any, error) {
		return s.svc.ArchiveOrReject(r.Context(), actor, cid, in)
	})
}

func (s *Server) handleListAITasks(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	tasks, err := s.svc.ListAITasks(r.Context(), actor, records.ListAITasksFilter{
		View:    q.Get("view"),
		GroupID: q.Get("group_id"),
		Limit:   limit,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if tasks == nil {
		tasks = []records.AITaskView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": tasks})
}

func (s *Server) handleBatchReprocess(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.BatchReprocessInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	res, err := s.svc.BatchReprocessRecords(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateInfoRequest(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateInformationRequestInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	res, err := s.svc.CreateInformationRequest(r.Context(), actor, r.PathValue("case_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleResolveInfoRequest(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.ResolveInformationRequestInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	res, err := s.svc.ResolveInformationRequest(r.Context(), actor, r.PathValue("case_id"), r.PathValue("request_id"), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleClaimAITask(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.ClaimAITaskInput
	_ = decodeJSONBody(r, &in, 1<<20) // optional body
	tid := r.PathValue("task_id")
	runIdempotent(w, r, s.svc, actor, "claimAITask:"+tid, in, http.StatusOK, func() (any, error) {
		return s.svc.ClaimAITask(r.Context(), actor, tid, in)
	})
}

func (s *Server) handlePrepareRecordAI(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.ClaimAITaskInput
	_ = decodeJSONBody(r, &in, 1<<20) // optional body
	cid := r.PathValue("case_id")
	res, err := s.svc.PrepareRecordForAIProcessing(r.Context(), actor, cid, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	q := r.URL.Query()
	assets, err := s.svc.ListAssets(r.Context(), actor, records.ListAssetsFilter{
		View:           q.Get("view"),
		GroupID:        q.Get("group_id"),
		Query:          q.Get("q"),
		VendorID:       q.Get("vendor_id"),
		OwnerID:        q.Get("owner_id"),
		WarrantyActive: q.Get("warranty_active") == "true" || q.Get("warranty_active") == "1",
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": assets})
}

func (s *Server) handleCreateAsset(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.CreateAssetInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	runIdempotent(w, r, s.svc, actor, "createAsset", in, http.StatusCreated, func() (any, error) {
		return s.svc.CreateAsset(r.Context(), actor, in)
	})
}

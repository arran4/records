package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

// GuideProposalView renders a pending guide edit proposal with a diff preview.
type GuideProposalView struct {
	ID           string
	BaseVersion  int64
	ProposalKind string
	Diff         string
	Rationale    string
	AuthorName   string
	AuthorKind   string
	CreatedAt    string
}

// GuideVersionView renders one historical revision entry in the guide editor.
type GuideVersionView struct {
	Version    int64
	AuthorName string
	CreatedAt  string
}

// GuideEditorView drives the single reusable living processing guide editor partial (#124).
type GuideEditorView struct {
	Heading          string
	Description      string
	NoteID           string
	ContextKind      string
	TargetID         string
	Body             string
	CurrentVersion   int64
	LegacyCount      int
	UpdatedAt        string
	ReturnTo         string
	CSRFToken        string
	Templates        []records.GuideTemplate
	PendingProposals []GuideProposalView
	Versions         []GuideVersionView
}

func (h *appHandler) buildGuideEditorView(r *http.Request, actor *domain.Actor, sess *domain.Session, contextKind, targetID, heading, description, returnTo string) *GuideEditorView {
	doc, err := h.svc.GetScopeGuide(r.Context(), actor, contextKind, targetID)
	if err != nil || doc == nil {
		return nil
	}
	v := &GuideEditorView{
		Heading:        heading,
		Description:    description,
		NoteID:         doc.NoteID,
		ContextKind:    doc.ContextKind,
		TargetID:       doc.TargetID,
		Body:           doc.Body,
		CurrentVersion: doc.CurrentVersion,
		LegacyCount:    doc.LegacyCount,
		UpdatedAt:      records.FormatDisplayTimestamp(doc.UpdatedAt, actor.Timezone),
		ReturnTo:       returnTo,
		CSRFToken:      sess.CSRFToken,
		Templates:      records.GuideStarterTemplates(),
	}
	for _, p := range doc.Proposals {
		if p.Status != "pending" {
			continue
		}
		v.PendingProposals = append(v.PendingProposals, GuideProposalView{
			ID:           p.ID,
			BaseVersion:  p.BaseVersion,
			ProposalKind: p.ProposalKind,
			Diff:         p.Diff,
			Rationale:    p.Rationale,
			AuthorName:   p.AuthorName,
			AuthorKind:   string(p.AuthorKind),
			CreatedAt:    records.FormatDisplayTimestamp(p.CreatedAt, actor.Timezone),
		})
	}
	for _, ver := range doc.Versions {
		v.Versions = append(v.Versions, GuideVersionView{
			Version:    ver.Version,
			AuthorName: ver.AuthorName,
			CreatedAt:  records.FormatDisplayTimestamp(ver.CreatedAt, actor.Timezone),
		})
	}
	return v
}

func appendQueryParam(dest, key, val string) string {
	u, err := url.Parse(dest)
	if err != nil {
		return dest
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.String()
}

func (h *appHandler) handleGuideSavePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	ck := strings.TrimSpace(r.FormValue("context_kind"))
	tid := strings.TrimSpace(r.FormValue("target_id"))
	body := r.FormValue("body")
	dest := safeReturnPath(r.FormValue("return_to"), "/rules")
	var exp *int64
	if rawExp := strings.TrimSpace(r.FormValue("expected_version")); rawExp != "" {
		if v, err := strconv.ParseInt(rawExp, 10, 64); err == nil {
			exp = &v
		}
	}
	if _, err := h.svc.SaveScopeGuide(r.Context(), actor, records.SaveGuideInput{
		ContextKind:     ck,
		TargetID:        tid,
		Body:            body,
		ExpectedVersion: exp,
	}); err != nil {
		http.Redirect(w, r, appendQueryParam(dest, "error", err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryParam(dest, "notice", "Processing guide saved"), http.StatusSeeOther)
}

func (h *appHandler) handleGuideTemplatePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	ck := strings.TrimSpace(r.FormValue("context_kind"))
	tid := strings.TrimSpace(r.FormValue("target_id"))
	tplID := strings.TrimSpace(r.FormValue("template_id"))
	dest := safeReturnPath(r.FormValue("return_to"), "/rules")
	if _, err := h.svc.AppendGuideTemplate(r.Context(), actor, ck, tid, tplID); err != nil {
		http.Redirect(w, r, appendQueryParam(dest, "error", err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryParam(dest, "notice", "Starter template appended to guide"), http.StatusSeeOther)
}

func (h *appHandler) handleGuideRestorePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	noteID := r.PathValue("id")
	dest := safeReturnPath(r.FormValue("return_to"), "/rules")
	ver, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("version")), 10, 64)
	if err != nil || ver < 1 {
		http.Redirect(w, r, appendQueryParam(dest, "error", "invalid guide version"), http.StatusSeeOther)
		return
	}
	var exp *int64
	if rawExp := strings.TrimSpace(r.FormValue("expected_version")); rawExp != "" {
		if v, err := strconv.ParseInt(rawExp, 10, 64); err == nil {
			exp = &v
		}
	}
	if _, err := h.svc.RestoreGuideVersion(r.Context(), actor, noteID, ver, exp); err != nil {
		http.Redirect(w, r, appendQueryParam(dest, "error", err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryParam(dest, "notice", "Restored historical version as a new revision"), http.StatusSeeOther)
}

func (h *appHandler) handleGuideProposalAcceptPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	dest := safeReturnPath(r.FormValue("return_to"), "/rules")
	if _, err := h.svc.AcceptGuideProposal(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, appendQueryParam(dest, "error", err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryParam(dest, "notice", "Guide proposal accepted"), http.StatusSeeOther)
}

func (h *appHandler) handleGuideProposalRejectPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	dest := safeReturnPath(r.FormValue("return_to"), "/rules")
	if err := h.svc.RejectGuideProposal(r.Context(), actor, r.PathValue("id")); err != nil {
		http.Redirect(w, r, appendQueryParam(dest, "error", err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryParam(dest, "notice", "Guide proposal rejected"), http.StatusSeeOther)
}

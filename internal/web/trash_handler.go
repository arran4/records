package web

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/money"
)

func (h *appHandler) handleTrashGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	res, err := h.svc.ListCases(r.Context(), actor, records.ListCasesFilter{
		View:          "all",
		DismissedOnly: true,
		Limit:         100,
	})
	if err != nil {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(err), err))
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Trash unavailable", err.Error())
		return
	}
	rows := make([]TrashRowView, 0, len(res.Items))
	for _, c := range res.Items {
		title := strings.TrimSpace(c.Facts.Title)
		if title == "" {
			title = strings.TrimSpace(c.Facts.VendorName)
		}
		if title == "" {
			title = strings.TrimSpace(c.CaptureNote)
		}
		if title == "" {
			title = c.ID
		}
		amt := "—"
		if c.Facts.TotalMinor != nil {
			cur := c.Facts.Currency
			if cur == "" {
				cur = "AUD"
			}
			amt = cur + " " + money.FormatMinor(*c.Facts.TotalMinor, cur)
		}
		dAt := c.DismissedAt
		if len(dAt) >= 19 {
			dAt = strings.Replace(dAt[:19], "T", " ", 1)
		}
		rows = append(rows, TrashRowView{
			ID:               c.ID,
			URL:              "/records/" + url.PathEscape(c.ID),
			Title:            title,
			Subtitle:         string(c.Facts.DocumentKind),
			ScopeDisplayName: c.ScopeDisplayName,
			DismissedAt:      dAt,
			DismissReason:    c.DismissReason,
			AmountDisplay:    amt,
		})
	}
	data := h.basePageData(r, actor, sess, "Trash", "trash", res.Counts.AllActive)
	data.Trash = &TrashView{
		Notice: r.URL.Query().Get("notice"),
		Error:  r.URL.Query().Get("error"),
		Rows:   rows,
	}
	h.render(w, r, http.StatusOK, "trash", data)
}

func (h *appHandler) handleRecordDismissPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	if err := parseFormAny(r); err != nil {
		setWebErrorCategory(w, "bad_request")
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		setWebErrorCategory(w, "csrf_invalid")
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	if _, err := h.svc.DismissRecord(r.Context(), actor, rid, records.DismissRecordInput{
		Reason:         strings.TrimSpace(r.FormValue("reason")),
		BaseRevisionID: strings.TrimSpace(r.FormValue("base_revision_id")),
	}); err != nil {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(err), err))
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Unable to dismiss record", err.Error())
		return
	}
	ret := safeReturnPath(r.FormValue("return_to"), "/inbox")
	sep := "?"
	if strings.Contains(ret, "?") {
		sep = "&"
	}
	http.Redirect(w, r, ret+sep+"notice="+url.QueryEscape("Moved to Trash. Attachments, revisions, and ledger entries are kept intact.")+"&undo="+url.QueryEscape(rid), http.StatusSeeOther)
}

func (h *appHandler) handleRecordRestorePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	if err := parseFormAny(r); err != nil {
		setWebErrorCategory(w, "bad_request")
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		setWebErrorCategory(w, "csrf_invalid")
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	if _, err := h.svc.RestoreRecord(r.Context(), actor, rid, records.RestoreRecordInput{
		BaseRevisionID: strings.TrimSpace(r.FormValue("base_revision_id")),
	}); err != nil {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(err), err))
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Unable to restore record", err.Error())
		return
	}
	ret := safeReturnPath(r.FormValue("return_to"), "/trash")
	sep := "?"
	if strings.Contains(ret, "?") {
		sep = "&"
	}
	http.Redirect(w, r, ret+sep+"notice="+url.QueryEscape("Record restored from Trash."), http.StatusSeeOther)
}

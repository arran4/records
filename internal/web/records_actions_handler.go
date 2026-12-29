package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func (h *appHandler) handleRecordNewGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	data := h.basePageData(r, actor, sess, "Capture record", "inbox", 0)
	selectedScope := "uncategorized:"
	if gid := strings.TrimSpace(r.URL.Query().Get("group")); gid != "" {
		selectedScope = "group:" + gid
	}
	data.RecordNew = &RecordNewView{
		Groups:         data.Groups,
		SelectedScope:  selectedScope,
		ProcessingMode: string(domain.ModeNormal),
	}
	h.render(w, r, http.StatusOK, "record_new", data)
}

func (h *appHandler) handleRecordNewPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	maxMem := h.cfg.MaxUploadBytes
	if maxMem <= 0 {
		maxMem = 50 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMem+(4<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		h.renderNewRecordError(w, r, actor, sess, "uncategorized:", string(domain.ModeNormal), "", false, "Invalid upload form: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}

	scopeVal := strings.TrimSpace(r.FormValue("scope"))
	scope, err := parseScopeValue(scopeVal)
	if err != nil {
		h.renderNewRecordError(w, r, actor, sess, scopeVal, r.FormValue("processing_mode"), r.FormValue("capture_note"), r.FormValue("separate_cases") == "true", err.Error(), http.StatusBadRequest)
		return
	}
	mode := strings.TrimSpace(r.FormValue("processing_mode"))
	if mode == "" {
		mode = string(domain.ModeNormal)
	}
	note := strings.TrimSpace(r.FormValue("capture_note"))
	separate := r.FormValue("separate_cases") == "true"

	var files []records.CaptureFileInput
	var openClosers []io.Closer
	defer func() {
		for _, cl := range openClosers {
			_ = cl.Close()
		}
	}()
	if r.MultipartForm != nil {
		for _, fh := range r.MultipartForm.File["files"] {
			f, err := fh.Open()
			if err != nil {
				h.renderNewRecordError(w, r, actor, sess, scopeVal, mode, note, separate, "Failed to read uploaded file: "+err.Error(), http.StatusBadRequest)
				return
			}
			openClosers = append(openClosers, f)
			files = append(files, records.CaptureFileInput{
				Filename:     fh.Filename,
				DeclaredMime: fh.Header.Get("Content-Type"),
				Reader:       f,
				Role:         storage.RoleOriginal,
				Source:       "web",
			})
		}
	}

	if len(files) == 0 && note == "" {
		h.renderNewRecordError(w, r, actor, sess, scopeVal, mode, note, separate, "Attach at least one file or enter a capture note.", http.StatusBadRequest)
		return
	}

	groups, gErr := parseCaptureFileGroups(r.FormValue("file_groups_json"), len(files), separate)
	if gErr != nil {
		h.renderNewRecordError(w, r, actor, sess, scopeVal, mode, note, separate, gErr.Error(), http.StatusBadRequest)
		return
	}

	if len(groups) <= 1 {
		ordered := files
		if len(groups) == 1 && len(groups[0]) > 0 {
			ordered = make([]records.CaptureFileInput, 0, len(groups[0]))
			for _, idx := range groups[0] {
				ordered = append(ordered, files[idx])
			}
		}
		created, err := h.svc.CaptureCases(r.Context(), actor, records.CaptureCaseInput{
			Scope:          scope,
			ProcessingMode: domain.ProcessingMode(mode),
			CaptureNote:    note,
			SeparateCases:  false,
			Files:          ordered,
		})
		if err != nil {
			status := httpStatusForError(err)
			h.renderNewRecordError(w, r, actor, sess, scopeVal, mode, note, separate, err.Error(), status)
			return
		}
		if len(created) == 1 {
			http.Redirect(w, r, "/records/"+url.PathEscape(created[0].ID)+"?notice="+url.QueryEscape("Captured successfully"), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/inbox", http.StatusSeeOther)
		return
	}

	var allCreated []domain.Case
	for _, idxs := range groups {
		groupFiles := make([]records.CaptureFileInput, 0, len(idxs))
		for _, idx := range idxs {
			groupFiles = append(groupFiles, files[idx])
		}
		created, err := h.svc.CaptureCases(r.Context(), actor, records.CaptureCaseInput{
			Scope:          scope,
			ProcessingMode: domain.ProcessingMode(mode),
			CaptureNote:    note,
			SeparateCases:  false,
			Files:          groupFiles,
		})
		if err != nil {
			status := httpStatusForError(err)
			h.renderNewRecordError(w, r, actor, sess, scopeVal, mode, note, separate, err.Error(), status)
			return
		}
		allCreated = append(allCreated, created...)
	}
	notice := fmt.Sprintf("Captured %d record(s) from %d file(s)", len(allCreated), len(files))
	http.Redirect(w, r, "/inbox?notice="+url.QueryEscape(notice), http.StatusSeeOther)
}

// parseCaptureFileGroups validates a JSON array of file-index groups (e.g. [[0,2],[1]])
// for multi-file capture cards (#129). When empty, falls back to separate_cases semantics.
func parseCaptureFileGroups(rawJSON string, fileCount int, separate bool) ([][]int, error) {
	if fileCount == 0 {
		return nil, nil
	}
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" {
		if separate {
			out := make([][]int, fileCount)
			for i := 0; i < fileCount; i++ {
				out[i] = []int{i}
			}
			return out, nil
		}
		all := make([]int, fileCount)
		for i := 0; i < fileCount; i++ {
			all[i] = i
		}
		return [][]int{all}, nil
	}
	var parsed [][]int
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil, domain.ValidationError("invalid_file_groups", "Invalid file grouping data.", nil)
	}
	if len(parsed) == 0 {
		return nil, domain.ValidationError("invalid_file_groups", "File grouping cannot be empty.", nil)
	}
	seen := make([]bool, fileCount)
	out := make([][]int, 0, len(parsed))
	for _, g := range parsed {
		if len(g) == 0 {
			continue
		}
		row := make([]int, 0, len(g))
		for _, idx := range g {
			if idx < 0 || idx >= fileCount {
				return nil, domain.ValidationError("invalid_file_groups", fmt.Sprintf("File index %d is out of range.", idx), nil)
			}
			if seen[idx] {
				return nil, domain.ValidationError("invalid_file_groups", fmt.Sprintf("Duplicate file index %d in grouping.", idx), nil)
			}
			seen[idx] = true
			row = append(row, idx)
		}
		if len(row) > 0 {
			out = append(out, row)
		}
	}
	var omitted []int
	for i, ok := range seen {
		if !ok {
			omitted = append(omitted, i)
		}
	}
	if len(omitted) > 0 {
		out = append(out, omitted)
	}
	if len(out) == 0 {
		return nil, domain.ValidationError("invalid_file_groups", "File grouping must assign at least one file.", nil)
	}
	return out, nil
}

func (h *appHandler) renderNewRecordError(w http.ResponseWriter, r *http.Request, actor *domain.Actor, sess *domain.Session, scopeVal, mode, note string, separate bool, errMsg string, status int) {
	data := h.basePageData(r, actor, sess, "Capture record", "inbox", 0)
	data.RecordNew = &RecordNewView{
		Groups:         data.Groups,
		SelectedScope:  scopeVal,
		ProcessingMode: mode,
		CaptureNote:    note,
		SeparateCases:  separate,
		Error:          errMsg,
	}
	h.render(w, r, status, "record_new", data)
}

func (h *appHandler) redirectAfterMutation(w http.ResponseWriter, r *http.Request, actor *domain.Actor, sess *domain.Session, rid, notice string) {
	if isFragmentRequest(r) {
		c, err := h.svc.GetCase(r.Context(), actor, rid)
		if err == nil {
			h.renderRecordDetail(w, r, actor, sess, c, c.Facts, 0, false, notice, "", "", http.StatusOK)
			return
		}
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape(notice), http.StatusSeeOther)
}

func (h *appHandler) handleRecordAttachPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	maxMem := h.cfg.MaxUploadBytes
	if maxMem <= 0 {
		maxMem = 50 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMem+(4<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(r.PathValue("id"))+"?error="+url.QueryEscape("Invalid upload form"), http.StatusSeeOther)
		return
	}
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	file, fh, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape("Please select a file to attach."), http.StatusSeeOther)
		return
	}
	defer file.Close()
	supersedesID := strings.TrimSpace(r.FormValue("supersedes_attachment_id"))
	if _, err := h.svc.AttachFile(r.Context(), actor, records.AttachFileInput{
		CaseID:                 rid,
		BaseRevisionID:         strings.TrimSpace(r.FormValue("base_revision_id")),
		Role:                   storage.RoleOriginal,
		SupersedesAttachmentID: supersedesID,
		Filename:               fh.Filename,
		DeclaredMime:           fh.Header.Get("Content-Type"),
		Source:                 "web",
		Reader:                 file,
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := "Original file attached"
	if supersedesID != "" {
		msg = "Improved photo retake stored (prior original preserved)"
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *appHandler) handleRecordPreferredAttachmentPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	attID := r.PathValue("att_id")
	if _, err := h.svc.SelectPreferredAttachment(r.Context(), actor, rid, attID); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Preferred original updated"), http.StatusSeeOther)
}

func (h *appHandler) handleRecordRotateAttachmentPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	attID := r.PathValue("att_id")
	deg, _ := strconv.Atoi(r.FormValue("rotate_deg"))
	if deg == 0 {
		deg = 90
	}
	if _, err := h.svc.CreateDerivedImagePreview(r.Context(), actor, rid, attID, records.DerivedImageTransformInput{
		RotateDeg: deg,
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Derived rotated preview created (original unchanged)"), http.StatusSeeOther)
}

func (h *appHandler) handleRecordScopePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	scope, err := parseScopeValue(r.FormValue("scope"))
	if err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := h.svc.MoveCaseScope(r.Context(), actor, rid, records.MoveCaseScopeInput{
		BaseRevisionID: strings.TrimSpace(r.FormValue("base_revision_id")),
		Scope:          scope,
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Moved record scope"), http.StatusSeeOther)
}

func (h *appHandler) handleRecordModePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	mode := domain.ProcessingMode(strings.TrimSpace(r.FormValue("processing_mode")))
	if _, err := h.svc.SetProcessingMode(r.Context(), actor, rid, mode); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Processing mode updated"), http.StatusSeeOther)
}

func (h *appHandler) handleRecordCommentPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	isQuestion := r.FormValue("is_question") == "true" || r.FormValue("is_question") == "on"
	blocking := r.FormValue("blocking") == "true" || r.FormValue("blocking") == "on"
	requeueAI := r.FormValue("requeue_ai") == "true" || r.FormValue("requeue_ai") == "on"
	if _, err := h.svc.AddTimelineComment(r.Context(), actor, rid, records.AddTimelineCommentInput{
		Comment:        r.FormValue("comment"),
		IsQuestion:     isQuestion,
		Blocking:       blocking,
		RequeueAI:      requeueAI,
		BaseRevisionID: strings.TrimSpace(r.FormValue("base_revision_id")),
	}); err != nil {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(err), err))
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	notice := "Comment added"
	if isQuestion && requeueAI {
		notice = "Question added and requeued for AI evaluation"
	} else if isQuestion {
		notice = "Question added"
	} else if requeueAI {
		notice = "Comment added and requeued for AI evaluation"
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape(notice), http.StatusSeeOther)
}

func buildInfoRequestViews(reqs []domain.InformationRequest) []InfoRequestView {
	out := make([]InfoRequestView, 0, len(reqs))
	for _, ir := range reqs {
		ts := ir.CreatedAt
		if len(ts) >= 19 {
			ts = strings.Replace(ts[:19], "T", " ", 1)
		}
		out = append(out, InfoRequestView{
			ID:             ir.ID,
			Question:       ir.Question,
			AuthorName:     ir.AuthorName,
			AuthorKind:     ir.AuthorKind,
			Blocking:       ir.Blocking,
			Status:         ir.Status,
			ResolutionNote: ir.ResolutionNote,
			ResolvedByName: ir.ResolvedByName,
			CreatedAt:      ts,
			IsOpen:         ir.Status == "open",
		})
	}
	return out
}

func (h *appHandler) handleRecordInfoRequestPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	if _, err := h.svc.CreateInformationRequest(r.Context(), actor, rid, records.CreateInformationRequestInput{
		Question: r.FormValue("question"),
		Blocking: r.FormValue("blocking") == "true" || r.FormValue("blocking") == "on",
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Information request added"), http.StatusSeeOther)
}

func (h *appHandler) handleRecordInfoResolvePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	reqID := r.PathValue("req_id")
	resolve := r.FormValue("action") != "reopen"
	if _, err := h.svc.ResolveInformationRequest(r.Context(), actor, rid, reqID, records.ResolveInformationRequestInput{
		Resolve:        resolve,
		ResolutionNote: r.FormValue("resolution_note"),
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := "Information request resolved"
	if !resolve {
		msg = "Information request reopened"
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *appHandler) handleRecordArchivePost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	_ = r.ParseForm()
	if !constantTimeEqual(sess.CSRFToken, r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	rid := r.PathValue("id")
	action := strings.TrimSpace(r.FormValue("action"))
	if action == "" {
		action = "archive"
	}
	if _, err := h.svc.ArchiveOrReject(r.Context(), actor, rid, records.ArchiveOrRejectInput{
		BaseRevisionID: strings.TrimSpace(r.FormValue("base_revision_id")),
		Action:         action,
	}); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := "Record archived"
	if action == "reject_proposal" {
		msg = "Pending proposal rejected"
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape(msg), http.StatusSeeOther)
}

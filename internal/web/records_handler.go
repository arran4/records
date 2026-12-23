package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
	"github.com/arran4/records/internal/storage"
)

func parseFormAny(r *http.Request) error {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		return r.ParseMultipartForm(4 << 20)
	}
	return r.ParseForm()
}

func parseScopeValue(raw string) (domain.Scope, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "uncategorized:" || s == "uncategorized" {
		return domain.Scope{Kind: domain.ScopeUncategorized}, nil
	}
	if strings.HasPrefix(s, "group:") {
		gid := strings.TrimSpace(strings.TrimPrefix(s, "group:"))
		if gid == "" {
			return domain.Scope{}, domain.ValidationError("missing_group_id", "group_id is required when filing in a group", nil)
		}
		return domain.Scope{Kind: domain.ScopeGroup, GroupID: gid}, nil
	}
	return domain.Scope{}, domain.ValidationError("invalid_scope", fmt.Sprintf("invalid scope %q", raw), nil)
}

func parsePartyKey(key string) domain.PartyRef {
	kind, pid, ok := strings.Cut(strings.TrimSpace(key), ":")
	if !ok {
		return domain.PartyRef{Kind: domain.PartyKind(strings.TrimSpace(key))}
	}
	return domain.PartyRef{Kind: domain.PartyKind(kind), ID: strings.TrimSpace(pid)}
}

func toProvenanceView(p *domain.Provenance) *ProvenanceView {
	if p == nil {
		return nil
	}
	ts := p.ObservedAt
	if len(ts) >= 19 {
		ts = strings.Replace(ts[:19], "T", " ", 1)
	}
	return &ProvenanceView{
		Channel:           p.Channel,
		ActorName:         p.ActorName,
		ActorKind:         p.ActorKind,
		ClientName:        p.ClientName,
		ObservedAt:        ts,
		SelfReportedModel: p.SelfReportedModel,
	}
}

func formatPartyKey(ref domain.PartyRef) string {
	return string(ref.Kind) + ":" + ref.ID
}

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

	created, err := h.svc.CaptureCases(r.Context(), actor, records.CaptureCaseInput{
		Scope:          scope,
		ProcessingMode: domain.ProcessingMode(mode),
		CaptureNote:    note,
		SeparateCases:  separate,
		Files:          files,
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

func httpStatusForError(err error) int {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, domain.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, domain.ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, domain.ErrValidation):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func (h *appHandler) handleRecordDetail(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	rid := r.PathValue("id")
	c, err := h.svc.GetCase(r.Context(), actor, rid)
	if err != nil {
		status := httpStatusForError(err)
		heading := "Record unavailable"
		if status == http.StatusNotFound {
			heading = "Record not found"
		} else if status == http.StatusForbidden {
			heading = "Access denied"
		}
		h.renderError(w, r, actor, sess, status, heading, err.Error())
		return
	}
	fileIdx, _ := strconv.Atoi(r.URL.Query().Get("file"))
	attachMode := r.URL.Query().Get("attach") == "1" || strings.HasSuffix(r.URL.Path, "/evidence")
	notice := strings.TrimSpace(r.URL.Query().Get("notice"))
	errMsg := strings.TrimSpace(r.URL.Query().Get("error"))
	h.renderRecordDetail(w, r, actor, sess, c, c.Facts, fileIdx, attachMode, notice, errMsg, "", http.StatusOK)
}

type recordDetailFeedback struct {
	notice               string
	errMsg               string
	splitNotice          string
	splitWarning         string
	splitError           string
	dormantOverallAllocs string
	conflictNotice       string
}

func (h *appHandler) renderRecordDetail(
	w http.ResponseWriter, r *http.Request,
	actor *domain.Actor, sess *domain.Session,
	c *domain.Case, facts domain.RecordFacts,
	fileIdx int, attachMode bool,
	notice, errMsg, conflictNotice string,
	status int,
) {
	h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, fileIdx, attachMode, recordDetailFeedback{
		notice:         notice,
		errMsg:         errMsg,
		conflictNotice: conflictNotice,
	}, status)
}

func (h *appHandler) renderRecordDetailWithFeedback(
	w http.ResponseWriter, r *http.Request,
	actor *domain.Actor, sess *domain.Session,
	c *domain.Case, facts domain.RecordFacts,
	fileIdx int, attachMode bool,
	fb recordDetailFeedback,
	status int,
) {
	notice, errMsg, conflictNotice := fb.notice, fb.errMsg, fb.conflictNotice
	ctxPayload, _ := h.svc.GetContext(r.Context(), actor, "", c.ID)
	hist, _ := h.svc.GetCaseHistory(r.Context(), actor, c.ID)
	revs, _ := h.svc.ListCaseRevisions(r.Context(), actor, c.ID)

	cur := strings.ToUpper(strings.TrimSpace(facts.Currency))
	if cur == "" {
		cur = "AUD"
	}
	valReport := records.ValidateAndNormalizeFacts(&facts, c.Scope)

	// Build party options and group shorthand options across all accessible groups and contacts.
	var partyOpts []PartyOptionView
	seenParty := map[string]bool{}
	addParty := func(kind domain.PartyKind, pid, label string) {
		k := string(kind) + ":" + pid
		if seenParty[k] {
			return
		}
		seenParty[k] = true
		partyOpts = append(partyOpts, PartyOptionView{Key: k, Kind: string(kind), ID: pid, Label: label})
	}
	addParty(domain.PartyMember, actor.AccountID, actor.DisplayName+" (You)")
	partyLabels := map[string]string{
		string(domain.PartyMember) + ":" + actor.AccountID: actor.DisplayName + " (You)",
	}
	var splitGroups []SplitGroupOption
	var vendors []string
	var groupNavs []GroupNavRow
	if ctxPayload != nil {
		groupNavs = buildGroupNavRows(ctxPayload.Groups)
		for _, g := range ctxPayload.Groups {
			splitGroups = append(splitGroups, SplitGroupOption{
				ID:          g.ID,
				DisplayName: g.DisplayName,
				MemberCount: len(g.Members),
			})
			for _, m := range g.Members {
				lbl := m.DisplayName
				if m.AccountID == actor.AccountID {
					lbl = m.DisplayName + " (You)"
				}
				addParty(m.PartyKind, m.PartyID, lbl)
				partyLabels[string(m.PartyKind)+":"+m.PartyID] = lbl
			}
			addParty(domain.PartyGroup, g.ID, g.DisplayName+" (Group)")
			partyLabels[string(domain.PartyGroup)+":"+g.ID] = g.DisplayName + " (Group)"
		}
		for _, ct := range ctxPayload.Contacts {
			addParty(domain.PartyContact, ct.ID, ct.DisplayName+" (Contact)")
			partyLabels[string(domain.PartyContact)+":"+ct.ID] = ct.DisplayName + " (Contact)"
		}
		for _, v := range ctxPayload.Vendors {
			vendors = append(vendors, v.CanonicalName)
		}
	}
	var unresolvedProposed []string
	for _, pc := range facts.ProposedContacts {
		if pc.ResolvedContactID == "" && pc.TempID != "" && pc.DisplayName != "" {
			lbl := pc.DisplayName + " (Proposed contact)"
			addParty(domain.PartyContact, pc.TempID, lbl)
			partyLabels[string(domain.PartyContact)+":"+pc.TempID] = lbl
			unresolvedProposed = append(unresolvedProposed, pc.DisplayName)
		}
	}
	addParty(domain.PartyUnknown, "", "Unknown")

	// Attachments and inline preview. Default to the preferred original when ?file= is omitted.
	atts := make([]AttachmentView, 0, len(c.Attachments))
	if r.URL.Query().Get("file") == "" && len(c.Attachments) > 0 {
		for i, a := range c.Attachments {
			if a.Role == string(storage.RoleOriginal) && a.IsPreferred {
				fileIdx = i
				break
			}
		}
	}
	if fileIdx < 0 || fileIdx >= len(c.Attachments) {
		fileIdx = 0
	}
	var activeAtt *AttachmentView
	var textPreview string
	for i, a := range c.Attachments {
		isImg := strings.HasPrefix(a.MimeType, "image/")
		isDecodable := a.MimeType == "image/jpeg" || a.MimeType == "image/png"
		isPDF := a.MimeType == "application/pdf"
		isTxt := strings.HasPrefix(a.MimeType, "text/") || a.MimeType == "message/rfc822" || a.MimeType == "application/json"
		av := AttachmentView{
			Index:                  i,
			ID:                     a.ID,
			Name:                   a.Name,
			Role:                   a.Role,
			EvidenceGroupID:        a.EvidenceGroupID,
			SupersedesAttachmentID: a.SupersedesAttachmentID,
			IsPreferred:            a.IsPreferred,
			IsOriginal:             a.Role == string(storage.RoleOriginal),
			HasTransform:           len(a.Transform) > 0,
			MimeType:               a.MimeType,
			SizeBytes:              a.SizeBytes,
			SHA256:                 a.SHA256,
			ContentURL:             fmt.Sprintf("/api/v1/cases/%s/attachments/%s/content", url.PathEscape(c.ID), url.PathEscape(a.ID)),
			PreviewURL:             fmt.Sprintf("/records/%s?file=%d", url.PathEscape(c.ID), i),
			Active:                 i == fileIdx,
			IsImage:                isImg,
			IsPDF:                  isPDF,
			IsText:                 isTxt,
			IsDecodableImage:       isDecodable,
		}
		atts = append(atts, av)
		if i == fileIdx {
			cp := av
			activeAtt = &cp
			if isTxt {
				if _, f, err := h.svc.OpenAttachment(r.Context(), actor, c.ID, a.ID); err == nil {
					b, _ := io.ReadAll(io.LimitReader(f, 64<<10))
					_ = f.Close()
					textPreview = string(b)
				}
			}
		}
	}

	// Lines, funding, whole-expense allocations.
	lineViews := make([]LineItemView, 0, len(facts.Lines))
	for i, ln := range facts.Lines {
		totIn := ""
		if ln.LineTotalMinor != nil {
			totIn = money.FormatMinor(*ln.LineTotalMinor, cur)
		}
		var allocParts []string
		for _, a := range ln.Allocations {
			lbl := partyLabels[string(a.Participant.Kind)+":"+a.Participant.ID]
			if lbl == "" {
				lbl = a.Participant.ID
			}
			switch a.Method {
			case "percent":
				allocParts = append(allocParts, lbl+" "+a.Value+"%")
			case "amount":
				allocParts = append(allocParts, lbl+" "+cur+" "+a.Value)
			default:
				allocParts = append(allocParts, lbl+" ("+a.Value+" share)")
			}
		}
		allocSummary := ""
		if len(allocParts) > 0 {
			allocSummary = "Per-item split: " + strings.Join(allocParts, ", ") + " (preserved on save)"
		}
		var metaParts []string
		if ln.SKU != "" {
			metaParts = append(metaParts, "SKU "+ln.SKU)
		}
		if ln.Unit != "" {
			metaParts = append(metaParts, "unit "+ln.Unit)
		}
		if ln.UnitPriceMinor != nil {
			metaParts = append(metaParts, "unit price "+cur+" "+money.FormatMinor(*ln.UnitPriceMinor, cur))
		}
		if ln.TaxMinor != nil {
			metaParts = append(metaParts, "tax "+cur+" "+money.FormatMinor(*ln.TaxMinor, cur))
		}
		if ln.DiscountMinor != nil {
			metaParts = append(metaParts, "discount "+cur+" "+money.FormatMinor(*ln.DiscountMinor, cur))
		}
		if len(ln.Attributes) > 0 {
			metaParts = append(metaParts, fmt.Sprintf("%d attr(s)", len(ln.Attributes)))
		}
		var lineAllocViews []AllocationRowView
		matrixVals := map[string]string{}
		for _, a := range ln.Allocations {
			pk := formatPartyKey(a.Participant)
			lbl := partyLabels[pk]
			if lbl == "" {
				lbl = a.Participant.ID
			}
			resDisp := ""
			if a.ResolvedMinor != nil {
				resDisp = cur + " " + money.FormatMinor(*a.ResolvedMinor, cur)
			}
			lineAllocViews = append(lineAllocViews, AllocationRowView{
				PartyKey:        pk,
				Label:           lbl,
				Method:          a.Method,
				Value:           a.Value,
				ResolvedDisplay: resDisp,
			})
			matrixVals[pk] = a.Value
		}
		lineViews = append(lineViews, LineItemView{
			Index:               i,
			ID:                  ln.ID,
			Kind:                ln.Kind,
			Desc:                ln.Description,
			ObservedDescription: ln.ObservedDescription,
			NormalizedName:      ln.NormalizedName,
			Qty:                 ln.Quantity,
			TotalInput:          totIn,
			AllocationSummary:   allocSummary,
			MetaSummary:         strings.Join(metaParts, " · "),
			IsFee:               ln.Kind == "fee" || ln.Kind == "delivery",
			FeePolicy:           ln.FeePolicy,
			LineAllocations:     lineAllocViews,
			MatrixValues:        matrixVals,
		})
	}
	hasPerItemAllocs := false
	for _, lv := range lineViews {
		if len(lv.LineAllocations) > 0 {
			hasPerItemAllocs = true
			break
		}
	}
	activeSplitSet := map[string]bool{}
	var activeSplitParticipants []PartyOptionView
	addActivePart := func(ref domain.PartyRef) {
		pk := formatPartyKey(ref)
		if pk == "" || activeSplitSet[pk] || ref.Kind == domain.PartyUnknown {
			return
		}
		activeSplitSet[pk] = true
		lbl := partyLabels[pk]
		if lbl == "" {
			lbl = ref.ID
		}
		activeSplitParticipants = append(activeSplitParticipants, PartyOptionView{Key: pk, Kind: string(ref.Kind), ID: ref.ID, Label: lbl})
	}
	for _, a := range facts.Allocations {
		addActivePart(a.Participant)
	}
	for _, ln := range facts.Lines {
		for _, a := range ln.Allocations {
			addActivePart(a.Participant)
		}
	}
	splitMode := strings.ToLower(strings.TrimSpace(facts.SplitMode))
	switch splitMode {
	case "none", "overall", "per_item":
	default:
		splitMode = "none"
		if facts.SplitEnabled || len(facts.Allocations) > 0 || hasPerItemAllocs {
			if hasPerItemAllocs {
				splitMode = "per_item"
			} else {
				splitMode = "overall"
			}
		}
	}
	dormantOverallJSON := fb.dormantOverallAllocs
	if dormantOverallJSON == "" && r != nil {
		dormantOverallJSON = strings.TrimSpace(r.FormValue("dormant_overall_allocs"))
	}
	var splitPreviewRows []AllocationRowView
	splitPreviewHasSummary := false
	splitPreviewFunded := ""
	splitPreviewAllocated := ""
	splitPreviewDiff := ""
	if splitMode != "none" && (len(valReport.AllocationByParty) > 0 || len(valReport.ContributionByParty) > 0) {
		splitPreviewHasSummary = true
		splitPreviewFunded = cur + " " + money.FormatMinor(valReport.FundingSumMinor, cur)
		splitPreviewAllocated = cur + " " + money.FormatMinor(valReport.AllocatedSumMinor, cur)
		if facts.TotalMinor != nil {
			splitPreviewDiff = cur + " " + money.FormatMinor(*facts.TotalMinor-valReport.AllocatedSumMinor, cur)
		}
		pkeys := make([]string, 0, len(valReport.AllocationByParty))
		for pk := range valReport.AllocationByParty {
			pkeys = append(pkeys, pk)
		}
		sort.Strings(pkeys)
		for _, pk := range pkeys {
			lbl := partyLabels[pk]
			if lbl == "" {
				lbl = pk
			}
			splitPreviewRows = append(splitPreviewRows, AllocationRowView{
				PartyKey:        pk,
				Label:           lbl,
				ResolvedDisplay: cur + " " + money.FormatMinor(valReport.AllocationByParty[pk], cur),
			})
		}
	}
	fundingViews := make([]FundingRowView, 0, len(facts.Funding))
	var fundingSum int64
	for i, fn := range facts.Funding {
		amtIn := ""
		if fn.AmountMinor != nil {
			amtIn = money.FormatMinor(*fn.AmountMinor, cur)
			fundingSum += *fn.AmountMinor
		}
		prov := fn.Provenance
		if prov == "" {
			prov = "explicit"
		}
		fundingViews = append(fundingViews, FundingRowView{
			Index:       i,
			PartyKey:    formatPartyKey(fn.Payer),
			AmountInput: amtIn,
			Provenance:  prov,
		})
	}
	allocViews := make([]AllocationRowView, 0, len(facts.Allocations))
	for _, a := range facts.Allocations {
		pk := formatPartyKey(a.Participant)
		lbl := partyLabels[pk]
		if lbl == "" {
			lbl = a.Participant.Label
		}
		if lbl == "" {
			lbl = pk
		}
		resolvedDisp := "—"
		if a.ResolvedMinor != nil {
			resolvedDisp = cur + " " + money.FormatMinor(*a.ResolvedMinor, cur)
		}
		allocViews = append(allocViews, AllocationRowView{
			PartyKey:        pk,
			Label:           lbl,
			Method:          a.Method,
			Value:           a.Value,
			ResolvedDisplay: resolvedDisp,
		})
	}

	totalInput := ""
	fundingDiffDisp := ""
	if facts.TotalMinor != nil {
		diff := *facts.TotalMinor - fundingSum
		fundingDiffDisp = cur + " " + money.FormatMinor(diff, cur)
	}
	totalDisp := ""
	if facts.TotalMinor != nil {
		totalInput = money.FormatMinor(*facts.TotalMinor, cur)
		totalDisp = cur + " " + totalInput
	}

	// Suggested scope label.
	var sugLabel, sugKind, sugGID string
	if c.SuggestedScope != nil {
		sugKind = string(c.SuggestedScope.Kind)
		sugGID = c.SuggestedScope.GroupID
		sugLabel = "Uncategorized"
		if c.SuggestedScope.Kind == domain.ScopeGroup {
			sugLabel = sugGID
			for _, g := range groupNavs {
				if g.ID == sugGID {
					sugLabel = g.DisplayName
					break
				}
			}
		}
	}

	// Validation summary.
	var discViews, warnViews []DiscrepancyView
	for _, d := range valReport.Discrepancies {
		discViews = append(discViews, DiscrepancyView{Code: d.Code, Message: d.Message, Expected: d.Expected, Observed: d.Observed})
	}
	for _, wv := range valReport.Warnings {
		warnViews = append(warnViews, DiscrepancyView{Code: wv.Code, Message: wv.Message})
	}
	valView := ValidationView{
		Clean:               len(valReport.BlockingErrors) == 0 && len(discViews) == 0 && len(warnViews) == 0 && !c.FinancialUnresolved,
		FinancialUnresolved: c.FinancialUnresolved,
		BlockingErrors:      valReport.BlockingErrors,
		Discrepancies:       discViews,
		Warnings:            warnViews,
	}

	events := make([]EventView, 0, len(hist))
	for _, ev := range hist {
		ts := ev.CreatedAt
		if len(ts) >= 19 {
			ts = strings.Replace(ts[:19], "T", " ", 1)
		}
		events = append(events, EventView{
			Type:      strings.ReplaceAll(ev.Type, "_", " "),
			ActorName: ev.ActorName,
			ActorKind: string(ev.ActorKind),
			CreatedAt: ts,
			Comment:   ev.Comment,
			IsComment: ev.Type == "comment",
		})
	}
	revViews := make([]RevisionView, 0, len(revs))
	for _, rv := range revs {
		revViews = append(revViews, RevisionView{
			ID:             rv.ID,
			RevisionNumber: rv.RevisionNumber,
			Kind:           rv.Kind,
			ActorKind:      rv.ActorKind,
			Model:          rv.Model,
		})
	}

	title := strings.TrimSpace(facts.Title)
	if title == "" {
		title = strings.TrimSpace(facts.VendorName)
	}
	if title == "" {
		title = strings.TrimSpace(c.CaptureNote)
	}
	if title == "" {
		title = "Record review"
	}
	revShort := c.RevisionID
	if len(revShort) > 8 {
		revShort = revShort[:8]
	}
	scopeVal := "uncategorized:"
	if c.Scope.Kind == domain.ScopeGroup {
		scopeVal = "group:" + c.Scope.GroupID
	}

	var ctxNotes []ContextualNoteView
	if notes, nErr := h.svc.ResolveContextualNotes(r.Context(), actor, string(c.Scope.Kind), c.Scope.GroupID, facts.VendorID, c.ID, true); nErr == nil {
		ctxNotes = toContextualNoteViews(notes)
	}
	var shas []string
	for _, a := range c.Attachments {
		shas = append(shas, a.SHA256)
	}
	var dupViews []DuplicateRowView
	if dupes, dErr := h.svc.FindPotentialDuplicates(r.Context(), actor, c.ID, &facts, shas); dErr == nil {
		for _, dp := range dupes {
			t := dp.Title
			if t == "" {
				t = dp.RecordID
			}
			dupViews = append(dupViews, DuplicateRowView{
				RecordID:         dp.RecordID,
				URL:              "/records/" + url.PathEscape(dp.RecordID),
				Title:            t,
				Reason:           dp.Reason,
				ScopeDisplayName: dp.ScopeDisplayName,
			})
		}
	}
	var attrViews []AttributeRowView
	if len(facts.Attributes) > 0 {
		keys := make([]string, 0, len(facts.Attributes))
		for k := range facts.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			av := facts.Attributes[k]
			valStr := ""
			isTyped := false
			if s, ok := av.Value.(string); ok {
				valStr = s
			} else if av.Value != nil {
				if jb, err := json.Marshal(av.Value); err == nil {
					valStr = string(jb)
					isTyped = true
				} else {
					valStr = fmt.Sprint(av.Value)
				}
			}
			attrViews = append(attrViews, AttributeRowView{
				Key:        k,
				Value:      valStr,
				OrigValue:  valStr,
				IsTyped:    isTyped,
				Provenance: av.Provenance,
				Confidence: av.Confidence,
			})
		}
	}
	actions := deriveReviewActionsView(c, len(valReport.Discrepancies) > 0)
	data := PageData{
		Title:     title,
		ActiveNav: "inbox",
		Version:   h.svc.AppVersion(),
		CSRFToken: sess.CSRFToken,
		Actor: &ActorView{
			AccountID:   actor.AccountID,
			DisplayName: actor.DisplayName,
			Email:       actor.Email,
			IsAdmin:     actor.IsAdmin,
		},
		Groups: groupNavs,
		RecordDetail: &RecordDetailView{
			ID:                         c.ID,
			RevisionID:                 c.RevisionID,
			RevisionShort:              revShort,
			Title:                      title,
			TitleInput:                 facts.Title,
			MerchantLocation:           formatMerchantLocation(facts.VendorName, facts.VendorLocationName),
			CaptureProvenance:          toProvenanceView(c.CaptureProvenance),
			LastProcessingProvenance:   toProvenanceView(c.LastProcessingProvenance),
			ScopeKind:                  string(c.Scope.Kind),
			ScopeGroupID:               c.Scope.GroupID,
			ScopeValue:                 scopeVal,
			ScopeDisplayName:           c.ScopeDisplayName,
			ProcessingMode:             string(c.ProcessingMode),
			AIEligible:                 c.AIEligible,
			ApprovalState:              string(c.ApprovalState),
			ApprovalLabel:              strings.ReplaceAll(string(c.ApprovalState), "_", " "),
			LifecycleStage:             c.LifecycleStage,
			LifecycleLabel:             lifecycleLabel(c.LifecycleStage),
			OpenInfoRequestCount:       c.OpenInfoRequestCount,
			InformationRequests:        buildInfoRequestViews(c.InformationRequests),
			QueueTags:                  c.QueueMemberships,
			CaptureNote:                c.CaptureNote,
			AttachMode:                 attachMode,
			IsDismissed:                c.IsDismissed,
			DismissedAt:                c.DismissedAt,
			DismissReason:              c.DismissReason,
			Notice:                     notice,
			Error:                      errMsg,
			SplitNotice:                fb.splitNotice,
			SplitWarning:               fb.splitWarning,
			SplitError:                 fb.splitError,
			DormantOverallAllocsJSON:   dormantOverallJSON,
			ConflictNotice:             conflictNotice,
			SuggestedScopeLabel:        sugLabel,
			SuggestedScopeKind:         sugKind,
			SuggestedScopeGroupID:      sugGID,
			Questions:                  c.Questions,
			UnresolvedProposedContacts: unresolvedProposed,
			Attachments:                atts,
			ActiveAttachment:           activeAtt,
			TextPreview:                textPreview,
			Groups:                     groupNavs,
			Vendors:                    vendors,
			PartyOptions:               partyOpts,
			SplitGroups:                splitGroups,
			DocumentKind:               string(facts.DocumentKind),
			VendorName:                 facts.VendorName,
			VendorLocationName:         facts.VendorLocationName,
			RecordDate:                 facts.RecordDate,
			PaymentDate:                facts.PaymentDate,
			Reference:                  facts.Reference,
			Currency:                   cur,
			TotalInput:                 totalInput,
			PaymentStatus:              string(facts.PaymentStatus),
			PaymentMethod:              facts.PaymentMethod,
			LabelsInput:                strings.Join(facts.Labels, ", "),
			Itemisation:                facts.Itemisation,
			Attributes:                 attrViews,
			SplitEnabled:               facts.SplitEnabled,
			SplitMode:                  splitMode,
			FeePolicy:                  facts.FeePolicy,
			HasPerItemAllocations:      hasPerItemAllocs,
			ActiveSplitParticipants:    activeSplitParticipants,
			SplitPreviewHasSummary:     splitPreviewHasSummary,
			SplitPreviewRows:           splitPreviewRows,
			SplitPreviewFunded:         splitPreviewFunded,
			SplitPreviewAllocated:      splitPreviewAllocated,
			SplitPreviewDiff:           splitPreviewDiff,
			Lines:                      lineViews,
			Funding:                    fundingViews,
			FundingTotalDisplay:        cur + " " + money.FormatMinor(fundingSum, cur),
			FundingDifferenceDisplay:   fundingDiffDisp,
			TotalDisplay:               totalDisp,
			WholeAllocations:           allocViews,
			Validation:                 valView,
			PotentialDuplicates:        dupViews,
			Events:                     events,
			Revisions:                  revViews,
			Actions:                    actions,
			ContextualNotes:            ctxNotes,
			CopyAIPrompt:               buildCopyAIPrompt(c),
		},
	}
	h.render(w, r, status, "record_detail", data)
}

func deriveReviewActionsView(c *domain.Case, hasDiscrepancies bool) ReviewActionsView {
	isApproved := c.ApprovalState == domain.StateApproved || c.ApprovalState == domain.StateApprovedWithDiscrepancy
	isArchived := c.ApprovalState == domain.StateArchived
	canReject := c.HasPendingProposal && c.ApprovedRevisionID != ""
	taskActive := c.PendingAITask != nil || c.AIStatus == "queued" || c.AIStatus == "in_progress"

	if isArchived {
		return ReviewActionsView{
			StatusBanner: "Archived record (original evidence and revisions preserved).",
			IsArchived:   true,
		}
	}
	if c.ProcessingMode == domain.ModeHumanOnly {
		return ReviewActionsView{
			StatusBanner: "Human-only mode: concealed from AI agents.",
			IsApproved:   isApproved,
			CanApprove:   true,
			CanOverride:  hasDiscrepancies,
		}
	}
	if isApproved {
		return ReviewActionsView{
			StatusBanner:      map[bool]string{true: "AI enhancement is queued or in progress.", false: ""}[taskActive],
			IsApproved:        true,
			CanApprove:        true,
			CanQueueAI:        !taskActive,
			QueueAILabel:      "Request AI enhancement",
			CanOverride:       hasDiscrepancies,
			CanRejectProposal: canReject,
		}
	}
	if !c.HasAIProposal {
		if c.ProcessingMode == domain.ModeHumanFirst && !c.AIReleased {
			return ReviewActionsView{
				StatusBanner:     "Held in Human-first mode until released to AI.",
				CanReleaseAI:     true,
				CanQueueAI:       true,
				QueueAILabel:     "Release to AI",
				CanApproveSkipAI: true,
				CanOverride:      hasDiscrepancies,
			}
		}
		if taskActive {
			return ReviewActionsView{
				StatusBanner:     "Awaiting initial AI processing.",
				CanApproveSkipAI: true,
				CanOverride:      hasDiscrepancies,
			}
		}
		return ReviewActionsView{
			StatusBanner:     "Initial AI processing has not been queued yet.",
			CanQueueAI:       true,
			QueueAILabel:     "Add to AI queue",
			CanApproveSkipAI: true,
			CanOverride:      hasDiscrepancies,
		}
	}
	return ReviewActionsView{
		StatusBanner:      map[bool]string{true: "AI redo is queued or in progress.", false: ""}[taskActive],
		CanApprove:        true,
		CanQueueAI:        !taskActive,
		QueueAILabel:      "Request AI redo",
		CanOverride:       hasDiscrepancies,
		CanRejectProposal: canReject,
	}
}

func parseFactsFromForm(r *http.Request, base domain.RecordFacts) (domain.RecordFacts, error) {
	facts := base
	cur := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	if cur == "" {
		cur = "AUD"
	}
	facts.Currency = cur
	if dk := strings.TrimSpace(r.FormValue("document_kind")); dk != "" {
		facts.DocumentKind = domain.DocumentKind(dk)
	}
	facts.Title = strings.TrimSpace(r.FormValue("title"))
	facts.Itemisation = strings.TrimSpace(r.FormValue("itemisation"))
	prevVendorName := facts.VendorName
	prevVendorLoc := facts.VendorLocationName
	facts.VendorName = strings.TrimSpace(r.FormValue("vendor_name"))
	facts.VendorLocationName = strings.TrimSpace(r.FormValue("vendor_location_name"))
	if facts.VendorName != prevVendorName {
		facts.VendorID = ""
		facts.VendorLocationID = ""
	} else if facts.VendorLocationName != prevVendorLoc {
		facts.VendorLocationID = ""
	}
	facts.RecordDate = strings.TrimSpace(r.FormValue("record_date"))
	facts.PaymentDate = strings.TrimSpace(r.FormValue("payment_date"))
	facts.Reference = strings.TrimSpace(r.FormValue("reference"))
	if ps := strings.TrimSpace(r.FormValue("payment_status")); ps != "" {
		facts.PaymentStatus = domain.PaymentStatus(ps)
	}
	facts.PaymentMethod = strings.TrimSpace(r.FormValue("payment_method"))

	// Extensible record metadata attributes (#106) — lossless round-trip preserving
	// unchanged typed values (numbers, bools, objects, arrays), confidence, and provenance.
	if attrKeys, hasAttrs := r.Form["attr_key"]; hasAttrs {
		attrVals := r.Form["attr_value"]
		attrOrigs := r.Form["attr_orig_value"]
		attrTyped := r.Form["attr_is_typed"]
		attrProvs := r.Form["attr_prov"]
		attrs := map[string]domain.AttributeValue{}
		for i, rawK := range attrKeys {
			k := strings.TrimSpace(rawK)
			if k == "" {
				continue
			}
			val := ""
			if i < len(attrVals) {
				val = attrVals[i]
			}
			origVal := ""
			hasOrig := i < len(attrOrigs)
			if hasOrig {
				origVal = attrOrigs[i]
			}
			if hasOrig && val == origVal {
				if prev, ok := base.Attributes[k]; ok {
					attrs[k] = prev
					continue
				}
			}
			prov := "explicit"
			if i < len(attrProvs) && strings.TrimSpace(attrProvs[i]) != "" {
				prov = strings.TrimSpace(attrProvs[i])
			}
			trimmed := strings.TrimSpace(val)
			var parsedVal any = trimmed
			isTypedFlag := i < len(attrTyped) && attrTyped[i] == "true"
			if isTypedFlag || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var v any
				if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
					parsedVal = v
				}
			}
			av := domain.AttributeValue{Value: parsedVal, Provenance: prov}
			if prev, ok := base.Attributes[k]; ok && prev.Confidence != "" {
				av.Confidence = prev.Confidence
			}
			attrs[k] = av
		}
		if len(attrs) > 0 {
			facts.Attributes = attrs
		} else {
			facts.Attributes = nil
		}
	}

	rawLabels := strings.Split(r.FormValue("labels"), ",")
	var labels []string
	for _, lb := range rawLabels {
		if t := strings.TrimSpace(lb); t != "" {
			labels = append(labels, t)
		}
	}
	facts.Labels = labels

	if totStr := strings.TrimSpace(r.FormValue("total")); totStr == "" {
		facts.TotalMinor = nil
	} else {
		m, err := money.ParseMajorToMinor(totStr, cur)
		if err != nil {
			return facts, fmt.Errorf("total: %w", err)
		}
		facts.TotalMinor = &m
	}

	// Index existing lines by stable ID so unseen metadata (SKU, unit, unit price,
	// tax, discount, attributes, and per-item allocations) is preserved across SSR edits.
	existingLinesByID := make(map[string]domain.LineItem, len(base.Lines))
	for _, el := range base.Lines {
		if el.ID != "" {
			existingLinesByID[el.ID] = el
		}
	}

	// Lines
	lineIDs := r.Form["line_id"]
	lineKinds := r.Form["line_kind"]
	linePrimaries := r.Form["line_primary"]
	linePrimaryTargets := r.Form["line_primary_target"]
	linePrimaryOrigs := r.Form["line_primary_orig"]
	lineDescs := r.Form["line_desc"]
	lineDescOrigs := r.Form["line_desc_orig"]
	lineNorms := r.Form["line_normalized"]
	lineNormOrigs := r.Form["line_normalized_orig"]
	lineObs := r.Form["line_observed"]
	lineObsOrigs := r.Form["line_observed_orig"]
	lineQtys := r.Form["line_qty"]
	lineTotals := r.Form["line_total"]
	if len(linePrimaries) > 0 || len(lineDescs) > 0 || len(lineIDs) > 0 || len(lineNorms) > 0 || len(lineObs) > 0 {
		n := len(lineIDs)
		for _, l := range []int{len(linePrimaries), len(lineDescs), len(lineNorms), len(lineObs)} {
			if l > n {
				n = l
			}
		}
		hasPrimaryMode := len(linePrimaries) > 0
		lines := make([]domain.LineItem, 0, n)
		for i := 0; i < n; i++ {
			var ln domain.LineItem
			existed := false
			if i < len(lineIDs) && strings.TrimSpace(lineIDs[i]) != "" {
				lid := strings.TrimSpace(lineIDs[i])
				if prev, ok := existingLinesByID[lid]; ok {
					ln = prev
					existed = true
				}
				ln.ID = lid
			} else {
				ln.ID = id.New()
			}
			if i < len(lineKinds) {
				ln.Kind = strings.TrimSpace(lineKinds[i])
			}
			if hasPrimaryMode {
				// Route Details inputs only when explicitly changed from their rendered original.
				if i < len(lineDescs) {
					dv := strings.TrimSpace(lineDescs[i])
					origD := ""
					hasOrigD := i < len(lineDescOrigs)
					if hasOrigD {
						origD = strings.TrimSpace(lineDescOrigs[i])
					}
					if !existed || !hasOrigD || dv != origD {
						ln.Description = dv
					}
				}
				if i < len(lineNorms) {
					nv := strings.TrimSpace(lineNorms[i])
					origN := ""
					hasOrigN := i < len(lineNormOrigs)
					if hasOrigN {
						origN = strings.TrimSpace(lineNormOrigs[i])
					}
					if !existed || !hasOrigN || nv != origN {
						ln.NormalizedName = nv
					}
				}
				if i < len(lineObs) {
					ov := strings.TrimSpace(lineObs[i])
					origO := ""
					hasOrigO := i < len(lineObsOrigs)
					if hasOrigO {
						origO = strings.TrimSpace(lineObsOrigs[i])
					}
					if !existed || !hasOrigO || ov != origO {
						ln.ObservedDescription = ov
					}
				}
				// Route visible primary input to its exact backing field only when modified.
				if i < len(linePrimaries) {
					pv := strings.TrimSpace(linePrimaries[i])
					origP := ""
					hasOrigP := i < len(linePrimaryOrigs)
					if hasOrigP {
						origP = strings.TrimSpace(linePrimaryOrigs[i])
					}
					target := "description"
					if i < len(linePrimaryTargets) && strings.TrimSpace(linePrimaryTargets[i]) == "normalized" {
						target = "normalized"
					}
					if !existed || !hasOrigP || pv != origP {
						if target == "normalized" {
							ln.NormalizedName = pv
						} else {
							ln.Description = pv
						}
					}
				}
			} else {
				// Legacy form compatibility (no line_primary input).
				if i < len(lineDescs) {
					ln.Description = strings.TrimSpace(lineDescs[i])
				}
				if i < len(lineNorms) {
					ln.NormalizedName = strings.TrimSpace(lineNorms[i])
				}
				if i < len(lineObs) {
					ln.ObservedDescription = strings.TrimSpace(lineObs[i])
				}
			}
			if ln.Description == "" {
				if ln.NormalizedName != "" {
					ln.Description = ln.NormalizedName
				} else if ln.ObservedDescription != "" {
					ln.Description = ln.ObservedDescription
				}
			}
			if i < len(lineQtys) {
				ln.Quantity = strings.TrimSpace(lineQtys[i])
			}
			if i < len(lineTotals) && strings.TrimSpace(lineTotals[i]) != "" {
				m, err := money.ParseMajorToMinor(lineTotals[i], cur)
				if err != nil {
					return facts, fmt.Errorf("line %d total: %w", i+1, err)
				}
				ln.LineTotalMinor = &m
			} else if i < len(lineTotals) {
				ln.LineTotalMinor = nil
			}
			lines = append(lines, ln)
		}
		facts.Lines = lines
	} else {
		facts.Lines = nil
	}

	// Funding
	pParties := r.Form["payer_party"]
	pAmts := r.Form["payer_amount"]
	pProvs := r.Form["payer_prov"]
	if len(pParties) > 0 {
		funding := make([]domain.Contribution, 0, len(pParties))
		for i := 0; i < len(pParties); i++ {
			c := domain.Contribution{Payer: parsePartyKey(pParties[i]), Provenance: "explicit"}
			if i < len(pProvs) && strings.TrimSpace(pProvs[i]) != "" {
				c.Provenance = strings.TrimSpace(pProvs[i])
			}
			if i < len(pAmts) && strings.TrimSpace(pAmts[i]) != "" {
				m, err := money.ParseMajorToMinor(pAmts[i], cur)
				if err != nil {
					return facts, fmt.Errorf("payer %d amount: %w", i+1, err)
				}
				c.AmountMinor = &m
			}
			funding = append(funding, c)
		}
		facts.Funding = funding
	} else {
		facts.Funding = nil
	}

	// Whole-expense allocations and explicit split mode / fee policy (#100, #116).
	splitMode := strings.ToLower(strings.TrimSpace(r.FormValue("split_mode")))
	if fp, ok := r.Form["fee_policy"]; ok && len(fp) > 0 {
		facts.FeePolicy = strings.TrimSpace(fp[0])
	}
	switch splitMode {
	case "none":
		facts.SplitEnabled = false
		facts.SplitMode = "none"
	case "overall", "per_item":
		facts.SplitEnabled = true
		facts.SplitMode = splitMode
	default:
		facts.SplitEnabled = r.FormValue("split_enabled") == "true"
		if !facts.SplitEnabled && facts.SplitMode == "" {
			facts.SplitMode = "none"
		}
	}
	for i := range facts.Lines {
		ln := &facts.Lines[i]
		if fpVals, ok := r.Form["line_fee_policy_"+ln.ID]; ok && len(fpVals) > 0 {
			ln.FeePolicy = strings.TrimSpace(fpVals[0])
		}
		pKey := "line_alloc_party_" + ln.ID
		mKey := "line_alloc_method_" + ln.ID
		vKey := "line_alloc_value_" + ln.ID
		lp := r.Form[pKey]
		if len(lp) == 0 {
			continue
		}
		lm := r.Form[mKey]
		lv := r.Form[vKey]
		var lallocs []domain.Allocation
		for j := range lp {
			pk := strings.TrimSpace(lp[j])
			if pk == "" {
				continue
			}
			a := domain.Allocation{
				LineID:      ln.ID,
				Participant: parsePartyKey(pk),
				Method:      "shares",
				Value:       "1",
			}
			if j < len(lm) && strings.TrimSpace(lm[j]) != "" {
				a.Method = strings.TrimSpace(lm[j])
			}
			if j < len(lv) && strings.TrimSpace(lv[j]) != "" {
				a.Value = strings.TrimSpace(lv[j])
			}
			lallocs = append(lallocs, a)
		}
		ln.Allocations = lallocs
	}
	aParties := r.Form["alloc_party"]
	aMethods := r.Form["alloc_method"]
	aVals := r.Form["alloc_value"]
	if len(aParties) > 0 {
		allocs := make([]domain.Allocation, 0, len(aParties))
		for i := 0; i < len(aParties); i++ {
			a := domain.Allocation{
				Participant: parsePartyKey(aParties[i]),
				Method:      "shares",
				Value:       "1",
			}
			if i < len(aMethods) && strings.TrimSpace(aMethods[i]) != "" {
				a.Method = strings.TrimSpace(aMethods[i])
			}
			if i < len(aVals) && strings.TrimSpace(aVals[i]) != "" {
				a.Value = strings.TrimSpace(aVals[i])
			}
			allocs = append(allocs, a)
		}
		facts.Allocations = allocs
	} else if splitMode == "per_item" || splitMode == "none" {
		// Preserve dormant/inherited record-level allocations when the Overall table is hidden.
		facts.Allocations = base.Allocations
	} else {
		facts.Allocations = nil
	}

	return facts, nil
}

func hasAnyLineAllocs(lines []domain.LineItem) bool {
	for _, ln := range lines {
		if len(ln.Allocations) > 0 {
			return true
		}
	}
	return false
}

func hasAnyLineFeePolicy(lines []domain.LineItem) bool {
	for _, ln := range lines {
		if strings.TrimSpace(ln.FeePolicy) != "" {
			return true
		}
	}
	return false
}

func hasFixedAmountAllocs(allocs []domain.Allocation) bool {
	for _, a := range allocs {
		if strings.EqualFold(strings.TrimSpace(a.Method), "amount") {
			return true
		}
	}
	return false
}

func appendUniqueParticipant(facts *domain.RecordFacts, ref domain.PartyRef) {
	if ref.Kind == "" || ref.ID == "" {
		return
	}
	facts.SplitEnabled = true
	pk := formatPartyKey(ref)
	for _, a := range facts.Allocations {
		if formatPartyKey(a.Participant) == pk {
			return
		}
	}
	facts.Allocations = append(facts.Allocations, domain.Allocation{
		Participant: ref,
		Method:      "shares",
		Value:       "1",
	})
}

func (h *appHandler) handleRecordDraftPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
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
	c, err := h.svc.GetCase(r.Context(), actor, rid)
	if err != nil {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(err), err))
		h.renderError(w, r, actor, sess, httpStatusForError(err), "Record unavailable", err.Error())
		return
	}
	baseRev := strings.TrimSpace(r.FormValue("base_revision_id"))
	if baseRev == "" {
		baseRev = c.RevisionID
	}

	facts, err := parseFactsFromForm(r, c.Facts)
	if err != nil {
		setWebErrorCategory(w, "validation_error")
		h.renderRecordDetail(w, r, actor, sess, c, c.Facts, 0, false, "", err.Error(), "", http.StatusBadRequest)
		return
	}

	seedPayersIfEnabling := func() {
		wasSplit := facts.SplitEnabled || len(facts.Allocations) > 0
		facts.SplitEnabled = true
		if facts.SplitMode == "" || facts.SplitMode == "none" {
			facts.SplitMode = "overall"
		}
		if !wasSplit && len(facts.Allocations) == 0 {
			for _, fn := range facts.Funding {
				if fn.Payer.Kind != "" && fn.Payer.ID != "" && fn.Payer.Kind != domain.PartyUnknown {
					appendUniqueParticipant(&facts, fn.Payer)
				}
			}
			if len(facts.Allocations) == 0 {
				appendUniqueParticipant(&facts, domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID})
			}
		}
	}
	dormantOverall := strings.TrimSpace(r.FormValue("dormant_overall_allocs"))

	action := strings.TrimSpace(r.FormValue("submit_action"))
	switch {
	case action == "add_attr":
		if facts.Attributes == nil {
			facts.Attributes = map[string]domain.AttributeValue{}
		}
		newK := strings.TrimSpace(r.FormValue("new_attr_key"))
		newV := strings.TrimSpace(r.FormValue("new_attr_value"))
		if newK == "" {
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Metadata key is required.", "", http.StatusBadRequest)
			return
		}
		facts.Attributes[newK] = domain.AttributeValue{Value: newV, Provenance: "explicit"}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case strings.HasPrefix(action, "remove_attr:"):
		rk := strings.TrimPrefix(action, "remove_attr:")
		if facts.Attributes != nil {
			delete(facts.Attributes, rk)
			if len(facts.Attributes) == 0 {
				facts.Attributes = nil
			}
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "add_line":
		facts.Lines = append(facts.Lines, domain.LineItem{ID: id.New(), Quantity: "1"})
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case strings.HasPrefix(action, "remove_line:"):
		if idx, convErr := strconv.Atoi(strings.TrimPrefix(action, "remove_line:")); convErr == nil && idx >= 0 && idx < len(facts.Lines) {
			facts.Lines = append(facts.Lines[:idx], facts.Lines[idx+1:]...)
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "default_paid":
		amt := int64(0)
		if facts.TotalMinor != nil {
			amt = *facts.TotalMinor
		}
		facts.Funding = []domain.Contribution{{
			Payer:       domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID},
			AmountMinor: &amt,
			Provenance:  "explicit",
		}}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "add_payer":
		zero := int64(0)
		facts.Funding = append(facts.Funding, domain.Contribution{
			Payer:       domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID},
			AmountMinor: &zero,
			Provenance:  "explicit",
		})
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case strings.HasPrefix(action, "remove_payer:"):
		if idx, convErr := strconv.Atoi(strings.TrimPrefix(action, "remove_payer:")); convErr == nil && idx >= 0 && idx < len(facts.Funding) {
			facts.Funding = append(facts.Funding[:idx], facts.Funding[idx+1:]...)
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "switch_split_mode":
		targetMode := strings.ToLower(strings.TrimSpace(r.FormValue("split_mode")))
		prevMode := strings.ToLower(strings.TrimSpace(r.FormValue("prev_split_mode")))
		var warnMsg, infoMsg string
		switch targetMode {
		case "none":
			facts.SplitEnabled = false
			facts.SplitMode = "none"
			if len(facts.Allocations) > 0 || hasAnyLineAllocs(facts.Lines) {
				warnMsg = "Splitting disabled. Previous allocations are preserved and excluded from totals if you re-enable splitting."
			} else {
				infoMsg = "Splitting disabled."
			}
		case "per_item":
			facts.SplitEnabled = true
			facts.SplitMode = "per_item"
			seedPayersIfEnabling()
			if prevMode != "per_item" && hasFixedAmountAllocs(facts.Allocations) {
				if b, mErr := json.Marshal(facts.Allocations); mErr == nil {
					dormantOverall = string(b)
				}
				converted := make([]domain.Allocation, len(facts.Allocations))
				for i, a := range facts.Allocations {
					converted[i] = domain.Allocation{Participant: a.Participant, Method: "shares", Value: "1"}
				}
				facts.Allocations = converted
				warnMsg = "Switched to Per item mode. Fixed Overall amounts were saved and converted to equal inherited shares per line (never duplicated). Switch back to Overall to restore them."
			} else {
				infoMsg = "Switched to Per item mode. Lines inherit default participants unless overridden below."
			}
		case "overall":
			facts.SplitEnabled = true
			facts.SplitMode = "overall"
			if dormantOverall != "" {
				var restored []domain.Allocation
				if uErr := json.Unmarshal([]byte(dormantOverall), &restored); uErr == nil && len(restored) > 0 {
					facts.Allocations = restored
					dormantOverall = ""
				}
			}
			seedPayersIfEnabling()
			if hasAnyLineAllocs(facts.Lines) || hasAnyLineFeePolicy(facts.Lines) {
				warnMsg = "Switched to Overall mode. Per-item allocations and fee overrides are preserved if you switch back, but are excluded from totals while in Overall mode."
			} else {
				infoMsg = "Switched to Overall mode."
			}
		default:
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError:           "Choose a valid split mode (No split, Overall, or Per item).",
				dormantOverallAllocs: dormantOverall,
			}, http.StatusBadRequest)
			return
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice:          infoMsg,
			splitWarning:         warnMsg,
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
		return
	case action == "apply_split_wizard":
		wMode := strings.ToLower(strings.TrimSpace(r.FormValue("wizard_mode")))
		wMethod := strings.ToLower(strings.TrimSpace(r.FormValue("wizard_method")))
		wFee := strings.ToLower(strings.TrimSpace(r.FormValue("wizard_fee_policy")))
		if wMode != "overall" && wMode != "per_item" {
			wMode = "overall"
		}
		facts.SplitEnabled = true
		facts.SplitMode = wMode
		facts.FeePolicy = wFee
		seedPayersIfEnabling()
		if hasFixedAmountAllocs(facts.Allocations) && wMethod != "amount" {
			if b, mErr := json.Marshal(facts.Allocations); mErr == nil {
				dormantOverall = string(b)
			}
		}
		n := len(facts.Allocations)
		switch wMethod {
		case "equal_shares", "shares":
			for i := range facts.Allocations {
				facts.Allocations[i].Method = "shares"
				facts.Allocations[i].Value = "1"
			}
		case "percent":
			if n > 0 {
				inputs := make([]money.AllocationInput, n)
				for i, a := range facts.Allocations {
					inputs[i] = money.AllocationInput{PartyKey: formatPartyKey(a.Participant), Method: money.MethodShares, Value: "1"}
				}
				// Allocate 10000 basis points evenly so percentages sum to exactly 100.00%.
				if res, aErr := money.ResolveAllocations(10000, inputs); aErr == nil {
					for i := range facts.Allocations {
						facts.Allocations[i].Method = "percent"
						facts.Allocations[i].Value = fmt.Sprintf("%d.%02d", res[i].ResolvedMinor/100, res[i].ResolvedMinor%100)
					}
				}
			}
		case "amount":
			if n > 0 && facts.TotalMinor != nil && *facts.TotalMinor >= 0 && wMode == "overall" {
				inputs := make([]money.AllocationInput, n)
				for i, a := range facts.Allocations {
					inputs[i] = money.AllocationInput{PartyKey: formatPartyKey(a.Participant), Method: money.MethodShares, Value: "1"}
				}
				if res, aErr := money.ResolveAllocations(*facts.TotalMinor, inputs); aErr == nil {
					for i := range facts.Allocations {
						facts.Allocations[i].Method = "amount"
						facts.Allocations[i].Value = strconv.FormatInt(res[i].ResolvedMinor, 10)
					}
				}
			}
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice:          fmt.Sprintf("Applied guided setup (%s, %s).", strings.ReplaceAll(wMode, "_", " "), strings.ReplaceAll(wMethod, "_", " ")),
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
		return
	case action == "enable_split":
		seedPayersIfEnabling()
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice:          "Expense splitting enabled. Add participants or adjust shares below.",
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
		return
	case action == "add_split_selection":
		selectedParties := r.Form["add_split_parties"]
		selectedGroups := r.Form["add_split_groups"]
		if len(selectedParties) == 0 && len(selectedGroups) == 0 {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError:           "Select at least one person, contact, or group to add.",
				dormantOverallAllocs: dormantOverall,
			}, http.StatusBadRequest)
			return
		}
		seedPayersIfEnabling()
		before := len(facts.Allocations)
		for _, raw := range selectedParties {
			ref := parsePartyKey(raw)
			if ref.Kind != "" && ref.ID != "" {
				appendUniqueParticipant(&facts, ref)
			}
		}
		for _, gid := range selectedGroups {
			gid = strings.TrimSpace(gid)
			if gid == "" {
				continue
			}
			grp, gErr := h.svc.GetGroup(r.Context(), actor, gid)
			if gErr != nil {
				setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(gErr), gErr))
				h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
					splitError:           "Selected group could not be loaded: " + gErr.Error(),
					dormantOverallAllocs: dormantOverall,
				}, httpStatusForError(gErr))
				return
			}
			for _, m := range grp.Members {
				appendUniqueParticipant(&facts, domain.PartyRef{Kind: m.PartyKind, ID: m.PartyID})
			}
		}
		added := len(facts.Allocations) - before
		msg := "Selected participant(s) are already in the split."
		if added > 0 {
			msg = fmt.Sprintf("Added %d participant(s) without changing filing scope or sharing this record.", added)
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice:          msg,
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
		return
	case action == "add_split_parties":
		selected := r.Form["add_split_parties"]
		if len(selected) == 0 {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError: "Select at least one person or contact to add.",
			}, http.StatusBadRequest)
			return
		}
		seedPayersIfEnabling()
		before := len(facts.Allocations)
		for _, raw := range selected {
			ref := parsePartyKey(raw)
			if ref.Kind != "" && ref.ID != "" {
				appendUniqueParticipant(&facts, ref)
			}
		}
		added := len(facts.Allocations) - before
		msg := "Selected participant(s) are already in the split."
		if added > 0 {
			msg = fmt.Sprintf("Added %d participant(s) to the split.", added)
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice: msg,
		}, http.StatusOK)
		return
	case action == "apply_matrix":
		facts.SplitEnabled = true
		seen := map[string]domain.PartyRef{}
		for _, a := range facts.Allocations {
			seen[formatPartyKey(a.Participant)] = a.Participant
		}
		for _, ln := range facts.Lines {
			for _, a := range ln.Allocations {
				seen[formatPartyKey(a.Participant)] = a.Participant
			}
		}
		for i := range facts.Lines {
			ln := &facts.Lines[i]
			var rowAllocs []domain.Allocation
			for pk, ref := range seen {
				raw := strings.TrimSpace(r.FormValue("matrix_val_" + ln.ID + "_" + pk))
				if raw == "" || raw == "0" {
					continue
				}
				rowAllocs = append(rowAllocs, domain.Allocation{
					LineID:      ln.ID,
					Participant: ref,
					Method:      "shares",
					Value:       raw,
				})
			}
			if len(rowAllocs) > 0 {
				sort.Slice(rowAllocs, func(a, b int) bool {
					return formatPartyKey(rowAllocs[a].Participant) < formatPartyKey(rowAllocs[b].Participant)
				})
				ln.Allocations = rowAllocs
			}
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "Updated per-item allocations from matrix.", "", "", http.StatusOK)
		return
	case action == "create_inline_contact":
		cName := strings.TrimSpace(r.FormValue("inline_contact_name"))
		cEmail := strings.TrimSpace(r.FormValue("inline_contact_email"))
		cPhone := strings.TrimSpace(r.FormValue("inline_contact_phone"))
		cNotes := strings.TrimSpace(r.FormValue("inline_contact_notes"))
		if cPhone != "" {
			if cNotes != "" {
				cNotes = "Phone: " + cPhone + "\n" + cNotes
			} else {
				cNotes = "Phone: " + cPhone
			}
		}
		if cName == "" {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError:           "Contact name is required.",
				dormantOverallAllocs: dormantOverall,
			}, http.StatusBadRequest)
			return
		}
		ct, cErr := h.svc.CreateContact(r.Context(), actor, records.CreateContactInput{
			DisplayName: cName,
			Email:       cEmail,
			Notes:       cNotes,
		})
		if cErr != nil {
			setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(cErr), cErr))
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError:           cErr.Error(),
				dormantOverallAllocs: dormantOverall,
			}, httpStatusForError(cErr))
			return
		}
		seedPayersIfEnabling()
		appendUniqueParticipant(&facts, domain.PartyRef{Kind: domain.PartyContact, ID: ct.ID})
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice:          "Added contact " + ct.DisplayName + " as split participant without sharing or moving this record.",
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
		return
	case strings.HasPrefix(action, "add_line_alloc:"):
		lid := strings.TrimPrefix(action, "add_line_alloc:")
		facts.SplitEnabled = true
		ref := parsePartyKey(r.FormValue("add_line_alloc_party_" + lid))
		if ref.Kind == "" || ref.ID == "" {
			ref = domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID}
		}
		for i := range facts.Lines {
			if facts.Lines[i].ID == lid {
				facts.Lines[i].Allocations = append(facts.Lines[i].Allocations, domain.Allocation{
					LineID:      lid,
					Participant: ref,
					Method:      "shares",
					Value:       "1",
				})
				break
			}
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "add_split_party":
		ref := parsePartyKey(r.FormValue("add_split_party"))
		if ref.Kind == "" || ref.ID == "" {
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Choose a person or contact to add.", "", http.StatusBadRequest)
			return
		}
		appendUniqueParticipant(&facts, ref)
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "add_split_group":
		gid := strings.TrimSpace(r.FormValue("add_split_group"))
		if gid == "" {
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Choose a group to expand its members.", "", http.StatusBadRequest)
			return
		}
		grp, gErr := h.svc.GetGroup(r.Context(), actor, gid)
		if gErr != nil {
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Selected group could not be loaded: "+gErr.Error(), "", httpStatusForError(gErr))
			return
		}
		for _, m := range grp.Members {
			appendUniqueParticipant(&facts, domain.PartyRef{Kind: m.PartyKind, ID: m.PartyID})
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "Added group members as participants without changing filing scope.", "", "", http.StatusOK)
		return
	case strings.HasPrefix(action, "remove_split_party:"):
		pk := strings.TrimPrefix(action, "remove_split_party:")
		filtered := facts.Allocations[:0]
		for _, a := range facts.Allocations {
			if formatPartyKey(a.Participant) != pk {
				filtered = append(filtered, a)
			}
		}
		facts.Allocations = filtered
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "", http.StatusOK)
		return
	case action == "equal_shares":
		for i := range facts.Allocations {
			facts.Allocations[i].Method = "shares"
			facts.Allocations[i].Value = "1"
		}
		msg := "Equal shares applied."
		if len(facts.Allocations) == 0 {
			msg = "Add participants before applying equal shares."
		} else {
			preview := records.CalculateAllocationPreview(records.AllocationPreviewInput{Facts: facts, Scope: c.Scope})
			cur := strings.ToUpper(strings.TrimSpace(facts.Currency))
			if cur == "" {
				cur = "AUD"
			}
			if facts.TotalMinor != nil && preview.AllocatedMinor > 0 {
				msg = fmt.Sprintf("Equal shares applied across %d participant(s) (%s %s total).", len(facts.Allocations), cur, money.FormatMinor(preview.AllocatedMinor, cur))
			}
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice: msg,
		}, http.StatusOK)
		return
	case action == "clear_split":
		facts.SplitEnabled = false
		facts.SplitMode = "none"
		facts.FeePolicy = ""
		facts.Allocations = nil
		for i := range facts.Lines {
			facts.Lines[i].Allocations = nil
		}
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			splitNotice: "Split removed.",
		}, http.StatusOK)
		return
	}

	// Persistence actions.
	handleErr := func(opErr error) {
		setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(opErr), opErr))
		if errors.Is(opErr, domain.ErrConflict) {
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "", "Revision conflict: this record was modified elsewhere. Reload latest before saving.", http.StatusConflict)
			return
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", opErr.Error(), "", httpStatusForError(opErr))
	}

	switch action {
	case "", "save":
		if _, err := h.svc.SaveDraft(r.Context(), actor, rid, records.RevisionActionInput{
			BaseRevisionID: baseRev,
			Facts:          &facts,
		}); err != nil {
			handleErr(err)
			return
		}
		h.redirectAfterMutation(w, r, actor, sess, rid, "Draft saved")
	case "needs_info":
		if _, err := h.svc.NeedsInformation(r.Context(), actor, rid, records.RevisionActionInput{
			BaseRevisionID: baseRev,
			Comment:        "Needs additional information",
			Facts:          &facts,
		}); err != nil {
			handleErr(err)
			return
		}
		h.redirectAfterMutation(w, r, actor, sess, rid, "Marked needs information")
	case "queue_ai":
		if _, err := h.svc.QueueAI(r.Context(), actor, rid, records.RevisionActionInput{
			BaseRevisionID: baseRev,
			Facts:          &facts,
		}); err != nil {
			handleErr(err)
			return
		}
		h.redirectAfterMutation(w, r, actor, sess, rid, "Queued for AI processing")
	case "approve", "approve_skip_ai", "approve_override":
		saved, err := h.svc.SaveDraft(r.Context(), actor, rid, records.RevisionActionInput{
			BaseRevisionID: baseRev,
			Facts:          &facts,
		})
		if err != nil {
			handleErr(err)
			return
		}
		in := records.ApproveInput{
			BaseRevisionID: saved.RevisionID,
		}
		if action == "approve_skip_ai" {
			in.SkipAI = true
		} else if action == "approve_override" {
			in.OverrideDiscrepancies = true
			in.Reason = strings.TrimSpace(r.FormValue("override_reason"))
			if saved.ProcessingMode != domain.ModeHumanOnly && !saved.HasAIProposal && saved.ApprovedRevisionID == "" {
				in.SkipAI = true
			}
		}
		if _, err := h.svc.ApproveRevision(r.Context(), actor, rid, in); err != nil {
			c = saved
			handleErr(err)
			return
		}
		h.redirectAfterMutation(w, r, actor, sess, rid, "Record approved")
	default:
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", fmt.Sprintf("Unknown action %q", action), "", http.StatusBadRequest)
	}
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
	if _, err := h.svc.AddComment(r.Context(), actor, rid, r.FormValue("comment")); err != nil {
		http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/records/"+url.PathEscape(rid)+"?notice="+url.QueryEscape("Comment added"), http.StatusSeeOther)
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

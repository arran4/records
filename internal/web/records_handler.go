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

func toProvenanceView(p *domain.Provenance, tz string) *ProvenanceView {
	if p == nil {
		return nil
	}
	return &ProvenanceView{
		Channel:           p.Channel,
		ActorName:         p.ActorName,
		ActorKind:         p.ActorKind,
		ClientName:        p.ClientName,
		ObservedAt:        records.FormatDisplayTimestamp(p.ObservedAt, tz),
		SelfReportedModel: p.SelfReportedModel,
	}
}

func formatHumanBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit && exp < 3; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

func formatPartyKey(ref domain.PartyRef) string {
	return string(ref.Kind) + ":" + ref.ID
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
	fundingError         string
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
	addParty := func(kind domain.PartyKind, pid, label, status string) {
		k := string(kind) + ":" + pid
		if seenParty[k] {
			return
		}
		seenParty[k] = true
		isOverflow := false
		if kind != domain.PartyUnknown && kind != domain.PartyGroup {
			nonGroupCount := 0
			for _, p := range partyOpts {
				if p.Kind != string(domain.PartyUnknown) && p.Kind != string(domain.PartyGroup) {
					nonGroupCount++
				}
			}
			isOverflow = nonGroupCount >= 12
		}
		partyOpts = append(partyOpts, PartyOptionView{Key: k, Kind: string(kind), ID: pid, Label: label, Status: status, IsOverflow: isOverflow})
	}
	addParty(domain.PartyMember, actor.AccountID, actor.DisplayName+" (You)", "active")
	seenMemberAcct := map[string]bool{actor.AccountID: true}
	memberLabels := map[string]string{actor.AccountID: actor.DisplayName + " (You)"}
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
				if m.PartyKind == domain.PartyMember {
					seenMemberAcct[m.PartyID] = true
					memberLabels[m.PartyID] = lbl
				}
				addParty(m.PartyKind, m.PartyID, lbl, "active")
				partyLabels[string(m.PartyKind)+":"+m.PartyID] = lbl
			}
			addParty(domain.PartyGroup, g.ID, g.DisplayName+" (Group)", "active")
			partyLabels[string(domain.PartyGroup)+":"+g.ID] = g.DisplayName + " (Group)"
		}
		for _, ct := range ctxPayload.Contacts {
			// Deduplicate linked account/contact identities (#125) while keeping label lookup for stored refs.
			if ct.LinkedAccountID != "" && seenMemberAcct[ct.LinkedAccountID] {
				partyLabels[string(domain.PartyContact)+":"+ct.ID] = memberLabels[ct.LinkedAccountID]
				continue
			}
			suffix := " (Contact)"
			if ct.Status == "provisional" {
				suffix = " (Provisional contact)"
			}
			addParty(domain.PartyContact, ct.ID, ct.DisplayName+suffix, ct.Status)
			partyLabels[string(domain.PartyContact)+":"+ct.ID] = ct.DisplayName + suffix
		}
		for _, v := range ctxPayload.Vendors {
			vendors = append(vendors, v.CanonicalName)
		}
	}
	var unresolvedProposed []string
	for _, pc := range facts.ProposedContacts {
		if pc.TempID != "" && pc.DisplayName != "" {
			lbl := pc.DisplayName + " (Proposed contact)"
			partyLabels[string(domain.PartyContact)+":"+pc.TempID] = lbl
			if pc.ResolvedContactID == "" {
				addParty(domain.PartyContact, pc.TempID, lbl, "provisional")
			}
			if c.ApprovalState != domain.StateApproved && c.ApprovalState != domain.StateApprovedWithDiscrepancy {
				unresolvedProposed = append(unresolvedProposed, pc.DisplayName)
			}
		}
	}
	addParty(domain.PartyUnknown, "", "Unknown", "")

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
			SizeDisplay:            formatHumanBytes(a.SizeBytes),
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
	remainingUnpaidInput := ""
	halfTotalInput := ""
	tenthTotalInput := ""
	if facts.TotalMinor != nil {
		diff := *facts.TotalMinor - fundingSum
		fundingDiffDisp = cur + " " + money.FormatMinor(diff, cur)
		if *facts.TotalMinor > 0 {
			halfTotalInput = money.FormatMinor((*facts.TotalMinor+1)/2, cur)
			tenthTotalInput = money.FormatMinor((*facts.TotalMinor*10+50)/100, cur)
			if diff > 0 {
				remainingUnpaidInput = money.FormatMinor(diff, cur)
			}
		}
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
		events = append(events, EventView{
			Type:      strings.ReplaceAll(ev.Type, "_", " "),
			ActorName: ev.ActorName,
			ActorKind: string(ev.ActorKind),
			CreatedAt: records.FormatDisplayTimestamp(ev.CreatedAt, actor.Timezone),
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

	recordGuide := h.buildGuideEditorView(
		r, actor, sess, "record", c.ID,
		"Record processing guide",
		"Living guidance specific to this record (overrides group, queue, and account guides). Separate from timeline comments.",
		"/records/"+url.PathEscape(c.ID),
	)
	var ctxNotes []ContextualNoteView
	if notes, nErr := h.svc.ResolveContextualNotes(r.Context(), actor, string(c.Scope.Kind), c.Scope.GroupID, facts.VendorID, c.ID, true); nErr == nil {
		activeGuideID := ""
		if recordGuide != nil {
			activeGuideID = recordGuide.NoteID
		}
		filtered := make([]domain.ContextNote, 0, len(notes))
		for _, n := range notes {
			if (activeGuideID != "" && n.ID == activeGuideID) || (n.ContextKind == "record" && n.TargetID == c.ID && strings.TrimSpace(n.Title) == "") {
				continue
			}
			filtered = append(filtered, n)
		}
		ctxNotes = toContextualNoteViews(filtered)
	}
	var guideBodyForPrompt string
	if recordGuide != nil && strings.TrimSpace(recordGuide.Body) != "" {
		guideBodyForPrompt = recordGuide.Body
	} else if qg, qErr := h.svc.GetScopeGuide(r.Context(), actor, "queue", ""); qErr == nil && qg != nil {
		guideBodyForPrompt = qg.Body
	}
	var customPromptTpls []records.PromptTemplate
	if tpls, tErr := h.svc.ListPromptTemplates(r.Context(), actor); tErr == nil {
		customPromptTpls = tpls
	}
	var primaryPrompt *PromptActionView
	var secondaryPrompts []PromptActionView
	for _, pa := range records.BuildContextualPromptActions(c, guideBodyForPrompt, customPromptTpls) {
		pv := PromptActionView{
			ID:          pa.ID,
			Label:       pa.Label,
			Description: pa.Description,
			Text:        pa.Text,
			Primary:     pa.Primary,
			IsCustom:    pa.IsCustom,
			RenderError: pa.RenderError,
		}
		if pa.Primary && primaryPrompt == nil {
			cp := pv
			primaryPrompt = &cp
		} else {
			secondaryPrompts = append(secondaryPrompts, pv)
		}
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
			CaptureProvenance:          toProvenanceView(c.CaptureProvenance, actor.Timezone),
			LastProcessingProvenance:   toProvenanceView(c.LastProcessingProvenance, actor.Timezone),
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
			UserLabels:                 facts.Labels,
			SystemLabels:               toSystemLabelViews(c.SystemLabels),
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
			RemainingUnpaidInput:       remainingUnpaidInput,
			HalfTotalInput:             halfTotalInput,
			TenthTotalInput:            tenthTotalInput,
			FundingError:               fb.fundingError,
			TotalDisplay:               totalDisp,
			WholeAllocations:           allocViews,
			Validation:                 valView,
			PotentialDuplicates:        dupViews,
			Events:                     events,
			Revisions:                  revViews,
			Actions:                    actions,
			ContextualNotes:            ctxNotes,
			Guide:                      recordGuide,
			PrimaryPromptAction:        primaryPrompt,
			SecondaryPromptActions:     secondaryPrompts,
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

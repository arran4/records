package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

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
	case action == "add_label":
		lbl := strings.TrimSpace(r.FormValue("new_label"))
		if lbl == "" {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Label name is required.", "", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(strings.ToLower(lbl), "sys:") {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "", "Labels starting with sys: are reserved for canonical workflow state.", "", http.StatusBadRequest)
			return
		}
		exists := false
		for _, curLbl := range facts.Labels {
			if strings.EqualFold(strings.TrimSpace(curLbl), lbl) {
				exists = true
				break
			}
		}
		if !exists {
			facts.Labels = append(facts.Labels, lbl)
		}
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "Added label #"+lbl+" (save draft to persist).", "", "", http.StatusOK)
		return
	case strings.HasPrefix(action, "remove_label:"):
		rm := strings.TrimSpace(strings.TrimPrefix(action, "remove_label:"))
		var kept []string
		for _, curLbl := range facts.Labels {
			if !strings.EqualFold(strings.TrimSpace(curLbl), rm) {
				kept = append(kept, curLbl)
			}
		}
		facts.Labels = kept
		h.renderRecordDetail(w, r, actor, sess, c, facts, 0, false, "Removed label #"+rm+" (save draft to persist).", "", "", http.StatusOK)
		return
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
		payerRef := domain.PartyRef{Kind: domain.PartyMember, ID: actor.AccountID}
		if rawParty := strings.TrimSpace(r.FormValue("add_payer_party")); rawParty != "" {
			if strings.HasPrefix(rawParty, "unknown:") {
				payerRef = domain.PartyRef{Kind: domain.PartyUnknown}
			} else if parsed := parsePartyKey(rawParty); parsed.Kind != "" && parsed.ID != "" {
				payerRef = parsed
			}
		}
		var amt int64
		cur := strings.TrimSpace(facts.Currency)
		if cur == "" {
			cur = "AUD"
		}
		if rawAmt := strings.TrimSpace(r.FormValue("add_payer_amount")); rawAmt != "" {
			parsedAmt, pErr := money.ParseMajorToMinor(rawAmt, cur)
			if pErr != nil || parsedAmt < 0 {
				setWebErrorCategory(w, "validation_error")
				h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
					fundingError:         "Enter a valid non-negative payment amount.",
					dormantOverallAllocs: dormantOverall,
				}, http.StatusBadRequest)
				return
			}
			amt = parsedAmt
		}
		facts.Funding = append(facts.Funding, domain.Contribution{
			Payer:       payerRef,
			AmountMinor: &amt,
			Provenance:  "explicit",
		})
		h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
			dormantOverallAllocs: dormantOverall,
		}, http.StatusOK)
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
		stagedNames := r.Form["staged_contact_name"]
		stagedEmails := r.Form["staged_contact_email"]
		stagedPhones := r.Form["staged_contact_phone"]
		stagedNotes := r.Form["staged_contact_notes"]
		type stagedContact struct {
			name, email, phone, notes string
		}
		var staged []stagedContact
		for i, rawName := range stagedNames {
			name := strings.TrimSpace(rawName)
			if name == "" {
				continue
			}
			sc := stagedContact{name: name}
			if i < len(stagedEmails) {
				sc.email = strings.TrimSpace(stagedEmails[i])
			}
			if i < len(stagedPhones) {
				sc.phone = strings.TrimSpace(stagedPhones[i])
			}
			if i < len(stagedNotes) {
				sc.notes = strings.TrimSpace(stagedNotes[i])
			}
			staged = append(staged, sc)
		}
		if len(selectedParties) == 0 && len(selectedGroups) == 0 && len(staged) == 0 {
			setWebErrorCategory(w, "validation_error")
			h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
				splitError:           "Select at least one person, contact, or group, or stage a new contact to add.",
				dormantOverallAllocs: dormantOverall,
			}, http.StatusBadRequest)
			return
		}
		contactToAcct := map[string]string{}
		if cts, cErr := h.svc.ListContacts(r.Context(), actor); cErr == nil {
			for _, ct := range cts {
				if ct.LinkedAccountID != "" {
					contactToAcct[ct.ID] = ct.LinkedAccountID
				}
			}
		}
		canonParticipant := func(ref domain.PartyRef) domain.PartyRef {
			if ref.Kind == domain.PartyContact {
				if acctID := contactToAcct[ref.ID]; acctID != "" {
					return domain.PartyRef{Kind: domain.PartyMember, ID: acctID}
				}
			}
			return ref
		}
		seedPayersIfEnabling()
		before := len(facts.Allocations)
		for _, raw := range selectedParties {
			ref := canonParticipant(parsePartyKey(raw))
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
				appendUniqueParticipant(&facts, canonParticipant(domain.PartyRef{Kind: m.PartyKind, ID: m.PartyID}))
			}
		}
		createdCount := 0
		for _, sc := range staged {
			ct, cErr := h.svc.CreateContact(r.Context(), actor, records.CreateContactInput{
				DisplayName: sc.name,
				Email:       sc.email,
				Phone:       sc.phone,
				Notes:       sc.notes,
			})
			if cErr != nil {
				setWebErrorCategory(w, classifyWebErrorCategory(httpStatusForError(cErr), cErr))
				h.renderRecordDetailWithFeedback(w, r, actor, sess, c, facts, 0, false, recordDetailFeedback{
					splitError:           cErr.Error(),
					dormantOverallAllocs: dormantOverall,
				}, httpStatusForError(cErr))
				return
			}
			createdCount++
			appendUniqueParticipant(&facts, domain.PartyRef{Kind: domain.PartyContact, ID: ct.ID})
		}
		added := len(facts.Allocations) - before
		msg := "Selected participant(s) are already in the split."
		if added > 0 && createdCount > 0 {
			msg = fmt.Sprintf("Created %d contact(s) and added %d participant(s) without changing filing scope or sharing this record.", createdCount, added)
		} else if added > 0 {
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
			Phone:       cPhone,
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

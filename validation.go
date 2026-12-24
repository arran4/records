package records

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

func partyKey(ref domain.PartyRef) string {
	return string(ref.Kind) + ":" + ref.ID
}

// ValidateAndNormalizeFacts normalizes IDs/defaults, deterministically resolves allocations
// using exact rational arithmetic, and computes blocking errors and non-blocking discrepancies.
func ValidateAndNormalizeFacts(facts *domain.RecordFacts, scope domain.Scope) domain.ValidationReport {
	report := domain.ValidationReport{
		Valid:               true,
		AllocationByParty:   map[string]int64{},
		ContributionByParty: map[string]int64{},
	}

	if facts.DocumentKind == "" {
		facts.DocumentKind = domain.KindDocument
	}
	switch facts.DocumentKind {
	case domain.KindReceipt, domain.KindInvoice, domain.KindMessage, domain.KindDocument, domain.KindOther:
	default:
		report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("invalid document_kind %q", facts.DocumentKind))
	}

	if facts.Currency == "" {
		facts.Currency = "AUD"
	} else {
		facts.Currency = strings.ToUpper(strings.TrimSpace(facts.Currency))
	}
	if err := money.ValidateCurrency(facts.Currency); err != nil {
		report.BlockingErrors = append(report.BlockingErrors, err.Error())
	}

	if facts.PaymentStatus == "" {
		facts.PaymentStatus = domain.PaymentUnknown
	}
	switch facts.PaymentStatus {
	case domain.PaymentPaid, domain.PaymentUnpaid, domain.PaymentPartial, domain.PaymentUnknown:
	default:
		report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("invalid payment_status %q", facts.PaymentStatus))
	}

	if facts.TotalMinor != nil && *facts.TotalMinor < 0 {
		report.BlockingErrors = append(report.BlockingErrors, "total_minor cannot be negative")
	}
	if facts.DiscountMinor != nil && *facts.DiscountMinor < 0 {
		report.BlockingErrors = append(report.BlockingErrors, "discount_minor cannot be negative")
	}

	facts.Title = strings.TrimSpace(facts.Title)
	facts.Labels = cleanStrings(facts.Labels)
	for _, lbl := range facts.Labels {
		if strings.HasPrefix(strings.ToLower(lbl), "sys:") {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("label %q uses reserved system prefix sys:", lbl))
		}
	}

	switch facts.Itemisation {
	case "", "complete", "partial", "summary_only", "unreadable":
	default:
		report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("invalid itemisation %q (use complete, partial, summary_only or unreadable)", facts.Itemisation))
	}
	if facts.Itemisation == "complete" && len(facts.Lines) == 0 {
		report.BlockingErrors = append(report.BlockingErrors, "itemisation is complete but no lines were supplied")
	}

	// Normalize line IDs and compute line sum.
	lineIDs := make(map[string]bool, len(facts.Lines))
	var lineSum int64
	hasAnyLineTotal := false
	hasMissingLineTotal := false
	hasPerLineAllocations := false

	for i := range facts.Lines {
		ln := &facts.Lines[i]
		if strings.TrimSpace(ln.ID) == "" {
			ln.ID = id.New()
		}
		if lineIDs[ln.ID] {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("duplicate line id %q", ln.ID))
		}
		lineIDs[ln.ID] = true

		ln.Description = strings.TrimSpace(ln.Description)
		ln.ObservedDescription = strings.TrimSpace(ln.ObservedDescription)
		ln.NormalizedName = strings.TrimSpace(ln.NormalizedName)
		if ln.Description == "" {
			if ln.NormalizedName != "" {
				ln.Description = ln.NormalizedName
			} else if ln.ObservedDescription != "" {
				ln.Description = ln.ObservedDescription
			}
		}
		if ln.Description == "" {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %d is missing description", i+1))
		}
		switch ln.Kind {
		case "", "item", "fee", "delivery", "discount", "adjustment":
		default:
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q has invalid kind %q (use item, fee, delivery, discount, or adjustment)", ln.Description, ln.Kind))
		}
		if ln.DiscountMinor != nil && *ln.DiscountMinor < 0 {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q has negative discount_minor", ln.Description))
		}
		isAdjustmentLine := ln.Kind == "discount" || ln.Kind == "adjustment"
		if ln.LineTotalMinor != nil {
			if *ln.LineTotalMinor < 0 && !isAdjustmentLine {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q has negative total (use kind='discount' or 'adjustment', or record in discount_minor)", ln.Description))
			} else {
				hasAnyLineTotal = true
				lineSum += *ln.LineTotalMinor
			}
		} else {
			hasMissingLineTotal = true
		}
		if len(ln.Allocations) > 0 {
			if ln.LineTotalMinor != nil && *ln.LineTotalMinor < 0 {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q cannot have per-line allocations on a negative total", ln.Description))
			}
			hasPerLineAllocations = true
		}
	}
	if hasAnyLineTotal {
		ls := lineSum
		report.LineSumMinor = &ls
	}

	// Validate proposed contacts (created/matched only on human approval).
	seenProposedTempIDs := make(map[string]bool, len(facts.ProposedContacts))
	for i := range facts.ProposedContacts {
		pc := &facts.ProposedContacts[i]
		pc.TempID = strings.TrimSpace(pc.TempID)
		pc.DisplayName = strings.TrimSpace(pc.DisplayName)
		pc.Email = strings.TrimSpace(strings.ToLower(pc.Email))
		pc.Notes = strings.TrimSpace(pc.Notes)
		if pc.TempID == "" {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("proposed contact %d is missing temp_id", i+1))
			continue
		}
		if seenProposedTempIDs[pc.TempID] {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("duplicate proposed contact temp_id %q", pc.TempID))
		}
		seenProposedTempIDs[pc.TempID] = true
		if pc.DisplayName == "" {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("proposed contact %q is missing display_name", pc.TempID))
		}
	}

	// Funding contributions.
	for i := range facts.Funding {
		c := &facts.Funding[i]
		if err := validatePartyRef(c.Payer, true); err != nil {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("funding %d: %v", i+1, err))
			continue
		}
		if c.AmountMinor != nil {
			if *c.AmountMinor < 0 {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("funding %d amount cannot be negative", i+1))
				continue
			}
			report.FundingSumMinor += *c.AmountMinor
			report.ContributionByParty[partyKey(c.Payer)] += *c.AmountMinor
		}
	}

	// Validate explicit split_mode (#116). Empty preserves legacy inference.
	facts.SplitMode = strings.ToLower(strings.TrimSpace(facts.SplitMode))
	switch facts.SplitMode {
	case "", "none", "overall", "per_item":
	default:
		report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("invalid split_mode %q", facts.SplitMode))
	}

	// Validate optional record-wide and per-line fee allocation policies (#100).
	validFeePolicy := func(p string) bool {
		switch p {
		case "", "payer_pays_all", "equal", "proportional_value", "proportional_quantity", "custom_shares", "percentages", "explicit_amounts":
			return true
		default:
			return false
		}
	}
	facts.FeePolicy = strings.ToLower(strings.TrimSpace(facts.FeePolicy))
	if !validFeePolicy(facts.FeePolicy) {
		report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("invalid fee_policy %q", facts.FeePolicy))
	}
	hasLineFeePolicy := false
	for i := range facts.Lines {
		facts.Lines[i].FeePolicy = strings.ToLower(strings.TrimSpace(facts.Lines[i].FeePolicy))
		if !validFeePolicy(facts.Lines[i].FeePolicy) {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q has invalid fee_policy %q", facts.Lines[i].Description, facts.Lines[i].FeePolicy))
		}
		if facts.Lines[i].FeePolicy != "" {
			hasLineFeePolicy = true
		}
	}

	// Resolve allocations deterministically by explicit split_mode (#116),
	// ensuring dormant inactive configurations never enter authoritative totals.
	usePerItem := false
	useOverall := false
	switch facts.SplitMode {
	case "none":
		// Dormant allocations are preserved untouched and excluded from calculation.
	case "per_item":
		usePerItem = true
	case "overall":
		useOverall = len(facts.Allocations) > 0
	default:
		usePerItem = hasPerLineAllocations || (hasLineFeePolicy && len(facts.Allocations) > 0)
		useOverall = !usePerItem && len(facts.Allocations) > 0
	}

	if usePerItem {
		participantValue := map[string]int64{}
		participantQty := map[string]*big.Rat{}
		participantRefs := map[string]domain.PartyRef{}
		for i := range facts.Lines {
			ln := &facts.Lines[i]
			isFee := ln.Kind == "fee" || ln.Kind == "delivery"
			effAllocs := ln.Allocations
			usedDefault := false
			if len(effAllocs) == 0 && !isFee && len(facts.Allocations) > 0 {
				effAllocs = make([]domain.Allocation, len(facts.Allocations))
				copy(effAllocs, facts.Allocations)
				usedDefault = true
			}
			if len(effAllocs) == 0 {
				continue
			}
			if ln.LineTotalMinor == nil {
				if !usedDefault {
					report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q has allocations but no line_total_minor", ln.Description))
				}
				continue
			}
			resolved, err := resolveAllocationSlice(*ln.LineTotalMinor, effAllocs)
			if err != nil {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("line %q allocations: %v", ln.Description, err))
				continue
			}
			for j := range effAllocs {
				val := resolved[j].ResolvedMinor
				if !usedDefault {
					ln.Allocations[j].LineID = ln.ID
					ln.Allocations[j].ResolvedMinor = &val
				}
				pk := partyKey(effAllocs[j].Participant)
				report.AllocationByParty[pk] += val
				report.AllocatedSumMinor += val
				if !isFee {
					participantRefs[pk] = effAllocs[j].Participant
					participantValue[pk] += val
					qtyRat, qErr := money.ParseRat(strings.TrimSpace(ln.Quantity))
					if qErr != nil || qtyRat.Sign() <= 0 {
						qtyRat = big.NewRat(1, 1)
					}
					if _, ok := participantQty[pk]; !ok {
						participantQty[pk] = new(big.Rat)
					}
					shareVal := big.NewRat(val, 1)
					lineTotRat := big.NewRat(*ln.LineTotalMinor, 1)
					if *ln.LineTotalMinor > 0 {
						frac := new(big.Rat).Quo(shareVal, lineTotRat)
						participantQty[pk].Add(participantQty[pk], new(big.Rat).Mul(qtyRat, frac))
					} else {
						participantQty[pk].Add(participantQty[pk], qtyRat)
					}
				}
			}
		}

		// Apply per-line fee_policy (falling back to record fee_policy, then inherited default
		// participants) to any unallocated fee/delivery lines using exact Hamilton rounding.
		if facts.SplitEnabled {
			for i := range facts.Lines {
				ln := &facts.Lines[i]
				if (ln.Kind != "fee" && ln.Kind != "delivery") || len(ln.Allocations) > 0 || ln.LineTotalMinor == nil || *ln.LineTotalMinor <= 0 {
					continue
				}
				policy := ln.FeePolicy
				if policy == "" {
					policy = facts.FeePolicy
				}
				var derived []domain.Allocation
				if policy != "" {
					derived = deriveFeeLineAllocations(policy, facts.Funding, participantRefs, participantValue, participantQty)
				} else if len(facts.Allocations) > 0 {
					derived = make([]domain.Allocation, len(facts.Allocations))
					copy(derived, facts.Allocations)
				}
				if len(derived) == 0 {
					continue
				}
				resolved, err := resolveAllocationSlice(*ln.LineTotalMinor, derived)
				if err != nil {
					report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("fee line %q (%s): %v", ln.Description, policy, err))
					continue
				}
				for j := range derived {
					val := resolved[j].ResolvedMinor
					pk := partyKey(derived[j].Participant)
					report.AllocationByParty[pk] += val
					report.AllocatedSumMinor += val
				}
			}
		}
	} else if useOverall {
		if facts.TotalMinor == nil {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "allocation_missing_total",
				Category: "financial",
				Message:  "Whole-expense allocations exist, but purchase total is unknown",
			})
			report.HasFinancialMismatch = true
		} else {
			resolved, err := resolveAllocationSlice(*facts.TotalMinor, facts.Allocations)
			if err != nil {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("allocations: %v", err))
			} else {
				for j := range facts.Allocations {
					val := resolved[j].ResolvedMinor
					facts.Allocations[j].ResolvedMinor = &val
					pk := partyKey(facts.Allocations[j].Participant)
					report.AllocationByParty[pk] += val
					report.AllocatedSumMinor += val
				}
			}
		}
	}

	// Validate asset proposals.
	seenAssetLines := map[string]bool{}
	for i := range facts.AssetProposals {
		ap := &facts.AssetProposals[i]
		if ap.LineID == "" {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("asset proposal %d is missing line_id", i+1))
			continue
		}
		if len(facts.Lines) > 0 && !lineIDs[ap.LineID] {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("asset proposal references unknown line_id %q", ap.LineID))
		}
		if seenAssetLines[ap.LineID] {
			report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("duplicate asset proposal for line_id %q", ap.LineID))
		}
		seenAssetLines[ap.LineID] = true
		if ap.Promote {
			if strings.TrimSpace(ap.Name) == "" {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("asset proposal for line %q requires a name", ap.LineID))
			}
			if ap.Owner.Kind == "" {
				ap.Owner = domain.PartyRef{Kind: domain.PartyUnknown, Label: "Unknown"}
			}
			if err := validatePartyRef(ap.Owner, true); err != nil {
				report.BlockingErrors = append(report.BlockingErrors, fmt.Sprintf("asset owner for %q: %v", ap.Name, err))
			}
		}
	}

	// Completeness checks for receipt / invoice.
	isPurchaseDoc := facts.DocumentKind == domain.KindReceipt || facts.DocumentKind == domain.KindInvoice
	if isPurchaseDoc {
		if strings.TrimSpace(facts.VendorName) == "" {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "missing_vendor",
				Category: "completeness",
				Message:  "Merchant / vendor name is missing",
			})
		}
		if strings.TrimSpace(facts.RecordDate) == "" {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "missing_record_date",
				Category: "completeness",
				Message:  "Receipt / invoice date is missing",
			})
		}
		if facts.TotalMinor == nil {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "missing_total",
				Category: "completeness",
				Message:  "Purchase total is unknown",
			})
			if facts.SplitEnabled {
				report.HasFinancialMismatch = true
			}
		}
	}

	if isPurchaseDoc {
		switch {
		case len(facts.Lines) == 0 && facts.Itemisation != "summary_only" && facts.Itemisation != "unreadable":
			report.Warnings = append(report.Warnings, domain.Discrepancy{
				Code:     "missing_line_items",
				Category: "completeness",
				Message:  "No purchased lines were extracted; itemise legible lines, or set itemisation to summary_only/unreadable",
			})
		case facts.Itemisation == "partial":
			report.Warnings = append(report.Warnings, domain.Discrepancy{
				Code:     "partial_itemisation",
				Category: "completeness",
				Message:  "Itemisation is partial; some purchased lines are missing or illegible",
			})
		}
	}

	// Line sum check when total and lines are present.
	if facts.TotalMinor != nil && hasAnyLineTotal {
		if hasMissingLineTotal {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "incomplete_line_totals",
				Category: "financial",
				Message:  "Some line items are missing totals",
				Expected: money.FormatMinor(*facts.TotalMinor, facts.Currency),
				Observed: money.FormatMinor(lineSum, facts.Currency),
			})
			if facts.SplitEnabled {
				report.HasFinancialMismatch = true
			}
		} else {
			tax := int64(0)
			if facts.TaxMinor != nil {
				tax = *facts.TaxMinor
			}
			disc := int64(0)
			if facts.DiscountMinor != nil {
				disc = *facts.DiscountMinor
			}
			// Accept tax-exclusive (lines+tax-discount) and tax-inclusive (lines-discount) totals without double counting tax.
			if lineSum != *facts.TotalMinor && (lineSum+tax-disc) != *facts.TotalMinor && (lineSum-disc) != *facts.TotalMinor {
				report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
					Code:     "line_total_mismatch",
					Category: "financial",
					Message:  "Sum of itemized lines does not equal document total",
					Expected: money.FormatMinor(*facts.TotalMinor, facts.Currency),
					Observed: money.FormatMinor(lineSum, facts.Currency),
				})
				if facts.SplitEnabled {
					report.HasFinancialMismatch = true
				}
			}
		}
	}

	// Funding vs total check if funding was supplied on a paid receipt.
	if facts.TotalMinor != nil && len(facts.Funding) > 0 && report.FundingSumMinor != *facts.TotalMinor {
		report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
			Code:     "funding_total_mismatch",
			Category: "financial",
			Message:  "Sum of funding contributions does not equal document total",
			Expected: money.FormatMinor(*facts.TotalMinor, facts.Currency),
			Observed: money.FormatMinor(report.FundingSumMinor, facts.Currency),
		})
		if facts.SplitEnabled {
			report.HasFinancialMismatch = true
		}
	}

	// Strict split-expense validation (independent of filing scope).
	if facts.SplitEnabled {
		if facts.PaymentStatus == domain.PaymentUnpaid || facts.PaymentStatus == domain.PaymentUnknown {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "split_unpaid_or_unknown",
				Category: "financial",
				Message:  "Split expense has unpaid or unknown payment status",
				Expected: string(domain.PaymentPaid),
				Observed: string(facts.PaymentStatus),
			})
			report.HasFinancialMismatch = true
		}
		if len(facts.Funding) == 0 && facts.TotalMinor != nil {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "split_missing_funding",
				Category: "financial",
				Message:  "Split expense has no recorded payer contributions",
				Expected: money.FormatMinor(*facts.TotalMinor, facts.Currency),
				Observed: money.FormatMinor(0, facts.Currency),
			})
			report.HasFinancialMismatch = true
		}
		hasActiveAllocs := (usePerItem && (hasPerLineAllocations || len(facts.Allocations) > 0)) || (useOverall && len(facts.Allocations) > 0)
		if !hasActiveAllocs {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "split_missing_allocations",
				Category: "financial",
				Message:  "Split expense is enabled, but no allocations are specified",
			})
			report.HasFinancialMismatch = true
		} else if facts.TotalMinor != nil && report.AllocatedSumMinor != *facts.TotalMinor {
			report.Discrepancies = append(report.Discrepancies, domain.Discrepancy{
				Code:     "allocation_total_mismatch",
				Category: "financial",
				Message:  "Sum of resolved allocations does not equal document total",
				Expected: money.FormatMinor(*facts.TotalMinor, facts.Currency),
				Observed: money.FormatMinor(report.AllocatedSumMinor, facts.Currency),
			})
			report.HasFinancialMismatch = true
		}
	}

	report.Valid = len(report.BlockingErrors) == 0 && len(report.Discrepancies) == 0
	return report
}

func resolveAllocationSlice(targetMinor int64, allocs []domain.Allocation) ([]money.AllocationResult, error) {
	inputs := make([]money.AllocationInput, len(allocs))
	for i, a := range allocs {
		if err := validatePartyRef(a.Participant, false); err != nil {
			return nil, fmt.Errorf("participant %d: %w", i+1, err)
		}
		inputs[i] = money.AllocationInput{
			PartyKey: partyKey(a.Participant),
			Method:   money.AllocationMethod(a.Method),
			Value:    a.Value,
		}
	}
	return money.ResolveAllocations(targetMinor, inputs)
}

func validatePartyRef(ref domain.PartyRef, allowUnknown bool) error {
	switch ref.Kind {
	case domain.PartyMember, domain.PartyContact, domain.PartyGroup:
		if strings.TrimSpace(ref.ID) == "" {
			return fmt.Errorf("party kind %q requires non-empty id", ref.Kind)
		}
		return nil
	case domain.PartyUnknown:
		if !allowUnknown {
			return fmt.Errorf("party kind 'unknown' is not allowed here")
		}
		return nil
	default:
		return fmt.Errorf("invalid party kind %q", ref.Kind)
	}
}

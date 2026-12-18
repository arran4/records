package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

func (s *Service) GetGroupLedger(ctx context.Context, actor *domain.Actor, groupID string) (*domain.Ledger, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
		return nil, err
	}
	g, err := s.loadGroupByID(ctx, s.db, groupID, actor.AccountID)
	if err != nil {
		return nil, err
	}

	ledger := &domain.Ledger{
		GroupID:           groupID,
		GroupDisplayName:  g.DisplayName,
		Balances:          []domain.PartyBalance{},
		PairwiseSummaries: []domain.PairwiseDebt{},
		UnresolvedCaseIDs: []string{},
		UnresolvedCases:   []domain.UnresolvedLedgerCase{},
		Repayments:        []domain.Repayment{},
	}

	type curParty struct {
		currency string
		partyKey string
	}
	acc := map[curParty]*domain.PartyBalance{}
	partyRefs := map[string]domain.PartyRef{}

	getBucket := func(currency string, ref domain.PartyRef) *domain.PartyBalance {
		pk := partyKey(ref)
		if _, ok := partyRefs[pk]; !ok {
			partyRefs[pk] = ref
		}
		k := curParty{currency: currency, partyKey: pk}
		b, ok := acc[k]
		if !ok {
			b = &domain.PartyBalance{
				Party:    partyRefs[pk],
				Currency: currency,
			}
			acc[k] = b
		}
		return b
	}

	extraWhere := ""
	if actor.Kind == domain.ActorAgent {
		extraWhere = ` AND ` + agentCaseEligibilitySQL
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.vendor_name, c.record_date, c.currency, c.total_minor, c.financial_unresolved, c.discrepancy_summary_json,
		       r.facts_json, r.validation_json
		FROM cases c
		JOIN case_revisions r ON r.id = c.approved_revision_id
		WHERE c.scope_kind = 'group'
		  AND c.group_id = ?
		  AND c.approved_revision_id IS NOT NULL
		  AND c.approval_state IN ('approved', 'approved_with_discrepancy')
		  AND c.split_enabled = 1`+extraWhere+`
		ORDER BY c.record_date ASC, c.created_at ASC
	`, groupID)
	if err != nil {
		return nil, fmt.Errorf("query group ledger cases: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var caseID, vendorName, recDate, currency, discJSON, factsJSON, valJSON string
		var total sql.NullInt64
		var finUnres int
		if err := rows.Scan(&caseID, &vendorName, &recDate, &currency, &total, &finUnres, &discJSON, &factsJSON, &valJSON); err != nil {
			return nil, err
		}
		if finUnres != 0 {
			var discs []domain.Discrepancy
			_ = json.Unmarshal([]byte(discJSON), &discs)
			var totPtr *int64
			if total.Valid {
				v := total.Int64
				totPtr = &v
			}
			ledger.UnresolvedCaseIDs = append(ledger.UnresolvedCaseIDs, caseID)
			ledger.UnresolvedCases = append(ledger.UnresolvedCases, domain.UnresolvedLedgerCase{
				CaseID:        caseID,
				VendorName:    vendorName,
				RecordDate:    recDate,
				Currency:      currency,
				TotalMinor:    totPtr,
				Discrepancies: discs,
			})
			continue
		}

		var facts domain.RecordFacts
		var val domain.ValidationReport
		_ = json.Unmarshal([]byte(factsJSON), &facts)
		_ = json.Unmarshal([]byte(valJSON), &val)
		if facts.Currency != "" {
			currency = facts.Currency
		}

		for _, c := range facts.Funding {
			if c.AmountMinor != nil {
				b := getBucket(currency, c.Payer)
				b.ContributedMinor += *c.AmountMinor
			}
		}

		if len(facts.Allocations) > 0 {
			for _, a := range facts.Allocations {
				if a.ResolvedMinor != nil {
					b := getBucket(currency, a.Participant)
					b.AllocatedMinor += *a.ResolvedMinor
				}
			}
		} else {
			for _, ln := range facts.Lines {
				for _, a := range ln.Allocations {
					if a.ResolvedMinor != nil {
						b := getBucket(currency, a.Participant)
						b.AllocatedMinor += *a.ResolvedMinor
					}
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	// Apply group repayments.
	repRows, err := s.db.QueryContext(ctx, `
		SELECT id, group_id, from_party_kind, from_party_id, to_party_kind, to_party_id,
		       currency, amount_minor, COALESCE(linked_case_id, ''), repaid_at, reference, note,
		       recorded_by_actor_id, origin_instance_id, created_at
		FROM repayments
		WHERE group_id = ?
		ORDER BY repaid_at DESC, created_at DESC
	`, groupID)
	if err != nil {
		return nil, fmt.Errorf("query repayments: %w", err)
	}
	defer repRows.Close()

	for repRows.Next() {
		var rep domain.Repayment
		var fpk, fpid, tpk, tpid string
		if err := repRows.Scan(
			&rep.ID, &rep.GroupID, &fpk, &fpid, &tpk, &tpid,
			&rep.Currency, &rep.AmountMinor, &rep.LinkedCaseID, &rep.RepaidAt, &rep.Reference, &rep.Note,
			&rep.RecordedByID, &rep.OriginInstanceID, &rep.CreatedAt,
		); err != nil {
			return nil, err
		}
		rep.From = domain.PartyRef{Kind: domain.PartyKind(fpk), ID: fpid}
		rep.To = domain.PartyRef{Kind: domain.PartyKind(tpk), ID: tpid}
		ledger.Repayments = append(ledger.Repayments, rep)

		fb := getBucket(rep.Currency, rep.From)
		fb.RepaidOutMinor += rep.AmountMinor

		tb := getBucket(rep.Currency, rep.To)
		tb.RepaidInMinor += rep.AmountMinor
	}
	if err := repRows.Err(); err != nil {
		return nil, err
	}
	_ = repRows.Close()

	for i := range ledger.Repayments {
		ledger.Repayments[i].From = s.resolvePartyLabel(ctx, s.db, ledger.Repayments[i].From)
		ledger.Repayments[i].To = s.resolvePartyLabel(ctx, s.db, ledger.Repayments[i].To)
	}

	byCur := map[string][]domain.PartyBalance{}
	for _, b := range acc {
		b.Party = s.resolvePartyLabel(ctx, s.db, b.Party)
		b.NetMinor = b.ContributedMinor - b.AllocatedMinor + b.RepaidOutMinor - b.RepaidInMinor
		ledger.Balances = append(ledger.Balances, *b)
		byCur[b.Currency] = append(byCur[b.Currency], *b)
	}

	sort.Slice(ledger.Balances, func(i, j int) bool {
		if ledger.Balances[i].Currency != ledger.Balances[j].Currency {
			return ledger.Balances[i].Currency < ledger.Balances[j].Currency
		}
		return partyKey(ledger.Balances[i].Party) < partyKey(ledger.Balances[j].Party)
	})

	multiPartyNoteNeeded := false
	for cur, list := range byCur {
		var debtors, creditors []domain.PartyBalance
		for _, b := range list {
			if b.NetMinor < 0 {
				debtors = append(debtors, b)
			} else if b.NetMinor > 0 {
				creditors = append(creditors, b)
			}
		}
		if len(debtors) == 1 && len(creditors) == 1 && -debtors[0].NetMinor == creditors[0].NetMinor {
			ledger.PairwiseSummaries = append(ledger.PairwiseSummaries, domain.PairwiseDebt{
				Currency:    cur,
				Debtor:      debtors[0].Party,
				Creditor:    creditors[0].Party,
				AmountMinor: creditors[0].NetMinor,
			})
		} else if len(debtors) > 1 || len(creditors) > 1 {
			multiPartyNoteNeeded = true
		}
	}
	if multiPartyNoteNeeded {
		ledger.Note = "Multi-creditor or multi-debtor balances are shown per participant without synthetic pro-rata routing."
	}

	return ledger, nil
}

type RecordRepaymentInput struct {
	From         domain.PartyRef `json:"from"`
	To           domain.PartyRef `json:"to"`
	Currency     string          `json:"currency"`
	AmountMinor  int64           `json:"amount_minor"`
	LinkedCaseID string          `json:"case_id,omitempty"`
	RepaidAt     string          `json:"repaid_at,omitempty"`
	Reference    string          `json:"reference,omitempty"`
	Note         string          `json:"note,omitempty"`
}

func (s *Service) RecordRepayment(ctx context.Context, actor *domain.Actor, groupID string, in RecordRepaymentInput) (*domain.Repayment, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if err := validatePartyRef(in.From, false); err != nil {
		return nil, domain.ValidationError("invalid_from_party", err.Error(), nil)
	}
	if err := validatePartyRef(in.To, false); err != nil {
		return nil, domain.ValidationError("invalid_to_party", err.Error(), nil)
	}
	if partyKey(in.From) == partyKey(in.To) {
		return nil, domain.ValidationError("same_party", "repayment from and to parties must differ", nil)
	}
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	if cur == "" {
		cur = "AUD"
	}
	if err := money.ValidateCurrency(cur); err != nil {
		return nil, domain.ValidationError("invalid_currency", err.Error(), nil)
	}
	if in.AmountMinor <= 0 {
		return nil, domain.ValidationError("invalid_amount", "amount_minor must be greater than 0", nil)
	}

	var rep *domain.Repayment
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireGroupAccess(ctx, tx, actor, groupID); err != nil {
			return err
		}
		var linkedArg any = nil
		if strings.TrimSpace(in.LinkedCaseID) != "" {
			var cScope, cGid string
			err := tx.QueryRowContext(ctx, `SELECT scope_kind, COALESCE(group_id, '') FROM cases WHERE id = ?`, in.LinkedCaseID).Scan(&cScope, &cGid)
			if err != nil || cScope != string(domain.ScopeGroup) || cGid != groupID {
				return domain.ValidationError("invalid_linked_case", "linked case does not belong to this group", nil)
			}
			linkedArg = in.LinkedCaseID
		}

		now := nowUTC()
		repaidAt := strings.TrimSpace(in.RepaidAt)
		if repaidAt == "" {
			repaidAt = now[:10]
		}
		repID := id.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO repayments (
				id, group_id, from_party_kind, from_party_id, to_party_kind, to_party_id,
				currency, amount_minor, linked_case_id, repaid_at, reference, note,
				recorded_by_actor_id, origin_instance_id, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, repID, groupID, string(in.From.Kind), in.From.ID, string(in.To.Kind), in.To.ID,
			cur, in.AmountMinor, linkedArg, repaidAt, strings.TrimSpace(in.Reference), strings.TrimSpace(in.Note),
			actor.AccountID, s.instanceID, now,
		); err != nil {
			return fmt.Errorf("insert repayment: %w", err)
		}

		if in.LinkedCaseID != "" {
			if err := s.appendEventTx(ctx, tx, in.LinkedCaseID, "", "", actor, "repayment_recorded", in.Note, map[string]any{
				"repayment_id": repID,
				"currency":     cur,
				"amount_minor": in.AmountMinor,
				"from":         in.From,
				"to":           in.To,
			}, now); err != nil {
				return err
			}
		}

		rep = &domain.Repayment{
			ID:               repID,
			GroupID:          groupID,
			From:             s.resolvePartyLabel(ctx, tx, in.From),
			To:               s.resolvePartyLabel(ctx, tx, in.To),
			Currency:         cur,
			AmountMinor:      in.AmountMinor,
			LinkedCaseID:     in.LinkedCaseID,
			RepaidAt:         repaidAt,
			Reference:        strings.TrimSpace(in.Reference),
			Note:             strings.TrimSpace(in.Note),
			RecordedByID:     actor.AccountID,
			OriginInstanceID: s.instanceID,
			CreatedAt:        now,
		}
		return nil
	})
	return rep, err
}

package records

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

func (s *Records) GetGroupLedger(ctx context.Context, actor *domain.Actor, groupID string) (*domain.Ledger, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}

	var ledger *domain.Ledger
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := requireGroupAccess(ctx, q, actor, groupID); err != nil {
			return err
		}
		g, err := s.loadGroupByID(ctx, q, groupID, actor.AccountID)
		if err != nil {
			return err
		}

		l := &domain.Ledger{
			GroupID:           groupID,
			GroupDisplayName:  g.DisplayName,
			PartialView:       actor.Kind == domain.ActorAgent,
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
		contactToAcct := loadContactToAccountMapTx(ctx, q)
		contactToMerged := loadContactToMergedMapTx(ctx, q)

		getBucket := func(currency string, ref domain.PartyRef) *domain.PartyBalance {
			ref = canonicalizePartyRef(ref, contactToAcct, contactToMerged)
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

		var agentOnly int64
		if actor.Kind == domain.ActorAgent {
			agentOnly = 1
		}
		splitRows, err := q.ListApprovedSplitCasesForGroup(ctx, sqlc.ListApprovedSplitCasesForGroupParams{
			GroupID:   nullStr(groupID),
			AgentOnly: agentOnly,
		})
		if err != nil {
			return fmt.Errorf("query group ledger cases: %w", err)
		}

		for _, r := range splitRows {
			if r.FinancialUnresolved != 0 {
				var discs []domain.Discrepancy
				_ = json.Unmarshal([]byte(r.DiscrepancySummaryJson), &discs)
				var totPtr *int64
				if r.TotalMinor.Valid {
					v := r.TotalMinor.Int64
					totPtr = &v
				}
				l.UnresolvedCaseIDs = append(l.UnresolvedCaseIDs, r.ID)
				l.UnresolvedCases = append(l.UnresolvedCases, domain.UnresolvedLedgerCase{
					CaseID:        r.ID,
					VendorName:    r.VendorName,
					RecordDate:    r.RecordDate,
					Currency:      r.Currency,
					TotalMinor:    totPtr,
					Discrepancies: discs,
				})
				continue
			}

			var facts domain.RecordFacts
			_ = json.Unmarshal([]byte(r.FactsJson), &facts)
			currency := r.Currency
			if facts.Currency != "" {
				currency = facts.Currency
			}

			refsByKey := map[string]domain.PartyRef{}
			recordRef := func(ref domain.PartyRef) {
				if ref.Kind == "" || ref.ID == "" {
					return
				}
				pk := partyKey(ref)
				if _, ok := refsByKey[pk]; !ok {
					refsByKey[pk] = ref
				}
			}
			for _, c := range facts.Funding {
				recordRef(c.Payer)
				if c.AmountMinor != nil {
					b := getBucket(currency, c.Payer)
					b.ContributedMinor += *c.AmountMinor
				}
			}
			for _, a := range facts.Allocations {
				recordRef(a.Participant)
			}
			for _, ln := range facts.Lines {
				for _, a := range ln.Allocations {
					recordRef(a.Participant)
				}
			}

			// Recompute authoritative effective allocations via the same validation
			// engine used on approval/preview so inherited lines, fee policies,
			// explicit split modes, and legacy revisions match without trusting
			// stale or dormant ResolvedMinor values (#116).
			effVal := ValidateAndNormalizeFacts(&facts, domain.Scope{Kind: domain.ScopeGroup, GroupID: groupID})
			pks := make([]string, 0, len(effVal.AllocationByParty))
			for pk := range effVal.AllocationByParty {
				pks = append(pks, pk)
			}
			sort.Strings(pks)
			for _, pk := range pks {
				ref, ok := refsByKey[pk]
				if !ok {
					if parts := strings.SplitN(pk, ":", 2); len(parts) == 2 {
						ref = domain.PartyRef{Kind: domain.PartyKind(parts[0]), ID: parts[1]}
					} else {
						continue
					}
				}
				b := getBucket(currency, ref)
				b.AllocatedMinor += effVal.AllocationByParty[pk]
			}
		}

		repRows, err := q.ListRepaymentsForGroup(ctx, sqlc.ListRepaymentsForGroupParams{
			GroupID:   groupID,
			AgentOnly: agentOnly,
		})
		if err != nil {
			return fmt.Errorf("query repayments: %w", err)
		}

		for _, r := range repRows {
			rep := domain.Repayment{
				ID:               r.ID,
				GroupID:          r.GroupID,
				From:             s.resolvePartyLabel(ctx, q, domain.PartyRef{Kind: domain.PartyKind(r.FromPartyKind), ID: r.FromPartyID}),
				To:               s.resolvePartyLabel(ctx, q, domain.PartyRef{Kind: domain.PartyKind(r.ToPartyKind), ID: r.ToPartyID}),
				Currency:         r.Currency,
				AmountMinor:      r.AmountMinor,
				LinkedCaseID:     r.LinkedCaseID,
				RepaidAt:         r.RepaidAt,
				Reference:        r.Reference,
				Note:             r.Note,
				RecordedByID:     r.RecordedByActorID,
				OriginInstanceID: r.OriginInstanceID,
				CreatedAt:        r.CreatedAt,
			}
			l.Repayments = append(l.Repayments, rep)

			fb := getBucket(rep.Currency, rep.From)
			fb.RepaidOutMinor += rep.AmountMinor

			tb := getBucket(rep.Currency, rep.To)
			tb.RepaidInMinor += rep.AmountMinor
		}

		byCur := map[string][]domain.PartyBalance{}
		for _, b := range acc {
			b.Party = s.resolvePartyLabel(ctx, q, b.Party)
			b.NetMinor = b.ContributedMinor - b.AllocatedMinor + b.RepaidOutMinor - b.RepaidInMinor
			l.Balances = append(l.Balances, *b)
			byCur[b.Currency] = append(byCur[b.Currency], *b)
		}

		sort.Slice(l.Balances, func(i, j int) bool {
			if l.Balances[i].Currency != l.Balances[j].Currency {
				return l.Balances[i].Currency < l.Balances[j].Currency
			}
			return partyKey(l.Balances[i].Party) < partyKey(l.Balances[j].Party)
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
				l.PairwiseSummaries = append(l.PairwiseSummaries, domain.PairwiseDebt{
					Currency:    cur,
					Debtor:      debtors[0].Party,
					Creditor:    creditors[0].Party,
					AmountMinor: creditors[0].NetMinor,
				})
			} else if len(debtors) > 1 || len(creditors) > 1 {
				multiPartyNoteNeeded = true
			}
		}
		var notes []string
		if l.PartialView {
			notes = append(notes, "Agent ledger view includes only agent-eligible cases and eligible repayments.")
		}
		if multiPartyNoteNeeded {
			notes = append(notes, "Multi-creditor or multi-debtor balances are shown per participant without synthetic pro-rata routing.")
		}
		l.Note = strings.Join(notes, " ")
		ledger = l
		return nil
	})
	return ledger, err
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

func (s *Records) RecordRepayment(ctx context.Context, actor *domain.Actor, groupID string, in RecordRepaymentInput) (*domain.Repayment, error) {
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
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := requireGroupAccess(ctx, q, actor, groupID); err != nil {
			return err
		}
		if strings.TrimSpace(in.LinkedCaseID) != "" {
			cs, err := q.GetCaseScopeByID(ctx, in.LinkedCaseID)
			if err != nil || cs.ScopeKind != string(domain.ScopeGroup) || cs.GroupID != groupID {
				return domain.ValidationError("invalid_linked_case", "linked case does not belong to this group", nil)
			}
		}

		now := nowUTC()
		repaidAt := strings.TrimSpace(in.RepaidAt)
		if repaidAt == "" {
			repaidAt = now[:10]
		}
		repID := id.New()
		if err := q.InsertRepayment(ctx, sqlc.InsertRepaymentParams{
			ID:                repID,
			GroupID:           groupID,
			FromPartyKind:     string(in.From.Kind),
			FromPartyID:       in.From.ID,
			ToPartyKind:       string(in.To.Kind),
			ToPartyID:         in.To.ID,
			Currency:          cur,
			AmountMinor:       in.AmountMinor,
			LinkedCaseID:      nullStr(in.LinkedCaseID),
			RepaidAt:          repaidAt,
			Reference:         strings.TrimSpace(in.Reference),
			Note:              strings.TrimSpace(in.Note),
			RecordedByActorID: actor.AccountID,
			OriginInstanceID:  s.instanceID,
			CreatedAt:         now,
		}); err != nil {
			return fmt.Errorf("insert repayment: %w", err)
		}

		if in.LinkedCaseID != "" {
			if err := s.appendEventTx(ctx, q, in.LinkedCaseID, "", "", actor, "repayment_recorded", in.Note, map[string]any{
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
			From:             s.resolvePartyLabel(ctx, q, in.From),
			To:               s.resolvePartyLabel(ctx, q, in.To),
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

func loadContactToAccountMapTx(ctx context.Context, q *sqlc.Queries) map[string]string {
	m := map[string]string{}
	rows, err := q.ListAllLinkedContacts(ctx)
	if err != nil {
		return m
	}
	for _, r := range rows {
		if r.LinkedAccountID.Valid && r.LinkedAccountID.String != "" {
			m[r.ID] = r.LinkedAccountID.String
		}
	}
	return m
}

func loadContactToMergedMapTx(ctx context.Context, q *sqlc.Queries) map[string]string {
	m := map[string]string{}
	rows, err := q.ListMergedContacts(ctx)
	if err != nil {
		return m
	}
	for _, r := range rows {
		if r.MergedIntoContactID.Valid && r.MergedIntoContactID.String != "" {
			m[r.ID] = r.MergedIntoContactID.String
		}
	}
	return m
}

// canonicalizePartyRef resolves merged provisional contact tombstones to their
// canonical contact and collapses a contact linked to an account into its
// canonical member identity so identities are never double-counted (#125).
func canonicalizePartyRef(ref domain.PartyRef, contactToAccount, contactToMerged map[string]string) domain.PartyRef {
	if ref.Kind != domain.PartyContact {
		return ref
	}
	curID := ref.ID
	seen := map[string]bool{}
	for i := 0; i < 8 && curID != ""; i++ {
		next := contactToMerged[curID]
		if next == "" || seen[next] {
			break
		}
		seen[curID] = true
		curID = next
	}
	if curID != ref.ID {
		ref = domain.PartyRef{Kind: domain.PartyContact, ID: curID}
	}
	if acctID := contactToAccount[ref.ID]; acctID != "" {
		return domain.PartyRef{Kind: domain.PartyMember, ID: acctID, Label: ref.Label}
	}
	return ref
}

package records

import (
	"context"
	"math/big"
	"sort"
	"strings"

	"github.com/arran4/records/internal/domain"
)

// AllocationPreviewInput specifies a side-effect-free split/funding preview request (#52).
type AllocationPreviewInput struct {
	Facts domain.RecordFacts `json:"facts"`
	Scope domain.Scope       `json:"scope"`
}

// AllocationPreviewOutput returns deterministic minor-unit calculations shared
// across SSR, REST, and MCP without modifying any database state.
type AllocationPreviewOutput struct {
	Currency            string                  `json:"currency"`
	TotalMinor          *int64                  `json:"total_minor,omitempty"`
	FundedMinor         int64                   `json:"funded_minor"`
	AllocatedMinor      int64                   `json:"allocated_minor"`
	DifferenceMinor     *int64                  `json:"difference_minor,omitempty"`
	FeePolicy           string                  `json:"fee_policy,omitempty"`
	AllocationByParty   map[string]int64        `json:"allocation_by_party"`
	ContributionByParty map[string]int64        `json:"contribution_by_party"`
	NetByParty          map[string]int64        `json:"net_by_party"`
	Validation          domain.ValidationReport `json:"validation"`
}

// CalculateAllocationPreview runs exact minor-unit validation, fee allocation policy
// resolution, and per-party net calculation with zero side effects.
func CalculateAllocationPreview(in AllocationPreviewInput) AllocationPreviewOutput {
	facts := in.Facts
	// Clone lines & allocations so caller structs are never mutated unexpectedly.
	if len(facts.Lines) > 0 {
		lines := make([]domain.LineItem, len(facts.Lines))
		for i, ln := range facts.Lines {
			if len(ln.Allocations) > 0 {
				ln.Allocations = append([]domain.Allocation(nil), ln.Allocations...)
			}
			lines[i] = ln
		}
		facts.Lines = lines
	}
	if len(facts.Allocations) > 0 {
		facts.Allocations = append([]domain.Allocation(nil), facts.Allocations...)
	}
	if len(facts.Funding) > 0 {
		facts.Funding = append([]domain.Contribution(nil), facts.Funding...)
	}

	report := ValidateAndNormalizeFacts(&facts, in.Scope)
	net := map[string]int64{}
	for pk, contrib := range report.ContributionByParty {
		net[pk] += contrib
	}
	for pk, alloc := range report.AllocationByParty {
		net[pk] -= alloc
	}
	var diff *int64
	if facts.TotalMinor != nil {
		d := *facts.TotalMinor - report.FundingSumMinor
		diff = &d
	}
	return AllocationPreviewOutput{
		Currency:            facts.Currency,
		TotalMinor:          facts.TotalMinor,
		FundedMinor:         report.FundingSumMinor,
		AllocatedMinor:      report.AllocatedSumMinor,
		DifferenceMinor:     diff,
		FeePolicy:           facts.FeePolicy,
		AllocationByParty:   report.AllocationByParty,
		ContributionByParty: report.ContributionByParty,
		NetByParty:          net,
		Validation:          report,
	}
}

func deriveFeeLineAllocations(policy string, funding []domain.Contribution, refs map[string]domain.PartyRef, valueByParty map[string]int64, qtyByParty map[string]*big.Rat) []domain.Allocation {
	switch policy {
	case "payer_pays_all":
		payerTotals := map[string]int64{}
		payerRefs := map[string]domain.PartyRef{}
		for _, fn := range funding {
			if fn.AmountMinor == nil || *fn.AmountMinor <= 0 || fn.Payer.Kind == "" || fn.Payer.ID == "" {
				continue
			}
			pk := partyKey(fn.Payer)
			payerTotals[pk] += *fn.AmountMinor
			payerRefs[pk] = fn.Payer
		}
		keys := sortedKeysInt64(payerTotals)
		out := make([]domain.Allocation, 0, len(keys))
		for _, pk := range keys {
			out = append(out, domain.Allocation{
				Participant: payerRefs[pk],
				Method:      "shares",
				Value:       big.NewInt(payerTotals[pk]).String(),
			})
		}
		return out
	case "equal":
		keys := sortedKeysRef(refs)
		out := make([]domain.Allocation, 0, len(keys))
		for _, pk := range keys {
			out = append(out, domain.Allocation{
				Participant: refs[pk],
				Method:      "shares",
				Value:       "1",
			})
		}
		return out
	case "proportional_value":
		keys := sortedKeysRef(refs)
		var out []domain.Allocation
		for _, pk := range keys {
			if valueByParty[pk] > 0 {
				out = append(out, domain.Allocation{
					Participant: refs[pk],
					Method:      "shares",
					Value:       big.NewInt(valueByParty[pk]).String(),
				})
			}
		}
		return out
	case "proportional_quantity":
		keys := sortedKeysRef(refs)
		var out []domain.Allocation
		for _, pk := range keys {
			q := qtyByParty[pk]
			if q != nil && q.Sign() > 0 {
				out = append(out, domain.Allocation{
					Participant: refs[pk],
					Method:      "shares",
					Value:       q.FloatString(6),
				})
			}
		}
		return out
	default:
		// custom_shares / percentages / explicit_amounts expect explicit per-line allocations.
		return nil
	}
}

func sortedKeysRef(m map[string]domain.PartyRef) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedKeysInt64(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// AccountBalancesOutput summarizes strictly currency-isolated balances across
// authorized groups and authorized private (uncategorized) split records (#52).
type AccountBalancesOutput struct {
	PartialView     bool                  `json:"partial_view"`
	GroupLedgers    []domain.Ledger       `json:"group_ledgers"`
	PrivateBalances []domain.PartyBalance `json:"private_balances"`
}

// GetAccountBalances returns read-only authorized balances across accessible groups
// and private split records, strictly bucketed by currency (never converted or mixed).
func (s *Records) GetAccountBalances(ctx context.Context, actor *domain.Actor) (*AccountBalancesOutput, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	out := &AccountBalancesOutput{
		PartialView:     actor.Kind == domain.ActorAgent && actor.HasGroupFilter,
		GroupLedgers:    []domain.Ledger{},
		PrivateBalances: []domain.PartyBalance{},
	}
	groups, err := s.ListGroups(ctx, actor)
	if err == nil {
		for _, g := range groups {
			if l, lErr := s.GetGroupLedger(ctx, actor, g.ID); lErr == nil && l != nil {
				if l.PartialView {
					out.PartialView = true
				}
				out.GroupLedgers = append(out.GroupLedgers, *l)
			}
		}
	}

	// Private (uncategorized) approved split records strictly within caller's scope.
	if actor.CanAccessUncategorized() {
		res, lErr := s.ListCases(ctx, actor, ListCasesFilter{
			View:          "uncategorized",
			ApprovalState: "filed",
			Limit:         100,
		})
		if lErr == nil {
			type curKey struct{ cur, party string }
			buckets := map[curKey]*domain.PartyBalance{}
			contactToAcct := loadContactToAccountMapTx(ctx, s.q)
			contactToMerged := loadContactToMergedMapTx(ctx, s.q)
			for _, c := range res.Items {
				if !c.Facts.SplitEnabled || c.FinancialUnresolved {
					continue
				}
				calc := CalculateAllocationPreview(AllocationPreviewInput{
					Facts: c.Facts,
					Scope: c.Scope,
				})
				cur := calc.Currency
				if cur == "" {
					cur = "AUD"
				}
				partyRefs := map[string]domain.PartyRef{}
				for _, fn := range c.Facts.Funding {
					ref := canonicalizePartyRef(fn.Payer, contactToAcct, contactToMerged)
					partyRefs[partyKey(ref)] = ref
				}
				for _, a := range c.Facts.Allocations {
					ref := canonicalizePartyRef(a.Participant, contactToAcct, contactToMerged)
					partyRefs[partyKey(ref)] = ref
				}
				for _, ln := range c.Facts.Lines {
					for _, a := range ln.Allocations {
						ref := canonicalizePartyRef(a.Participant, contactToAcct, contactToMerged)
						partyRefs[partyKey(ref)] = ref
					}
				}
				canonKey := func(pk string) string {
					parts := strings.SplitN(pk, ":", 2)
					if len(parts) != 2 {
						return pk
					}
					return partyKey(canonicalizePartyRef(domain.PartyRef{Kind: domain.PartyKind(parts[0]), ID: parts[1]}, contactToAcct, contactToMerged))
				}
				for pk, amt := range calc.ContributionByParty {
					cpk := canonKey(pk)
					ck := curKey{cur: cur, party: cpk}
					b := buckets[ck]
					if b == nil {
						b = &domain.PartyBalance{Currency: cur, Party: partyRefs[cpk]}
						buckets[ck] = b
					}
					b.ContributedMinor += amt
				}
				for pk, amt := range calc.AllocationByParty {
					cpk := canonKey(pk)
					ck := curKey{cur: cur, party: cpk}
					b := buckets[ck]
					if b == nil {
						b = &domain.PartyBalance{Currency: cur, Party: partyRefs[cpk]}
						buckets[ck] = b
					}
					b.AllocatedMinor += amt
				}
			}
			for _, b := range buckets {
				b.NetMinor = b.ContributedMinor - b.AllocatedMinor
				out.PrivateBalances = append(out.PrivateBalances, *b)
			}
			sort.Slice(out.PrivateBalances, func(i, j int) bool {
				if out.PrivateBalances[i].Currency != out.PrivateBalances[j].Currency {
					return out.PrivateBalances[i].Currency < out.PrivateBalances[j].Currency
				}
				return partyKey(out.PrivateBalances[i].Party) < partyKey(out.PrivateBalances[j].Party)
			})
		}
	}
	return out, nil
}

package records

import (
	"context"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/domain"
)

const maxPotentialDuplicates = 5

// FindPotentialDuplicates searches ONLY within the caller's authorized read scope
// for exact evidence SHA-256 matches or candidate normalized fact matches.
// Capture-only credentials without cases:read receive nil with no error so no
// read data is ever leaked. Never merges records or changes filing scope.
func (s *Records) FindPotentialDuplicates(ctx context.Context, actor *domain.Actor, excludeCaseID string, facts *domain.RecordFacts, sha256s []string) ([]domain.PotentialDuplicate, error) {
	if actor == nil || !actor.HasScope(domain.ScopeCasesRead) {
		return nil, nil
	}
	scopeWhere, scopeArgs, emptyScope, err := s.actorScopePredicate(ctx, actor, "all", "")
	if err != nil || emptyScope {
		return nil, err
	}

	seen := map[string]bool{}
	if excludeCaseID != "" {
		seen[excludeCaseID] = true
	}
	var out []domain.PotentialDuplicate

	// 1. Exact evidence SHA-256 matches across visible non-archived records.
	var cleanSHAs []string
	shaSeen := map[string]bool{}
	for _, h := range sha256s {
		h = strings.ToLower(strings.TrimSpace(h))
		if len(h) == 64 && !shaSeen[h] {
			shaSeen[h] = true
			cleanSHAs = append(cleanSHAs, h)
		}
	}
	if len(cleanSHAs) > 0 {
		placeholders := make([]string, len(cleanSHAs))
		args := append([]any{}, scopeArgs...)
		for i, h := range cleanSHAs {
			placeholders[i] = "?"
			args = append(args, h)
		}
		qStr := fmt.Sprintf(`
			SELECT DISTINCT c.id
			FROM cases c
			JOIN attachments a ON a.case_id = c.id
			WHERE (%s)
			  AND c.approval_state <> 'archived'
			  AND LOWER(a.sha256) IN (%s)
			LIMIT %d
		`, scopeWhere, strings.Join(placeholders, ","), maxPotentialDuplicates+1)
		rows, qErr := s.db.QueryContext(ctx, qStr, args...)
		if qErr != nil {
			return nil, fmt.Errorf("find duplicate evidence: %w", qErr)
		}
		var ids []string
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err == nil {
				ids = append(ids, cid)
			}
		}
		rows.Close()
		for _, cid := range ids {
			if seen[cid] || len(out) >= maxPotentialDuplicates {
				continue
			}
			c, cErr := s.loadCaseTx(ctx, s.q, actor, cid)
			if cErr != nil {
				continue
			}
			seen[cid] = true
			out = append(out, duplicateFromCase(c, "exact_evidence_sha256", "Matches identical original evidence file (SHA-256)."))
		}
	}

	// 2. Candidate semantic match: normalized vendor + record_date + currency + total_minor.
	if len(out) < maxPotentialDuplicates && facts != nil && facts.TotalMinor != nil &&
		strings.TrimSpace(facts.RecordDate) != "" && strings.TrimSpace(facts.VendorName) != "" {
		vNorm := strings.ToLower(strings.TrimSpace(facts.VendorName))
		cur := strings.ToUpper(strings.TrimSpace(facts.Currency))
		if cur == "" {
			cur = "AUD"
		}
		args := append([]any{}, scopeArgs...)
		args = append(args, strings.TrimSpace(facts.RecordDate), cur, *facts.TotalMinor, vNorm)
		qStr := fmt.Sprintf(`
			SELECT c.id
			FROM cases c
			WHERE (%s)
			  AND c.approval_state <> 'archived'
			  AND c.record_date = ?
			  AND UPPER(c.currency) = ?
			  AND c.total_minor = ?
			  AND LOWER(TRIM(c.vendor_name)) = ?
			LIMIT %d
		`, scopeWhere, maxPotentialDuplicates+1)
		rows, qErr := s.db.QueryContext(ctx, qStr, args...)
		if qErr != nil {
			return nil, fmt.Errorf("find candidate duplicates: %w", qErr)
		}
		var ids []string
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err == nil {
				ids = append(ids, cid)
			}
		}
		rows.Close()
		for _, cid := range ids {
			if seen[cid] || len(out) >= maxPotentialDuplicates {
				continue
			}
			c, cErr := s.loadCaseTx(ctx, s.q, actor, cid)
			if cErr != nil {
				continue
			}
			seen[cid] = true
			out = append(out, duplicateFromCase(c, "candidate_facts", "Same merchant, date, currency, and total amount."))
		}
	}

	return out, nil
}

func duplicateFromCase(c *domain.Case, matchKind, reason string) domain.PotentialDuplicate {
	title := strings.TrimSpace(c.Facts.Title)
	if title == "" {
		title = strings.TrimSpace(c.Facts.VendorName)
	}
	return domain.PotentialDuplicate{
		RecordID:         c.ID,
		Title:            title,
		VendorName:       c.Facts.VendorName,
		RecordDate:       c.Facts.RecordDate,
		Currency:         c.Facts.Currency,
		TotalMinor:       c.Facts.TotalMinor,
		MatchKind:        matchKind,
		Reason:           reason,
		ScopeDisplayName: c.ScopeDisplayName,
	}
}

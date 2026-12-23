package records

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
)

// DismissRecordInput specifies an optional reason for moving a record to Trash (#98).
type DismissRecordInput struct {
	Reason         string `json:"reason,omitempty"`
	BaseRevisionID string `json:"base_revision_id,omitempty"`
}

// RestoreRecordInput specifies optional optimistic parameters when restoring a dismissed record (#98).
type RestoreRecordInput struct {
	BaseRevisionID string `json:"base_revision_id,omitempty"`
}

type preDismissState struct {
	InHumanTriage  int64 `json:"in_human_triage"`
	InHumanReview  int64 `json:"in_human_review"`
	InAIProcessing int64 `json:"in_ai_processing"`
	InNeedsInfo    int64 `json:"in_needs_info"`
}

func requireDismissPermission(actor *domain.Actor) error {
	if actor == nil {
		return domain.UnauthorizedError("authentication required")
	}
	if actor.Kind == domain.ActorHuman {
		return nil
	}
	if err := requireScope(actor, domain.ScopeCasesDismiss); err != nil {
		return domain.ForbiddenError("dismissing or restoring records requires human approval or explicit cases:dismiss permission")
	}
	return nil
}

// DismissRecord moves a record out of active inbox queues into recoverable Trash.
// It never deletes attachments, revisions, approved records, or ledger entries,
// and never changes filing scope or waives debts. Repeating dismissal is idempotent.
func (s *Records) DismissRecord(ctx context.Context, actor *domain.Actor, recordID string, in DismissRecordInput) (*domain.Case, error) {
	if err := requireDismissPermission(actor); err != nil {
		return nil, err
	}
	var changed bool
	var ownerID string
	var scope domain.Scope
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		var err error
		ownerID, scope, err = requireCaseVisible(ctx, q, actor, recordID)
		if err != nil {
			return err
		}
		ds, err := q.GetCaseDismissState(ctx, recordID)
		if err != nil {
			return err
		}
		if ds.DismissedAt.Valid && ds.DismissedAt.String != "" {
			// Idempotent repeat dismiss.
			return nil
		}
		now := nowUTC()
		reason := strings.TrimSpace(in.Reason)
		if len(reason) > 500 {
			reason = reason[:500]
		}
		pre := preDismissState{
			InHumanTriage:  ds.InHumanTriage,
			InHumanReview:  ds.InHumanReview,
			InAIProcessing: ds.InAiProcessing,
			InNeedsInfo:    ds.InNeedsInfo,
		}
		preJSON, _ := json.Marshal(pre)
		if err := q.DismissCaseByID(ctx, sqlc.DismissCaseByIDParams{
			DismissedAt:          nullStr(now),
			DismissedByAccountID: nullStr(actor.AccountID),
			DismissedByKind:      nullStr(string(actor.Kind)),
			DismissReason:        reason,
			PreDismissStateJson:  nullStr(string(preJSON)),
			UpdatedAt:            now,
			ID:                   recordID,
		}); err != nil {
			return err
		}
		if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
			UpdatedAt: now,
			CaseID:    recordID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, recordID, "", in.BaseRevisionID, actor, "record_dismissed", reason, map[string]any{
			"reason": reason,
		}, now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		s.notifyCaseParticipants(ctx, actor, recordID, ownerID, scope, "dismissed", "")
	}
	return s.loadCaseTx(ctx, s.q, actor, recordID)
}

// RestoreRecord restores a dismissed record from Trash back to the active workspace.
// Prior eligible queue flags are restored safely without releasing human_only or
// unreleased human_first records to AI or re-queuing approved/archived records.
func (s *Records) RestoreRecord(ctx context.Context, actor *domain.Actor, recordID string, in RestoreRecordInput) (*domain.Case, error) {
	if err := requireDismissPermission(actor); err != nil {
		return nil, err
	}
	var changed bool
	var ownerID string
	var scope domain.Scope
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		var err error
		ownerID, scope, err = requireCaseVisible(ctx, q, actor, recordID)
		if err != nil {
			return err
		}
		ds, err := q.GetCaseDismissState(ctx, recordID)
		if err != nil {
			return err
		}
		if !ds.DismissedAt.Valid || ds.DismissedAt.String == "" {
			// Idempotent repeat restore.
			return nil
		}
		var pre preDismissState
		if ds.PreDismissStateJson != "" {
			_ = json.Unmarshal([]byte(ds.PreDismissStateJson), &pre)
		}
		// Never re-enter pending triage/review/AI queues for already approved or archived records.
		switch domain.ApprovalState(ds.ApprovalState) {
		case domain.StateApproved, domain.StateApprovedWithDiscrepancy, domain.StateArchived:
			pre.InHumanTriage = 0
			pre.InHumanReview = 0
			pre.InAIProcessing = 0
			pre.InNeedsInfo = 0
		}
		// Never accidentally release human_only or unreleased human_first records to AI.
		mode := domain.ProcessingMode(ds.ProcessingMode)
		if mode == domain.ModeHumanOnly || (mode == domain.ModeHumanFirst && ds.AiReleased == 0) {
			pre.InAIProcessing = 0
		}
		now := nowUTC()
		if err := q.RestoreCaseByID(ctx, sqlc.RestoreCaseByIDParams{
			InHumanTriage:  pre.InHumanTriage,
			InHumanReview:  pre.InHumanReview,
			InAiProcessing: pre.InAIProcessing,
			InNeedsInfo:    pre.InNeedsInfo,
			UpdatedAt:      now,
			ID:             recordID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, recordID, "", in.BaseRevisionID, actor, "record_restored", "", nil, now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		s.notifyCaseParticipants(ctx, actor, recordID, ownerID, scope, "restored", "")
	}
	return s.loadCaseTx(ctx, s.q, actor, recordID)
}

// CountDismissedCases returns how many dismissed records are visible to actor for Trash badges.
func (s *Records) CountDismissedCases(ctx context.Context, actor *domain.Actor) (int, error) {
	if actor == nil {
		return 0, domain.UnauthorizedError("authentication required")
	}
	res, err := s.ListCases(ctx, actor, ListCasesFilter{
		View:          "all",
		DismissedOnly: true,
		Limit:         100,
	})
	if err != nil {
		return 0, err
	}
	return len(res.Items), nil
}

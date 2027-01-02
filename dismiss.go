package records

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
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
	InHumanTriage     int64  `json:"in_human_triage"`
	InHumanReview     int64  `json:"in_human_review"`
	InAIProcessing    int64  `json:"in_ai_processing"`
	InNeedsInfo       int64  `json:"in_needs_info"`
	HadOpenAITask     bool   `json:"had_open_ai_task,omitempty"`
	PendingTaskKind   string `json:"pending_task_kind,omitempty"`
	PendingTaskReason string `json:"pending_task_reason,omitempty"`
	PendingTaskReqBy  string `json:"pending_task_requested_by,omitempty"`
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
		if baseRev := strings.TrimSpace(in.BaseRevisionID); baseRev != "" && baseRev != ds.CurrentRevisionID {
			return domain.ConflictError("revision_conflict", "base_revision_id is stale; refresh the record and retry", map[string]any{
				"current_revision_id": ds.CurrentRevisionID,
			})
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
		if activeTask, tErr := q.GetActiveAITaskForCase(ctx, recordID); tErr == nil {
			pre.HadOpenAITask = true
			pre.PendingTaskKind = activeTask.Kind
			pre.PendingTaskReason = activeTask.Reason
			pre.PendingTaskReqBy = activeTask.RequestedByActorID
		} else if !errors.Is(tErr, sql.ErrNoRows) {
			return tErr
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
		if err := s.appendEventTx(ctx, q, recordID, ds.CurrentRevisionID, in.BaseRevisionID, actor, "record_dismissed", reason, map[string]any{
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
		if baseRev := strings.TrimSpace(in.BaseRevisionID); baseRev != "" && baseRev != ds.CurrentRevisionID {
			return domain.ConflictError("revision_conflict", "base_revision_id is stale; refresh the record and retry", map[string]any{
				"current_revision_id": ds.CurrentRevisionID,
			})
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
		if err := q.ReviveProvisionalContactsForCase(ctx, sqlc.ReviveProvisionalContactsForCaseParams{
			UpdatedAt: now,
			CaseID:    recordID,
		}); err != nil {
			return err
		}
		if err := q.ReviveProvisionalVendorsForCase(ctx, sqlc.ReviveProvisionalVendorsForCaseParams{
			UpdatedAt: now,
			CaseID:    recordID,
		}); err != nil {
			return err
		}
		if err := q.ReviveProvisionalVendorLocationsForCase(ctx, sqlc.ReviveProvisionalVendorLocationsForCaseParams{
			UpdatedAt: now,
			CaseID:    recordID,
		}); err != nil {
			return err
		}
		// Restore an eligible cancelled AI task transactionally with a fresh queued
		// task and fresh lease lifecycle (never reusing any stale prior lease).
		requeuedTaskID := ""
		if pre.InAIProcessing == 1 {
			openCnt, cErr := q.CountActiveAITasksForCase(ctx, recordID)
			if cErr != nil {
				return cErr
			}
			if openCnt == 0 {
				kind := pre.PendingTaskKind
				if kind == "" {
					kind = "triage"
				}
				tReason := pre.PendingTaskReason
				if tReason == "" {
					tReason = "restored from trash"
				}
				reqBy := pre.PendingTaskReqBy
				if reqBy == "" {
					reqBy = actor.AccountID
				}
				requeuedTaskID = id.New()
				if err := q.InsertAITask(ctx, sqlc.InsertAITaskParams{
					ID:                 requeuedTaskID,
					CaseID:             recordID,
					Kind:               kind,
					State:              "queued",
					BaseRevisionID:     ds.CurrentRevisionID,
					Reason:             tReason,
					RequestedByActorID: reqBy,
					CreatedAt:          now,
					UpdatedAt:          now,
				}); err != nil {
					return err
				}
			}
		}
		var evPayload map[string]any
		if requeuedTaskID != "" {
			evPayload = map[string]any{"requeued_task_id": requeuedTaskID}
		}
		if err := s.appendEventTx(ctx, q, recordID, ds.CurrentRevisionID, in.BaseRevisionID, actor, "record_restored", "", evPayload, now); err != nil {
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

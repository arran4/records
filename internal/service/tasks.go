package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type ListAITasksFilter struct {
	View    string // all | uncategorized | group
	GroupID string
	Limit   int
}

type AITaskView struct {
	Task    domain.AITask      `json:"task"`
	Case    domain.Case        `json:"case"`
	History []domain.CaseEvent `json:"history,omitempty"`
}

func (s *Service) ListAITasks(ctx context.Context, actor *domain.Actor, f ListAITasksFilter) ([]AITaskView, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	if f.View == "group" {
		if err := requireGroupAccess(ctx, s.db, actor, f.GroupID); err != nil {
			return nil, err
		}
	}

	now := nowUTC()
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.case_id, t.kind, t.state, t.base_revision_id, t.reason, t.requested_by_actor_id,
		       COALESCE(t.lease_id, ''), COALESCE(t.leased_by_actor_id, ''), COALESCE(t.lease_expires_at, ''),
		       COALESCE(t.completed_revision_id, ''), t.error_message, t.created_at, t.updated_at,
		       c.owner_account_id, c.scope_kind, COALESCE(c.group_id, ''), c.processing_mode, c.ai_released
		FROM ai_tasks t
		JOIN cases c ON c.id = t.case_id
		WHERE (t.state = 'queued' OR (t.state = 'leased' AND t.lease_expires_at < ?))
		  AND c.processing_mode != 'human_only'
		  AND (c.processing_mode = 'normal' OR c.ai_released = 1)
		  AND c.approval_state != 'archived'
		ORDER BY t.created_at ASC
		LIMIT 200
	`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type candidate struct {
		task      domain.AITask
		ownerID   string
		scopeKind string
		groupID   string
	}
	var cands []candidate
	for rows.Next() {
		var item candidate
		var pm string
		var rel int
		if err := rows.Scan(
			&item.task.ID, &item.task.CaseID, &item.task.Kind, &item.task.State, &item.task.BaseRevisionID,
			&item.task.Reason, &item.task.RequestedByActorID, &item.task.LeaseID, &item.task.LeasedByActorID,
			&item.task.LeaseExpiresAt, &item.task.CompletedRevisionID, &item.task.ErrorMessage,
			&item.task.CreatedAt, &item.task.UpdatedAt,
			&item.ownerID, &item.scopeKind, &item.groupID, &pm, &rel,
		); err != nil {
			return nil, err
		}
		if item.scopeKind == string(domain.ScopeUncategorized) {
			if item.ownerID != actor.AccountID || !actor.CanAccessUncategorized() {
				continue
			}
			if f.View == "group" {
				continue
			}
		} else {
			if f.View == "uncategorized" {
				continue
			}
			if f.View == "group" && item.groupID != f.GroupID {
				continue
			}
			if !actor.CanAccessGroup(item.groupID) {
				continue
			}
		}
		cands = append(cands, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	out := make([]AITaskView, 0, len(cands))
	for _, cand := range cands {
		if cand.scopeKind == string(domain.ScopeGroup) {
			var member int
			if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM group_members WHERE group_id = ? AND account_id = ? LIMIT 1`, cand.groupID, actor.AccountID).Scan(&member); err != nil {
				continue
			}
		}
		c, err := s.loadCaseTx(ctx, s.db, actor, cand.task.CaseID)
		if err != nil {
			continue
		}
		out = append(out, AITaskView{Task: cand.task, Case: *c})
		if len(out) >= f.Limit {
			break
		}
	}
	return out, nil
}

type ClaimAITaskInput struct {
	BaseRevisionID string `json:"base_revision_id,omitempty"`
}

type ClaimedTaskResult struct {
	Task    domain.AITask          `json:"task"`
	Case    domain.Case            `json:"case"`
	History []domain.CaseEvent     `json:"history"`
	Context *domain.ContextPayload `json:"context,omitempty"`
}

func (s *Service) ClaimAITask(ctx context.Context, actor *domain.Actor, taskID string, in ClaimAITaskInput) (*ClaimedTaskResult, error) {
	if err := requireScope(actor, domain.ScopeTasksClaim); err != nil {
		return nil, err
	}

	var result *ClaimedTaskResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var t domain.AITask
		var leaseID, leasedBy, leaseExp, compRev sql.NullString
		var pm, appState, curRev string
		var rel int
		err := tx.QueryRowContext(ctx, `
			SELECT t.id, t.case_id, t.kind, t.state, t.base_revision_id, t.reason, t.requested_by_actor_id,
			       t.lease_id, t.leased_by_actor_id, t.lease_expires_at, t.completed_revision_id, t.error_message, t.created_at, t.updated_at,
			       c.processing_mode, c.ai_released, c.approval_state, c.current_revision_id
			FROM ai_tasks t
			JOIN cases c ON c.id = t.case_id
			WHERE t.id = ?
		`, taskID).Scan(
			&t.ID, &t.CaseID, &t.Kind, &t.State, &t.BaseRevisionID, &t.Reason, &t.RequestedByActorID,
			&leaseID, &leasedBy, &leaseExp, &compRev, &t.ErrorMessage, &t.CreatedAt, &t.UpdatedAt,
			&pm, &rel, &appState, &curRev,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("ai task not found")
		}
		if err != nil {
			return err
		}

		_, scope, err := requireCaseVisible(ctx, tx, actor, t.CaseID)
		if err != nil {
			return err
		}
		if pm == string(domain.ModeHumanOnly) {
			return domain.ForbiddenError("case is marked human_only and cannot be claimed by AI")
		}
		if pm == string(domain.ModeHumanFirst) && rel == 0 {
			return domain.ForbiddenError("case is human_first and has not been released to AI")
		}
		if appState == string(domain.StateArchived) {
			return domain.ConflictError("case_archived", "case is archived", nil)
		}
		if in.BaseRevisionID != "" && in.BaseRevisionID != curRev {
			return domain.ConflictError("revision_conflict", "case revision changed before claim", map[string]any{
				"current_revision_id": curRev,
			})
		}
		if t.BaseRevisionID != curRev {
			return domain.ConflictError("revision_conflict", "task base_revision_id is stale", map[string]any{
				"current_revision_id": curRev,
			})
		}

		nowTime := time.Now().UTC()
		now := nowTime.Format(time.RFC3339Nano)
		if t.State == "leased" && leaseExp.Valid {
			if expT, pErr := time.Parse(time.RFC3339Nano, leaseExp.String); pErr == nil && expT.After(nowTime) {
				return domain.ConflictError("task_already_leased", "task is currently leased by another worker", map[string]any{
					"lease_expires_at": leaseExp.String,
				})
			}
		} else if t.State != "queued" && t.State != "leased" {
			return domain.ConflictError("task_not_claimable", fmt.Sprintf("task is in state %q", t.State), nil)
		}

		newLeaseID := id.New()
		newExp := nowTime.Add(s.cfg.LeaseDuration).Format(time.RFC3339Nano)
		var tokArg any = nil
		if actor.TokenID != "" {
			tokArg = actor.TokenID
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_tasks SET state = 'leased', lease_id = ?, leased_by_token_id = ?, leased_by_actor_id = ?, lease_expires_at = ?, updated_at = ?
			WHERE id = ?
		`, newLeaseID, tokArg, actor.AccountID, newExp, now, t.ID); err != nil {
			return err
		}

		if err := s.appendEventTx(ctx, tx, t.CaseID, curRev, curRev, actor, "ai_task_claimed", "", map[string]any{
			"task_id":          t.ID,
			"lease_id":         newLeaseID,
			"lease_expires_at": newExp,
		}, now); err != nil {
			return err
		}

		t.State = "leased"
		t.LeaseID = newLeaseID
		t.LeasedByActorID = actor.AccountID
		t.LeaseExpiresAt = newExp
		t.UpdatedAt = now

		c, err := s.loadCaseTx(ctx, tx, actor, t.CaseID)
		if err != nil {
			return err
		}
		var groupID string
		if scope.Kind == domain.ScopeGroup {
			groupID = scope.GroupID
		}
		result = &ClaimedTaskResult{
			Task:    t,
			Case:    *c,
			Context: &domain.ContextPayload{},
		}
		_ = groupID
		return nil
	})
	if err != nil {
		return nil, err
	}

	hist, err := s.GetCaseHistory(ctx, actor, result.Case.ID)
	if err == nil {
		result.History = hist
	}
	if actor.HasScope(domain.ScopeContextRead) {
		var gid string
		if result.Case.Scope.Kind == domain.ScopeGroup {
			gid = result.Case.Scope.GroupID
		}
		if ctxPayload, err := s.GetContext(ctx, actor, gid, result.Case.ID); err == nil {
			result.Context = ctxPayload
		}
	}
	return result, nil
}

type SubmitProposalInput struct {
	BaseRevisionID      string             `json:"base_revision_id"`
	LeaseID             string             `json:"lease_id,omitempty"`
	SuggestedScope      *domain.Scope      `json:"suggested_scope,omitempty"`
	Facts               domain.RecordFacts `json:"facts"`
	Model               string             `json:"model,omitempty"`
	SourceAttachmentIDs []string           `json:"source_attachment_ids,omitempty"`
	RawExtraction       map[string]any     `json:"raw_extraction,omitempty"`
	Questions           []string           `json:"questions,omitempty"`
	Comment             string             `json:"comment,omitempty"`
}

func (s *Service) SubmitProposal(ctx context.Context, actor *domain.Actor, caseID string, in SubmitProposalInput) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeProposalsWrite); err != nil {
		return nil, err
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}

	var updated *domain.Case
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, scope, err := requireCaseVisible(ctx, tx, actor, caseID)
		if err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, tx, caseID)
		if err != nil {
			return err
		}
		if state.ProcessingMode == domain.ModeHumanOnly {
			return domain.ForbiddenError("case is human_only; agent proposals are not permitted")
		}
		if state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0 {
			return domain.ForbiddenError("case is human_first and has not been released to AI")
		}
		if state.ApprovalState == domain.StateArchived {
			return domain.ConflictError("case_archived", "case is archived", nil)
		}
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "proposal base_revision_id is stale; fetch latest case and comments before resubmitting", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		if in.LeaseID != "" {
			var taskID, tState string
			err := tx.QueryRowContext(ctx, `
				SELECT id, state FROM ai_tasks WHERE case_id = ? AND lease_id = ?
			`, caseID, in.LeaseID).Scan(&taskID, &tState)
			if errors.Is(err, sql.ErrNoRows) {
				return domain.ConflictError("invalid_lease", "lease_id does not match an active task on this case", nil)
			}
			if err != nil {
				return err
			}
			if tState != "leased" {
				return domain.ConflictError("lease_not_active", fmt.Sprintf("lease is in state %q", tState), nil)
			}
		}

		if in.SuggestedScope != nil {
			if err := requireScopeAccess(ctx, tx, actor, *in.SuggestedScope); err != nil {
				return domain.ForbiddenError("suggested_scope is not accessible to this credential")
			}
		}

		facts := in.Facts
		if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, scope, &facts); err != nil {
			return err
		}
		// Keep split_enabled valid for current scope during proposal; if agent proposed split on uncategorized,
		// normalize/validate against suggested_scope only as a suggestion, never silently moving scope!
		valScope := scope
		if in.SuggestedScope != nil && facts.SplitEnabled {
			valScope = *in.SuggestedScope
		}
		validation := ValidateAndNormalizeFacts(&facts, valScope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_proposal_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		now := nowUTC()
		newRevID, err := s.insertRevisionTx(
			ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "ai_proposal", actor,
			facts, in.SuggestedScope, in.RawExtraction, strings.TrimSpace(in.Model), in.SourceAttachmentIDs, in.Questions, validation, now,
		)
		if err != nil {
			return err
		}

		// Complete matching leased/queued AI task(s) for this base revision.
		if in.LeaseID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_tasks SET state = 'complete', completed_revision_id = ?, updated_at = ?
				WHERE case_id = ? AND lease_id = ?
			`, newRevID, now, caseID, in.LeaseID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_tasks SET state = 'complete', completed_revision_id = ?, updated_at = ?
				WHERE case_id = ? AND base_revision_id = ? AND state IN ('queued', 'leased')
			`, newRevID, now, caseID, in.BaseRevisionID); err != nil {
				return err
			}
		}

		// Proposal NEVER alters approved_revision_id or case scope; it puts the case into human review!
		newAppState := state.ApprovalState
		if newAppState == domain.StateDraft {
			newAppState = domain.StatePendingReview
		}
		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, newRevID, newAppState, true, 0, 1, 0, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, newRevID, state.CurrentRevisionID, actor, "proposal_submitted", in.Comment, map[string]any{
			"model":           in.Model,
			"suggested_scope": in.SuggestedScope,
			"questions":       in.Questions,
		}, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

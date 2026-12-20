package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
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

func (s *Records) ListAITasks(ctx context.Context, actor *domain.Actor, f ListAITasksFilter) ([]AITaskView, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	if f.View == "group" {
		if err := requireGroupAccess(ctx, s.q, actor, f.GroupID); err != nil {
			return nil, err
		}
	}

	now := nowUTC()
	rows, err := s.q.ListEligibleAITasks(ctx, nullStr(now))
	if err != nil {
		return nil, err
	}

	type candidate struct {
		task      domain.AITask
		ownerID   string
		scopeKind string
		groupID   string
	}
	var cands []candidate
	for _, r := range rows {
		item := candidate{
			task: domain.AITask{
				ID:                  r.ID,
				CaseID:              r.CaseID,
				Kind:                r.Kind,
				State:               r.State,
				BaseRevisionID:      r.BaseRevisionID,
				Reason:              r.Reason,
				RequestedByActorID:  r.RequestedByActorID,
				LeaseID:             r.LeaseID,
				LeasedByActorID:     r.LeasedByActorID,
				LeaseExpiresAt:      r.LeaseExpiresAt,
				CompletedRevisionID: r.CompletedRevisionID,
				ErrorMessage:        r.ErrorMessage,
				CreatedAt:           r.CreatedAt,
				UpdatedAt:           r.UpdatedAt,
			},
			ownerID:   r.OwnerAccountID,
			scopeKind: r.ScopeKind,
			groupID:   r.GroupID,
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

	out := make([]AITaskView, 0, len(cands))
	for _, cand := range cands {
		if cand.scopeKind == string(domain.ScopeGroup) {
			if _, err := s.q.CheckGroupMembership(ctx, sqlc.CheckGroupMembershipParams{
				GroupID:   cand.groupID,
				AccountID: nullStr(actor.AccountID),
			}); err != nil {
				continue
			}
		}
		c, err := s.loadCaseTx(ctx, s.q, actor, cand.task.CaseID)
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

func (s *Records) ClaimAITask(ctx context.Context, actor *domain.Actor, taskID string, in ClaimAITaskInput) (*ClaimedTaskResult, error) {
	if err := requireScope(actor, domain.ScopeTasksClaim); err != nil {
		return nil, err
	}

	var result *ClaimedTaskResult
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.GetAITaskForClaim(ctx, taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("ai task not found")
		}
		if err != nil {
			return err
		}
		t := domain.AITask{
			ID:                  row.ID,
			CaseID:              row.CaseID,
			Kind:                row.Kind,
			State:               row.State,
			BaseRevisionID:      row.BaseRevisionID,
			Reason:              row.Reason,
			RequestedByActorID:  row.RequestedByActorID,
			LeaseID:             row.LeaseID.String,
			LeasedByActorID:     row.LeasedByActorID.String,
			LeaseExpiresAt:      row.LeaseExpiresAt.String,
			CompletedRevisionID: row.CompletedRevisionID.String,
			ErrorMessage:        row.ErrorMessage,
			CreatedAt:           row.CreatedAt,
			UpdatedAt:           row.UpdatedAt,
		}

		_, scope, err := requireCaseVisible(ctx, q, actor, t.CaseID)
		if err != nil {
			return err
		}
		if row.ProcessingMode == string(domain.ModeHumanOnly) {
			return domain.ForbiddenError("case is marked human_only and cannot be claimed by AI")
		}
		if row.ProcessingMode == string(domain.ModeHumanFirst) && row.AiReleased == 0 {
			return domain.ForbiddenError("case is human_first and has not been released to AI")
		}
		if row.ApprovalState == string(domain.StateArchived) {
			return domain.ConflictError("case_archived", "case is archived", nil)
		}
		if in.BaseRevisionID != "" && in.BaseRevisionID != row.CurrentRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before claim", map[string]any{
				"current_revision_id": row.CurrentRevisionID,
			})
		}
		if t.BaseRevisionID != row.CurrentRevisionID {
			return domain.ConflictError("revision_conflict", "task base_revision_id is stale", map[string]any{
				"current_revision_id": row.CurrentRevisionID,
			})
		}

		nowTime := time.Now().UTC()
		now := nowTime.Format(time.RFC3339Nano)
		if t.State == "leased" && row.LeaseExpiresAt.Valid {
			if expT, pErr := time.Parse(time.RFC3339Nano, row.LeaseExpiresAt.String); pErr == nil && expT.After(nowTime) {
				return domain.ConflictError("task_already_leased", "task is currently leased by another worker", map[string]any{
					"lease_expires_at": row.LeaseExpiresAt.String,
				})
			}
		} else if t.State != "queued" && t.State != "leased" {
			return domain.ConflictError("task_not_claimable", fmt.Sprintf("task is in state %q", t.State), nil)
		}

		newLeaseID := id.New()
		newExp := nowTime.Add(s.cfg.LeaseDuration).Format(time.RFC3339Nano)
		if err := q.LeaseAITask(ctx, sqlc.LeaseAITaskParams{
			LeaseID:         nullStr(newLeaseID),
			LeasedByTokenID: nullStr(actor.TokenID),
			LeasedByActorID: nullStr(actor.AccountID),
			LeaseExpiresAt:  nullStr(newExp),
			UpdatedAt:       now,
			ID:              t.ID,
		}); err != nil {
			return err
		}

		if err := s.appendEventTx(ctx, q, t.CaseID, row.CurrentRevisionID, row.CurrentRevisionID, actor, "ai_task_claimed", "", map[string]any{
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

		c, err := s.loadCaseTx(ctx, q, actor, t.CaseID)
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
	BaseRevisionID        string             `json:"base_revision_id"`
	LeaseID               string             `json:"lease_id,omitempty"`
	SuggestedScope        *domain.Scope      `json:"suggested_scope,omitempty"`
	CreateMissingMerchant bool               `json:"create_missing_merchant,omitempty"`
	Facts                 domain.RecordFacts `json:"facts"`
	Model                 string             `json:"model,omitempty"`
	SourceAttachmentIDs   []string           `json:"source_attachment_ids,omitempty"`
	RawExtraction         map[string]any     `json:"raw_extraction,omitempty"`
	Questions             []string           `json:"questions,omitempty"`
	Comment               string             `json:"comment,omitempty"`
}

func (s *Records) SubmitProposal(ctx context.Context, actor *domain.Actor, caseID string, in SubmitProposalInput) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeProposalsWrite); err != nil {
		return nil, err
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}

	var updated *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		_, scope, err := requireCaseVisible(ctx, q, actor, caseID)
		if err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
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
			leaseRow, err := q.GetAITaskLeaseState(ctx, sqlc.GetAITaskLeaseStateParams{
				CaseID:  caseID,
				LeaseID: nullStr(in.LeaseID),
			})
			if errors.Is(err, sql.ErrNoRows) {
				return domain.ConflictError("invalid_lease", "lease_id does not match an active task on this case", nil)
			}
			if err != nil {
				return err
			}
			if leaseRow.State != "leased" {
				return domain.ConflictError("lease_not_active", fmt.Sprintf("lease is in state %q", leaseRow.State), nil)
			}
		}

		if in.SuggestedScope != nil {
			if err := requireScopeAccess(ctx, q, actor, *in.SuggestedScope); err != nil {
				return domain.ForbiddenError("suggested_scope is not accessible to this credential")
			}
		}

		facts := in.Facts
		if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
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

		if in.CreateMissingMerchant {
			if err := recordProposalMerchantTx(ctx, q, actor, scope, &facts); err != nil {
				return err
			}
		}

		now := nowUTC()
		newRevID, err := s.insertRevisionTx(
			ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "ai_proposal", actor,
			facts, in.SuggestedScope, in.RawExtraction, strings.TrimSpace(in.Model), in.SourceAttachmentIDs, in.Questions, validation, now,
		)
		if err != nil {
			return err
		}

		// Complete matching leased/queued AI task(s) for this base revision.
		if in.LeaseID != "" {
			if err := q.CompleteAITaskByLease(ctx, sqlc.CompleteAITaskByLeaseParams{
				CompletedRevisionID: nullStr(newRevID),
				UpdatedAt:           now,
				CaseID:              caseID,
				LeaseID:             nullStr(in.LeaseID),
			}); err != nil {
				return err
			}
		} else {
			if err := q.CompleteAITaskByBaseRevision(ctx, sqlc.CompleteAITaskByBaseRevisionParams{
				CompletedRevisionID: nullStr(newRevID),
				UpdatedAt:           now,
				CaseID:              caseID,
				BaseRevisionID:      in.BaseRevisionID,
			}); err != nil {
				return err
			}
		}

		// Proposal NEVER alters approved_revision_id or case scope; it puts the case into human review!
		newAppState := state.ApprovalState
		if newAppState == domain.StateDraft {
			newAppState = domain.StatePendingReview
		}
		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, newRevID, newAppState, true, 0, 1, 0, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, newRevID, state.CurrentRevisionID, actor, "proposal_submitted", in.Comment, map[string]any{
			"model":           in.Model,
			"suggested_scope": in.SuggestedScope,
			"questions":       in.Questions,
		}, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

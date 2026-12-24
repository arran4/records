package records

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type RevisionActionInput struct {
	BaseRevisionID string              `json:"base_revision_id"`
	Comment        string              `json:"comment,omitempty"`
	Facts          *domain.RecordFacts `json:"facts,omitempty"`
}

func (s *Records) SaveDraft(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}

	var updated *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		ownerAccountID, scope, err := requireCaseVisible(ctx, q, actor, caseID)
		if err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case was modified by another action; reload latest revision", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		facts := state.Facts
		if in.Facts != nil {
			facts = *in.Facts
		}
		if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
			return err
		}
		validation := ValidateAndNormalizeFacts(&facts, scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		now := nowUTC()
		if len(facts.ProposedContacts) > 0 || len(state.Facts.ProposedContacts) > 0 {
			if err := s.syncProvisionalContactsTx(ctx, q, ownerAccountID, caseID, &facts, now); err != nil {
				return err
			}
		}
		if facts.VendorID != "" || state.Facts.VendorID != "" || facts.VendorLocationID != "" || state.Facts.VendorLocationID != "" {
			if err := s.syncProvisionalMerchantSourcesTx(ctx, q, caseID, &facts, now); err != nil {
				return err
			}
		}
		newRevID, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		appState := state.ApprovalState
		hasPend := state.HasPendingProposal
		var inRev int64 = 1
		if appState == domain.StateApproved || appState == domain.StateApprovedWithDiscrepancy {
			hasPend = true
		} else if appState == domain.StateDraft {
			appState = domain.StatePendingReview
		}

		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, newRevID, appState, hasPend, 0, inRev, state.InAIProcessing, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := q.RefreshQueuedAITasksBaseRevision(ctx, sqlc.RefreshQueuedAITasksBaseRevisionParams{
			BaseRevisionID: newRevID,
			UpdatedAt:      now,
			CaseID:         caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, newRevID, state.CurrentRevisionID, actor, "draft_saved", in.Comment, nil, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

type MoveCaseScopeInput struct {
	BaseRevisionID string       `json:"base_revision_id"`
	Scope          domain.Scope `json:"scope"`
}

func (s *Records) MoveCaseScope(ctx context.Context, actor *domain.Actor, caseID string, in MoveCaseScopeInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if in.Scope.Kind == "" {
		return nil, domain.ValidationError("invalid_scope", "scope.kind is required", nil)
	}
	var updated *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		_, oldScope, err := requireCaseVisible(ctx, q, actor, caseID)
		if err != nil {
			return err
		}
		if err := requireScopeAccess(ctx, q, actor, in.Scope); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if in.BaseRevisionID != "" && state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before move", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		facts := state.Facts
		validation := ValidateAndNormalizeFacts(&facts, in.Scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		now := nowUTC()
		newRevID, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		var gidArg = nullStr("")
		if in.Scope.Kind == domain.ScopeGroup {
			gidArg = nullStr(in.Scope.GroupID)
		}
		if err := q.UpdateCaseScope(ctx, sqlc.UpdateCaseScopeParams{
			ScopeKind: string(in.Scope.Kind),
			GroupID:   gidArg,
			UpdatedAt: now,
			ID:        caseID,
		}); err != nil {
			return err
		}
		// Keep linked assets aligned with filing scope without changing asset ownership.
		if err := q.UpdateAssetsScopeByCase(ctx, sqlc.UpdateAssetsScopeByCaseParams{
			ScopeKind: string(in.Scope.Kind),
			GroupID:   gidArg,
			UpdatedAt: now,
			CaseID:    nullStr(caseID),
		}); err != nil {
			return err
		}

		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, newRevID, state.ApprovalState, state.HasPendingProposal, state.InHumanTriage, state.InHumanReview, state.InAIProcessing, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := q.RefreshQueuedAITasksBaseRevision(ctx, sqlc.RefreshQueuedAITasksBaseRevisionParams{
			BaseRevisionID: newRevID,
			UpdatedAt:      now,
			CaseID:         caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, newRevID, state.CurrentRevisionID, actor, "scope_moved", "", map[string]any{
			"from_scope": oldScope,
			"to_scope":   in.Scope,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Records) SetProcessingMode(ctx context.Context, actor *domain.Actor, caseID string, mode domain.ProcessingMode) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	switch mode {
	case domain.ModeNormal, domain.ModeHumanFirst, domain.ModeHumanOnly:
	default:
		return nil, domain.ValidationError("invalid_processing_mode", fmt.Sprintf("invalid processing_mode %q", mode), nil)
	}
	var updated *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, caseID); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		now := nowUTC()
		inAI := state.InAIProcessing
		aiRel := state.AIReleased

		if mode == domain.ModeHumanOnly {
			inAI = 0
			aiRel = 0
			if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
				UpdatedAt: now,
				CaseID:    caseID,
			}); err != nil {
				return err
			}
		} else if mode == domain.ModeHumanFirst {
			if (state.ApprovalState == domain.StateDraft || state.ApprovalState == domain.StatePendingReview) && !state.HasAIProposal {
				inAI = 0
				aiRel = 0
				if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
					UpdatedAt: now,
					CaseID:    caseID,
				}); err != nil {
					return err
				}
			}
		} else if mode == domain.ModeNormal && (state.ApprovalState == domain.StateDraft || state.ApprovalState == domain.StatePendingReview) && !state.HasAIProposal {
			inAI = 1
			aiRel = 1
			activeCount, err := q.CountActiveAITasksForCase(ctx, caseID)
			if err != nil {
				return err
			}
			if activeCount == 0 {
				if err := q.InsertAITask(ctx, sqlc.InsertAITaskParams{
					ID:                 id.New(),
					CaseID:             caseID,
					Kind:               "triage",
					State:              "queued",
					BaseRevisionID:     state.CurrentRevisionID,
					Reason:             "Switched to normal AI processing",
					RequestedByActorID: actor.AccountID,
					CreatedAt:          now,
					UpdatedAt:          now,
				}); err != nil {
					return err
				}
			} else {
				if err := q.RefreshQueuedAITasksBaseRevision(ctx, sqlc.RefreshQueuedAITasksBaseRevisionParams{
					BaseRevisionID: state.CurrentRevisionID,
					UpdatedAt:      now,
					CaseID:         caseID,
				}); err != nil {
					return err
				}
			}
		}

		if err := q.UpdateCaseProcessingMode(ctx, sqlc.UpdateCaseProcessingModeParams{
			ProcessingMode: string(mode),
			InAiProcessing: inAI,
			AiReleased:     aiRel,
			UpdatedAt:      now,
			ID:             caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, state.CurrentRevisionID, "", actor, "processing_mode_changed", "", map[string]any{
			"processing_mode": mode,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Records) QueueAI(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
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
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed; refresh before queueing AI", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}
		if state.ProcessingMode == domain.ModeHumanOnly {
			return domain.ValidationError("human_only_blocked", "case is marked human_only; change processing mode before releasing to AI", nil)
		}

		now := nowUTC()
		targetRevID := state.CurrentRevisionID
		facts := state.Facts
		if in.Facts != nil {
			facts = *in.Facts
			if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
				return err
			}
			validation := ValidateAndNormalizeFacts(&facts, scope)
			if len(validation.BlockingErrors) > 0 {
				return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
					"blocking_errors": validation.BlockingErrors,
				})
			}
			targetRevID, err = s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
			if err != nil {
				return err
			}
		}

		taskKind := "triage"
		if state.ApprovedRevisionID != "" {
			taskKind = "enhance"
		} else if state.HasAIProposal {
			taskKind = "redo"
		}

		// Idempotent guard: never create a duplicate initial triage task when one is already active at this revision.
		if taskKind == "triage" && in.Facts == nil && strings.TrimSpace(in.Comment) == "" {
			if activeTask, tErr := q.GetActiveAITaskForCase(ctx, caseID); tErr == nil && activeTask.Kind == "triage" && activeTask.BaseRevisionID == state.CurrentRevisionID {
				if state.AIReleased == 0 {
					if err := q.UpdateCaseAIReleased(ctx, caseID); err != nil {
						return err
					}
				}
				updated, err = s.loadCaseTx(ctx, q, actor, caseID)
				return err
			}
		}

		// Cancel any superseded queued/leased tasks for this case.
		if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
			UpdatedAt: now,
			CaseID:    caseID,
		}); err != nil {
			return err
		}

		wasUnreleasedHumanFirst := state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0
		reason := strings.TrimSpace(in.Comment)
		if reason == "" {
			switch taskKind {
			case "enhance":
				reason = "Requested AI enhancement"
			case "redo":
				reason = "Requested AI redo"
			default:
				if wasUnreleasedHumanFirst {
					reason = "Released for initial AI processing"
				} else {
					reason = "Queued for initial AI processing"
				}
			}
		}

		taskID := id.New()
		if err := q.InsertAITask(ctx, sqlc.InsertAITaskParams{
			ID:                 taskID,
			CaseID:             caseID,
			Kind:               taskKind,
			State:              "queued",
			BaseRevisionID:     targetRevID,
			Reason:             reason,
			RequestedByActorID: actor.AccountID,
			CreatedAt:          now,
			UpdatedAt:          now,
		}); err != nil {
			return fmt.Errorf("insert ai task: %w", err)
		}

		if err := q.UpdateCaseAIReleased(ctx, caseID); err != nil {
			return err
		}
		hasPend := state.HasPendingProposal
		if state.ApprovedRevisionID != "" && in.Facts != nil {
			hasPend = true
		}
		inTri := state.InHumanTriage
		if taskKind == "triage" {
			inTri = 0
		}
		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, targetRevID, state.ApprovalState, hasPend, inTri, state.InHumanReview, 1, 0, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, targetRevID, state.CurrentRevisionID, actor, "queued_for_ai", in.Comment, map[string]any{
			"task_id":        taskID,
			"task_kind":      taskKind,
			"released_to_ai": wasUnreleasedHumanFirst,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Records) NeedsInformation(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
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
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed; refresh before marking needs information", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		now := nowUTC()
		targetRevID := state.CurrentRevisionID
		facts := state.Facts
		if in.Facts != nil {
			facts = *in.Facts
			if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
				return err
			}
			validation := ValidateAndNormalizeFacts(&facts, scope)
			if len(validation.BlockingErrors) > 0 {
				return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
					"blocking_errors": validation.BlockingErrors,
				})
			}
			targetRevID, err = s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
			if err != nil {
				return err
			}
		}

		appState := state.ApprovalState
		if appState == domain.StateDraft {
			appState = domain.StatePendingReview
		}
		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, targetRevID, appState, state.HasPendingProposal, 0, 1, state.InAIProcessing, 1, facts, now); err != nil {
			return err
		}
		if targetRevID != state.CurrentRevisionID {
			if err := q.RefreshQueuedAITasksBaseRevision(ctx, sqlc.RefreshQueuedAITasksBaseRevisionParams{
				BaseRevisionID: targetRevID,
				UpdatedAt:      now,
				CaseID:         caseID,
			}); err != nil {
				return err
			}
		}
		if comment := strings.TrimSpace(in.Comment); comment != "" {
			if err := q.InsertInformationRequest(ctx, sqlc.InsertInformationRequestParams{
				ID:            id.New(),
				CaseID:        caseID,
				Question:      comment,
				AuthorActorID: actor.AccountID,
				AuthorKind:    string(actor.Kind),
				AuthorName:    actor.DisplayName,
				Blocking:      0,
				CreatedAt:     now,
				UpdatedAt:     now,
			}); err != nil {
				return err
			}
		}
		if err := s.appendEventTx(ctx, q, caseID, targetRevID, state.CurrentRevisionID, actor, "needs_information", in.Comment, nil, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Records) AddComment(ctx context.Context, actor *domain.Actor, caseID, comment string) (*domain.CaseEvent, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return nil, domain.ValidationError("empty_comment", "comment is required", nil)
	}
	var ev *domain.CaseEvent
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, caseID); err != nil {
			return err
		}
		revID, err := q.GetCaseCurrentRevisionID(ctx, caseID)
		if err != nil {
			return err
		}
		now := nowUTC()
		evID := id.New()
		if err := q.InsertEvent(ctx, sqlc.InsertEventParams{
			ID:               evID,
			CaseID:           caseID,
			RevisionID:       nullStr(revID),
			ActorID:          actor.AccountID,
			ActorKind:        string(actor.Kind),
			ActorName:        actor.DisplayName,
			OriginInstanceID: s.instanceID,
			EventType:        "comment",
			Comment:          comment,
			PayloadJson:      "{}",
			CreatedAt:        now,
		}); err != nil {
			return err
		}
		ev = &domain.CaseEvent{
			ID:               evID,
			CaseID:           caseID,
			RevisionID:       revID,
			ActorID:          actor.AccountID,
			ActorKind:        string(actor.Kind),
			ActorName:        actor.DisplayName,
			OriginInstanceID: s.instanceID,
			Type:             "comment",
			Comment:          comment,
			CreatedAt:        now,
		}
		return nil
	})
	return ev, err
}

type ApproveInput struct {
	BaseRevisionID        string `json:"base_revision_id"`
	OverrideDiscrepancies bool   `json:"override_discrepancies,omitempty"`
	SkipAI                bool   `json:"skip_ai,omitempty"`
	Reason                string `json:"reason,omitempty"`
}

func (s *Records) ApproveRevision(ctx context.Context, actor *domain.Actor, caseID string, in ApproveInput) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeHumanApprove); err != nil {
		return nil, err
	}
	if in.OverrideDiscrepancies && actor.Kind != domain.ActorHuman {
		return nil, domain.ForbiddenError("only an authorized human session may override discrepancies")
	}
	if in.SkipAI && actor.Kind != domain.ActorHuman {
		return nil, domain.ForbiddenError("only an authorized human session may skip initial AI processing")
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}
	if in.OverrideDiscrepancies && strings.TrimSpace(in.Reason) == "" {
		return nil, domain.ValidationError("override_reason_required", "explicit reason is required when overriding discrepancies", nil)
	}

	var updated *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		ownerAccountID, scope, err := requireCaseVisible(ctx, q, actor, caseID)
		if err != nil {
			return err
		}
		if err := requireHuman(actor); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before approval; reload and inspect latest draft", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		skippedAI := false
		if state.ProcessingMode != domain.ModeHumanOnly && !state.HasAIProposal && state.ApprovedRevisionID == "" {
			if !in.SkipAI {
				if state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0 {
					return domain.ValidationError("ai_release_required", "human_first cases must be released to AI first, or explicitly filed with skip_ai=true", nil)
				}
				return domain.ValidationError("ai_processing_pending", "initial AI processing has not completed yet; approve explicitly with skip_ai=true to file now", nil)
			}
			skippedAI = true
		}

		facts := state.Facts
		if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
			return err
		}
		now := nowUTC()
		resolvedContactIDs, err := s.resolveProposedContactsTx(ctx, q, ownerAccountID, &facts, now)
		if err != nil {
			return err
		}
		if err := s.promoteProvisionalMerchantTx(ctx, q, &facts, now); err != nil {
			return err
		}
		validation := ValidateAndNormalizeFacts(&facts, scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("blocking_validation_errors", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
				"validation":      validation,
			})
		}

		if len(validation.Discrepancies) > 0 && !in.OverrideDiscrepancies {
			return domain.ValidationError("discrepancies_present", "record has validation discrepancies; resolve them or explicitly approve regardless with a reason", map[string]any{
				"discrepancies":          validation.Discrepancies,
				"has_financial_mismatch": validation.HasFinancialMismatch,
				"validation":             validation,
			})
		}

		appState := domain.StateApproved
		revKind := "approved"
		var finUnres int64
		discJSON := "[]"
		evType := "approved"
		evComment := strings.TrimSpace(in.Reason)
		evPayload := map[string]any{
			"revision_number": state.MaxRevNum + 1,
		}
		if len(resolvedContactIDs) > 0 {
			evPayload["resolved_contact_ids"] = resolvedContactIDs
		}
		if skippedAI {
			evPayload["skipped_ai"] = true
			if evComment == "" {
				evComment = "Approved before initial AI processing (skipped AI)"
			}
		}

		if len(validation.Discrepancies) > 0 {
			appState = domain.StateApprovedWithDiscrepancy
			revKind = "approved_with_discrepancy"
			if validation.HasFinancialMismatch {
				finUnres = 1
			}
			discJSON = encodeJSON(validation.Discrepancies)
			evType = "approved_with_discrepancy"
			var parts []string
			for _, d := range validation.Discrepancies {
				if d.Expected != "" || d.Observed != "" {
					parts = append(parts, fmt.Sprintf("%s (expected %s, observed %s)", d.Message, d.Expected, d.Observed))
				} else {
					parts = append(parts, d.Message)
				}
			}
			evComment = fmt.Sprintf("Approved with discrepancy override by %s: %s [Discrepancies: %s]", actor.DisplayName, strings.TrimSpace(in.Reason), strings.Join(parts, "; "))
			evPayload["reason"] = strings.TrimSpace(in.Reason)
			evPayload["discrepancies"] = validation.Discrepancies
			evPayload["financial_unresolved"] = finUnres == 1
		}

		// Promote marked lines into inventory/warranty assets exactly once per (case_id, line_id).
		attIDs, err := q.ListAttachmentIDsByCase(ctx, caseID)
		if err != nil {
			attIDs = nil
		}

		promotedAssetIDs := []string{}
		for i := range facts.AssetProposals {
			ap := &facts.AssetProposals[i]
			if !ap.Promote {
				continue
			}
			existingID, err := q.GetAssetIDByCaseLine(ctx, sqlc.GetAssetIDByCaseLineParams{
				CaseID: nullStr(caseID),
				LineID: ap.LineID,
			})
			if err == nil && existingID != "" {
				ap.AssetID = existingID
				continue
			}
			assetID := id.New()
			srcIDs := ap.SourceAttachmentIDs
			if len(srcIDs) == 0 {
				srcIDs = attIDs
			}
			owner := s.resolvePartyLabel(ctx, q, ap.Owner)
			qty := nonEmptyStr(ap.Quantity, "1")
			var gidArg = nullStr("")
			if scope.Kind == domain.ScopeGroup {
				gidArg = nullStr(scope.GroupID)
			}
			if err := q.InsertAssetOnConflictIgnore(ctx, sqlc.InsertAssetOnConflictIgnoreParams{
				ID:                      assetID,
				OwnerAccountID:          ownerAccountID,
				ScopeKind:               string(scope.Kind),
				GroupID:                 gidArg,
				OwnerPartyKind:          string(owner.Kind),
				OwnerPartyID:            owner.ID,
				OwnerLabel:              owner.Label,
				CaseID:                  nullStr(caseID),
				LineID:                  ap.LineID,
				Name:                    strings.TrimSpace(ap.Name),
				Quantity:                qty,
				Model:                   strings.TrimSpace(ap.Model),
				Serial:                  strings.TrimSpace(ap.Serial),
				VendorID:                nullStr(facts.VendorID),
				VendorName:              facts.VendorName,
				VendorLocationName:      facts.VendorLocationName,
				PurchaseDate:            facts.RecordDate,
				WarrantyUntil:           strings.TrimSpace(ap.WarrantyUntil),
				WarrantyDuration:        strings.TrimSpace(ap.WarrantyDuration),
				WarrantyNotes:           strings.TrimSpace(ap.WarrantyNotes),
				SourceAttachmentIdsJson: encodeJSON(srcIDs),
				Notes:                   "",
				CreatedByActorID:        actor.AccountID,
				OriginInstanceID:        s.instanceID,
				CreatedAt:               now,
				UpdatedAt:               now,
			}); err != nil {
				return fmt.Errorf("promote asset: %w", err)
			}
			if resolvedID, err := q.GetAssetIDByCaseLine(ctx, sqlc.GetAssetIDByCaseLineParams{
				CaseID: nullStr(caseID),
				LineID: ap.LineID,
			}); err == nil && resolvedID != "" {
				assetID = resolvedID
			}
			ap.AssetID = assetID
			promotedAssetIDs = append(promotedAssetIDs, assetID)
		}
		if len(promotedAssetIDs) > 0 {
			evPayload["promoted_asset_ids"] = promotedAssetIDs
		}

		newRevID, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, revKind, actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		if err := q.UpdateCaseApprovedMeta(ctx, sqlc.UpdateCaseApprovedMetaParams{
			ApprovedRevisionID:     nullStr(newRevID),
			FinancialUnresolved:    finUnres,
			DiscrepancySummaryJson: discJSON,
			ID:                     caseID,
		}); err != nil {
			return err
		}
		if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, newRevID, appState, false, 0, 0, 0, 0, facts, now); err != nil {
			return err
		}
		if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
			UpdatedAt: now,
			CaseID:    caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, newRevID, state.CurrentRevisionID, actor, evType, evComment, evPayload, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	if err == nil && updated != nil {
		s.notifyCaseParticipants(ctx, actor, updated.ID, updated.OwnerAccountID, updated.Scope, "approved", "Record approved and filed")
	}
	return updated, err
}

type ArchiveOrRejectInput struct {
	BaseRevisionID string `json:"base_revision_id"`
	Action         string `json:"action,omitempty"` // archive | reject_proposal
	Comment        string `json:"comment,omitempty"`
}

func (s *Records) ArchiveOrReject(ctx context.Context, actor *domain.Actor, caseID string, in ArchiveOrRejectInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}
	if in.Action == "" {
		in.Action = "archive"
	}
	if in.Action != "archive" && in.Action != "reject_proposal" {
		return nil, domain.ValidationError("invalid_action", "action must be archive or reject_proposal", nil)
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
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed; reload before continuing", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		now := nowUTC()
		if err := q.CancelOpenAITasksForCase(ctx, sqlc.CancelOpenAITasksForCaseParams{
			UpdatedAt: now,
			CaseID:    caseID,
		}); err != nil {
			return err
		}

		if in.Action == "reject_proposal" {
			if state.ApprovedRevisionID != "" {
				appFactsJSON, err := q.GetRevisionFacts(ctx, state.ApprovedRevisionID)
				if err != nil {
					return err
				}
				var appFacts domain.RecordFacts
				_ = json.Unmarshal([]byte(appFactsJSON), &appFacts)
				validation := ValidateAndNormalizeFacts(&appFacts, scope)

				if _, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "rejected_proposal", actor, state.Facts, nil, nil, "", nil, nil, validation, now); err != nil {
					return err
				}
				if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, state.ApprovedRevisionID, state.ApprovalState, false, 0, 0, 0, 0, appFacts, now); err != nil {
					return err
				}
				if err := s.appendEventTx(ctx, q, caseID, state.ApprovedRevisionID, state.CurrentRevisionID, actor, "proposal_rejected", in.Comment, nil, now); err != nil {
					return err
				}
			} else {
				// Rejecting a pending proposal on an unapproved case clears pending proposal & returns to human triage without archiving evidence.
				validation := ValidateAndNormalizeFacts(&state.Facts, scope)
				rejRevID, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "rejected_proposal", actor, state.Facts, nil, nil, "", nil, nil, validation, now)
				if err != nil {
					return err
				}
				if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, rejRevID, domain.StateDraft, false, 1, 0, 0, 0, state.Facts, now); err != nil {
					return err
				}
				if err := s.appendEventTx(ctx, q, caseID, rejRevID, state.CurrentRevisionID, actor, "proposal_rejected", in.Comment, nil, now); err != nil {
					return err
				}
			}
		} else {
			archRevID, err := s.insertRevisionTx(ctx, q, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "archived", actor, state.Facts, nil, nil, "", nil, nil, ValidateAndNormalizeFacts(&state.Facts, scope), now)
			if err != nil {
				return err
			}
			if err := s.updateCaseFactsAndStateTx(ctx, q, caseID, archRevID, domain.StateArchived, false, 0, 0, 0, 0, state.Facts, now); err != nil {
				return err
			}
			if err := s.appendEventTx(ctx, q, caseID, archRevID, state.CurrentRevisionID, actor, "archived", in.Comment, nil, now); err != nil {
				return err
			}
		}

		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	return updated, err
}

type caseRevState struct {
	CurrentRevisionID  string
	ApprovedRevisionID string
	MaxRevNum          int64
	ProcessingMode     domain.ProcessingMode
	ApprovalState      domain.ApprovalState
	HasPendingProposal bool
	HasAIProposal      bool
	InHumanTriage      int64
	InHumanReview      int64
	InAIProcessing     int64
	InNeedsInfo        int64
	AIReleased         int64
	Facts              domain.RecordFacts
}

func (s *Records) loadCaseRevisionStateTx(ctx context.Context, q *sqlc.Queries, caseID string) (*caseRevState, error) {
	row, err := q.GetCaseRevisionState(ctx, caseID)
	if err != nil {
		return nil, err
	}
	st := caseRevState{
		CurrentRevisionID:  row.CurrentRevisionID,
		ApprovedRevisionID: row.ApprovedRevisionID.String,
		ProcessingMode:     domain.ProcessingMode(row.ProcessingMode),
		ApprovalState:      domain.ApprovalState(row.ApprovalState),
		HasPendingProposal: row.HasPendingProposal != 0,
		InHumanTriage:      row.InHumanTriage,
		InHumanReview:      row.InHumanReview,
		InAIProcessing:     row.InAiProcessing,
		InNeedsInfo:        row.InNeedsInfo,
		AIReleased:         row.AiReleased,
	}

	factsJSON, err := q.GetRevisionFacts(ctx, st.CurrentRevisionID)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(factsJSON), &st.Facts)
	maxRev, err := q.GetMaxRevisionNumber(ctx, caseID)
	if err != nil {
		return nil, err
	}
	st.MaxRevNum = maxRev
	aiProps, err := q.CountAIProposalRevisionsByCase(ctx, caseID)
	if err != nil {
		return nil, err
	}
	st.HasAIProposal = aiProps > 0
	return &st, nil
}

func (s *Records) insertRevisionTx(
	ctx context.Context, q *sqlc.Queries,
	caseID, parentRevID string, revNum int64, kind string, actor *domain.Actor,
	facts domain.RecordFacts, suggestedScope *domain.Scope, rawExtraction map[string]any,
	model string, sourceAttIDs []string, questions []string, validation domain.ValidationReport, now string,
) (string, error) {
	revID := id.New()
	var sugStr, rawStr string
	if suggestedScope != nil {
		sugStr = encodeJSON(suggestedScope)
	}
	if rawExtraction != nil {
		rawStr = encodeJSON(rawExtraction)
	}
	if sourceAttIDs == nil {
		sourceAttIDs = []string{}
	}
	if questions == nil {
		questions = []string{}
	}
	if err := q.InsertRevision(ctx, sqlc.InsertRevisionParams{
		ID:                      revID,
		CaseID:                  caseID,
		ParentRevisionID:        nullStr(parentRevID),
		RevisionNumber:          revNum,
		Kind:                    kind,
		ActorID:                 actor.AccountID,
		ActorKind:               string(actor.Kind),
		OriginInstanceID:        s.instanceID,
		FactsJson:               encodeJSON(facts),
		SuggestedScopeJson:      nullStr(sugStr),
		RawExtractionJson:       nullStr(rawStr),
		Model:                   model,
		SourceAttachmentIdsJson: encodeJSON(sourceAttIDs),
		QuestionsJson:           encodeJSON(questions),
		ValidationJson:          encodeJSON(validation),
		CreatedAt:               now,
	}); err != nil {
		return "", fmt.Errorf("insert revision: %w", err)
	}
	return revID, nil
}

func (s *Records) updateCaseFactsAndStateTx(
	ctx context.Context, q *sqlc.Queries, caseID, revID string,
	appState domain.ApprovalState, hasPending bool,
	tri, rev, ai, info int64, facts domain.RecordFacts, now string,
) error {
	var hasPendInt, splitInt int64
	if hasPending {
		hasPendInt = 1
	}
	if facts.SplitEnabled {
		splitInt = 1
	}
	return q.UpdateCaseFactsAndState(ctx, sqlc.UpdateCaseFactsAndStateParams{
		CurrentRevisionID:  revID,
		ApprovalState:      string(appState),
		HasPendingProposal: hasPendInt,
		InHumanTriage:      tri,
		InHumanReview:      rev,
		InAiProcessing:     ai,
		InNeedsInfo:        info,
		DocumentKind:       string(facts.DocumentKind),
		VendorID:           nullStr(facts.VendorID),
		VendorName:         facts.VendorName,
		VendorLocationID:   nullStr(facts.VendorLocationID),
		VendorLocationName: facts.VendorLocationName,
		RecordDate:         facts.RecordDate,
		Currency:           facts.Currency,
		TotalMinor:         nullInt64Ptr(facts.TotalMinor),
		Reference:          facts.Reference,
		LabelsJson:         encodeJSON(facts.Labels),
		SplitEnabled:       splitInt,
		UpdatedAt:          now,
		ID:                 caseID,
	})
}

// syncProvisionalContactsTx ensures every proposed contact declared on a live
// inbox/pending record exists in contacts (as status='provisional' if new, never
// silently matching existing active contacts on name or unverified contact details,
// and never mutating existing active contacts) and reconciles contact_sources for caseID.
// No invitations or emails are ever sent (#125).
func (s *Records) syncProvisionalContactsTx(ctx context.Context, q *sqlc.Queries, ownerAccountID, caseID string, facts *domain.RecordFacts, now string) error {
	if err := q.DeleteContactSourcesForCase(ctx, caseID); err != nil {
		return fmt.Errorf("clear contact sources: %w", err)
	}
	if len(facts.ProposedContacts) == 0 {
		return nil
	}
	existing, err := q.ListContactsByOwner(ctx, ownerAccountID)
	if err != nil {
		return fmt.Errorf("list contacts for provisional sync: %w", err)
	}
	byID := make(map[string]sqlc.ListContactsByOwnerRow, len(existing))
	for _, c := range existing {
		byID[c.ID] = c
	}
	for i := range facts.ProposedContacts {
		pc := &facts.ProposedContacts[i]
		pc.TempID = strings.TrimSpace(pc.TempID)
		pc.DisplayName = strings.TrimSpace(pc.DisplayName)
		pc.Email = strings.TrimSpace(strings.ToLower(pc.Email))
		pc.Phone = strings.TrimSpace(pc.Phone)
		pc.Notes = strings.TrimSpace(pc.Notes)
		if pc.DisplayName == "" {
			continue
		}
		matchedID := strings.TrimSpace(pc.ResolvedContactID)
		if matchedID != "" {
			if row, rErr := resolveMergedContactTx(ctx, q, matchedID); rErr == nil {
				if c, ok := byID[row.ID]; ok && c.Status != "deleted" {
					matchedID = c.ID
				} else {
					matchedID = ""
				}
			} else {
				matchedID = ""
			}
		}
		// Only deduplicate unaccepted provisional contacts when at least one
		// contact detail (email or phone) is present and normalized
		// (display_name, email, phone) all match exactly. Never auto-match
		// name-only contacts or silently match existing active contacts.
		if matchedID == "" {
			for _, c := range existing {
				if c.Status == "provisional" && provisionalIdentityMatches(c, pc) {
					matchedID = c.ID
					break
				}
			}
		}
		if matchedID == "" {
			matchedID = id.New()
			if err := q.InsertContact(ctx, sqlc.InsertContactParams{
				ID:             matchedID,
				OwnerAccountID: ownerAccountID,
				DisplayName:    pc.DisplayName,
				Email:          pc.Email,
				Phone:          pc.Phone,
				Notes:          pc.Notes,
				Status:         "provisional",
				CreatedAt:      now,
				UpdatedAt:      now,
			}); err != nil {
				return fmt.Errorf("create provisional contact %q: %w", pc.DisplayName, err)
			}
			newRow := sqlc.ListContactsByOwnerRow{
				ID:             matchedID,
				OwnerAccountID: ownerAccountID,
				DisplayName:    pc.DisplayName,
				Email:          pc.Email,
				Phone:          pc.Phone,
				Notes:          pc.Notes,
				Status:         "provisional",
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			existing = append(existing, newRow)
			byID[matchedID] = newRow
		}
		pc.ResolvedContactID = matchedID
		if err := q.UpsertContactSource(ctx, sqlc.UpsertContactSourceParams{
			ContactID: matchedID,
			CaseID:    caseID,
			CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("link contact source: %w", err)
		}
	}
	return nil
}

func provisionalIdentityMatches(c sqlc.ListContactsByOwnerRow, pc *domain.ProposedContact) bool {
	if strings.TrimSpace(pc.Email) == "" && strings.TrimSpace(pc.Phone) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.DisplayName), pc.DisplayName) &&
		strings.EqualFold(strings.TrimSpace(c.Email), pc.Email) &&
		strings.TrimSpace(c.Phone) == pc.Phone
}

// resolveProposedContactsTx creates or promotes owner-scoped contacts declared in
// facts.ProposedContacts during human approval only. It never silently conflates
// proposed contacts with existing active contacts based on names or unverified
// email/phone; explicit matching must go through MatchProvisionalContact or an
// explicit ResolvedContactID. Provisional contacts are promoted in place so all
// existing IDs remain stable across every referring record and revision. Existing
// active contacts are never mutated (#125).
func (s *Records) resolveProposedContactsTx(ctx context.Context, q *sqlc.Queries, ownerAccountID string, facts *domain.RecordFacts, now string) ([]string, error) {
	if len(facts.ProposedContacts) == 0 {
		return nil, nil
	}
	existing, err := q.ListContactsByOwner(ctx, ownerAccountID)
	if err != nil {
		return nil, fmt.Errorf("list contacts for proposed resolution: %w", err)
	}
	byID := make(map[string]sqlc.ListContactsByOwnerRow, len(existing))
	for _, c := range existing {
		byID[c.ID] = c
	}
	rewrite := map[string]domain.PartyRef{}
	resolvedIDs := make([]string, 0, len(facts.ProposedContacts))
	for i := range facts.ProposedContacts {
		pc := &facts.ProposedContacts[i]
		pc.TempID = strings.TrimSpace(pc.TempID)
		pc.DisplayName = strings.TrimSpace(pc.DisplayName)
		pc.Email = strings.TrimSpace(strings.ToLower(pc.Email))
		pc.Phone = strings.TrimSpace(pc.Phone)
		pc.Notes = strings.TrimSpace(pc.Notes)
		if pc.DisplayName == "" {
			continue
		}
		var matchedID, matchedName, matchedStatus string
		if pc.ResolvedContactID != "" {
			if row, rErr := resolveMergedContactTx(ctx, q, pc.ResolvedContactID); rErr == nil {
				if c, ok := byID[row.ID]; ok && c.Status != "deleted" {
					matchedID = c.ID
					matchedName = c.DisplayName
					matchedStatus = c.Status
				}
			}
		}
		// Only reuse an existing provisional contact when at least one contact
		// detail (email or phone) is present and normalized
		// (display_name, email, phone) all match exactly.
		if matchedID == "" {
			for _, c := range existing {
				if c.Status == "provisional" && provisionalIdentityMatches(c, pc) {
					matchedID = c.ID
					matchedName = c.DisplayName
					matchedStatus = c.Status
					break
				}
			}
		}
		if matchedID == "" {
			matchedID = id.New()
			matchedName = pc.DisplayName
			matchedStatus = "active"
			if err := q.InsertContact(ctx, sqlc.InsertContactParams{
				ID:             matchedID,
				OwnerAccountID: ownerAccountID,
				DisplayName:    matchedName,
				Email:          pc.Email,
				Phone:          pc.Phone,
				Notes:          pc.Notes,
				Status:         "active",
				CreatedAt:      now,
				UpdatedAt:      now,
			}); err != nil {
				return nil, fmt.Errorf("create proposed contact %q: %w", pc.DisplayName, err)
			}
			newRow := sqlc.ListContactsByOwnerRow{
				ID:             matchedID,
				OwnerAccountID: ownerAccountID,
				DisplayName:    matchedName,
				Email:          pc.Email,
				Phone:          pc.Phone,
				Notes:          pc.Notes,
				Status:         "active",
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			existing = append(existing, newRow)
			byID[matchedID] = newRow
		} else if matchedStatus == "provisional" {
			if err := q.PromoteContact(ctx, sqlc.PromoteContactParams{
				UpdatedAt:      now,
				ID:             matchedID,
				OwnerAccountID: ownerAccountID,
			}); err != nil {
				return nil, fmt.Errorf("promote provisional contact %q: %w", matchedID, err)
			}
			for j := range existing {
				if existing[j].ID == matchedID {
					existing[j].Status = "active"
					byID[matchedID] = existing[j]
				}
			}
		}
		pc.ResolvedContactID = matchedID
		if pc.TempID != "" {
			rewrite[pc.TempID] = domain.PartyRef{Kind: domain.PartyContact, ID: matchedID, Label: matchedName}
		}
		resolvedIDs = append(resolvedIDs, matchedID)
	}
	if len(rewrite) == 0 {
		return nil, nil
	}
	rewriteRef := func(ref domain.PartyRef) domain.PartyRef {
		if ref.Kind == domain.PartyContact {
			if target, ok := rewrite[ref.ID]; ok {
				return target
			}
		}
		return ref
	}
	for i := range facts.Funding {
		facts.Funding[i].Payer = rewriteRef(facts.Funding[i].Payer)
	}
	for i := range facts.Allocations {
		facts.Allocations[i].Participant = rewriteRef(facts.Allocations[i].Participant)
	}
	for i := range facts.Lines {
		for j := range facts.Lines[i].Allocations {
			facts.Lines[i].Allocations[j].Participant = rewriteRef(facts.Lines[i].Allocations[j].Participant)
		}
	}
	for i := range facts.AssetProposals {
		facts.AssetProposals[i].Owner = rewriteRef(facts.AssetProposals[i].Owner)
	}
	return resolvedIDs, nil
}

// TransitionSystemLabel applies a canonical workflow state transition requested
// via a reserved sys:* label without creating a competing state machine (#123).
func (s *Records) TransitionSystemLabel(ctx context.Context, actor *domain.Actor, recordID, label string, add bool, baseRevisionID string) (*domain.Case, error) {
	lbl := strings.ToLower(strings.TrimSpace(label))
	switch lbl {
	case "sys:ai-evaluation":
		if !add {
			return nil, domain.ValidationError("invalid_system_label_transition", "removing sys:ai-evaluation directly is not supported; approve, mark needs info, or dismiss instead", nil)
		}
		return s.QueueAI(ctx, actor, recordID, RevisionActionInput{
			BaseRevisionID: baseRevisionID,
			Comment:        "Queued via sys:ai-evaluation label",
		})
	case "sys:trashed":
		if add {
			return s.DismissRecord(ctx, actor, recordID, DismissRecordInput{
				BaseRevisionID: baseRevisionID,
			})
		}
		return s.RestoreRecord(ctx, actor, recordID, RestoreRecordInput{
			BaseRevisionID: baseRevisionID,
		})
	case "sys:approved", "sys:archived", "sys:human-only", "sys:human-review", "sys:needs-info":
		return nil, domain.ValidationError("invalid_system_label_transition", fmt.Sprintf("system label %q cannot be toggled directly; use its workflow action", lbl), nil)
	default:
		return nil, domain.ValidationError("unknown_system_label", fmt.Sprintf("unknown system label %q", label), nil)
	}
}

// AddTimelineCommentInput submits either an ordinary comment or a question/information
// request through the unified timeline composer, with optional explicit AI requeue (#134).
type AddTimelineCommentInput struct {
	Comment        string `json:"comment"`
	IsQuestion     bool   `json:"is_question,omitempty"`
	Blocking       bool   `json:"blocking,omitempty"`
	RequeueAI      bool   `json:"requeue_ai,omitempty"`
	BaseRevisionID string `json:"base_revision_id,omitempty"`
}

// AddTimelineComment adds a comment or question to a record timeline without ever
// silently cancelling or requeuing AI work. RequeueAI only runs when explicitly set.
func (s *Records) AddTimelineComment(ctx context.Context, actor *domain.Actor, caseID string, in AddTimelineCommentInput) (*domain.Case, error) {
	text := strings.TrimSpace(in.Comment)
	if text == "" {
		return nil, domain.ValidationError("missing_comment", "comment text is required", nil)
	}
	var updated *domain.Case
	var err error
	if in.IsQuestion {
		if _, err = s.CreateInformationRequest(ctx, actor, caseID, CreateInformationRequestInput{
			Question: text,
			Blocking: in.Blocking,
		}); err != nil {
			return nil, err
		}
	} else {
		if _, err = s.AddComment(ctx, actor, caseID, text); err != nil {
			return nil, err
		}
	}
	updated, err = s.GetCase(ctx, actor, caseID)
	if err != nil {
		return nil, err
	}
	if in.RequeueAI {
		baseRev := strings.TrimSpace(in.BaseRevisionID)
		if baseRev == "" {
			baseRev = updated.RevisionID
		}
		updated, err = s.QueueAI(ctx, actor, caseID, RevisionActionInput{
			BaseRevisionID: baseRev,
			Comment:        "Requeued from timeline comment",
		})
		if err != nil {
			return nil, err
		}
	}
	return updated, nil
}

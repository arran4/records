package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type RevisionActionInput struct {
	BaseRevisionID string              `json:"base_revision_id"`
	Comment        string              `json:"comment,omitempty"`
	Facts          *domain.RecordFacts `json:"facts,omitempty"`
}

func (s *Service) SaveDraft(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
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
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case was modified by another action; reload latest revision", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		facts := state.Facts
		if in.Facts != nil {
			facts = *in.Facts
		}
		if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, scope, &facts); err != nil {
			return err
		}
		validation := ValidateAndNormalizeFacts(&facts, scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		now := nowUTC()
		newRevID, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		appState := state.ApprovalState
		hasPend := state.HasPendingProposal
		inRev := 1
		if appState == domain.StateApproved || appState == domain.StateApprovedWithDiscrepancy {
			hasPend = true
		} else if appState == domain.StateDraft {
			appState = domain.StatePendingReview
		}

		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, newRevID, appState, hasPend, 0, inRev, state.InAIProcessing, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, newRevID, state.CurrentRevisionID, actor, "draft_saved", in.Comment, nil, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

type MoveCaseScopeInput struct {
	BaseRevisionID string       `json:"base_revision_id"`
	Scope          domain.Scope `json:"scope"`
}

func (s *Service) MoveCaseScope(ctx context.Context, actor *domain.Actor, caseID string, in MoveCaseScopeInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if in.Scope.Kind == "" {
		return nil, domain.ValidationError("invalid_scope", "scope.kind is required", nil)
	}
	var updated *domain.Case
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, oldScope, err := requireCaseVisible(ctx, tx, actor, caseID)
		if err != nil {
			return err
		}
		if err := requireScopeAccess(ctx, tx, actor, in.Scope); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, tx, caseID)
		if err != nil {
			return err
		}
		if in.BaseRevisionID != "" && state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before move", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		facts := state.Facts
		if in.Scope.Kind == domain.ScopeUncategorized && facts.SplitEnabled {
			facts.SplitEnabled = false
		}
		validation := ValidateAndNormalizeFacts(&facts, in.Scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		now := nowUTC()
		newRevID, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		var gidArg any = nil
		if in.Scope.Kind == domain.ScopeGroup {
			gidArg = in.Scope.GroupID
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE cases SET scope_kind = ?, group_id = ?, updated_at = ?
			WHERE id = ?
		`, string(in.Scope.Kind), gidArg, now, caseID); err != nil {
			return err
		}
		// Keep linked assets aligned with filing scope without changing asset ownership.
		if _, err := tx.ExecContext(ctx, `
			UPDATE assets SET scope_kind = ?, group_id = ?, updated_at = ?
			WHERE case_id = ?
		`, string(in.Scope.Kind), gidArg, now, caseID); err != nil {
			return err
		}

		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, newRevID, state.ApprovalState, state.HasPendingProposal, state.InHumanTriage, state.InHumanReview, state.InAIProcessing, state.InNeedsInfo, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, newRevID, state.CurrentRevisionID, actor, "scope_moved", "", map[string]any{
			"from_scope": oldScope,
			"to_scope":   in.Scope,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Service) SetProcessingMode(ctx context.Context, actor *domain.Actor, caseID string, mode domain.ProcessingMode) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	switch mode {
	case domain.ModeNormal, domain.ModeHumanFirst, domain.ModeHumanOnly:
	default:
		return nil, domain.ValidationError("invalid_processing_mode", fmt.Sprintf("invalid processing_mode %q", mode), nil)
	}
	var updated *domain.Case
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := requireCaseVisible(ctx, tx, actor, caseID); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, tx, caseID)
		if err != nil {
			return err
		}
		now := nowUTC()
		inAI := state.InAIProcessing
		aiRel := state.AIReleased

		if mode == domain.ModeHumanOnly {
			inAI = 0
			aiRel = 0
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_tasks SET state = 'cancelled', updated_at = ?
				WHERE case_id = ? AND state IN ('queued', 'leased')
			`, now, caseID); err != nil {
				return err
			}
		} else if mode == domain.ModeNormal && state.ApprovalState == domain.StateDraft {
			inAI = 1
			aiRel = 1
			var activeCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_tasks WHERE case_id = ? AND state IN ('queued', 'leased')`, caseID).Scan(&activeCount); err != nil {
				return err
			}
			if activeCount == 0 {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO ai_tasks (id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id, created_at, updated_at)
					VALUES (?, ?, 'triage', 'queued', ?, 'Switched to normal AI processing', ?, ?, ?)
				`, id.New(), caseID, state.CurrentRevisionID, actor.AccountID, now, now); err != nil {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE cases SET processing_mode = ?, in_ai_processing = ?, ai_released = ?, updated_at = ?
			WHERE id = ?
		`, string(mode), inAI, aiRel, now, caseID); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, state.CurrentRevisionID, "", actor, "processing_mode_changed", "", map[string]any{
			"processing_mode": mode,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Service) QueueAI(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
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
			if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, scope, &facts); err != nil {
				return err
			}
			validation := ValidateAndNormalizeFacts(&facts, scope)
			if len(validation.BlockingErrors) > 0 {
				return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
					"blocking_errors": validation.BlockingErrors,
				})
			}
			targetRevID, err = s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
			if err != nil {
				return err
			}
		}

		// Cancel any superseded queued/leased tasks for this case.
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_tasks SET state = 'cancelled', updated_at = ?
			WHERE case_id = ? AND state IN ('queued', 'leased')
		`, now, caseID); err != nil {
			return err
		}

		taskKind := "triage"
		if state.ApprovedRevisionID != "" {
			taskKind = "enhance"
		} else if state.MaxRevNum > 1 || strings.TrimSpace(in.Comment) != "" {
			taskKind = "redo"
		}
		reason := strings.TrimSpace(in.Comment)
		if reason == "" {
			reason = "Queued for AI processing"
		}

		taskID := id.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_tasks (id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id, created_at, updated_at)
			VALUES (?, ?, ?, 'queued', ?, ?, ?, ?, ?)
		`, taskID, caseID, taskKind, targetRevID, reason, actor.AccountID, now, now); err != nil {
			return fmt.Errorf("insert ai task: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `UPDATE cases SET ai_released = 1 WHERE id = ?`, caseID); err != nil {
			return err
		}
		hasPend := state.HasPendingProposal
		if state.ApprovedRevisionID != "" && in.Facts != nil {
			hasPend = true
		}
		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, targetRevID, state.ApprovalState, hasPend, state.InHumanTriage, state.InHumanReview, 1, 0, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, targetRevID, state.CurrentRevisionID, actor, "queued_for_ai", in.Comment, map[string]any{
			"task_id":   taskID,
			"task_kind": taskKind,
		}, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Service) NeedsInformation(ctx context.Context, actor *domain.Actor, caseID string, in RevisionActionInput) (*domain.Case, error) {
	if err := requireHuman(actor); err != nil {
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
			if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, scope, &facts); err != nil {
				return err
			}
			validation := ValidateAndNormalizeFacts(&facts, scope)
			if len(validation.BlockingErrors) > 0 {
				return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
					"blocking_errors": validation.BlockingErrors,
				})
			}
			targetRevID, err = s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "human_edit", actor, facts, nil, nil, "", nil, nil, validation, now)
			if err != nil {
				return err
			}
		}

		appState := state.ApprovalState
		if appState == domain.StateDraft {
			appState = domain.StatePendingReview
		}
		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, targetRevID, appState, state.HasPendingProposal, 0, 1, state.InAIProcessing, 1, facts, now); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, targetRevID, state.CurrentRevisionID, actor, "needs_information", in.Comment, nil, now); err != nil {
			return err
		}
		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

func (s *Service) AddComment(ctx context.Context, actor *domain.Actor, caseID, comment string) (*domain.CaseEvent, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return nil, domain.ValidationError("empty_comment", "comment is required", nil)
	}
	var ev *domain.CaseEvent
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := requireCaseVisible(ctx, tx, actor, caseID); err != nil {
			return err
		}
		var revID string
		if err := tx.QueryRowContext(ctx, `SELECT current_revision_id FROM cases WHERE id = ?`, caseID).Scan(&revID); err != nil {
			return err
		}
		now := nowUTC()
		evID := id.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO case_events (id, case_id, revision_id, base_revision_id, actor_id, actor_kind, actor_name, origin_instance_id, event_type, comment, payload_json, created_at)
			VALUES (?, ?, ?, NULL, ?, ?, ?, ?, 'comment', ?, '{}', ?)
		`, evID, caseID, revID, actor.AccountID, string(actor.Kind), actor.DisplayName, s.instanceID, comment, now); err != nil {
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
	Reason                string `json:"reason,omitempty"`
}

func (s *Service) ApproveRevision(ctx context.Context, actor *domain.Actor, caseID string, in ApproveInput) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeHumanApprove); err != nil {
		return nil, err
	}
	if in.OverrideDiscrepancies && actor.Kind != domain.ActorHuman {
		return nil, domain.ForbiddenError("only an authorized human session may override discrepancies")
	}
	if in.BaseRevisionID == "" {
		return nil, domain.ValidationError("missing_base_revision", "base_revision_id is required", nil)
	}
	if in.OverrideDiscrepancies && strings.TrimSpace(in.Reason) == "" {
		return nil, domain.ValidationError("override_reason_required", "explicit reason is required when overriding discrepancies", nil)
	}

	var updated *domain.Case
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		ownerAccountID, scope, err := requireCaseVisible(ctx, tx, actor, caseID)
		if err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, tx, caseID)
		if err != nil {
			return err
		}
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before approval; reload and inspect latest draft", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		facts := state.Facts
		if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, scope, &facts); err != nil {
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

		now := nowUTC()
		appState := domain.StateApproved
		revKind := "approved"
		finUnres := 0
		discJSON := "[]"
		evType := "approved"
		evComment := strings.TrimSpace(in.Reason)
		evPayload := map[string]any{
			"revision_number": state.MaxRevNum + 1,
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
		var attIDs []string
		attRows, err := tx.QueryContext(ctx, `SELECT id FROM attachments WHERE case_id = ?`, caseID)
		if err == nil {
			for attRows.Next() {
				var aid string
				if err := attRows.Scan(&aid); err == nil {
					attIDs = append(attIDs, aid)
				}
			}
			attRows.Close()
		}

		promotedAssetIDs := []string{}
		for i := range facts.AssetProposals {
			ap := &facts.AssetProposals[i]
			if !ap.Promote {
				continue
			}
			var existingID string
			err := tx.QueryRowContext(ctx, `SELECT id FROM assets WHERE case_id = ? AND line_id = ?`, caseID, ap.LineID).Scan(&existingID)
			if err == nil && existingID != "" {
				ap.AssetID = existingID
				continue
			}
			assetID := id.New()
			srcIDs := ap.SourceAttachmentIDs
			if len(srcIDs) == 0 {
				srcIDs = attIDs
			}
			owner := s.resolvePartyLabel(ctx, tx, ap.Owner)
			qty := nonEmptyStr(ap.Quantity, "1")
			var gidArg, vidArg any
			if scope.Kind == domain.ScopeGroup {
				gidArg = scope.GroupID
			}
			if facts.VendorID != "" {
				vidArg = facts.VendorID
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO assets (
					id, owner_account_id, scope_kind, group_id, owner_party_kind, owner_party_id, owner_label,
					case_id, line_id, name, quantity, model, serial, vendor_id, vendor_name, vendor_location_name,
					purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes,
					created_by_actor_id, origin_instance_id, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(case_id, line_id) WHERE case_id IS NOT NULL AND line_id != '' DO NOTHING
			`, assetID, ownerAccountID, string(scope.Kind), gidArg, string(owner.Kind), owner.ID, owner.Label,
				caseID, ap.LineID, strings.TrimSpace(ap.Name), qty, strings.TrimSpace(ap.Model), strings.TrimSpace(ap.Serial),
				vidArg, facts.VendorName, facts.VendorLocationName,
				facts.RecordDate, strings.TrimSpace(ap.WarrantyUntil), strings.TrimSpace(ap.WarrantyDuration), strings.TrimSpace(ap.WarrantyNotes),
				encodeJSON(srcIDs), "", actor.AccountID, s.instanceID, now, now,
			); err != nil {
				return fmt.Errorf("promote asset: %w", err)
			}
			_ = tx.QueryRowContext(ctx, `SELECT id FROM assets WHERE case_id = ? AND line_id = ?`, caseID, ap.LineID).Scan(&assetID)
			ap.AssetID = assetID
			promotedAssetIDs = append(promotedAssetIDs, assetID)
		}
		if len(promotedAssetIDs) > 0 {
			evPayload["promoted_asset_ids"] = promotedAssetIDs
		}

		newRevID, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, revKind, actor, facts, nil, nil, "", nil, nil, validation, now)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE cases SET approved_revision_id = ?, financial_unresolved = ?, discrepancy_summary_json = ?
			WHERE id = ?
		`, newRevID, finUnres, discJSON, caseID); err != nil {
			return err
		}
		if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, newRevID, appState, false, 0, 0, 0, 0, facts, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_tasks SET state = 'cancelled', updated_at = ?
			WHERE case_id = ? AND state IN ('queued', 'leased')
		`, now, caseID); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, caseID, newRevID, state.CurrentRevisionID, actor, evType, evComment, evPayload, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

type ArchiveOrRejectInput struct {
	BaseRevisionID string `json:"base_revision_id"`
	Action         string `json:"action,omitempty"` // archive | reject_proposal
	Comment        string `json:"comment,omitempty"`
}

func (s *Service) ArchiveOrReject(ctx context.Context, actor *domain.Actor, caseID string, in ArchiveOrRejectInput) (*domain.Case, error) {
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, scope, err := requireCaseVisible(ctx, tx, actor, caseID)
		if err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, tx, caseID)
		if err != nil {
			return err
		}
		if state.CurrentRevisionID != in.BaseRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed; reload before continuing", map[string]any{
				"current_revision_id": state.CurrentRevisionID,
			})
		}

		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_tasks SET state = 'cancelled', updated_at = ?
			WHERE case_id = ? AND state IN ('queued', 'leased')
		`, now, caseID); err != nil {
			return err
		}

		if in.Action == "reject_proposal" {
			if state.ApprovedRevisionID != "" {
				var appFactsJSON string
				if err := tx.QueryRowContext(ctx, `SELECT facts_json FROM case_revisions WHERE id = ?`, state.ApprovedRevisionID).Scan(&appFactsJSON); err != nil {
					return err
				}
				var appFacts domain.RecordFacts
				_ = json.Unmarshal([]byte(appFactsJSON), &appFacts)
				validation := ValidateAndNormalizeFacts(&appFacts, scope)

				if _, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "rejected_proposal", actor, state.Facts, nil, nil, "", nil, nil, validation, now); err != nil {
					return err
				}
				if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, state.ApprovedRevisionID, state.ApprovalState, false, 0, 0, 0, 0, appFacts, now); err != nil {
					return err
				}
				if err := s.appendEventTx(ctx, tx, caseID, state.ApprovedRevisionID, state.CurrentRevisionID, actor, "proposal_rejected", in.Comment, nil, now); err != nil {
					return err
				}
			} else {
				// Rejecting a pending proposal on an unapproved case clears pending proposal & returns to human triage without archiving evidence.
				validation := ValidateAndNormalizeFacts(&state.Facts, scope)
				rejRevID, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "rejected_proposal", actor, state.Facts, nil, nil, "", nil, nil, validation, now)
				if err != nil {
					return err
				}
				if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, rejRevID, domain.StateDraft, false, 1, 0, 0, 0, state.Facts, now); err != nil {
					return err
				}
				if err := s.appendEventTx(ctx, tx, caseID, rejRevID, state.CurrentRevisionID, actor, "proposal_rejected", in.Comment, nil, now); err != nil {
					return err
				}
			}
		} else {
			archRevID, err := s.insertRevisionTx(ctx, tx, caseID, state.CurrentRevisionID, state.MaxRevNum+1, "archived", actor, state.Facts, nil, nil, "", nil, nil, ValidateAndNormalizeFacts(&state.Facts, scope), now)
			if err != nil {
				return err
			}
			if err := s.updateCaseFactsAndStateTx(ctx, tx, caseID, archRevID, domain.StateArchived, false, 0, 0, 0, 0, state.Facts, now); err != nil {
				return err
			}
			if err := s.appendEventTx(ctx, tx, caseID, archRevID, state.CurrentRevisionID, actor, "archived", in.Comment, nil, now); err != nil {
				return err
			}
		}

		updated, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return updated, err
}

type caseRevState struct {
	CurrentRevisionID  string
	ApprovedRevisionID string
	MaxRevNum          int
	ProcessingMode     domain.ProcessingMode
	ApprovalState      domain.ApprovalState
	HasPendingProposal bool
	InHumanTriage      int
	InHumanReview      int
	InAIProcessing     int
	InNeedsInfo        int
	AIReleased         int
	Facts              domain.RecordFacts
}

func (s *Service) loadCaseRevisionStateTx(ctx context.Context, tx *sql.Tx, caseID string) (*caseRevState, error) {
	var st caseRevState
	var appRev sql.NullString
	var pm, as string
	var hasPend int
	err := tx.QueryRowContext(ctx, `
		SELECT current_revision_id, approved_revision_id, processing_mode, approval_state,
		       has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released
		FROM cases WHERE id = ?
	`, caseID).Scan(
		&st.CurrentRevisionID, &appRev, &pm, &as,
		&hasPend, &st.InHumanTriage, &st.InHumanReview, &st.InAIProcessing, &st.InNeedsInfo, &st.AIReleased,
	)
	if err != nil {
		return nil, err
	}
	st.ApprovedRevisionID = appRev.String
	st.ProcessingMode = domain.ProcessingMode(pm)
	st.ApprovalState = domain.ApprovalState(as)
	st.HasPendingProposal = hasPend != 0

	var factsJSON string
	if err := tx.QueryRowContext(ctx, `SELECT facts_json FROM case_revisions WHERE id = ?`, st.CurrentRevisionID).Scan(&factsJSON); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(factsJSON), &st.Facts)
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision_number), 0) FROM case_revisions WHERE case_id = ?`, caseID).Scan(&st.MaxRevNum); err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Service) insertRevisionTx(
	ctx context.Context, tx *sql.Tx,
	caseID, parentRevID string, revNum int, kind string, actor *domain.Actor,
	facts domain.RecordFacts, suggestedScope *domain.Scope, rawExtraction map[string]any,
	model string, sourceAttIDs []string, questions []string, validation domain.ValidationReport, now string,
) (string, error) {
	revID := id.New()
	var parentArg, sugArg, rawArg any
	if parentRevID != "" {
		parentArg = parentRevID
	}
	if suggestedScope != nil {
		sugArg = encodeJSON(suggestedScope)
	}
	if rawExtraction != nil {
		rawArg = encodeJSON(rawExtraction)
	}
	if sourceAttIDs == nil {
		sourceAttIDs = []string{}
	}
	if questions == nil {
		questions = []string{}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO case_revisions (
			id, case_id, parent_revision_id, revision_number, kind, actor_id, actor_kind, origin_instance_id,
			facts_json, suggested_scope_json, raw_extraction_json, model, source_attachment_ids_json, questions_json, validation_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, revID, caseID, parentArg, revNum, kind, actor.AccountID, string(actor.Kind), s.instanceID,
		encodeJSON(facts), sugArg, rawArg, model, encodeJSON(sourceAttIDs), encodeJSON(questions), encodeJSON(validation), now,
	); err != nil {
		return "", fmt.Errorf("insert revision: %w", err)
	}
	return revID, nil
}

func (s *Service) updateCaseFactsAndStateTx(
	ctx context.Context, tx *sql.Tx, caseID, revID string,
	appState domain.ApprovalState, hasPending bool,
	tri, rev, ai, info int, facts domain.RecordFacts, now string,
) error {
	var vendorIDArg, locIDArg, totalArg any
	if facts.VendorID != "" {
		vendorIDArg = facts.VendorID
	}
	if facts.VendorLocationID != "" {
		locIDArg = facts.VendorLocationID
	}
	if facts.TotalMinor != nil {
		totalArg = *facts.TotalMinor
	}
	hasPendInt := 0
	if hasPending {
		hasPendInt = 1
	}
	splitInt := 0
	if facts.SplitEnabled {
		splitInt = 1
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE cases SET
			current_revision_id = ?, approval_state = ?, has_pending_proposal = ?,
			in_human_triage = ?, in_human_review = ?, in_ai_processing = ?, in_needs_info = ?,
			document_kind = ?, vendor_id = ?, vendor_name = ?, vendor_location_id = ?, vendor_location_name = ?,
			record_date = ?, currency = ?, total_minor = ?, reference = ?, labels_json = ?, split_enabled = ?,
			updated_at = ?
		WHERE id = ?
	`, revID, string(appState), hasPendInt,
		tri, rev, ai, info,
		string(facts.DocumentKind), vendorIDArg, facts.VendorName, locIDArg, facts.VendorLocationName,
		facts.RecordDate, facts.Currency, totalArg, facts.Reference, encodeJSON(facts.Labels), splitInt,
		now, caseID,
	)
	return err
}

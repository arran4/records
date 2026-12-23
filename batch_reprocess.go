package records

import (
	"context"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

const (
	defaultBatchReprocessLimit = 20
	maxBatchReprocessLimit     = 50
)

type BatchReprocessInput struct {
	View          string   `json:"view,omitempty"`
	GroupID       string   `json:"group_id,omitempty"`
	Queue         string   `json:"queue,omitempty"`
	ApprovalState string   `json:"approval_state,omitempty"`
	DocumentKind  string   `json:"document_kind,omitempty"`
	Query         string   `json:"query,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	LabelMatch    string   `json:"label_match,omitempty"`
	DateFrom      string   `json:"date_from,omitempty"`
	DateTo        string   `json:"date_to,omitempty"`
	Instructions  string   `json:"instructions,omitempty"`
	DryRun        bool     `json:"dry_run,omitempty"`
	Limit         int      `json:"limit,omitempty"`
}

type BatchReprocessItemOutcome struct {
	RecordID string `json:"record_id"`
	Title    string `json:"title"`
	Status   string `json:"status"` // would_queue | queued | already_queued | excluded | error
	TaskID   string `json:"task_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type BatchReprocessResult struct {
	DryRun             bool                        `json:"dry_run"`
	MatchedCount       int                         `json:"matched_count"`
	EligibleCount      int                         `json:"eligible_count"`
	QueuedCount        int                         `json:"queued_count"`
	AlreadyQueuedCount int                         `json:"already_queued_count"`
	ExcludedCount      int                         `json:"excluded_count"`
	Items              []BatchReprocessItemOutcome `json:"items"`
}

// BatchReprocessRecords safely queues a bounded batch of authorized records for AI
// reprocessing with run-specific task instructions. It never alters labels,
// permanent global rules, approved facts, or human edits.
func (s *Records) BatchReprocessRecords(ctx context.Context, actor *domain.Actor, in BatchReprocessInput) (*BatchReprocessResult, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if !in.DryRun && actor.Kind == domain.ActorAgent && !actor.HasScope(domain.ScopeTasksClaim) && !actor.HasScope(domain.ScopeProposalsWrite) {
		return nil, domain.ForbiddenError("queueing batch reprocessing requires human session or tasks:claim/proposals:write scope")
	}

	limit := in.Limit
	if limit <= 0 {
		limit = defaultBatchReprocessLimit
	}
	if limit > maxBatchReprocessLimit {
		limit = maxBatchReprocessLimit
	}

	listed, err := s.ListCases(ctx, actor, ListCasesFilter{
		View:          in.View,
		GroupID:       in.GroupID,
		Queue:         in.Queue,
		ApprovalState: in.ApprovalState,
		DocumentKind:  in.DocumentKind,
		Query:         in.Query,
		Labels:        in.Labels,
		LabelMatch:    in.LabelMatch,
		DateFrom:      in.DateFrom,
		DateTo:        in.DateTo,
		Limit:         limit,
	})
	if err != nil {
		return nil, err
	}

	instructions := strings.TrimSpace(in.Instructions)
	res := &BatchReprocessResult{
		DryRun:       in.DryRun,
		MatchedCount: len(listed.Items),
		Items:        make([]BatchReprocessItemOutcome, 0, len(listed.Items)),
	}

	for _, c := range listed.Items {
		title := strings.TrimSpace(c.Facts.Title)
		if title == "" {
			title = strings.TrimSpace(c.Facts.VendorName)
		}
		if title == "" {
			title = strings.TrimSpace(c.CaptureNote)
		}
		if title == "" {
			title = c.ID
		}
		outcome := BatchReprocessItemOutcome{RecordID: c.ID, Title: title}

		if c.ApprovalState == domain.StateArchived {
			outcome.Status = "excluded"
			outcome.Reason = "archived"
			res.ExcludedCount++
			res.Items = append(res.Items, outcome)
			continue
		}
		if c.ProcessingMode == domain.ModeHumanOnly {
			outcome.Status = "excluded"
			outcome.Reason = "human_only"
			res.ExcludedCount++
			res.Items = append(res.Items, outcome)
			continue
		}
		if c.ProcessingMode == domain.ModeHumanFirst && !c.AIReleased {
			outcome.Status = "excluded"
			outcome.Reason = "human_first_unreleased"
			res.ExcludedCount++
			res.Items = append(res.Items, outcome)
			continue
		}

		if c.PendingAITask != nil && (c.PendingAITask.State == "queued" || c.PendingAITask.State == "leased") {
			outcome.Status = "already_queued"
			outcome.TaskID = c.PendingAITask.ID
			outcome.Reason = "active task already exists"
			res.AlreadyQueuedCount++
			res.Items = append(res.Items, outcome)
			continue
		}

		res.EligibleCount++
		if in.DryRun {
			outcome.Status = "would_queue"
			res.Items = append(res.Items, outcome)
			continue
		}

		var taskID string
		qErr := s.withTx(ctx, func(q *sqlc.Queries) error {
			if _, _, vErr := requireCaseVisible(ctx, q, actor, c.ID); vErr != nil {
				outcome.Status = "excluded"
				outcome.Reason = "unauthorized"
				res.ExcludedCount++
				res.EligibleCount--
				return nil
			}
			state, sErr := s.loadCaseRevisionStateTx(ctx, q, c.ID)
			if sErr != nil {
				return sErr
			}
			if state.ApprovalState == domain.StateArchived {
				outcome.Status = "excluded"
				outcome.Reason = "archived"
				res.ExcludedCount++
				res.EligibleCount--
				return nil
			}
			if state.ProcessingMode == domain.ModeHumanOnly {
				outcome.Status = "excluded"
				outcome.Reason = "human_only"
				res.ExcludedCount++
				res.EligibleCount--
				return nil
			}
			if state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0 {
				outcome.Status = "excluded"
				outcome.Reason = "human_first_unreleased"
				res.ExcludedCount++
				res.EligibleCount--
				return nil
			}
			if existing, tErr := q.GetActiveAITaskForCase(ctx, c.ID); tErr == nil && (existing.State == "queued" || existing.State == "leased") {
				taskID = existing.ID
				outcome.Status = "already_queued"
				outcome.TaskID = existing.ID
				outcome.Reason = "active task already exists"
				res.AlreadyQueuedCount++
				res.EligibleCount--
				return nil
			}
			kind := "triage"
			if state.ApprovedRevisionID != "" {
				kind = "enhance"
			} else if state.HasAIProposal {
				kind = "redo"
			}
			reason := instructions
			if reason == "" {
				reason = "Batch reprocessing requested"
			}
			now := nowUTC()
			taskID = id.New()
			if err := q.InsertAITask(ctx, sqlc.InsertAITaskParams{
				ID:                 taskID,
				CaseID:             c.ID,
				Kind:               kind,
				State:              "queued",
				BaseRevisionID:     state.CurrentRevisionID,
				Reason:             reason,
				RequestedByActorID: actor.AccountID,
				CreatedAt:          now,
				UpdatedAt:          now,
			}); err != nil {
				return err
			}
			if actor.Kind == domain.ActorHuman && state.AIReleased == 0 {
				if err := q.UpdateCaseAIReleased(ctx, c.ID); err != nil {
					return err
				}
			}
			if err := s.updateCaseFactsAndStateTx(ctx, q, c.ID, state.CurrentRevisionID, state.ApprovalState, state.HasPendingProposal, state.InHumanTriage, state.InHumanReview, 1, state.InNeedsInfo, state.Facts, now); err != nil {
				return err
			}
			if err := s.appendEventTx(ctx, q, c.ID, state.CurrentRevisionID, "", actor, "batch_reprocess_queued", instructions, map[string]any{
				"task_id":   taskID,
				"task_kind": kind,
			}, now); err != nil {
				return err
			}
			outcome.Status = "queued"
			outcome.TaskID = taskID
			res.QueuedCount++
			return nil
		})
		if qErr != nil {
			outcome.Status = "error"
			outcome.Reason = qErr.Error()
		}
		res.Items = append(res.Items, outcome)
	}
	return res, nil
}

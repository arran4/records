package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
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
		if ds, dsErr := q.GetCaseDismissState(ctx, t.CaseID); dsErr == nil && ds.DismissedAt.Valid && ds.DismissedAt.String != "" {
			return domain.ConflictError("record_dismissed", "record is dismissed; restore it from Trash before claiming tasks", nil)
		}
		if in.BaseRevisionID != "" && in.BaseRevisionID != row.CurrentRevisionID {
			return domain.ConflictError("revision_conflict", "case revision changed before claim; refresh the record and retry", map[string]any{
				"record_id":             t.CaseID,
				"task_id":               t.ID,
				"current_revision_id":   row.CurrentRevisionID,
				"task_base_revision_id": t.BaseRevisionID,
				"stale_task":            t.BaseRevisionID != row.CurrentRevisionID,
				"next_action":           "call records_prepare_record_processing with record_id or retry claim with current_revision_id",
			})
		}

		nowTime := time.Now().UTC()
		now := nowTime.Format(time.RFC3339Nano)
		if t.State == "leased" && row.LeaseExpiresAt.Valid {
			if expT, pErr := time.Parse(time.RFC3339Nano, row.LeaseExpiresAt.String); pErr == nil && expT.After(nowTime) {
				return domain.ConflictError("task_already_leased", "task is currently leased by another worker", map[string]any{
					"record_id":        t.CaseID,
					"task_id":          t.ID,
					"lease_expires_at": row.LeaseExpiresAt.String,
				})
			}
		} else if t.State != "queued" && t.State != "leased" {
			return domain.ConflictError("task_not_claimable", fmt.Sprintf("task is in state %q", t.State), map[string]any{
				"record_id": t.CaseID,
				"task_id":   t.ID,
				"state":     t.State,
			})
		}

		refreshedFrom := ""
		if t.BaseRevisionID != row.CurrentRevisionID {
			refreshedFrom = t.BaseRevisionID
		}

		newLeaseID := id.New()
		newExp := nowTime.Add(s.cfg.LeaseDuration).Format(time.RFC3339Nano)
		if err := q.LeaseAITask(ctx, sqlc.LeaseAITaskParams{
			BaseRevisionID:  row.CurrentRevisionID,
			LeaseID:         nullStr(newLeaseID),
			LeasedByTokenID: nullStr(actor.TokenID),
			LeasedByActorID: nullStr(actor.AccountID),
			LeaseExpiresAt:  nullStr(newExp),
			UpdatedAt:       now,
			ID:              t.ID,
		}); err != nil {
			return err
		}

		evPayload := map[string]any{
			"task_id":          t.ID,
			"lease_id":         newLeaseID,
			"lease_expires_at": newExp,
		}
		if refreshedFrom != "" {
			evPayload["refreshed_from_revision_id"] = refreshedFrom
		}
		if err := s.appendEventTx(ctx, q, t.CaseID, row.CurrentRevisionID, row.CurrentRevisionID, actor, "ai_task_claimed", "", evPayload, now); err != nil {
			return err
		}

		t.State = "leased"
		t.BaseRevisionID = row.CurrentRevisionID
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

type EvidenceSummaryItem struct {
	AttachmentID string `json:"attachment_id"`
	Role         string `json:"role"`
	Name         string `json:"name"`
	MimeType     string `json:"mime_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"sha256"`
}

type PrepareRecordProcessingResult struct {
	RecordID        string                      `json:"record_id"`
	CaseID          string                      `json:"case_id"`
	RecordURL       string                      `json:"record_url,omitempty"`
	AttachURL       string                      `json:"attach_url,omitempty"`
	RevisionID      string                      `json:"revision_id"`
	Claimed         bool                        `json:"claimed"`
	AlreadyLeased   bool                        `json:"already_leased,omitempty"`
	Task            *domain.AITask              `json:"task,omitempty"`
	LeaseID         string                      `json:"lease_id,omitempty"`
	Record          domain.Case                 `json:"record"`
	History         []domain.CaseEvent          `json:"history"`
	Revisions       []domain.CaseRevision       `json:"revisions"`
	Context         *domain.ContextPayload      `json:"context,omitempty"`
	ApplicableNotes []domain.ContextNote        `json:"applicable_notes,omitempty"`
	Comments        []domain.CaseEvent          `json:"comments,omitempty"`
	OpenQuestions   []domain.InformationRequest `json:"open_questions,omitempty"`
	Evidence        []EvidenceSummaryItem       `json:"evidence"`
	NextActions     []string                    `json:"next_actions"`
}

type PrepareNextRecordInput struct {
	View    string `json:"view,omitempty" jsonschema:"Scope view: all (default) or group"`
	GroupID string `json:"group_id,omitempty" jsonschema:"Group UUID when view=group"`
}

type PrepareNextRecordResult struct {
	QueueEmpty     bool                           `json:"queue_empty"`
	RemainingCount int                            `json:"remaining_count"`
	Record         *PrepareRecordProcessingResult `json:"record,omitempty"`
	NextActions    []string                       `json:"next_actions"`
}

type DeferAITaskInput struct {
	LeaseID string `json:"lease_id,omitempty" jsonschema:"Active lease UUID to release"`
	Reason  string `json:"reason,omitempty" jsonschema:"Reason for deferring task back to queued state"`
}

func buildEvidenceSummary(c *domain.Case) []EvidenceSummaryItem {
	out := make([]EvidenceSummaryItem, 0, len(c.Attachments))
	for _, a := range c.Attachments {
		out = append(out, EvidenceSummaryItem{
			AttachmentID: a.ID,
			Role:         a.Role,
			Name:         a.Name,
			MimeType:     a.MimeType,
			SizeBytes:    a.SizeBytes,
			SHA256:       a.SHA256,
		})
	}
	return out
}

// ClaimAITaskByRecordID claims the active queued or expired-lease AI task for recordID.
func (s *Records) ClaimAITaskByRecordID(ctx context.Context, actor *domain.Actor, recordID string, in ClaimAITaskInput) (*ClaimedTaskResult, error) {
	if err := requireScope(actor, domain.ScopeTasksClaim); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, recordID); err != nil {
		return nil, err
	}
	active, err := s.q.GetActiveAITaskForCase(ctx, recordID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("no active ai task for record")
	}
	if err != nil {
		return nil, err
	}
	return s.ClaimAITask(ctx, actor, active.ID, in)
}

// PrepareRecordForAIProcessing loads a specific record directly by record_id,
// claiming any eligible queued (or expired-lease) AI task atomically when the
// caller holds tasks:claim, and returns full context, revisions, evidence
// metadata, and actionable next steps without requiring search/list round trips.
func (s *Records) PrepareRecordForAIProcessing(ctx context.Context, actor *domain.Actor, recordID string, in ClaimAITaskInput) (*PrepareRecordProcessingResult, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	recordID = strings.TrimSpace(recordID)
	if recordID == "" {
		return nil, domain.ValidationError("missing_record_id", "record_id is required", nil)
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, recordID); err != nil {
		return nil, err
	}

	c, err := s.GetCase(ctx, actor, recordID)
	if err != nil {
		return nil, err
	}
	if c.ProcessingMode == domain.ModeHumanOnly {
		return nil, domain.ForbiddenError("record is marked human_only and cannot be processed by AI")
	}
	if c.ProcessingMode == domain.ModeHumanFirst && !c.AIReleased {
		return nil, domain.ForbiddenError("record is human_first and has not been released to AI")
	}
	if c.ApprovalState == domain.StateArchived {
		return nil, domain.ConflictError("case_archived", "record is archived", map[string]any{
			"record_id": c.ID,
		})
	}
	if in.BaseRevisionID != "" && in.BaseRevisionID != c.RevisionID {
		return nil, domain.ConflictError("revision_conflict", "record revision changed; refresh and retry", map[string]any{
			"record_id":           c.ID,
			"current_revision_id": c.RevisionID,
			"next_action":         "call records_prepare_record_processing with record_id and the current revision_id (or omit base_revision_id)",
		})
	}

	res := &PrepareRecordProcessingResult{
		RecordID:   c.ID,
		CaseID:     c.ID,
		RecordURL:  s.RecordURL(c.ID),
		AttachURL:  s.AttachURL(c.ID),
		RevisionID: c.RevisionID,
		Record:     *c,
		Evidence:   buildEvidenceSummary(c),
	}

	active, tErr := s.q.GetActiveAITaskForCase(ctx, c.ID)
	if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) {
		return nil, tErr
	}
	if tErr == nil {
		task := domain.AITask{
			ID:                  active.ID,
			CaseID:              active.CaseID,
			Kind:                active.Kind,
			State:               active.State,
			BaseRevisionID:      active.BaseRevisionID,
			Reason:              active.Reason,
			RequestedByActorID:  active.RequestedByActorID,
			LeasedByActorID:     active.LeasedByActorID.String,
			LeaseExpiresAt:      active.LeaseExpiresAt.String,
			CompletedRevisionID: active.CompletedRevisionID.String,
			ErrorMessage:        active.ErrorMessage,
			CreatedAt:           active.CreatedAt,
			UpdatedAt:           active.UpdatedAt,
		}
		isExpired := true
		if task.State == "leased" && active.LeaseExpiresAt.Valid {
			if expT, pErr := time.Parse(time.RFC3339Nano, active.LeaseExpiresAt.String); pErr == nil && expT.After(time.Now().UTC()) {
				isExpired = false
			}
		}
		if task.State == "leased" && !isExpired {
			res.Task = &task
			res.AlreadyLeased = true
		} else if actor.HasScope(domain.ScopeTasksClaim) {
			claimed, cErr := s.ClaimAITask(ctx, actor, task.ID, in)
			if cErr != nil {
				var apiErr *domain.APIError
				if errors.As(cErr, &apiErr) && apiErr.Code == "task_already_leased" {
					res.Task = &task
					res.AlreadyLeased = true
				} else {
					return nil, cErr
				}
			} else {
				res.Claimed = true
				tCopy := claimed.Task
				res.Task = &tCopy
				res.LeaseID = claimed.Task.LeaseID
				res.Record = claimed.Case
				res.RevisionID = claimed.Case.RevisionID
				res.Evidence = buildEvidenceSummary(&claimed.Case)
				res.History = claimed.History
				res.Context = claimed.Context
			}
		} else {
			res.Task = &task
		}
	}

	if res.History == nil {
		if hist, hErr := s.GetCaseHistory(ctx, actor, c.ID); hErr == nil {
			res.History = hist
		}
	}
	if revs, rErr := s.ListCaseRevisions(ctx, actor, c.ID); rErr == nil {
		res.Revisions = revs
	}
	if res.Context == nil && actor.HasScope(domain.ScopeContextRead) {
		var gid string
		if res.Record.Scope.Kind == domain.ScopeGroup {
			gid = res.Record.Scope.GroupID
		}
		if ctxPayload, ctxErr := s.GetContext(ctx, actor, gid, c.ID); ctxErr == nil {
			res.Context = ctxPayload
		}
	}
	if actor.HasScope(domain.ScopeContextRead) {
		var gid string
		if res.Record.Scope.Kind == domain.ScopeGroup {
			gid = res.Record.Scope.GroupID
		}
		if notes, nErr := s.ResolveContextualNotes(ctx, actor, string(res.Record.Scope.Kind), gid, res.Record.Facts.VendorID, res.Record.ID, true); nErr == nil {
			res.ApplicableNotes = notes
		}
	}
	// Populate bounded chronological comments and open questions distinct from living guides (#134).
	const maxContextComments = 50
	var comments []domain.CaseEvent
	for _, ev := range res.History {
		if ev.Type == "comment" {
			comments = append(comments, ev)
		}
	}
	if len(comments) > maxContextComments {
		comments = comments[len(comments)-maxContextComments:]
	}
	res.Comments = comments
	for _, ir := range res.Record.InformationRequests {
		if ir.Status == "open" {
			res.OpenQuestions = append(res.OpenQuestions, ir)
		}
	}

	if len(res.Evidence) > 0 {
		res.NextActions = append(res.NextActions, "Inspect each relevant attachment with records_read_attachment using record_id and attachment_id.")
	} else {
		res.NextActions = append(res.NextActions, "No files are attached yet; request upload via records_prepare_evidence_upload or ask the user to attach the original receipt before finalizing facts.")
	}
	switch {
	case res.Claimed:
		res.NextActions = append(res.NextActions, fmt.Sprintf("Submit extracted or corrected facts with records_submit_proposal using record_id=%q, base_revision_id=%q, and lease_id=%q.", res.RecordID, res.RevisionID, res.LeaseID))
	case res.AlreadyLeased:
		res.NextActions = append(res.NextActions, fmt.Sprintf("Task %s is actively leased until %s; wait for lease expiry or review timeline comments before submitting a proposal.", res.Task.ID, res.Task.LeaseExpiresAt))
	default:
		res.NextActions = append(res.NextActions, fmt.Sprintf("No active claimed task lease; if authorized (proposals:write), submit facts directly with records_submit_proposal using record_id=%q and base_revision_id=%q.", res.RecordID, res.RevisionID))
	}
	res.NextActions = append(res.NextActions, "All proposals stay pending_review until approved by a human in Records.")
	return res, nil
}

// PrepareNextRecordForAIProcessing atomically claims the oldest eligible authorized
// queued (or expired-lease) AI task, returning an explicit QueueEmpty=true result
// distinct from errors when no eligible work remains.
func (s *Records) PrepareNextRecordForAIProcessing(ctx context.Context, actor *domain.Actor, in PrepareNextRecordInput) (*PrepareNextRecordResult, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if err := requireScope(actor, domain.ScopeTasksClaim); err != nil {
		return nil, err
	}
	view := strings.TrimSpace(in.View)
	if view == "" {
		view = "all"
	}
	tasks, err := s.ListAITasks(ctx, actor, ListAITasksFilter{
		View:    view,
		GroupID: strings.TrimSpace(in.GroupID),
		Limit:   100,
	})
	if err != nil {
		return nil, err
	}
	// Deterministic oldest-eligible-first ordering with stable ID tie-break.
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Task.CreatedAt != tasks[j].Task.CreatedAt {
			return tasks[i].Task.CreatedAt < tasks[j].Task.CreatedAt
		}
		return tasks[i].Task.ID < tasks[j].Task.ID
	})
	if len(tasks) == 0 {
		return &PrepareNextRecordResult{
			QueueEmpty:     true,
			RemainingCount: 0,
			NextActions:    []string{"Queue is empty: no eligible authorized AI tasks are ready to process."},
		}, nil
	}

	for i, tv := range tasks {
		prep, pErr := s.PrepareRecordForAIProcessing(ctx, actor, tv.Task.CaseID, ClaimAITaskInput{})
		if pErr != nil {
			// Skip records that became ineligible or inaccessible concurrently without starving later tasks.
			if errors.Is(pErr, domain.ErrForbidden) || errors.Is(pErr, domain.ErrNotFound) {
				continue
			}
			var apiErr *domain.APIError
			if errors.As(pErr, &apiErr) && (apiErr.Code == "case_archived" || apiErr.Code == "task_already_leased" || apiErr.Code == "record_dismissed") {
				continue
			}
			return nil, pErr
		}
		if prep.AlreadyLeased && !prep.Claimed {
			continue
		}
		rem := len(tasks) - i - 1
		if rem < 0 {
			rem = 0
		}
		return &PrepareNextRecordResult{
			QueueEmpty:     false,
			RemainingCount: rem,
			Record:         prep,
			NextActions:    prep.NextActions,
		}, nil
	}
	return &PrepareNextRecordResult{
		QueueEmpty:     true,
		RemainingCount: 0,
		NextActions:    []string{"Queue is empty: all candidate tasks are actively leased or ineligible."},
	}, nil
}

// DeferAITask releases an active leased AI task back to queued so it can be safely retried later.
func (s *Records) DeferAITask(ctx context.Context, actor *domain.Actor, taskID string, in DeferAITaskInput) error {
	if err := requireScope(actor, domain.ScopeTasksClaim); err != nil {
		return err
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return domain.ValidationError("missing_task_id", "task_id is required", nil)
	}
	var caseID, leaseID, curRev, state string
	err := s.db.QueryRowContext(ctx, `SELECT case_id, COALESCE(lease_id,''), base_revision_id, state FROM ai_tasks WHERE id = ?`, taskID).
		Scan(&caseID, &leaseID, &curRev, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("ai task not found")
	}
	if err != nil {
		return err
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return err
	}
	if state != "leased" {
		return domain.ConflictError("task_not_leased", fmt.Sprintf("cannot defer task in state %q", state), nil)
	}
	if in.LeaseID != "" && leaseID != in.LeaseID {
		return domain.ConflictError("invalid_lease", "lease_id does not match the active lease for this task", nil)
	}
	now := nowUTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE ai_tasks
		SET state = 'queued', lease_id = NULL, leased_by_token_id = NULL, leased_by_actor_id = NULL, lease_expires_at = NULL, updated_at = ?
		WHERE id = ? AND state = 'leased' AND COALESCE(lease_id,'') = ?
	`, now, taskID, leaseID)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		return domain.ConflictError("task_not_leased", "task lease changed concurrently", nil)
	}
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		return s.appendEventTx(ctx, q, caseID, curRev, "", actor, "ai_task_deferred", strings.TrimSpace(in.Reason), map[string]any{
			"task_id": taskID,
		}, now)
	})
}

type SubmitProposalInput struct {
	BaseRevisionID        string             `json:"base_revision_id"`
	LeaseID               string             `json:"lease_id,omitempty"`
	SuggestedScope        *domain.Scope      `json:"suggested_scope,omitempty"`
	CreateMissingMerchant bool               `json:"create_missing_merchant,omitempty"`
	Facts                 domain.RecordFacts `json:"facts"`
	Model                 string             `json:"model,omitempty"`
	SourceAttachmentIDs   []string           `json:"source_attachment_ids,omitempty"`
	SourceNoteVersions    []string           `json:"source_note_versions,omitempty"`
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
		ownerAccountID, scope, err := requireCaseVisible(ctx, q, actor, caseID)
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
		if ds, dsErr := q.GetCaseDismissState(ctx, caseID); dsErr == nil && ds.DismissedAt.Valid && ds.DismissedAt.String != "" {
			return domain.ConflictError("record_dismissed", "record is dismissed; restore it from Trash before submitting proposals", nil)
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
		// Preserve human-edited title and line item names/observations when omitted on AI redo (#71, #77).
		if strings.TrimSpace(facts.Title) == "" && strings.TrimSpace(state.Facts.Title) != "" {
			facts.Title = state.Facts.Title
		}
		if len(state.Facts.Lines) > 0 && len(facts.Lines) > 0 {
			prevByID := make(map[string]domain.LineItem, len(state.Facts.Lines))
			for _, pl := range state.Facts.Lines {
				if pl.ID != "" {
					prevByID[pl.ID] = pl
				}
			}
			for i := range facts.Lines {
				ln := &facts.Lines[i]
				if pl, ok := prevByID[ln.ID]; ok {
					if strings.TrimSpace(ln.ObservedDescription) == "" && pl.ObservedDescription != "" {
						ln.ObservedDescription = pl.ObservedDescription
					}
					if strings.TrimSpace(ln.NormalizedName) == "" && pl.NormalizedName != "" {
						ln.NormalizedName = pl.NormalizedName
					}
				}
			}
		}
		if err := s.canonicalizeFactsVendorTx(ctx, q, actor, scope, &facts); err != nil {
			return err
		}
		// Splits are independent of filing scope; validate against the current scope.
		validation := ValidateAndNormalizeFacts(&facts, scope)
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
		payload := map[string]any{
			"model":               in.Model,
			"self_reported_model": strings.TrimSpace(in.Model),
			"suggested_scope":     in.SuggestedScope,
			"questions":           in.Questions,
		}
		if len(in.SourceNoteVersions) > 0 {
			payload["source_note_versions"] = in.SourceNoteVersions
		}
		if err := s.appendEventTx(ctx, q, caseID, newRevID, state.CurrentRevisionID, actor, "proposal_submitted", in.Comment, payload, now); err != nil {
			return err
		}

		updated, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	if err == nil && updated != nil {
		s.notifyCaseParticipants(ctx, actor, updated.ID, updated.OwnerAccountID, updated.Scope, "proposal_submitted", "AI proposal submitted for review")
	}
	return updated, err
}

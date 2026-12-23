package records

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type CreateInformationRequestInput struct {
	Question string `json:"question"`
	Blocking bool   `json:"blocking,omitempty"`
}

type ResolveInformationRequestInput struct {
	Resolve        bool   `json:"resolve"`
	ResolutionNote string `json:"resolution_note,omitempty"`
}

// CreateInformationRequest records an explicit open question/missing-information request
// on a record without cancelling or stranding queued AI work or forcing an exclusive state transition.
func (s *Records) CreateInformationRequest(ctx context.Context, actor *domain.Actor, caseID string, in CreateInformationRequestInput) (*domain.InformationRequest, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if actor.Kind == domain.ActorAgent && !actor.HasScope(domain.ScopeProposalsWrite) && !actor.HasScope(domain.ScopeTasksClaim) {
		return nil, domain.ForbiddenError("mutating information requests requires human session or proposals:write/tasks:claim scope")
	}
	question := strings.TrimSpace(in.Question)
	if question == "" {
		return nil, domain.ValidationError("empty_question", "question is required", nil)
	}
	var out *domain.InformationRequest
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, caseID); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if state.ApprovalState == domain.StateArchived {
			return domain.ConflictError("case_archived", "record is archived", nil)
		}
		if actor.Kind == domain.ActorAgent {
			if state.ProcessingMode == domain.ModeHumanOnly {
				return domain.ForbiddenError("record is human_only; agent updates are not permitted")
			}
			if state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0 {
				return domain.ForbiddenError("record is human_first and has not been released to AI")
			}
		}

		now := nowUTC()
		reqID := id.New()
		var blockingInt int64
		if in.Blocking {
			blockingInt = 1
		}
		if err := q.InsertInformationRequest(ctx, sqlc.InsertInformationRequestParams{
			ID:            reqID,
			CaseID:        caseID,
			Question:      question,
			AuthorActorID: actor.AccountID,
			AuthorKind:    string(actor.Kind),
			AuthorName:    actor.DisplayName,
			Blocking:      blockingInt,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			return err
		}
		if err := q.SetCaseNeedsInfoFlag(ctx, sqlc.SetCaseNeedsInfoFlagParams{
			InNeedsInfo: 1,
			UpdatedAt:   now,
			ID:          caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, state.CurrentRevisionID, "", actor, "information_requested", question, map[string]any{
			"request_id": reqID,
			"blocking":   in.Blocking,
		}, now); err != nil {
			return err
		}
		out = &domain.InformationRequest{
			ID:            reqID,
			CaseID:        caseID,
			Question:      question,
			AuthorActorID: actor.AccountID,
			AuthorKind:    string(actor.Kind),
			AuthorName:    actor.DisplayName,
			Blocking:      in.Blocking,
			Status:        "open",
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		return nil
	})
	if err == nil && out != nil {
		if vis, vErr := s.q.GetCaseVisibility(ctx, caseID); vErr == nil {
			sc := domain.Scope{Kind: domain.ScopeKind(vis.ScopeKind)}
			if vis.GroupID.Valid {
				sc.GroupID = vis.GroupID.String
			}
			s.notifyCaseParticipants(ctx, actor, caseID, vis.OwnerAccountID, sc, "info_requested", "Information requested on record: "+out.Question)
		}
	}
	return out, err
}

// ResolveInformationRequest resolves or reopens an explicit information request on a record
// and updates the derived in_needs_info flag from the count of remaining open requests.
func (s *Records) ResolveInformationRequest(ctx context.Context, actor *domain.Actor, caseID, requestID string, in ResolveInformationRequestInput) (*domain.InformationRequest, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if actor.Kind == domain.ActorAgent && !actor.HasScope(domain.ScopeProposalsWrite) && !actor.HasScope(domain.ScopeTasksClaim) {
		return nil, domain.ForbiddenError("mutating information requests requires human session or proposals:write/tasks:claim scope")
	}
	var out *domain.InformationRequest
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, caseID); err != nil {
			return err
		}
		state, err := s.loadCaseRevisionStateTx(ctx, q, caseID)
		if err != nil {
			return err
		}
		if state.ApprovalState == domain.StateArchived {
			return domain.ConflictError("case_archived", "record is archived", nil)
		}
		if actor.Kind == domain.ActorAgent {
			if state.ProcessingMode == domain.ModeHumanOnly {
				return domain.ForbiddenError("record is human_only; agent updates are not permitted")
			}
			if state.ProcessingMode == domain.ModeHumanFirst && state.AIReleased == 0 {
				return domain.ForbiddenError("record is human_first and has not been released to AI")
			}
		}

		existing, err := q.GetInformationRequestByID(ctx, sqlc.GetInformationRequestByIDParams{
			ID:     requestID,
			CaseID: caseID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("information request not found")
		}
		if err != nil {
			return err
		}

		now := nowUTC()
		status := "open"
		note := strings.TrimSpace(in.ResolutionNote)
		var resActorID sql.NullString
		var resActorName string
		var resAt sql.NullString
		evType := "information_request_reopened"
		if in.Resolve {
			status = "resolved"
			resActorID = nullStr(actor.AccountID)
			resActorName = actor.DisplayName
			resAt = nullStr(now)
			evType = "information_request_resolved"
		}
		if err := q.UpdateInformationRequestStatus(ctx, sqlc.UpdateInformationRequestStatusParams{
			Status:            status,
			ResolutionNote:    note,
			ResolvedByActorID: resActorID,
			ResolvedByName:    resActorName,
			ResolvedAt:        resAt,
			UpdatedAt:         now,
			ID:                requestID,
			CaseID:            caseID,
		}); err != nil {
			return err
		}

		openCount, err := q.CountOpenInformationRequestsByCase(ctx, caseID)
		if err != nil {
			return err
		}
		var flag int64
		if openCount > 0 {
			flag = 1
		}
		if err := q.SetCaseNeedsInfoFlag(ctx, sqlc.SetCaseNeedsInfoFlagParams{
			InNeedsInfo: flag,
			UpdatedAt:   now,
			ID:          caseID,
		}); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, q, caseID, state.CurrentRevisionID, "", actor, evType, note, map[string]any{
			"request_id": requestID,
		}, now); err != nil {
			return err
		}
		out = &domain.InformationRequest{
			ID:                existing.ID,
			CaseID:            existing.CaseID,
			Question:          existing.Question,
			AuthorActorID:     existing.AuthorActorID,
			AuthorKind:        existing.AuthorKind,
			AuthorName:        existing.AuthorName,
			Blocking:          existing.Blocking == 1,
			Status:            status,
			ResolutionNote:    note,
			ResolvedByActorID: resActorID.String,
			ResolvedByName:    resActorName,
			ResolvedAt:        resAt.String,
			CreatedAt:         existing.CreatedAt,
			UpdatedAt:         now,
		}
		return nil
	})
	return out, err
}

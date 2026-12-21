package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type UpsertNoteInput struct {
	ID      string  `json:"id,omitempty"`
	GroupID *string `json:"group_id,omitempty"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
}

type UpsertRuleInput struct {
	ID      string  `json:"id,omitempty"`
	GroupID *string `json:"group_id,omitempty"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
	Enabled *bool   `json:"enabled,omitempty"`
}

func (s *Records) ListNotes(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.ContextNote, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}
	rows, err := s.q.ListVisibleNotes(ctx, sqlc.ListVisibleNotesParams{
		OwnerAccountID: actor.AccountID,
		AccountID:      nullStr(actor.AccountID),
	})
	if err != nil {
		return nil, err
	}

	var out []domain.ContextNote
	for _, r := range rows {
		n := domain.ContextNote{
			ID:             r.ID,
			ScopeKind:      r.ScopeKind,
			OwnerAccountID: r.OwnerAccountID,
			Title:          r.Title,
			Body:           r.Body,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		}
		if r.GroupID.Valid && r.GroupID.String != "" {
			if !actor.CanAccessGroup(r.GroupID.String) {
				continue
			}
			if groupID != "" && r.GroupID.String != groupID {
				continue
			}
			g := r.GroupID.String
			n.GroupID = &g
		} else if !actor.CanAccessUncategorized() {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

func (s *Records) UpsertNote(ctx context.Context, actor *domain.Actor, in UpsertNoteInput) (*domain.ContextNote, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	if in.Title == "" && in.Body == "" {
		return nil, domain.ValidationError("invalid_note", "title or body is required", nil)
	}
	if in.Title == "" {
		in.Title = "Context note"
	}

	scopeKind := "account"
	var cleanGID *string
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.q, actor, g); err != nil {
			return nil, err
		}
		scopeKind = "group"
		cleanGID = &g
	}

	now := nowUTC()
	if in.ID != "" {
		existing, err := s.q.GetContextNoteScope(ctx, in.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("note not found")
		}
		if err != nil {
			return nil, err
		}
		if existing.GroupID.Valid && existing.GroupID.String != "" {
			if err := requireGroupAccess(ctx, s.q, actor, existing.GroupID.String); err != nil {
				return nil, err
			}
		} else if existing.OwnerAccountID != actor.AccountID {
			return nil, domain.NotFoundError("note not found")
		}

		if err := s.q.UpdateContextNote(ctx, sqlc.UpdateContextNoteParams{
			Title:            in.Title,
			Body:             in.Body,
			UpdatedByActorID: actor.AccountID,
			UpdatedAt:        now,
			ID:               in.ID,
		}); err != nil {
			return nil, err
		}
		return &domain.ContextNote{
			ID:             in.ID,
			ScopeKind:      scopeKind,
			OwnerAccountID: existing.OwnerAccountID,
			GroupID:        cleanGID,
			Title:          in.Title,
			Body:           in.Body,
			CreatedAt:      now,
			UpdatedAt:      now,
		}, nil
	}

	nid := id.New()
	if err := s.q.InsertContextNote(ctx, sqlc.InsertContextNoteParams{
		ID:               nid,
		ScopeKind:        scopeKind,
		OwnerAccountID:   actor.AccountID,
		GroupID:          nullStrPtr(cleanGID),
		Title:            in.Title,
		Body:             in.Body,
		UpdatedByActorID: actor.AccountID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}); err != nil {
		return nil, fmt.Errorf("insert note: %w", err)
	}
	return &domain.ContextNote{
		ID:             nid,
		ScopeKind:      scopeKind,
		OwnerAccountID: actor.AccountID,
		GroupID:        cleanGID,
		Title:          in.Title,
		Body:           in.Body,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *Records) ListRules(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.StandingRule, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}
	rows, err := s.q.ListVisibleRules(ctx, sqlc.ListVisibleRulesParams{
		OwnerAccountID: actor.AccountID,
		AccountID:      nullStr(actor.AccountID),
	})
	if err != nil {
		return nil, err
	}

	var out []domain.StandingRule
	for _, r := range rows {
		rule := domain.StandingRule{
			ID:             r.ID,
			ScopeKind:      r.ScopeKind,
			OwnerAccountID: r.OwnerAccountID,
			Title:          r.Title,
			Body:           r.Body,
			Enabled:        r.Enabled != 0,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		}
		if r.GroupID.Valid && r.GroupID.String != "" {
			if !actor.CanAccessGroup(r.GroupID.String) {
				continue
			}
			if groupID != "" && r.GroupID.String != groupID {
				continue
			}
			g := r.GroupID.String
			rule.GroupID = &g
		} else if !actor.CanAccessUncategorized() {
			continue
		}
		out = append(out, rule)
	}
	return out, nil
}

func (s *Records) UpsertRule(ctx context.Context, actor *domain.Actor, in UpsertRuleInput) (*domain.StandingRule, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	if in.Title == "" || in.Body == "" {
		return nil, domain.ValidationError("invalid_rule", "title and body are required", nil)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	var enabledInt int64
	if enabled {
		enabledInt = 1
	}

	scopeKind := "account"
	var cleanGID *string
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.q, actor, g); err != nil {
			return nil, err
		}
		scopeKind = "group"
		cleanGID = &g
	}

	now := nowUTC()
	if in.ID != "" {
		existing, err := s.q.GetStandingRuleScope(ctx, in.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("rule not found")
		}
		if err != nil {
			return nil, err
		}
		if existing.GroupID.Valid && existing.GroupID.String != "" {
			if err := requireGroupAccess(ctx, s.q, actor, existing.GroupID.String); err != nil {
				return nil, err
			}
		} else if existing.OwnerAccountID != actor.AccountID {
			return nil, domain.NotFoundError("rule not found")
		}
		if err := s.q.UpdateStandingRule(ctx, sqlc.UpdateStandingRuleParams{
			Title:            in.Title,
			Body:             in.Body,
			Enabled:          enabledInt,
			UpdatedByActorID: actor.AccountID,
			UpdatedAt:        now,
			ID:               in.ID,
		}); err != nil {
			return nil, err
		}
		return &domain.StandingRule{
			ID:             in.ID,
			ScopeKind:      scopeKind,
			OwnerAccountID: existing.OwnerAccountID,
			GroupID:        cleanGID,
			Title:          in.Title,
			Body:           in.Body,
			Enabled:        enabled,
			CreatedAt:      now,
			UpdatedAt:      now,
		}, nil
	}

	rid := id.New()
	if err := s.q.InsertStandingRule(ctx, sqlc.InsertStandingRuleParams{
		ID:               rid,
		ScopeKind:        scopeKind,
		OwnerAccountID:   actor.AccountID,
		GroupID:          nullStrPtr(cleanGID),
		Title:            in.Title,
		Body:             in.Body,
		Enabled:          enabledInt,
		UpdatedByActorID: actor.AccountID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}); err != nil {
		return nil, fmt.Errorf("insert rule: %w", err)
	}
	return &domain.StandingRule{
		ID:             rid,
		ScopeKind:      scopeKind,
		OwnerAccountID: actor.AccountID,
		GroupID:        cleanGID,
		Title:          in.Title,
		Body:           in.Body,
		Enabled:        enabled,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

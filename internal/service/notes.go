package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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

func (s *Service) ListNotes(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.ContextNote, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope_kind, owner_account_id, group_id, title, body, created_at, updated_at
		FROM context_notes
		WHERE (scope_kind = 'account' AND owner_account_id = ?)
		   OR (scope_kind = 'group' AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = context_notes.group_id AND gm.account_id = ?
		   ))
		ORDER BY updated_at DESC
	`, actor.AccountID, actor.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ContextNote
	for rows.Next() {
		var n domain.ContextNote
		var gid sql.NullString
		if err := rows.Scan(&n.ID, &n.ScopeKind, &n.OwnerAccountID, &gid, &n.Title, &n.Body, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		if gid.Valid && gid.String != "" {
			if !actor.CanAccessGroup(gid.String) {
				continue
			}
			if groupID != "" && gid.String != groupID {
				continue
			}
			g := gid.String
			n.GroupID = &g
		} else {
			if !actor.CanAccessUncategorized() {
				continue
			}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Service) UpsertNote(ctx context.Context, actor *domain.Actor, in UpsertNoteInput) (*domain.ContextNote, error) {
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
	var gidArg any = nil
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.db, actor, g); err != nil {
			return nil, err
		}
		scopeKind = "group"
		cleanGID = &g
		gidArg = g
	}

	now := nowUTC()
	if in.ID != "" {
		var existingOwner string
		var existingGID sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT owner_account_id, group_id FROM context_notes WHERE id = ?`, in.ID).Scan(&existingOwner, &existingGID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("note not found")
		}
		if err != nil {
			return nil, err
		}
		if existingGID.Valid && existingGID.String != "" {
			if err := requireGroupAccess(ctx, s.db, actor, existingGID.String); err != nil {
				return nil, err
			}
		} else if existingOwner != actor.AccountID {
			return nil, domain.NotFoundError("note not found")
		}

		if _, err := s.db.ExecContext(ctx, `
			UPDATE context_notes SET title = ?, body = ?, updated_by_actor_id = ?, updated_at = ?
			WHERE id = ?
		`, in.Title, in.Body, actor.AccountID, now, in.ID); err != nil {
			return nil, err
		}
		return &domain.ContextNote{
			ID:             in.ID,
			ScopeKind:      scopeKind,
			OwnerAccountID: existingOwner,
			GroupID:        cleanGID,
			Title:          in.Title,
			Body:           in.Body,
			CreatedAt:      now,
			UpdatedAt:      now,
		}, nil
	}

	nid := id.New()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO context_notes (id, scope_kind, owner_account_id, group_id, title, body, updated_by_actor_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, nid, scopeKind, actor.AccountID, gidArg, in.Title, in.Body, actor.AccountID, now, now); err != nil {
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

func (s *Service) ListRules(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.StandingRule, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope_kind, owner_account_id, group_id, title, body, enabled, created_at, updated_at
		FROM standing_rules
		WHERE (scope_kind = 'account' AND owner_account_id = ?)
		   OR (scope_kind = 'group' AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = standing_rules.group_id AND gm.account_id = ?
		   ))
		ORDER BY updated_at DESC
	`, actor.AccountID, actor.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.StandingRule
	for rows.Next() {
		var r domain.StandingRule
		var gid sql.NullString
		var enabledInt int
		if err := rows.Scan(&r.ID, &r.ScopeKind, &r.OwnerAccountID, &gid, &r.Title, &r.Body, &enabledInt, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabledInt != 0
		if gid.Valid && gid.String != "" {
			if !actor.CanAccessGroup(gid.String) {
				continue
			}
			if groupID != "" && gid.String != groupID {
				continue
			}
			g := gid.String
			r.GroupID = &g
		} else {
			if !actor.CanAccessUncategorized() {
				continue
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) UpsertRule(ctx context.Context, actor *domain.Actor, in UpsertRuleInput) (*domain.StandingRule, error) {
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
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}

	scopeKind := "account"
	var cleanGID *string
	var gidArg any = nil
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.db, actor, g); err != nil {
			return nil, err
		}
		scopeKind = "group"
		cleanGID = &g
		gidArg = g
	}

	now := nowUTC()
	if in.ID != "" {
		var existingOwner string
		var existingGID sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT owner_account_id, group_id FROM standing_rules WHERE id = ?`, in.ID).Scan(&existingOwner, &existingGID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("rule not found")
		}
		if err != nil {
			return nil, err
		}
		if existingGID.Valid && existingGID.String != "" {
			if err := requireGroupAccess(ctx, s.db, actor, existingGID.String); err != nil {
				return nil, err
			}
		} else if existingOwner != actor.AccountID {
			return nil, domain.NotFoundError("rule not found")
		}
		if _, err := s.db.ExecContext(ctx, `
			UPDATE standing_rules SET title = ?, body = ?, enabled = ?, updated_by_actor_id = ?, updated_at = ?
			WHERE id = ?
		`, in.Title, in.Body, enabledInt, actor.AccountID, now, in.ID); err != nil {
			return nil, err
		}
		return &domain.StandingRule{
			ID:             in.ID,
			ScopeKind:      scopeKind,
			OwnerAccountID: existingOwner,
			GroupID:        cleanGID,
			Title:          in.Title,
			Body:           in.Body,
			Enabled:        enabled,
			CreatedAt:      now,
			UpdatedAt:      now,
		}, nil
	}

	rid := id.New()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO standing_rules (id, scope_kind, owner_account_id, group_id, title, body, enabled, updated_by_actor_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rid, scopeKind, actor.AccountID, gidArg, in.Title, in.Body, enabledInt, actor.AccountID, now, now); err != nil {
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

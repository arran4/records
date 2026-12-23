package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/events"
	"github.com/arran4/records/internal/id"
)

// SubscribeEvents opens a bounded per-account invalidation hint stream.
// Hints carry no sensitive record payloads; clients still fetch authorized views.
func (s *Records) SubscribeEvents(actor *domain.Actor) (<-chan events.Event, func(), error) {
	if actor == nil || actor.AccountID == "" {
		return nil, nil, domain.UnauthorizedError("authentication required")
	}
	return s.hub.Subscribe(actor.AccountID)
}

func (s *Records) notifyCaseParticipants(ctx context.Context, actor *domain.Actor, caseID, ownerAccountID string, scope domain.Scope, kind, message string) {
	recipients := make(map[string]struct{})
	if scope.Kind == domain.ScopeGroup && scope.GroupID != "" {
		members, err := s.q.ListGroupMembers(ctx, scope.GroupID)
		if err == nil {
			for _, m := range members {
				if m.AccountID != "" {
					recipients[m.AccountID] = struct{}{}
				}
			}
		}
	} else if ownerAccountID != "" {
		recipients[ownerAccountID] = struct{}{}
	}
	if actor != nil && actor.AccountID != "" {
		// Always notify other tabs of the acting account via SSE hint if they own or belong to the record.
		if scope.Kind != domain.ScopeGroup && ownerAccountID == actor.AccountID {
			recipients[actor.AccountID] = struct{}{}
		}
	}
	now := nowUTC()
	hint := events.Event{
		Type:     "record_updated",
		RecordID: caseID,
		Kind:     kind,
	}
	msg := strings.TrimSpace(message)
	for acctID := range recipients {
		// Persist inbox notification for authorized recipients.
		if msg != "" {
			_ = s.q.InsertNotification(ctx, sqlc.InsertNotificationParams{
				ID:        id.New(),
				AccountID: acctID,
				CaseID:    caseID,
				Kind:      kind,
				Message:   msg,
				CreatedAt: now,
			})
		}
		if s.hub != nil {
			s.hub.Publish(acctID, hint)
		}
	}
}

func (s *Records) ListNotifications(ctx context.Context, actor *domain.Actor, limit int) ([]domain.Notification, int, error) {
	if actor == nil || actor.AccountID == "" {
		return nil, 0, domain.UnauthorizedError("authentication required")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.q.ListNotificationsByAccount(ctx, sqlc.ListNotificationsByAccountParams{
		AccountID: actor.AccountID,
		Limit:     int64(limit),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list notifications: %w", err)
	}
	unread, err := s.q.CountUnreadNotifications(ctx, actor.AccountID)
	if err != nil {
		return nil, 0, fmt.Errorf("count unread notifications: %w", err)
	}
	out := make([]domain.Notification, 0, len(rows))
	for _, r := range rows {
		n := domain.Notification{
			ID:        r.ID,
			AccountID: r.AccountID,
			CaseID:    r.CaseID,
			Kind:      r.Kind,
			Message:   r.Message,
			CreatedAt: r.CreatedAt,
		}
		if r.ReadAt.Valid {
			n.ReadAt = r.ReadAt.String
		}
		out = append(out, n)
	}
	return out, int(unread), nil
}

func (s *Records) UnreadNotificationCount(ctx context.Context, actor *domain.Actor) (int, error) {
	if actor == nil || actor.AccountID == "" {
		return 0, domain.UnauthorizedError("authentication required")
	}
	cnt, err := s.q.CountUnreadNotifications(ctx, actor.AccountID)
	if err != nil {
		return 0, err
	}
	return int(cnt), nil
}

func (s *Records) MarkNotificationRead(ctx context.Context, actor *domain.Actor, notifID string) error {
	if actor == nil || actor.AccountID == "" {
		return domain.UnauthorizedError("authentication required")
	}
	notifID = strings.TrimSpace(notifID)
	if notifID == "" {
		return domain.NotFoundError("notification not found")
	}
	rows, err := s.q.MarkNotificationRead(ctx, sqlc.MarkNotificationReadParams{
		ReadAt:    sql.NullString{String: nowUTC(), Valid: true},
		ID:        notifID,
		AccountID: actor.AccountID,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_ = rows
	return nil
}

func (s *Records) MarkAllNotificationsRead(ctx context.Context, actor *domain.Actor) error {
	if actor == nil || actor.AccountID == "" {
		return domain.UnauthorizedError("authentication required")
	}
	return s.q.MarkAllNotificationsRead(ctx, sqlc.MarkAllNotificationsReadParams{
		ReadAt:    sql.NullString{String: nowUTC(), Valid: true},
		AccountID: actor.AccountID,
	})
}

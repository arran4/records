package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/events"
)

const sseKeepaliveInterval = 25 * time.Second

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	actor, _, err := s.authenticateRequest(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	ch, unsub, err := s.svc.SubscribeEvents(actor)
	if err != nil {
		if errors.Is(err, events.ErrTooManyConnections) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{"code": "too_many_streams", "message": err.Error()},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	defer unsub()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": map[string]any{"code": "streaming_unsupported", "message": "streaming not supported"},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			// Re-verify session/token before emitting any hint after long idle periods.
			if _, _, aErr := s.authenticateRequest(r); aErr != nil {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: hint\ndata: %s\n\n", b)
			flusher.Flush()
		case <-ticker.C:
			// Close stream promptly when session/token expires or is revoked.
			if _, _, aErr := s.authenticateRequest(r); aErr != nil {
				return
			}
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, unread, err := s.svc.ListNotifications(r.Context(), actor, limit)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []domain.Notification{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":        items,
		"unread_count": unread,
	})
}

func (s *Server) handleMarkNotificationRead(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.MarkNotificationRead(r.Context(), actor, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMarkAllNotificationsRead(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.MarkAllNotificationsRead(r.Context(), actor); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

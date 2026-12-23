package web

import (
	"net/http"
	"net/url"
)

func (h *appHandler) handleNotificationsGet(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	items, unread, err := h.svc.ListNotifications(r.Context(), actor, 100)
	if err != nil {
		h.renderError(w, r, actor, sess, http.StatusInternalServerError, "Failed to load notifications", err.Error())
		return
	}
	views := make([]NotificationView, 0, len(items))
	for _, n := range items {
		recURL := ""
		if n.CaseID != "" {
			recURL = "/records/" + url.PathEscape(n.CaseID)
		}
		views = append(views, NotificationView{
			ID:        n.ID,
			CaseID:    n.CaseID,
			RecordURL: recURL,
			Kind:      n.Kind,
			Message:   n.Message,
			Unread:    n.ReadAt == "",
			CreatedAt: n.CreatedAt,
		})
	}
	data := h.basePageData(r, actor, sess, "Notifications", "notifications", 0)
	data.UnreadNotifications = unread
	data.Notifications = &NotificationsView{
		Items:       views,
		UnreadCount: unread,
		Notice:      r.URL.Query().Get("notice"),
	}
	h.render(w, r, http.StatusOK, "notifications", data)
}

func (h *appHandler) handleNotificationReadPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	_ = h.svc.MarkNotificationRead(r.Context(), actor, r.PathValue("id"))
	http.Redirect(w, r, "/notifications", http.StatusSeeOther)
}

func (h *appHandler) handleNotificationsReadAllPost(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := h.requireHuman(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if !h.checkCSRF(w, r, sess) {
		return
	}
	_ = h.svc.MarkAllNotificationsRead(r.Context(), actor)
	http.Redirect(w, r, "/notifications?notice="+url.QueryEscape("All notifications marked as read"), http.StatusSeeOther)
}

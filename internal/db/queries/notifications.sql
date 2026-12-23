-- name: InsertNotification :exec
INSERT INTO notifications (id, account_id, case_id, kind, message, read_at, created_at)
VALUES (?, ?, ?, ?, ?, NULL, ?);

-- name: ListNotificationsByAccount :many
SELECT id, account_id, case_id, kind, message, read_at, created_at
FROM notifications
WHERE account_id = ?
ORDER BY created_at DESC
LIMIT ?;

-- name: CountUnreadNotifications :one
SELECT COUNT(*)
FROM notifications
WHERE account_id = ? AND read_at IS NULL;

-- name: MarkNotificationRead :execrows
UPDATE notifications
SET read_at = ?
WHERE id = ? AND account_id = ? AND read_at IS NULL;

-- name: MarkAllNotificationsRead :exec
UPDATE notifications
SET read_at = ?
WHERE account_id = ? AND read_at IS NULL;

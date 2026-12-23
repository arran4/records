-- +goose Up
CREATE TABLE notifications (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    case_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    message TEXT NOT NULL,
    read_at TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_notifications_account_created ON notifications(account_id, created_at DESC);
CREATE INDEX idx_notifications_account_unread ON notifications(account_id, read_at) WHERE read_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_notifications_account_unread;
DROP INDEX IF EXISTS idx_notifications_account_created;
DROP TABLE IF EXISTS notifications;

-- +goose Up
ALTER TABLE idempotency_keys ADD COLUMN status TEXT NOT NULL DEFAULT 'completed';
ALTER TABLE idempotency_keys ADD COLUMN updated_at TEXT NOT NULL DEFAULT '';

-- +goose Down
-- SQLite does not support DROP COLUMN cleanly prior to 3.35 without rebuild; keep additive columns.
SELECT 1;

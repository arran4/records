-- +goose Up
ALTER TABLE accounts ADD COLUMN timezone TEXT NOT NULL DEFAULT '';

-- +goose Down
-- SQLite keeps the additive column safely on rollback.

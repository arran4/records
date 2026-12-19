-- +goose Up
ALTER TABLE sessions ADD COLUMN app_version TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN app_version;

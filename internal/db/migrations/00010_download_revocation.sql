-- +goose Up
ALTER TABLE evidence_downloads ADD COLUMN created_by_token_id TEXT NOT NULL DEFAULT '';
ALTER TABLE evidence_downloads ADD COLUMN revoked_at TEXT;
CREATE INDEX idx_evidence_downloads_token ON evidence_downloads(created_by_token_id);

-- +goose Down
DROP INDEX IF EXISTS idx_evidence_downloads_token;

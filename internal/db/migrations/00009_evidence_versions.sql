-- +goose Up
ALTER TABLE attachments ADD COLUMN evidence_group_id TEXT NOT NULL DEFAULT '';
ALTER TABLE attachments ADD COLUMN supersedes_attachment_id TEXT REFERENCES attachments(id) ON DELETE SET NULL;
ALTER TABLE attachments ADD COLUMN is_preferred INTEGER NOT NULL DEFAULT 1;
ALTER TABLE attachments ADD COLUMN transform_json TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_attachments_evidence_group ON attachments(case_id, evidence_group_id);

-- +goose Down
DROP INDEX IF EXISTS idx_attachments_evidence_group;

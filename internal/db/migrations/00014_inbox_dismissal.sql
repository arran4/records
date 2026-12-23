-- +goose Up
ALTER TABLE cases ADD COLUMN dismissed_at TEXT;
ALTER TABLE cases ADD COLUMN dismissed_by_account_id TEXT;
ALTER TABLE cases ADD COLUMN dismissed_by_kind TEXT;
ALTER TABLE cases ADD COLUMN dismiss_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN pre_dismiss_state_json TEXT;
CREATE INDEX idx_cases_dismissed ON cases(dismissed_at);

-- +goose Down
DROP INDEX IF EXISTS idx_cases_dismissed;

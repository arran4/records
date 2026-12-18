-- +goose Up
CREATE INDEX IF NOT EXISTS idx_cases_owner_updated ON cases(owner_account_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_cases_group_updated ON cases(group_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_assets_case ON assets(case_id);

-- +goose Down
DROP INDEX IF EXISTS idx_assets_case;
DROP INDEX IF EXISTS idx_cases_group_updated;
DROP INDEX IF EXISTS idx_cases_owner_updated;

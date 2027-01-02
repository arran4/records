-- +goose Up
CREATE TABLE prompt_templates (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    body_template TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_prompt_templates_owner ON prompt_templates(owner_account_id, name);

-- +goose Down
DROP INDEX IF EXISTS idx_prompt_templates_owner;
DROP TABLE IF EXISTS prompt_templates;

-- +goose Up
CREATE TABLE evidence_downloads (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    created_by_actor_kind TEXT NOT NULL CHECK (created_by_actor_kind IN ('human', 'agent')),
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    attachment_id TEXT NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_evidence_downloads_case_att ON evidence_downloads(case_id, attachment_id);
CREATE INDEX idx_evidence_downloads_expires_at ON evidence_downloads(expires_at);

-- +goose Down
DROP TABLE evidence_downloads;

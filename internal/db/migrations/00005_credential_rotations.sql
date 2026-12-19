-- +goose Up
CREATE TABLE credential_rotations (
    id TEXT PRIMARY KEY,
    credential_kind TEXT NOT NULL CHECK (credential_kind IN ('agent_token', 'oauth_client')),
    credential_id TEXT NOT NULL,
    actor_account_id TEXT,
    grants_revoked INTEGER NOT NULL CHECK (grants_revoked IN (0, 1)),
    created_at TEXT NOT NULL
);
CREATE INDEX idx_credential_rotations_credential ON credential_rotations(credential_kind, credential_id);

-- +goose Down
DROP TABLE credential_rotations;

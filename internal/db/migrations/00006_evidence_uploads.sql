-- +goose Up
CREATE TABLE evidence_uploads (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    created_by_actor_kind TEXT NOT NULL CHECK (created_by_actor_kind IN ('human', 'agent')),
    case_id TEXT REFERENCES cases(id) ON DELETE CASCADE,
    base_revision_id TEXT NOT NULL DEFAULT '',
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('uncategorized', 'group')),
    group_id TEXT REFERENCES groups(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('original', 'preview')),
    derived_from_id TEXT,
    filename TEXT NOT NULL,
    declared_mime TEXT NOT NULL DEFAULT '',
    max_bytes INTEGER NOT NULL,
    expected_sha256 TEXT NOT NULL DEFAULT '',
    token_hash TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('pending', 'uploaded', 'attached')),
    sha256 TEXT NOT NULL DEFAULT '',
    mime_type TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    attachment_id TEXT REFERENCES attachments(id) ON DELETE SET NULL,
    expires_at TEXT NOT NULL,
    uploaded_at TEXT,
    attached_at TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_evidence_uploads_owner_state ON evidence_uploads(owner_account_id, state);
CREATE INDEX idx_evidence_uploads_expires_at ON evidence_uploads(expires_at);

-- +goose Down
DROP TABLE evidence_uploads;

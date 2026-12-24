-- +goose Up
ALTER TABLE accounts ADD COLUMN default_guide_seeded INTEGER NOT NULL DEFAULT 0;

CREATE TABLE guide_proposals (
    id TEXT PRIMARY KEY,
    note_id TEXT NOT NULL REFERENCES context_notes(id) ON DELETE CASCADE,
    base_version INTEGER NOT NULL,
    proposal_kind TEXT NOT NULL CHECK (proposal_kind IN ('append', 'replace')),
    proposed_body TEXT NOT NULL,
    rationale TEXT NOT NULL DEFAULT '',
    author_actor_id TEXT NOT NULL,
    author_kind TEXT NOT NULL CHECK (author_kind IN ('human', 'agent', 'system')),
    author_name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('pending', 'accepted', 'rejected')),
    reviewed_by_actor_id TEXT,
    reviewed_at TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_guide_proposals_note_status ON guide_proposals(note_id, status, created_at DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_guide_proposals_note_status;
DROP TABLE IF EXISTS guide_proposals;

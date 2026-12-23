-- +goose Up
ALTER TABLE context_notes ADD COLUMN context_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE context_notes ADD COLUMN target_id TEXT NOT NULL DEFAULT '';
ALTER TABLE context_notes ADD COLUMN current_version INTEGER NOT NULL DEFAULT 1;

CREATE TABLE context_note_versions (
    id TEXT PRIMARY KEY,
    note_id TEXT NOT NULL REFERENCES context_notes(id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    author_actor_id TEXT NOT NULL,
    author_name TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    UNIQUE(note_id, version)
);

CREATE INDEX idx_context_notes_context ON context_notes(context_kind, target_id);
CREATE INDEX idx_context_note_versions_note ON context_note_versions(note_id, version DESC);

UPDATE context_notes
SET context_kind = scope_kind,
    target_id = COALESCE(group_id, '')
WHERE context_kind = '';

INSERT OR IGNORE INTO context_note_versions (id, note_id, version, title, body, author_actor_id, author_name, created_at)
SELECT id || '_v1', id, 1, title, body, updated_by_actor_id, '', updated_at
FROM context_notes;

-- +goose Down
DROP INDEX IF EXISTS idx_context_note_versions_note;
DROP INDEX IF EXISTS idx_context_notes_context;
DROP TABLE IF EXISTS context_note_versions;

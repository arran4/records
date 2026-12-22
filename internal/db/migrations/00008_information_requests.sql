-- +goose Up
CREATE TABLE case_information_requests (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    question TEXT NOT NULL,
    author_actor_id TEXT NOT NULL,
    author_kind TEXT NOT NULL CHECK (author_kind IN ('human', 'agent', 'system')),
    author_name TEXT NOT NULL DEFAULT '',
    blocking INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL CHECK (status IN ('open', 'resolved')),
    resolution_note TEXT NOT NULL DEFAULT '',
    resolved_by_actor_id TEXT,
    resolved_by_name TEXT NOT NULL DEFAULT '',
    resolved_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_case_info_requests_case_status ON case_information_requests(case_id, status);

-- +goose Down
DROP TABLE case_information_requests;

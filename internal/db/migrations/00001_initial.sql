-- +goose Up
CREATE TABLE instance_meta (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    instance_id TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    is_admin INTEGER NOT NULL DEFAULT 0,
    self_contact_id TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    csrf_token TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_sessions_account ON sessions(account_id);

CREATE TABLE agent_tokens (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    token_prefix TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    scopes_json TEXT NOT NULL,
    allowed_group_ids_json TEXT NOT NULL DEFAULT '[]',
    allow_uncategorized INTEGER NOT NULL DEFAULT 1,
    revoked_at TEXT,
    last_used_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_agent_tokens_account ON agent_tokens(account_id);

CREATE TABLE contacts (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    linked_account_id TEXT REFERENCES accounts(id) ON DELETE SET NULL,
    display_name TEXT NOT NULL,
    email TEXT NOT NULL DEFAULT '',
    notes TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_contacts_owner ON contacts(owner_account_id);

CREATE TABLE groups (
    id TEXT PRIMARY KEY,
    parent_id TEXT REFERENCES groups(id) ON DELETE RESTRICT,
    name TEXT,
    is_personal INTEGER NOT NULL DEFAULT 0,
    created_by_account_id TEXT NOT NULL REFERENCES accounts(id),
    approval_policy TEXT NOT NULL DEFAULT 'single_member',
    default_currency TEXT NOT NULL DEFAULT 'AUD',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_groups_parent ON groups(parent_id);

CREATE TABLE group_members (
    id TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    party_kind TEXT NOT NULL CHECK (party_kind IN ('member', 'contact')),
    party_id TEXT NOT NULL,
    account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
    display_name TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('owner', 'member', 'viewer')),
    created_at TEXT NOT NULL,
    UNIQUE(group_id, party_kind, party_id)
);
CREATE INDEX idx_group_members_account ON group_members(account_id);
CREATE INDEX idx_group_members_group ON group_members(group_id);

CREATE TABLE vendors (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    group_id TEXT REFERENCES groups(id) ON DELETE CASCADE,
    canonical_name TEXT NOT NULL,
    aliases_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_vendors_owner ON vendors(owner_account_id);
CREATE INDEX idx_vendors_group ON vendors(group_id);

CREATE TABLE vendor_locations (
    id TEXT PRIMARY KEY,
    vendor_id TEXT NOT NULL REFERENCES vendors(id) ON DELETE CASCADE,
    display_name TEXT NOT NULL,
    address TEXT NOT NULL DEFAULT '',
    locality TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    store_number TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_vendor_locations_vendor ON vendor_locations(vendor_id);

CREATE TABLE cases (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id),
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('uncategorized', 'group')),
    group_id TEXT REFERENCES groups(id),
    processing_mode TEXT NOT NULL CHECK (processing_mode IN ('normal', 'human_first', 'human_only')),
    approval_state TEXT NOT NULL CHECK (approval_state IN ('draft', 'pending_review', 'approved', 'approved_with_discrepancy', 'archived')),
    has_pending_proposal INTEGER NOT NULL DEFAULT 0,
    in_human_triage INTEGER NOT NULL DEFAULT 0,
    in_human_review INTEGER NOT NULL DEFAULT 0,
    in_ai_processing INTEGER NOT NULL DEFAULT 0,
    in_needs_info INTEGER NOT NULL DEFAULT 0,
    ai_released INTEGER NOT NULL DEFAULT 0,
    current_revision_id TEXT NOT NULL,
    approved_revision_id TEXT,
    capture_note TEXT NOT NULL DEFAULT '',
    financial_unresolved INTEGER NOT NULL DEFAULT 0,
    discrepancy_summary_json TEXT NOT NULL DEFAULT '[]',
    origin_instance_id TEXT NOT NULL,
    document_kind TEXT NOT NULL DEFAULT 'document',
    vendor_id TEXT,
    vendor_name TEXT NOT NULL DEFAULT '',
    vendor_location_id TEXT,
    vendor_location_name TEXT NOT NULL DEFAULT '',
    record_date TEXT NOT NULL DEFAULT '',
    currency TEXT NOT NULL DEFAULT 'AUD',
    total_minor INTEGER,
    reference TEXT NOT NULL DEFAULT '',
    labels_json TEXT NOT NULL DEFAULT '[]',
    split_enabled INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_cases_scope ON cases(scope_kind, group_id, owner_account_id);
CREATE INDEX idx_cases_queues ON cases(approval_state, in_human_triage, in_human_review, in_ai_processing, in_needs_info);
CREATE INDEX idx_cases_record_date ON cases(record_date);

CREATE TABLE case_revisions (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    parent_revision_id TEXT,
    revision_number INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('capture', 'human_edit', 'ai_proposal', 'approved', 'approved_with_discrepancy', 'rejected_proposal', 'archived')),
    actor_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('human', 'agent', 'system')),
    origin_instance_id TEXT NOT NULL,
    facts_json TEXT NOT NULL,
    suggested_scope_json TEXT,
    raw_extraction_json TEXT,
    model TEXT NOT NULL DEFAULT '',
    source_attachment_ids_json TEXT NOT NULL DEFAULT '[]',
    questions_json TEXT NOT NULL DEFAULT '[]',
    validation_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);
CREATE INDEX idx_case_revisions_case ON case_revisions(case_id, revision_number);

CREATE TABLE attachments (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('original', 'preview')),
    derived_from_id TEXT REFERENCES attachments(id) ON DELETE SET NULL,
    display_name TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    size_bytes INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'upload',
    uploaded_by_actor_id TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_attachments_case ON attachments(case_id);

CREATE TABLE ai_tasks (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('triage', 'redo', 'enhance')),
    state TEXT NOT NULL CHECK (state IN ('queued', 'leased', 'complete', 'failed', 'cancelled')),
    base_revision_id TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    requested_by_actor_id TEXT NOT NULL,
    lease_id TEXT,
    leased_by_token_id TEXT,
    leased_by_actor_id TEXT,
    lease_expires_at TEXT,
    completed_revision_id TEXT,
    error_message TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_ai_tasks_state ON ai_tasks(state, case_id);

CREATE TABLE case_events (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    revision_id TEXT,
    base_revision_id TEXT,
    actor_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('human', 'agent', 'system')),
    actor_name TEXT NOT NULL,
    origin_instance_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    comment TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);
CREATE INDEX idx_case_events_case ON case_events(case_id, created_at);

CREATE TABLE repayments (
    id TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    from_party_kind TEXT NOT NULL CHECK (from_party_kind IN ('member', 'contact', 'group')),
    from_party_id TEXT NOT NULL,
    to_party_kind TEXT NOT NULL CHECK (to_party_kind IN ('member', 'contact', 'group')),
    to_party_id TEXT NOT NULL,
    currency TEXT NOT NULL,
    amount_minor INTEGER NOT NULL CHECK (amount_minor > 0),
    linked_case_id TEXT REFERENCES cases(id) ON DELETE SET NULL,
    repaid_at TEXT NOT NULL,
    reference TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    recorded_by_actor_id TEXT NOT NULL,
    origin_instance_id TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_repayments_group ON repayments(group_id, currency);

CREATE TABLE assets (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT NOT NULL REFERENCES accounts(id),
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('uncategorized', 'group')),
    group_id TEXT REFERENCES groups(id),
    owner_party_kind TEXT NOT NULL CHECK (owner_party_kind IN ('member', 'group', 'contact', 'unknown')),
    owner_party_id TEXT NOT NULL DEFAULT '',
    owner_label TEXT NOT NULL DEFAULT '',
    case_id TEXT REFERENCES cases(id) ON DELETE SET NULL,
    line_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    quantity TEXT NOT NULL DEFAULT '1',
    model TEXT NOT NULL DEFAULT '',
    serial TEXT NOT NULL DEFAULT '',
    vendor_id TEXT,
    vendor_name TEXT NOT NULL DEFAULT '',
    vendor_location_name TEXT NOT NULL DEFAULT '',
    purchase_date TEXT NOT NULL DEFAULT '',
    warranty_until TEXT NOT NULL DEFAULT '',
    warranty_duration TEXT NOT NULL DEFAULT '',
    warranty_notes TEXT NOT NULL DEFAULT '',
    source_attachment_ids_json TEXT NOT NULL DEFAULT '[]',
    notes TEXT NOT NULL DEFAULT '',
    created_by_actor_id TEXT NOT NULL,
    origin_instance_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_assets_case_line ON assets(case_id, line_id) WHERE case_id IS NOT NULL AND line_id != '';
CREATE INDEX idx_assets_scope ON assets(scope_kind, group_id, owner_account_id);

CREATE TABLE context_notes (
    id TEXT PRIMARY KEY,
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('account', 'group')),
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    group_id TEXT REFERENCES groups(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    updated_by_actor_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_context_notes_scope ON context_notes(scope_kind, owner_account_id, group_id);

CREATE TABLE standing_rules (
    id TEXT PRIMARY KEY,
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('account', 'group')),
    owner_account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    group_id TEXT REFERENCES groups(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    updated_by_actor_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_standing_rules_scope ON standing_rules(scope_kind, owner_account_id, group_id);

CREATE TABLE idempotency_keys (
    actor_id TEXT NOT NULL,
    operation TEXT NOT NULL,
    key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    response_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (actor_id, operation, key)
);

-- +goose Down
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS standing_rules;
DROP TABLE IF EXISTS context_notes;
DROP TABLE IF EXISTS assets;
DROP TABLE IF EXISTS repayments;
DROP TABLE IF EXISTS case_events;
DROP TABLE IF EXISTS ai_tasks;
DROP TABLE IF EXISTS attachments;
DROP TABLE IF EXISTS case_revisions;
DROP TABLE IF EXISTS cases;
DROP TABLE IF EXISTS vendor_locations;
DROP TABLE IF EXISTS vendors;
DROP TABLE IF EXISTS group_members;
DROP TABLE IF EXISTS groups;
DROP TABLE IF EXISTS contacts;
DROP TABLE IF EXISTS agent_tokens;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS accounts;
DROP TABLE IF EXISTS instance_meta;

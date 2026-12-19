-- +goose Up
CREATE TABLE oauth_clients (
    id TEXT PRIMARY KEY,
    owner_account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    registration_source TEXT NOT NULL CHECK (registration_source IN ('manual', 'dynamic')),
    token_endpoint_auth_method TEXT NOT NULL CHECK (token_endpoint_auth_method IN ('client_secret_basic', 'client_secret_post', 'none')),
    client_secret_prefix TEXT NOT NULL DEFAULT '',
    client_secret_hash TEXT NOT NULL DEFAULT '',
    redirect_uris_json TEXT NOT NULL,
    grant_types_json TEXT NOT NULL,
    scopes_json TEXT NOT NULL,
    allowed_group_ids_json TEXT NOT NULL DEFAULT '[]',
    allow_uncategorized INTEGER NOT NULL DEFAULT 1,
    revoked_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_oauth_clients_owner ON oauth_clients(owner_account_id);
CREATE INDEX idx_oauth_clients_source_created ON oauth_clients(registration_source, created_at);

CREATE TABLE oauth_grants (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    resource TEXT NOT NULL,
    scopes_json TEXT NOT NULL,
    allowed_group_ids_json TEXT NOT NULL DEFAULT '[]',
    allow_uncategorized INTEGER NOT NULL DEFAULT 0,
    last_used_at TEXT,
    revoked_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_oauth_grants_account ON oauth_grants(account_id);
CREATE INDEX idx_oauth_grants_client ON oauth_grants(client_id);

CREATE TABLE oauth_auth_codes (
    id TEXT PRIMARY KEY,
    code_hash TEXT NOT NULL UNIQUE,
    client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL,
    resource TEXT NOT NULL,
    scopes_json TEXT NOT NULL,
    allowed_group_ids_json TEXT NOT NULL DEFAULT '[]',
    allow_uncategorized INTEGER NOT NULL DEFAULT 0,
    grant_id TEXT,
    used_at TEXT,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_oauth_auth_codes_client ON oauth_auth_codes(client_id);

CREATE TABLE oauth_access_tokens (
    id TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    token_prefix TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    resource TEXT NOT NULL,
    scopes_json TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked_at TEXT,
    last_used_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_oauth_access_tokens_grant ON oauth_access_tokens(grant_id);
CREATE INDEX idx_oauth_access_tokens_client ON oauth_access_tokens(client_id);

CREATE TABLE oauth_refresh_tokens (
    id TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    token_prefix TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TEXT NOT NULL,
    rotated_at TEXT,
    replaced_by_id TEXT,
    revoked_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_oauth_refresh_tokens_grant ON oauth_refresh_tokens(grant_id);
CREATE INDEX idx_oauth_refresh_tokens_client ON oauth_refresh_tokens(client_id);

-- +goose Down
DROP INDEX IF EXISTS idx_oauth_refresh_tokens_client;
DROP INDEX IF EXISTS idx_oauth_refresh_tokens_grant;
DROP TABLE IF EXISTS oauth_refresh_tokens;
DROP INDEX IF EXISTS idx_oauth_access_tokens_client;
DROP INDEX IF EXISTS idx_oauth_access_tokens_grant;
DROP TABLE IF EXISTS oauth_access_tokens;
DROP INDEX IF EXISTS idx_oauth_auth_codes_client;
DROP TABLE IF EXISTS oauth_auth_codes;
DROP INDEX IF EXISTS idx_oauth_grants_client;
DROP INDEX IF EXISTS idx_oauth_grants_account;
DROP TABLE IF EXISTS oauth_grants;
DROP INDEX IF EXISTS idx_oauth_clients_source_created;
DROP INDEX IF EXISTS idx_oauth_clients_owner;
DROP TABLE IF EXISTS oauth_clients;

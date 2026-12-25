-- name: CountAccounts :one
SELECT COUNT(*) FROM accounts;

-- name: CountAccountsByEmail :one
SELECT COUNT(*) FROM accounts WHERE email = ?;

-- name: CountAccountByID :one
SELECT COUNT(*) FROM accounts WHERE id = ?;

-- name: InsertAccount :exec
INSERT INTO accounts (id, email, display_name, password_hash, is_admin, self_contact_id, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetAccountByEmail :one
SELECT id, email, display_name, password_hash, is_admin, self_contact_id, created_at
FROM accounts
WHERE email = ?;

-- name: GetAccountLookupByEmail :one
SELECT id, display_name, self_contact_id, is_admin
FROM accounts
WHERE email = ?;

-- name: GetAccountDisplayName :one
SELECT display_name FROM accounts WHERE id = ?;

-- name: ListAllAccounts :many
SELECT id, email, display_name, is_admin, self_contact_id, created_at
FROM accounts
ORDER BY created_at ASC;

-- name: ListSingleAccount :many
SELECT id, email, display_name, is_admin, self_contact_id, created_at
FROM accounts
WHERE id = ?
ORDER BY created_at ASC;

-- name: InsertSession :exec
INSERT INTO sessions (id, account_id, token_hash, csrf_token, app_version, expires_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: DeleteSessionsFromOtherVersions :exec
DELETE FROM sessions WHERE app_version <> ?;

-- name: DeleteSessionByTokenHash :exec
DELETE FROM sessions WHERE token_hash = ?;

-- name: DeleteSessionByID :exec
DELETE FROM sessions WHERE id = ?;

-- name: GetSessionWithAccount :one
SELECT s.id, s.account_id, s.csrf_token, s.app_version, s.expires_at,
       a.email, a.display_name, a.is_admin, a.self_contact_id, a.timezone, a.created_at
FROM sessions s
JOIN accounts a ON a.id = s.account_id
WHERE s.token_hash = ?;

-- name: GetAccountTimezone :one
SELECT timezone FROM accounts WHERE id = ?;

-- name: UpdateAccountTimezone :exec
UPDATE accounts SET timezone = ? WHERE id = ?;

-- name: GetAgentTokenWithAccount :one
SELECT t.id, t.account_id, t.scopes_json, t.allowed_group_ids_json, t.allow_uncategorized, t.revoked_at,
       a.display_name, a.email, a.self_contact_id, a.is_admin
FROM agent_tokens t
JOIN accounts a ON a.id = t.account_id
WHERE t.token_hash = ?;

-- name: TouchAgentTokenLastUsed :exec
UPDATE agent_tokens SET last_used_at = ? WHERE id = ?;

-- name: InsertAgentToken :exec
INSERT INTO agent_tokens (id, account_id, name, token_prefix, token_hash, scopes_json, allowed_group_ids_json, allow_uncategorized, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListAgentTokensByAccount :many
SELECT id, account_id, name, token_prefix, scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, last_used_at, created_at
FROM agent_tokens
WHERE account_id = ?
ORDER BY created_at DESC;

-- name: RevokeAgentToken :execrows
UPDATE agent_tokens
SET revoked_at = COALESCE(revoked_at, ?)
WHERE id = ? AND account_id = ?;

-- name: RotateAgentTokenSecret :execrows
UPDATE agent_tokens
SET token_prefix = ?, token_hash = ?
WHERE id = ? AND account_id = ? AND revoked_at IS NULL;

-- name: GetAgentTokenByIDForAccount :one
SELECT id, account_id, name, token_prefix, scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, last_used_at, created_at
FROM agent_tokens
WHERE id = ? AND account_id = ?;

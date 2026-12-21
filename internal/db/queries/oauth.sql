-- name: InsertOAuthClient :exec
INSERT INTO oauth_clients (
    id, owner_account_id, name, registration_source, token_endpoint_auth_method,
    client_secret_prefix, client_secret_hash, redirect_uris_json, grant_types_json,
    scopes_json, allowed_group_ids_json, allow_uncategorized, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthClientByID :one
SELECT id, owner_account_id, name, registration_source, token_endpoint_auth_method,
       client_secret_prefix, client_secret_hash, redirect_uris_json, grant_types_json,
       scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, created_at, updated_at
FROM oauth_clients
WHERE id = ?;

-- name: ListOAuthClientsByOwner :many
SELECT id, owner_account_id, name, registration_source, token_endpoint_auth_method,
       client_secret_prefix, redirect_uris_json, grant_types_json,
       scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, created_at, updated_at
FROM oauth_clients
WHERE owner_account_id = ?
ORDER BY created_at DESC;

-- name: ListAllOAuthClients :many
SELECT id, owner_account_id, name, registration_source, token_endpoint_auth_method,
       client_secret_prefix, redirect_uris_json, grant_types_json,
       scopes_json, allowed_group_ids_json, allow_uncategorized, revoked_at, created_at, updated_at
FROM oauth_clients
ORDER BY created_at DESC;

-- name: CountActiveDynamicOAuthClients :one
SELECT COUNT(*)
FROM oauth_clients
WHERE registration_source = 'dynamic' AND revoked_at IS NULL;

-- name: PruneUnusedDynamicOAuthClients :exec
DELETE FROM oauth_clients
WHERE registration_source = 'dynamic'
  AND created_at < ?
  AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = oauth_clients.id);

-- name: RevokeOAuthClient :execrows
UPDATE oauth_clients
SET revoked_at = COALESCE(revoked_at, ?), updated_at = ?
WHERE id = ? AND (owner_account_id = ? OR ? = 1);

-- name: RevokeOAuthClientByID :execrows
UPDATE oauth_clients
SET revoked_at = COALESCE(revoked_at, ?), updated_at = ?
WHERE id = ?;

-- name: RotateOAuthClientSecret :execrows
UPDATE oauth_clients
SET client_secret_prefix = ?, client_secret_hash = ?, updated_at = ?
WHERE id = ? AND (owner_account_id = ? OR ? = 1) AND revoked_at IS NULL AND token_endpoint_auth_method != 'none';

-- name: UpdateOAuthClient :execrows
UPDATE oauth_clients
SET name = ?, redirect_uris_json = ?, grant_types_json = ?, scopes_json = ?,
    allowed_group_ids_json = ?, allow_uncategorized = ?, updated_at = ?
WHERE id = ? AND (owner_account_id = ? OR ? = 1) AND revoked_at IS NULL AND registration_source = 'manual';

-- name: InsertOAuthGrant :exec
INSERT INTO oauth_grants (
    id, client_id, account_id, resource, scopes_json, allowed_group_ids_json,
    allow_uncategorized, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthGrantByID :one
SELECT g.id, g.client_id, g.account_id, g.resource, g.scopes_json, g.allowed_group_ids_json,
       g.allow_uncategorized, g.last_used_at, g.revoked_at, g.created_at,
       c.name AS client_name, c.registration_source AS client_registration_source, c.revoked_at AS client_revoked_at
FROM oauth_grants g
JOIN oauth_clients c ON c.id = g.client_id
WHERE g.id = ?;

-- name: ListOAuthGrantsByAccount :many
SELECT g.id, g.client_id, g.account_id, g.resource, g.scopes_json, g.allowed_group_ids_json,
       g.allow_uncategorized, g.last_used_at, g.revoked_at, g.created_at,
       c.name AS client_name, c.registration_source AS client_registration_source
FROM oauth_grants g
JOIN oauth_clients c ON c.id = g.client_id
WHERE g.account_id = ?
ORDER BY g.created_at DESC;

-- name: TouchOAuthGrantLastUsed :exec
UPDATE oauth_grants SET last_used_at = ? WHERE id = ?;

-- name: RevokeOAuthGrantForAccount :execrows
UPDATE oauth_grants
SET revoked_at = COALESCE(revoked_at, ?)
WHERE id = ? AND account_id = ?;

-- name: RevokeOAuthGrantByID :execrows
UPDATE oauth_grants
SET revoked_at = COALESCE(revoked_at, ?)
WHERE id = ?;

-- name: RevokeOAuthGrantsByClient :exec
UPDATE oauth_grants
SET revoked_at = COALESCE(revoked_at, ?)
WHERE client_id = ?;

-- name: InsertOAuthAuthCode :exec
INSERT INTO oauth_auth_codes (
    id, code_hash, client_id, account_id, redirect_uri, code_challenge,
    code_challenge_method, resource, scopes_json, allowed_group_ids_json,
    allow_uncategorized, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthAuthCodeByHash :one
SELECT id, code_hash, client_id, account_id, redirect_uri, code_challenge,
       code_challenge_method, resource, scopes_json, allowed_group_ids_json,
       allow_uncategorized, grant_id, used_at, expires_at, created_at
FROM oauth_auth_codes
WHERE code_hash = ?;

-- name: MarkOAuthAuthCodeUsed :exec
UPDATE oauth_auth_codes
SET used_at = ?, grant_id = ?
WHERE id = ? AND used_at IS NULL;

-- name: InvalidatePendingOAuthCodes :exec
UPDATE oauth_auth_codes SET used_at = ? WHERE client_id = ? AND used_at IS NULL;

-- name: InsertOAuthAccessToken :exec
INSERT INTO oauth_access_tokens (
    id, grant_id, client_id, account_id, token_prefix, token_hash,
    resource, scopes_json, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthAccessTokenWithContext :one
SELECT t.id, t.grant_id, t.client_id, t.account_id, t.resource, t.scopes_json,
       t.expires_at, t.revoked_at,
       g.allowed_group_ids_json, g.allow_uncategorized, g.revoked_at AS grant_revoked_at,
       c.revoked_at AS client_revoked_at,
       a.display_name, a.email, a.self_contact_id, a.is_admin
FROM oauth_access_tokens t
JOIN oauth_grants g ON g.id = t.grant_id
JOIN oauth_clients c ON c.id = t.client_id
JOIN accounts a ON a.id = t.account_id
WHERE t.token_hash = ?;

-- name: TouchOAuthAccessTokenLastUsed :exec
UPDATE oauth_access_tokens SET last_used_at = ? WHERE id = ?;

-- name: RevokeOAuthAccessTokenByID :exec
UPDATE oauth_access_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?;

-- name: RevokeOAuthAccessTokensByGrant :exec
UPDATE oauth_access_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE grant_id = ?;

-- name: RevokeOAuthAccessTokensByClient :exec
UPDATE oauth_access_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE client_id = ?;

-- name: InsertOAuthRefreshToken :exec
INSERT INTO oauth_refresh_tokens (
    id, grant_id, client_id, account_id, token_prefix, token_hash, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthRefreshTokenByHash :one
SELECT r.id, r.grant_id, r.client_id, r.account_id, r.expires_at,
       r.rotated_at, r.replaced_by_id, r.revoked_at,
       g.resource, g.scopes_json, g.allowed_group_ids_json, g.allow_uncategorized,
       g.revoked_at AS grant_revoked_at,
       c.revoked_at AS client_revoked_at
FROM oauth_refresh_tokens r
JOIN oauth_grants g ON g.id = r.grant_id
JOIN oauth_clients c ON c.id = r.client_id
WHERE r.token_hash = ?;

-- name: MarkOAuthRefreshTokenRotated :exec
UPDATE oauth_refresh_tokens
SET rotated_at = ?, replaced_by_id = ?
WHERE id = ? AND rotated_at IS NULL;

-- name: RevokeOAuthRefreshTokensByGrant :exec
UPDATE oauth_refresh_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE grant_id = ?;

-- name: RevokeOAuthRefreshTokensByClient :exec
UPDATE oauth_refresh_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE client_id = ?;

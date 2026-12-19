-- name: RecordCredentialRotation :exec
INSERT INTO credential_rotations (id, credential_kind, credential_id, actor_account_id, grants_revoked, created_at)
VALUES (?, ?, ?, ?, ?, ?);

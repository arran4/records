-- name: GetIdempotencyKey :one
SELECT request_hash, status, status_code, response_json, created_at, updated_at
FROM idempotency_keys
WHERE actor_id = ? AND operation = ? AND key = ?;

-- name: InsertIdempotencyKey :exec
INSERT INTO idempotency_keys (actor_id, operation, key, request_hash, status, status_code, response_json, created_at, updated_at)
VALUES (?, ?, ?, ?, 'completed', ?, ?, ?, ?)
ON CONFLICT(actor_id, operation, key) DO NOTHING;

-- name: ClaimIdempotencyKey :execrows
INSERT INTO idempotency_keys (actor_id, operation, key, request_hash, status, status_code, response_json, created_at, updated_at)
VALUES (?, ?, ?, ?, 'in_progress', 0, '', ?, ?)
ON CONFLICT(actor_id, operation, key) DO NOTHING;

-- name: CompleteIdempotencyKey :execrows
UPDATE idempotency_keys
SET status = 'completed', status_code = ?, response_json = ?, updated_at = ?
WHERE actor_id = ? AND operation = ? AND key = ? AND request_hash = ?;

-- name: DeleteInProgressIdempotencyKey :exec
DELETE FROM idempotency_keys
WHERE actor_id = ? AND operation = ? AND key = ? AND status = 'in_progress';

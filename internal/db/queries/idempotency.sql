-- name: GetIdempotencyKey :one
SELECT request_hash, status_code, response_json
FROM idempotency_keys
WHERE actor_id = ? AND operation = ? AND key = ?;

-- name: InsertIdempotencyKey :exec
INSERT INTO idempotency_keys (actor_id, operation, key, request_hash, status_code, response_json, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(actor_id, operation, key) DO NOTHING;

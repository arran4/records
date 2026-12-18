-- name: GetInstanceID :one
SELECT instance_id FROM instance_meta WHERE id = 1;

-- name: SeedInstanceMeta :exec
INSERT OR IGNORE INTO instance_meta (id, instance_id, created_at)
VALUES (1, ?, ?);

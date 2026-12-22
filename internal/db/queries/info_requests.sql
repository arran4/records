-- name: InsertInformationRequest :exec
INSERT INTO case_information_requests (
    id, case_id, question, author_actor_id, author_kind, author_name,
    blocking, status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 'open', ?, ?);

-- name: ListInformationRequestsByCase :many
SELECT id, case_id, question, author_actor_id, author_kind, author_name,
       blocking, status, resolution_note,
       COALESCE(resolved_by_actor_id, '') AS resolved_by_actor_id,
       resolved_by_name,
       COALESCE(resolved_at, '') AS resolved_at,
       created_at, updated_at
FROM case_information_requests
WHERE case_id = ?
ORDER BY created_at ASC, id ASC;

-- name: GetInformationRequestByID :one
SELECT id, case_id, question, author_actor_id, author_kind, author_name,
       blocking, status, resolution_note,
       COALESCE(resolved_by_actor_id, '') AS resolved_by_actor_id,
       resolved_by_name,
       COALESCE(resolved_at, '') AS resolved_at,
       created_at, updated_at
FROM case_information_requests
WHERE id = ? AND case_id = ?;

-- name: UpdateInformationRequestStatus :exec
UPDATE case_information_requests
SET status = ?,
    resolution_note = ?,
    resolved_by_actor_id = ?,
    resolved_by_name = ?,
    resolved_at = ?,
    updated_at = ?
WHERE id = ? AND case_id = ?;

-- name: CountOpenInformationRequestsByCase :one
SELECT COUNT(*) FROM case_information_requests WHERE case_id = ? AND status = 'open';

-- name: SetCaseNeedsInfoFlag :exec
UPDATE cases SET in_needs_info = ?, updated_at = ? WHERE id = ?;

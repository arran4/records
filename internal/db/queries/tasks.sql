-- name: ListEligibleAITasks :many
SELECT t.id, t.case_id, t.kind, t.state, t.base_revision_id, t.reason, t.requested_by_actor_id,
       COALESCE(t.lease_id, '') AS lease_id, COALESCE(t.leased_by_actor_id, '') AS leased_by_actor_id,
       COALESCE(t.lease_expires_at, '') AS lease_expires_at, COALESCE(t.completed_revision_id, '') AS completed_revision_id,
       t.error_message, t.created_at, t.updated_at,
       c.owner_account_id, c.scope_kind, COALESCE(c.group_id, '') AS group_id, c.processing_mode, c.ai_released,
       c.current_revision_id
FROM ai_tasks t
JOIN cases c ON c.id = t.case_id
WHERE (t.state = 'queued' OR (t.state = 'leased' AND t.lease_expires_at < ?))
  AND (c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1))
  AND c.approval_state != 'archived'
  AND c.dismissed_at IS NULL
ORDER BY t.created_at ASC
LIMIT 200;

-- name: CountActiveAITasksForCase :one
SELECT COUNT(*) FROM ai_tasks WHERE case_id = ? AND state IN ('queued', 'leased');

-- name: CancelOpenAITasksForCase :exec
UPDATE ai_tasks SET state = 'cancelled', updated_at = ?
WHERE case_id = ? AND state IN ('queued', 'leased');

-- name: RefreshQueuedAITasksBaseRevision :exec
UPDATE ai_tasks
SET base_revision_id = ?, updated_at = ?
WHERE case_id = ? AND state = 'queued';

-- name: RefreshAllStaleQueuedAITasks :exec
UPDATE ai_tasks
SET base_revision_id = (SELECT current_revision_id FROM cases WHERE cases.id = ai_tasks.case_id),
    updated_at = ?
WHERE state = 'queued'
  AND base_revision_id != (SELECT current_revision_id FROM cases WHERE cases.id = ai_tasks.case_id);

-- name: InsertAITask :exec
INSERT INTO ai_tasks (id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAITaskForClaim :one
SELECT t.id, t.case_id, t.kind, t.state, t.base_revision_id, t.reason, t.requested_by_actor_id,
       t.lease_id, t.leased_by_actor_id, t.lease_expires_at, t.completed_revision_id, t.error_message, t.created_at, t.updated_at,
       c.processing_mode, c.ai_released, c.approval_state, c.current_revision_id
FROM ai_tasks t
JOIN cases c ON c.id = t.case_id
WHERE t.id = ?;

-- name: LeaseAITask :exec
UPDATE ai_tasks
SET state = 'leased', base_revision_id = ?, lease_id = ?, leased_by_token_id = ?, leased_by_actor_id = ?, lease_expires_at = ?, updated_at = ?
WHERE id = ?;

-- name: GetAITaskLeaseState :one
SELECT id, state FROM ai_tasks WHERE case_id = ? AND lease_id = ?;

-- name: CompleteAITaskByLease :exec
UPDATE ai_tasks SET state = 'complete', completed_revision_id = ?, updated_at = ?
WHERE case_id = ? AND lease_id = ?;

-- name: CompleteAITaskByBaseRevision :exec
UPDATE ai_tasks SET state = 'complete', completed_revision_id = ?, updated_at = ?
WHERE case_id = ? AND base_revision_id = ? AND state IN ('queued', 'leased');

-- name: GetActiveAITaskForCase :one
SELECT id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id,
       lease_id, leased_by_actor_id, lease_expires_at, completed_revision_id, error_message, created_at, updated_at
FROM ai_tasks
WHERE case_id = ? AND state IN ('queued', 'leased')
ORDER BY created_at DESC
LIMIT 1;

-- name: ListVisibleNotes :many
SELECT id, scope_kind, owner_account_id, group_id, title, body, created_at, updated_at
FROM context_notes
WHERE (scope_kind = 'account' AND owner_account_id = ?)
   OR (scope_kind = 'group' AND EXISTS (
        SELECT 1 FROM group_members gm WHERE gm.group_id = context_notes.group_id AND gm.account_id = ?
   ))
ORDER BY updated_at DESC;

-- name: GetContextNoteScope :one
SELECT owner_account_id, group_id FROM context_notes WHERE id = ?;

-- name: UpdateContextNote :exec
UPDATE context_notes
SET title = ?, body = ?, updated_by_actor_id = ?, updated_at = ?
WHERE id = ?;

-- name: InsertContextNote :exec
INSERT INTO context_notes (id, scope_kind, owner_account_id, group_id, title, body, updated_by_actor_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListVisibleRules :many
SELECT id, scope_kind, owner_account_id, group_id, title, body, enabled, created_at, updated_at
FROM standing_rules
WHERE (scope_kind = 'account' AND owner_account_id = ?)
   OR (scope_kind = 'group' AND EXISTS (
        SELECT 1 FROM group_members gm WHERE gm.group_id = standing_rules.group_id AND gm.account_id = ?
   ))
ORDER BY updated_at DESC;

-- name: GetStandingRuleScope :one
SELECT owner_account_id, group_id FROM standing_rules WHERE id = ?;

-- name: UpdateStandingRule :exec
UPDATE standing_rules
SET title = ?, body = ?, enabled = ?, updated_by_actor_id = ?, updated_at = ?
WHERE id = ?;

-- name: InsertStandingRule :exec
INSERT INTO standing_rules (id, scope_kind, owner_account_id, group_id, title, body, enabled, updated_by_actor_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

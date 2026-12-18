-- name: CheckGroupMembership :one
SELECT 1 FROM group_members
WHERE group_id = ? AND account_id = ?
LIMIT 1;

-- name: ListGroupsForAccount :many
SELECT g.id, g.parent_id, g.name, g.is_personal, g.created_by_account_id, g.approval_policy, g.default_currency, g.created_at, g.updated_at
FROM groups g
WHERE EXISTS (
    SELECT 1 FROM group_members gm
    WHERE gm.group_id = g.id AND gm.account_id = ?
)
ORDER BY g.is_personal DESC, g.created_at ASC;

-- name: GetGroupByID :one
SELECT id, parent_id, name, is_personal, created_by_account_id, approval_policy, default_currency, created_at, updated_at
FROM groups
WHERE id = ?;

-- name: GetGroupName :one
SELECT name FROM groups WHERE id = ?;

-- name: GetGroupParentID :one
SELECT parent_id FROM groups WHERE id = ?;

-- name: GetGroupIsPersonal :one
SELECT is_personal FROM groups WHERE id = ?;

-- name: ListGroupMembers :many
SELECT id, group_id, party_kind, party_id, COALESCE(account_id, '') AS account_id, display_name, role, created_at
FROM group_members
WHERE group_id = ?
ORDER BY created_at ASC;

-- name: InsertGroup :exec
INSERT INTO groups (id, parent_id, name, is_personal, created_by_account_id, approval_policy, default_currency, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertGroupMember :exec
INSERT INTO group_members (id, group_id, party_kind, party_id, account_id, display_name, role, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(group_id, party_kind, party_id) DO NOTHING;

-- name: UpdateGroup :exec
UPDATE groups
SET parent_id = ?, name = ?, default_currency = ?, approval_policy = ?, updated_at = ?
WHERE id = ?;

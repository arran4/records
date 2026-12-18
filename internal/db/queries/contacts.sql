-- name: ListContactsByOwner :many
SELECT id, owner_account_id, COALESCE(linked_account_id, '') AS linked_account_id, display_name, email, notes, created_at, updated_at
FROM contacts
WHERE owner_account_id = ?
ORDER BY display_name ASC, created_at ASC;

-- name: InsertContact :exec
INSERT INTO contacts (id, owner_account_id, linked_account_id, display_name, email, notes, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetContactByIDAndOwner :one
SELECT display_name, linked_account_id
FROM contacts
WHERE id = ? AND owner_account_id = ?;

-- name: GetContactDisplayName :one
SELECT display_name FROM contacts WHERE id = ?;

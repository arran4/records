-- name: ListContactsByOwner :many
SELECT id, owner_account_id, COALESCE(linked_account_id, '') AS linked_account_id, display_name, email, phone, notes, status, created_at, updated_at
FROM contacts
WHERE owner_account_id = ? AND status != 'deleted'
ORDER BY display_name ASC, created_at ASC;

-- name: InsertContact :exec
INSERT INTO contacts (id, owner_account_id, linked_account_id, display_name, email, phone, notes, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetContactByIDAndOwner :one
SELECT display_name, linked_account_id
FROM contacts
WHERE id = ? AND owner_account_id = ?;

-- name: GetContactByIDAndOwnerFull :one
SELECT id, owner_account_id, COALESCE(linked_account_id, '') AS linked_account_id, display_name, email, phone, notes, status, COALESCE(merged_into_contact_id, '') AS merged_into_contact_id, created_at, updated_at
FROM contacts
WHERE id = ? AND owner_account_id = ?;

-- name: GetContactResolutionByID :one
SELECT id, display_name, status, COALESCE(merged_into_contact_id, '') AS merged_into_contact_id, COALESCE(linked_account_id, '') AS linked_account_id
FROM contacts
WHERE id = ?;

-- name: GetContactDisplayName :one
SELECT display_name FROM contacts WHERE id = ?;

-- name: UpdateContactLink :exec
UPDATE contacts
SET linked_account_id = ?, updated_at = ?
WHERE id = ? AND owner_account_id = ?;

-- name: PromoteContact :exec
UPDATE contacts
SET status = 'active', updated_at = ?
WHERE id = ? AND owner_account_id = ?;

-- name: DeleteProvisionalContactByID :execrows
DELETE FROM contacts
WHERE id = ? AND owner_account_id = ? AND status = 'provisional';

-- name: SoftDeleteProvisionalContactByID :execrows
UPDATE contacts
SET status = 'deleted', deleted_at = ?, updated_at = ?
WHERE id = ? AND owner_account_id = ? AND status = 'provisional';

-- name: ReviveProvisionalContactsForCase :exec
UPDATE contacts
SET status = 'provisional', deleted_at = NULL, updated_at = ?
WHERE status = 'deleted'
  AND merged_into_contact_id IS NULL
  AND id IN (SELECT contact_id FROM contact_sources WHERE case_id = ?);

-- name: MergeProvisionalContactInto :execrows
UPDATE contacts
SET status = 'deleted', deleted_at = ?, merged_into_contact_id = ?, updated_at = ?
WHERE id = ? AND owner_account_id = ? AND status = 'provisional';

-- name: MigrateContactSources :exec
INSERT OR IGNORE INTO contact_sources (contact_id, case_id, created_at)
SELECT sqlc.arg(target_contact_id), cs.case_id, cs.created_at
FROM contact_sources cs
WHERE cs.contact_id = sqlc.arg(source_contact_id);

-- name: DeleteContactSourcesForContact :exec
DELETE FROM contact_sources
WHERE contact_id = ?;

-- name: UpsertContactSource :exec
INSERT OR IGNORE INTO contact_sources (contact_id, case_id, created_at)
VALUES (?, ?, ?);

-- name: DeleteContactSourcesForCase :exec
DELETE FROM contact_sources
WHERE case_id = ?;

-- name: ListActiveContactSourcesByOwner :many
SELECT cs.contact_id, cs.case_id
FROM contact_sources cs
JOIN contacts ct ON ct.id = cs.contact_id
JOIN cases c ON c.id = cs.case_id
WHERE ct.owner_account_id = ? AND c.dismissed_at IS NULL
ORDER BY cs.created_at DESC;

-- name: CountActiveSourcesForContact :one
SELECT COUNT(*)
FROM contact_sources cs
JOIN cases c ON c.id = cs.case_id
WHERE cs.contact_id = ? AND c.dismissed_at IS NULL;

-- name: CountAllSourcesForContact :one
SELECT COUNT(*)
FROM contact_sources
WHERE contact_id = ?;

-- name: ListLinkedContactsByOwner :many
SELECT id, linked_account_id
FROM contacts
WHERE owner_account_id = ? AND linked_account_id IS NOT NULL AND linked_account_id != '';

-- name: ListAllLinkedContacts :many
SELECT id, linked_account_id
FROM contacts
WHERE linked_account_id IS NOT NULL AND linked_account_id != '';

-- name: ListMergedContacts :many
SELECT id, merged_into_contact_id
FROM contacts
WHERE merged_into_contact_id IS NOT NULL AND merged_into_contact_id != '';

-- name: CountApprovedCasesReferencingContact :one
SELECT COUNT(*)
FROM cases c
JOIN case_revisions cr ON cr.id = c.approved_revision_id
WHERE c.owner_account_id = ?
  AND c.approved_revision_id IS NOT NULL
  AND cr.facts_json LIKE '%' || ? || '%';

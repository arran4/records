-- name: ListVisibleNotes :many
SELECT id, scope_kind, context_kind, target_id, owner_account_id, group_id, title, body, current_version, created_at, updated_at
FROM context_notes
WHERE (scope_kind = 'account' AND owner_account_id = ?)
   OR (scope_kind = 'group' AND EXISTS (
        SELECT 1 FROM group_members gm WHERE gm.group_id = context_notes.group_id AND gm.account_id = ?
   ))
ORDER BY updated_at DESC;

-- name: GetContextNoteScope :one
SELECT owner_account_id, group_id, scope_kind, context_kind, target_id, current_version FROM context_notes WHERE id = ?;

-- name: GetContextNoteByID :one
SELECT id, scope_kind, context_kind, target_id, owner_account_id, group_id, title, body, current_version, created_at, updated_at
FROM context_notes
WHERE id = ?;

-- name: UpdateContextNote :exec
UPDATE context_notes
SET title = ?, body = ?, updated_by_actor_id = ?, updated_at = ?
WHERE id = ?;

-- name: UpdateContextNoteVersioned :execrows
UPDATE context_notes
SET title = ?, body = ?, context_kind = ?, target_id = ?, current_version = current_version + 1, updated_by_actor_id = ?, updated_at = ?
WHERE id = ? AND current_version = ?;

-- name: InsertContextNote :exec
INSERT INTO context_notes (id, scope_kind, context_kind, target_id, owner_account_id, group_id, title, body, current_version, updated_by_actor_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertContextNoteVersion :exec
INSERT INTO context_note_versions (id, note_id, version, title, body, author_actor_id, author_name, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListContextNoteVersions :many
SELECT id, note_id, version, title, body, author_actor_id, author_name, created_at
FROM context_note_versions
WHERE note_id = ?
ORDER BY version DESC;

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

-- name: GetAccountDefaultGuideSeeded :one
SELECT default_guide_seeded FROM accounts WHERE id = ?;

-- name: MarkAccountDefaultGuideSeeded :exec
UPDATE accounts SET default_guide_seeded = 1 WHERE id = ?;

-- name: GetContextNoteVersionByNumber :one
SELECT id, note_id, version, title, body, author_actor_id, author_name, created_at
FROM context_note_versions
WHERE note_id = ? AND version = ?;

-- name: InsertGuideProposal :exec
INSERT INTO guide_proposals (
    id, note_id, base_version, proposal_kind, proposed_body, rationale,
    author_actor_id, author_kind, author_name, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?);

-- name: GetGuideProposalByID :one
SELECT id, note_id, base_version, proposal_kind, proposed_body, rationale,
       author_actor_id, author_kind, author_name, status,
       COALESCE(reviewed_by_actor_id, '') AS reviewed_by_actor_id,
       COALESCE(reviewed_at, '') AS reviewed_at,
       created_at
FROM guide_proposals
WHERE id = ?;

-- name: ListGuideProposalsByNote :many
SELECT id, note_id, base_version, proposal_kind, proposed_body, rationale,
       author_actor_id, author_kind, author_name, status,
       COALESCE(reviewed_by_actor_id, '') AS reviewed_by_actor_id,
       COALESCE(reviewed_at, '') AS reviewed_at,
       created_at
FROM guide_proposals
WHERE note_id = ?
ORDER BY created_at DESC;

-- name: UpdateGuideProposalStatus :execrows
UPDATE guide_proposals
SET status = ?, reviewed_by_actor_id = ?, reviewed_at = ?
WHERE id = ? AND status = 'pending';

-- name: ReassignGuideProposalsNoteID :exec
UPDATE guide_proposals
SET note_id = ?
WHERE note_id = ?;

-- name: ListPromptTemplatesByOwner :many
SELECT id, owner_account_id, name, description, body_template, created_at, updated_at
FROM prompt_templates
WHERE owner_account_id = ?
ORDER BY name ASC, created_at ASC;

-- name: GetPromptTemplateByIDAndOwner :one
SELECT id, owner_account_id, name, description, body_template, created_at, updated_at
FROM prompt_templates
WHERE id = ? AND owner_account_id = ?;

-- name: InsertPromptTemplate :exec
INSERT INTO prompt_templates (id, owner_account_id, name, description, body_template, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: UpdatePromptTemplate :exec
UPDATE prompt_templates
SET name = ?, description = ?, body_template = ?, updated_at = ?
WHERE id = ? AND owner_account_id = ?;

-- name: DeletePromptTemplateByID :execrows
DELETE FROM prompt_templates
WHERE id = ? AND owner_account_id = ?;

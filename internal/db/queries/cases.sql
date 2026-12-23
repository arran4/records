-- name: GetCaseVisibility :one
SELECT owner_account_id, scope_kind, group_id, processing_mode, ai_released
FROM cases
WHERE id = ?;

-- name: GetCaseCurrentRevisionID :one
SELECT current_revision_id FROM cases WHERE id = ?;

-- name: GetCaseByID :one
SELECT id, owner_account_id, scope_kind, group_id, processing_mode, approval_state,
       has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released,
       current_revision_id, approved_revision_id, capture_note, financial_unresolved, discrepancy_summary_json,
       origin_instance_id, created_at, updated_at
FROM cases
WHERE id = ?;

-- name: GetCaseRevisionState :one
SELECT current_revision_id, approved_revision_id, processing_mode, approval_state,
       has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released
FROM cases
WHERE id = ?;

-- name: GetMaxRevisionNumber :one
SELECT CAST(COALESCE(MAX(revision_number), 0) AS INTEGER) AS max_rev
FROM case_revisions
WHERE case_id = ?;

-- name: CountAIProposalRevisionsByCase :one
SELECT COUNT(*) FROM case_revisions WHERE case_id = ? AND kind = 'ai_proposal';

-- name: GetRevisionSummary :one
SELECT facts_json, COALESCE(suggested_scope_json, '') AS suggested_scope_json, questions_json, validation_json
FROM case_revisions
WHERE id = ?;

-- name: GetRevisionFacts :one
SELECT facts_json FROM case_revisions WHERE id = ?;

-- name: ListCaseRevisions :many
SELECT id, case_id, COALESCE(parent_revision_id, '') AS parent_revision_id, revision_number, kind, actor_id, actor_kind, origin_instance_id,
       facts_json, COALESCE(suggested_scope_json, '') AS suggested_scope_json, COALESCE(raw_extraction_json, '') AS raw_extraction_json, model,
       source_attachment_ids_json, questions_json, validation_json, created_at
FROM case_revisions
WHERE case_id = ?
ORDER BY revision_number DESC;

-- name: ListCaseEvents :many
SELECT id, case_id, COALESCE(revision_id, '') AS revision_id, COALESCE(base_revision_id, '') AS base_revision_id,
       actor_id, actor_kind, actor_name, origin_instance_id, event_type, comment, payload_json, created_at
FROM case_events
WHERE case_id = ?
ORDER BY created_at ASC, rowid ASC;

-- name: InsertCase :exec
INSERT INTO cases (
    id, owner_account_id, scope_kind, group_id, processing_mode, approval_state,
    has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released,
    current_revision_id, approved_revision_id, capture_note, financial_unresolved, discrepancy_summary_json,
    origin_instance_id, document_kind, vendor_id, vendor_name, vendor_location_id, vendor_location_name,
    record_date, currency, total_minor, reference, labels_json, split_enabled, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, 0, '[]', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertRevision :exec
INSERT INTO case_revisions (
    id, case_id, parent_revision_id, revision_number, kind, actor_id, actor_kind, origin_instance_id,
    facts_json, suggested_scope_json, raw_extraction_json, model, source_attachment_ids_json, questions_json, validation_json, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertEvent :exec
INSERT INTO case_events (id, case_id, revision_id, base_revision_id, actor_id, actor_kind, actor_name, origin_instance_id, event_type, comment, payload_json, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertAttachment :exec
INSERT INTO attachments (
    id, case_id, role, derived_from_id, evidence_group_id, supersedes_attachment_id, is_preferred, transform_json,
    display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: CountAttachmentInCase :one
SELECT COUNT(*) FROM attachments WHERE id = ? AND case_id = ?;

-- name: GetAttachmentByIDAndCase :one
SELECT id, case_id, role, derived_from_id, evidence_group_id, supersedes_attachment_id, is_preferred, transform_json,
       display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at
FROM attachments
WHERE id = ? AND case_id = ?;

-- name: ListAttachmentsByCase :many
SELECT id, case_id, role, COALESCE(derived_from_id, '') AS derived_from_id,
       evidence_group_id, COALESCE(supersedes_attachment_id, '') AS supersedes_attachment_id,
       is_preferred, transform_json,
       display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at
FROM attachments
WHERE case_id = ?
ORDER BY created_at ASC, rowid ASC;

-- name: ClearPreferredInEvidenceGroup :exec
UPDATE attachments SET is_preferred = 0 WHERE case_id = ? AND evidence_group_id = ? AND role = 'original';

-- name: SetAttachmentPreferred :exec
UPDATE attachments SET is_preferred = 1 WHERE case_id = ? AND id = ?;

-- name: SetAttachmentEvidenceGroup :exec
UPDATE attachments SET evidence_group_id = ? WHERE case_id = ? AND id = ?;

-- name: ListAttachmentIDsByCase :many
SELECT id FROM attachments WHERE case_id = ?;

-- name: UpdateCaseUpdatedAt :exec
UPDATE cases SET updated_at = ? WHERE id = ?;

-- name: UpdateCaseScope :exec
UPDATE cases SET scope_kind = ?, group_id = ?, updated_at = ? WHERE id = ?;

-- name: UpdateCaseProcessingMode :exec
UPDATE cases SET processing_mode = ?, in_ai_processing = ?, ai_released = ?, updated_at = ? WHERE id = ?;

-- name: UpdateCaseAIReleased :exec
UPDATE cases SET ai_released = 1 WHERE id = ?;

-- name: UpdateCaseApprovedMeta :exec
UPDATE cases SET approved_revision_id = ?, financial_unresolved = ?, discrepancy_summary_json = ? WHERE id = ?;

-- name: UpdateCaseFactsAndState :exec
UPDATE cases SET
    current_revision_id = ?, approval_state = ?, has_pending_proposal = ?,
    in_human_triage = ?, in_human_review = ?, in_ai_processing = ?, in_needs_info = ?,
    document_kind = ?, vendor_id = ?, vendor_name = ?, vendor_location_id = ?, vendor_location_name = ?,
    record_date = ?, currency = ?, total_minor = ?, reference = ?, labels_json = ?, split_enabled = ?,
    updated_at = ?
WHERE id = ?;

-- name: ListCaseQueueRows :many
SELECT c.approval_state, c.has_pending_proposal,
       c.in_human_triage, c.in_human_review, c.in_ai_processing, c.in_needs_info
FROM cases c
WHERE c.dismissed_at IS NULL
AND (
    (sqlc.arg(view) = 'uncategorized' AND sqlc.arg(allow_uncat) = 1 AND c.scope_kind = 'uncategorized' AND c.owner_account_id = sqlc.arg(account_id))
    OR (sqlc.arg(view) = 'group' AND c.scope_kind = 'group' AND c.group_id = sqlc.arg(group_id))
    OR (sqlc.arg(view) = 'all' AND (
        (sqlc.arg(allow_uncat) = 1 AND c.scope_kind = 'uncategorized' AND c.owner_account_id = sqlc.arg(account_id))
        OR (c.scope_kind = 'group'
            AND (sqlc.arg(has_group_filter) = 0 OR INSTR(sqlc.arg(allowed_groups_pipe), '|' || COALESCE(c.group_id, '') || '|') > 0)
            AND EXISTS (
                SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = sqlc.arg(account_id)
            )
        )
    ))
)
AND (sqlc.arg(agent_only) = 0 OR (c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1)));

-- name: GetCaseDismissState :one
SELECT id, current_revision_id, dismissed_at, dismiss_reason, COALESCE(pre_dismiss_state_json, '') AS pre_dismiss_state_json,
       approval_state, processing_mode, ai_released,
       in_human_triage, in_human_review, in_ai_processing, in_needs_info
FROM cases
WHERE id = ?;

-- name: DismissCaseByID :exec
UPDATE cases SET
    dismissed_at = ?,
    dismissed_by_account_id = ?,
    dismissed_by_kind = ?,
    dismiss_reason = ?,
    pre_dismiss_state_json = ?,
    in_human_triage = 0,
    in_human_review = 0,
    in_ai_processing = 0,
    in_needs_info = 0,
    updated_at = ?
WHERE id = ?;

-- name: RestoreCaseByID :exec
UPDATE cases SET
    dismissed_at = NULL,
    dismissed_by_account_id = NULL,
    dismissed_by_kind = NULL,
    dismiss_reason = '',
    pre_dismiss_state_json = NULL,
    in_human_triage = ?,
    in_human_review = ?,
    in_ai_processing = ?,
    in_needs_info = ?,
    updated_at = ?
WHERE id = ?;

-- name: ListApprovedSplitCasesForGroup :many
SELECT c.id, c.vendor_name, c.record_date, c.currency, c.total_minor, c.financial_unresolved, c.discrepancy_summary_json,
       r.facts_json, r.validation_json
FROM cases c
JOIN case_revisions r ON r.id = c.approved_revision_id
WHERE c.scope_kind = 'group'
  AND c.group_id = sqlc.arg(group_id)
  AND c.approved_revision_id IS NOT NULL
  AND c.approval_state IN ('approved', 'approved_with_discrepancy')
  AND c.split_enabled = 1
  AND (sqlc.arg(agent_only) = 0 OR (c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1)))
ORDER BY c.record_date ASC, c.created_at ASC;

-- name: GetCaseScopeByID :one
SELECT scope_kind, COALESCE(group_id, '') AS group_id
FROM cases
WHERE id = ?;

-- name: ListRepaymentsForGroup :many
SELECT r.id, r.group_id, r.from_party_kind, r.from_party_id, r.to_party_kind, r.to_party_id,
       r.currency, r.amount_minor, COALESCE(r.linked_case_id, '') AS linked_case_id, r.repaid_at, r.reference, r.note,
       r.recorded_by_actor_id, r.origin_instance_id, r.created_at
FROM repayments r
LEFT JOIN cases c ON c.id = r.linked_case_id
WHERE r.group_id = sqlc.arg(group_id)
  AND (
      sqlc.arg(agent_only) = 0
      OR r.linked_case_id IS NULL
      OR (c.id IS NOT NULL AND (c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1)))
  )
ORDER BY r.repaid_at DESC, r.created_at DESC;

-- name: InsertRepayment :exec
INSERT INTO repayments (
    id, group_id, from_party_kind, from_party_id, to_party_kind, to_party_id,
    currency, amount_minor, linked_case_id, repaid_at, reference, note,
    recorded_by_actor_id, origin_instance_id, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

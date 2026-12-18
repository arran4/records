-- name: GetAssetIDByCaseLine :one
SELECT id FROM assets WHERE case_id = ? AND line_id = ?;

-- name: InsertAssetOnConflictIgnore :exec
INSERT INTO assets (
    id, owner_account_id, scope_kind, group_id, owner_party_kind, owner_party_id, owner_label,
    case_id, line_id, name, quantity, model, serial, vendor_id, vendor_name, vendor_location_name,
    purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes,
    created_by_actor_id, origin_instance_id, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(case_id, line_id) WHERE case_id IS NOT NULL AND line_id != '' DO NOTHING;

-- name: InsertAsset :exec
INSERT INTO assets (
    id, owner_account_id, scope_kind, group_id, owner_party_kind, owner_party_id, owner_label,
    case_id, line_id, name, quantity, model, serial, vendor_id, vendor_name, vendor_location_name,
    purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes,
    created_by_actor_id, origin_instance_id, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateAssetsScopeByCase :exec
UPDATE assets SET scope_kind = ?, group_id = ?, updated_at = ? WHERE case_id = ?;

-- name: ListAssetsByCase :many
SELECT id, owner_account_id, scope_kind, COALESCE(group_id, '') AS group_id, owner_party_kind, owner_party_id, owner_label,
       COALESCE(case_id, '') AS case_id, line_id, name, quantity, model, serial, COALESCE(vendor_id, '') AS vendor_id, vendor_name, vendor_location_name,
       purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes, origin_instance_id, created_at, updated_at
FROM assets
WHERE case_id = ?
ORDER BY created_at ASC;

-- name: ListAssetsFiltered :many
SELECT a.id, a.owner_account_id, a.scope_kind, COALESCE(a.group_id, '') AS group_id, a.owner_party_kind, a.owner_party_id, a.owner_label,
       COALESCE(a.case_id, '') AS case_id, a.line_id, a.name, a.quantity, a.model, a.serial, COALESCE(a.vendor_id, '') AS vendor_id, a.vendor_name, a.vendor_location_name,
       a.purchase_date, a.warranty_until, a.warranty_duration, a.warranty_notes, a.source_attachment_ids_json, a.notes,
       a.origin_instance_id, a.created_at, a.updated_at
FROM assets a
WHERE (
    (sqlc.arg(view) = 'uncategorized' AND a.scope_kind = 'uncategorized' AND a.owner_account_id = sqlc.arg(account_id))
    OR (sqlc.arg(view) = 'group' AND a.scope_kind = 'group' AND a.group_id = sqlc.arg(group_id))
    OR (sqlc.arg(view) = 'all' AND (
        (a.scope_kind = 'uncategorized' AND a.owner_account_id = sqlc.arg(account_id))
        OR (a.scope_kind = 'group' AND EXISTS (
            SELECT 1 FROM group_members gm WHERE gm.group_id = a.group_id AND gm.account_id = sqlc.arg(account_id)
        ))
    ))
)
AND (
    sqlc.arg(agent_only) = 0
    OR a.case_id IS NULL
    OR EXISTS (
        SELECT 1 FROM cases c
        WHERE c.id = a.case_id
          AND (c.processing_mode = 'normal' OR (c.processing_mode = 'human_first' AND c.ai_released = 1))
    )
)
AND (sqlc.arg(vendor_id) = '' OR a.vendor_id = sqlc.arg(vendor_id))
AND (sqlc.arg(owner_id) = '' OR a.owner_party_id = sqlc.arg(owner_id))
AND (sqlc.arg(warranty_min_date) = '' OR a.warranty_until >= sqlc.arg(warranty_min_date))
AND (
    sqlc.arg(search_lower) = ''
    OR INSTR(LOWER(a.name), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(a.model), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(a.serial), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(a.vendor_name), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(a.vendor_location_name), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(a.owner_label), sqlc.arg(search_lower)) > 0
)
ORDER BY a.created_at DESC;

-- name: ListVisibleVendors :many
SELECT v.id, v.owner_account_id, v.group_id, v.canonical_name, v.aliases_json, v.created_at, v.updated_at
FROM vendors v
WHERE (
    (v.group_id IS NULL AND v.owner_account_id = sqlc.arg(account_id))
    OR (v.group_id IS NOT NULL AND EXISTS (
        SELECT 1 FROM group_members gm WHERE gm.group_id = v.group_id AND gm.account_id = sqlc.arg(account_id)
    ))
)
AND (sqlc.arg(filter_group_id) = '' OR v.group_id IS NULL OR v.group_id = sqlc.arg(filter_group_id))
AND (
    sqlc.arg(search_lower) = ''
    OR INSTR(LOWER(v.canonical_name), sqlc.arg(search_lower)) > 0
    OR INSTR(LOWER(v.aliases_json), sqlc.arg(search_lower)) > 0
)
ORDER BY v.canonical_name ASC;

-- name: GetVendorVisibility :one
SELECT owner_account_id, group_id FROM vendors WHERE id = ?;

-- name: GetVendorCanonicalName :one
SELECT canonical_name FROM vendors WHERE id = ?;

-- name: ListVendorLocations :many
SELECT id, vendor_id, display_name, address, locality, country, store_number, created_at, updated_at
FROM vendor_locations
WHERE vendor_id = ?
ORDER BY display_name ASC;

-- name: GetVendorLocationByIDAndVendor :one
SELECT display_name FROM vendor_locations WHERE id = ? AND vendor_id = ?;

-- name: FindVendorLocationByName :one
SELECT id, display_name FROM vendor_locations
WHERE vendor_id = ? AND LOWER(display_name) = ?
LIMIT 1;

-- name: InsertVendor :exec
INSERT INTO vendors (id, owner_account_id, group_id, canonical_name, aliases_json, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: InsertVendorLocation :exec
INSERT INTO vendor_locations (id, vendor_id, display_name, address, locality, country, store_number, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

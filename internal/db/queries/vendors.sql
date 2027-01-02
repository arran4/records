-- name: ListVisibleVendors :many
SELECT v.id, v.owner_account_id, v.group_id, v.canonical_name, v.aliases_json, v.status, v.created_at, v.updated_at
FROM vendors v
WHERE v.status != 'deleted'
AND (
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

-- name: GetVendorByID :one
SELECT id, owner_account_id, group_id, canonical_name, aliases_json, status, created_at, updated_at
FROM vendors
WHERE id = ?;

-- name: GetVendorCanonicalName :one
SELECT canonical_name FROM vendors WHERE id = ?;

-- name: ListVendorLocations :many
SELECT id, vendor_id, display_name, address, locality, country, store_number, status, created_at, updated_at
FROM vendor_locations
WHERE vendor_id = ? AND status != 'deleted'
ORDER BY display_name ASC;

-- name: GetVendorLocationByID :one
SELECT id, vendor_id, display_name, address, locality, country, store_number, status, created_at, updated_at
FROM vendor_locations
WHERE id = ? AND vendor_id = ?;

-- name: GetVendorLocationByIDAndVendor :one
SELECT display_name FROM vendor_locations WHERE id = ? AND vendor_id = ?;

-- name: FindVendorLocationByName :one
SELECT id, display_name FROM vendor_locations
WHERE vendor_id = ? AND LOWER(display_name) = ? AND status != 'deleted'
LIMIT 1;

-- name: InsertVendor :exec
INSERT INTO vendors (id, owner_account_id, group_id, canonical_name, aliases_json, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertVendorLocation :exec
INSERT INTO vendor_locations (id, vendor_id, display_name, address, locality, country, store_number, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: PromoteVendor :exec
UPDATE vendors SET status = 'active', updated_at = ? WHERE id = ?;

-- name: PromoteVendorLocation :exec
UPDATE vendor_locations SET status = 'active', updated_at = ? WHERE id = ?;

-- name: DeleteProvisionalVendorByID :execrows
DELETE FROM vendors WHERE id = ? AND status = 'provisional';

-- name: SoftDeleteProvisionalVendorByID :execrows
UPDATE vendors
SET status = 'deleted', deleted_at = ?, updated_at = ?
WHERE id = ? AND status = 'provisional';

-- name: DeleteProvisionalVendorLocationByID :execrows
DELETE FROM vendor_locations WHERE id = ? AND vendor_id = ? AND status = 'provisional';

-- name: SoftDeleteProvisionalVendorLocationByID :execrows
UPDATE vendor_locations
SET status = 'deleted', deleted_at = ?, updated_at = ?
WHERE id = ? AND vendor_id = ? AND status = 'provisional';

-- name: ReviveProvisionalVendorsForCase :exec
UPDATE vendors
SET status = 'provisional', deleted_at = NULL, updated_at = sqlc.arg(updated_at)
WHERE status = 'deleted'
  AND (
      vendors.id IN (SELECT vs.vendor_id FROM vendor_sources vs WHERE vs.case_id = sqlc.arg(case_id))
      OR vendors.id = (SELECT c.vendor_id FROM cases c WHERE c.id = sqlc.arg(case_id))
  );

-- name: ReviveProvisionalVendorLocationsForCase :exec
UPDATE vendor_locations
SET status = 'provisional', deleted_at = NULL, updated_at = sqlc.arg(updated_at)
WHERE status = 'deleted'
  AND (
      vendor_locations.id IN (SELECT ls.location_id FROM vendor_location_sources ls WHERE ls.case_id = sqlc.arg(case_id))
      OR vendor_locations.id = (SELECT c.vendor_location_id FROM cases c WHERE c.id = sqlc.arg(case_id))
  );

-- name: UpsertVendorSource :exec
INSERT OR IGNORE INTO vendor_sources (vendor_id, case_id, created_at)
VALUES (?, ?, ?);

-- name: DeleteVendorSourcesForCase :exec
DELETE FROM vendor_sources WHERE case_id = ?;

-- name: UpsertVendorLocationSource :exec
INSERT OR IGNORE INTO vendor_location_sources (location_id, case_id, created_at)
VALUES (?, ?, ?);

-- name: DeleteVendorLocationSourcesForCase :exec
DELETE FROM vendor_location_sources WHERE case_id = ?;

-- name: ListActiveVendorSources :many
SELECT vs.vendor_id, vs.case_id
FROM vendor_sources vs
JOIN cases c ON c.id = vs.case_id
WHERE c.dismissed_at IS NULL
  AND (
      c.owner_account_id = sqlc.arg(account_id)
      OR (c.scope_kind = 'group' AND EXISTS (
          SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = sqlc.arg(account_id)
      ))
  )
ORDER BY vs.created_at DESC;

-- name: ListActiveVendorLocationSources :many
SELECT ls.location_id, ls.case_id
FROM vendor_location_sources ls
JOIN cases c ON c.id = ls.case_id
WHERE c.dismissed_at IS NULL
  AND (
      c.owner_account_id = sqlc.arg(account_id)
      OR (c.scope_kind = 'group' AND EXISTS (
          SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = sqlc.arg(account_id)
      ))
  )
ORDER BY ls.created_at DESC;

-- name: CountActiveSourcesForVendor :one
SELECT COUNT(*)
FROM vendor_sources vs
JOIN cases c ON c.id = vs.case_id
WHERE vs.vendor_id = ? AND c.dismissed_at IS NULL;

-- name: CountAllSourcesForVendor :one
SELECT CAST((
    (SELECT COUNT(*) FROM vendor_sources vs WHERE vs.vendor_id = sqlc.arg(vendor_id))
    + (SELECT COUNT(*) FROM cases c WHERE c.vendor_id = sqlc.arg(vendor_id))
) AS INTEGER) AS total_count;

-- name: CountActiveSourcesForVendorLocation :one
SELECT COUNT(*)
FROM vendor_location_sources ls
JOIN cases c ON c.id = ls.case_id
WHERE ls.location_id = ? AND c.dismissed_at IS NULL;

-- name: CountAllSourcesForVendorLocation :one
SELECT CAST((
    (SELECT COUNT(*) FROM vendor_location_sources ls WHERE ls.location_id = sqlc.arg(location_id))
    + (SELECT COUNT(*) FROM cases c WHERE c.vendor_location_id = sqlc.arg(location_id))
) AS INTEGER) AS total_count;

-- name: CountApprovedCasesReferencingVendor :one
SELECT COUNT(*)
FROM cases
WHERE approved_revision_id IS NOT NULL AND vendor_id = ?;

-- name: CountApprovedCasesReferencingVendorLocation :one
SELECT COUNT(*)
FROM cases
WHERE approved_revision_id IS NOT NULL AND vendor_location_id = ?;

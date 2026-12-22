-- name: InsertEvidenceUpload :exec
INSERT INTO evidence_uploads (
    id, owner_account_id, created_by_actor_kind, case_id, base_revision_id,
    scope_kind, group_id, role, derived_from_id, filename, declared_mime,
    max_bytes, expected_sha256, token_hash, state, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEvidenceUploadByID :one
SELECT * FROM evidence_uploads WHERE id = ?;

-- name: MarkEvidenceUploadUploaded :exec
UPDATE evidence_uploads
SET state = 'uploaded',
    sha256 = ?,
    mime_type = ?,
    size_bytes = ?,
    uploaded_at = ?
WHERE id = ? AND state = 'pending';

-- name: MarkEvidenceUploadAttached :exec
UPDATE evidence_uploads
SET state = 'attached',
    case_id = ?,
    attachment_id = ?,
    sha256 = ?,
    mime_type = ?,
    size_bytes = ?,
    uploaded_at = COALESCE(uploaded_at, ?),
    attached_at = ?
WHERE id = ?;

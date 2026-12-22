-- name: InsertEvidenceDownload :exec
INSERT INTO evidence_downloads (
    id, owner_account_id, created_by_actor_kind, case_id, attachment_id, token_hash, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEvidenceDownloadByID :one
SELECT * FROM evidence_downloads WHERE id = ?;

-- name: DeleteExpiredEvidenceDownloads :exec
DELETE FROM evidence_downloads WHERE expires_at < ?;

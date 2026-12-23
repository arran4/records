-- name: InsertEvidenceDownload :exec
INSERT INTO evidence_downloads (
    id, owner_account_id, created_by_actor_kind, created_by_token_id, case_id, attachment_id, token_hash, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEvidenceDownloadByID :one
SELECT * FROM evidence_downloads WHERE id = ?;

-- name: RevokeEvidenceDownloadsByTokenID :exec
UPDATE evidence_downloads
SET revoked_at = COALESCE(revoked_at, ?)
WHERE created_by_token_id = ?;

-- name: RevokeEvidenceDownloadsByOAuthClient :exec
UPDATE evidence_downloads
SET revoked_at = COALESCE(revoked_at, ?)
WHERE created_by_token_id IN (
    SELECT 'oauth:' || id FROM oauth_grants WHERE client_id = ?
);

-- name: DeleteExpiredEvidenceDownloads :exec
DELETE FROM evidence_downloads WHERE expires_at < ?;

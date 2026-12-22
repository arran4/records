package records

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/storage"
)

const EvidenceUploadTokenPrefix = "rec_upl_"

type PrepareEvidenceUploadInput struct {
	RecordID       string       `json:"record_id,omitempty"`
	BaseRevisionID string       `json:"base_revision_id,omitempty"`
	Scope          domain.Scope `json:"scope,omitempty"`
	Role           storage.Role `json:"role,omitempty"`
	DerivedFromID  string       `json:"derived_from_id,omitempty"`
	Filename       string       `json:"filename"`
	DeclaredMime   string       `json:"mime_type,omitempty"`
	ExpectedSHA256 string       `json:"expected_sha256,omitempty"`
	MaxBytes       int64        `json:"max_bytes,omitempty"`
}

type CompleteEvidenceUploadInput struct {
	ArtifactID     string
	Signature      string
	Actor          *domain.Actor
	Filename       string
	DeclaredMime   string
	ExpectedSHA256 string
	Source         string
	Reader         io.Reader
}

func normalizeExpectedSHA256(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if len(s) != 64 {
		return "", domain.ValidationError("invalid_checksum", "expected_sha256 must be a 64-character hex SHA-256 digest", nil)
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", domain.ValidationError("invalid_checksum", "expected_sha256 must be valid hexadecimal", nil)
	}
	return s, nil
}

func (s *Records) evidenceUploadURLs(artifactID, rawSig, recordID string) (uploadURL, recordURL, attachURL string) {
	base := s.PublicURL()
	if rawSig != "" {
		rel := "/api/v1/uploads/" + url.PathEscape(artifactID) + "?sig=" + url.QueryEscape(rawSig)
		if base != "" {
			uploadURL = base + rel
		} else {
			uploadURL = rel
		}
	}
	if recordID != "" && base != "" {
		recordURL = base + "/?case=" + url.QueryEscape(recordID)
		attachURL = recordURL + "&action=attach"
	}
	return uploadURL, recordURL, attachURL
}

func (s *Records) toEvidenceUploadDomain(row sqlc.EvidenceUpload, rawSig string) *domain.EvidenceUpload {
	status := row.State
	if status == "pending" {
		if exp, err := time.Parse(time.RFC3339Nano, row.ExpiresAt); err == nil && s.now().After(exp) {
			status = "expired"
		}
	}
	recordID := ""
	if row.CaseID.Valid {
		recordID = row.CaseID.String
	}
	attID := ""
	if row.AttachmentID.Valid {
		attID = row.AttachmentID.String
	}
	uploadURL, recordURL, attachURL := s.evidenceUploadURLs(row.ID, rawSig, recordID)
	out := &domain.EvidenceUpload{
		ArtifactID:     row.ID,
		Status:         status,
		Role:           row.Role,
		RecordID:       recordID,
		AttachmentID:   attID,
		Filename:       row.Filename,
		MimeType:       row.MimeType,
		SizeBytes:      row.SizeBytes,
		SHA256:         row.Sha256,
		MaxBytes:       row.MaxBytes,
		ExpectedSHA256: row.ExpectedSha256,
		UploadURL:      uploadURL,
		RecordURL:      recordURL,
		AttachURL:      attachURL,
		ExpiresAt:      row.ExpiresAt,
		CreatedAt:      row.CreatedAt,
	}
	if rawSig != "" {
		out.UploadMethods = []string{"PUT", "POST"}
	}
	if row.UploadedAt.Valid {
		out.UploadedAt = row.UploadedAt.String
	}
	if row.AttachedAt.Valid {
		out.AttachedAt = row.AttachedAt.String
	}
	if out.MimeType == "" {
		out.MimeType = row.DeclaredMime
	}
	return out
}

// PrepareEvidenceUpload issues a short-lived, scoped upload URL and stable artifact_id
// for direct binary PUT or multipart POST uploads using Records' existing blob store.
func (s *Records) PrepareEvidenceUpload(ctx context.Context, actor *domain.Actor, in PrepareEvidenceUploadInput) (*domain.EvidenceUpload, error) {
	role := nonEmptyRole(in.Role)
	if role != storage.RoleOriginal && role != storage.RolePreview {
		return nil, domain.ValidationError("invalid_role", "attachment role must be original or preview", nil)
	}
	filename := strings.TrimSpace(in.Filename)
	if filename == "" {
		return nil, domain.ValidationError("filename_required", "filename is required", nil)
	}
	expectedSHA, err := normalizeExpectedSHA256(in.ExpectedSHA256)
	if err != nil {
		return nil, err
	}
	maxBytes := s.blobs.MaxBytes()
	if in.MaxBytes > 0 && in.MaxBytes < maxBytes {
		maxBytes = in.MaxBytes
	}

	scope := in.Scope
	if scope.Kind == "" {
		scope.Kind = domain.ScopeUncategorized
	}

	recordID := strings.TrimSpace(in.RecordID)
	if recordID != "" {
		if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
			return nil, err
		}
		_, caseScope, err := requireCaseVisible(ctx, s.q, actor, recordID)
		if err != nil {
			return nil, err
		}
		scope = caseScope
		if in.BaseRevisionID != "" {
			curRev, err := s.q.GetCaseCurrentRevisionID(ctx, recordID)
			if err != nil {
				return nil, err
			}
			if in.BaseRevisionID != curRev {
				return nil, domain.ConflictError("revision_conflict", "record revision has changed; refresh before preparing upload", map[string]any{
					"current_revision_id": curRev,
				})
			}
		}
		if in.DerivedFromID != "" {
			cnt, err := s.q.CountAttachmentInCase(ctx, sqlc.CountAttachmentInCaseParams{
				ID:     in.DerivedFromID,
				CaseID: recordID,
			})
			if err != nil {
				return nil, err
			}
			if cnt == 0 {
				return nil, domain.ValidationError("invalid_derived_from", "derived_from_id does not belong to this record", nil)
			}
		}
	} else {
		if err := s.AuthorizeCapture(ctx, actor, scope); err != nil {
			return nil, err
		}
	}

	rawTok, err := randomToken(EvidenceUploadTokenPrefix, 32)
	if err != nil {
		return nil, fmt.Errorf("generate upload token: %w", err)
	}
	nowTime := s.now()
	now := nowTime.Format(time.RFC3339Nano)
	exp := nowTime.Add(s.cfg.UploadTTL).Format(time.RFC3339Nano)
	artifactID := id.New()

	var groupArg sql.NullString
	if scope.Kind == domain.ScopeGroup && scope.GroupID != "" {
		groupArg = nullStr(scope.GroupID)
	}
	actorKind := string(actor.Kind)
	if actorKind == "" {
		actorKind = string(domain.ActorAgent)
	}
	params := sqlc.InsertEvidenceUploadParams{
		ID:                 artifactID,
		OwnerAccountID:     actor.AccountID,
		CreatedByActorKind: actorKind,
		CaseID:             nullStr(recordID),
		BaseRevisionID:     strings.TrimSpace(in.BaseRevisionID),
		ScopeKind:          string(scope.Kind),
		GroupID:            groupArg,
		Role:               string(role),
		DerivedFromID:      nullStr(strings.TrimSpace(in.DerivedFromID)),
		Filename:           filename,
		DeclaredMime:       strings.TrimSpace(in.DeclaredMime),
		MaxBytes:           maxBytes,
		ExpectedSha256:     expectedSHA,
		TokenHash:          hashSecret(rawTok),
		State:              "pending",
		ExpiresAt:          exp,
		CreatedAt:          now,
	}
	if err := s.q.InsertEvidenceUpload(ctx, params); err != nil {
		return nil, fmt.Errorf("insert evidence upload: %w", err)
	}
	row, err := s.q.GetEvidenceUploadByID(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	return s.toEvidenceUploadDomain(row, rawTok), nil
}

// GetEvidenceUpload returns the current status of an upload artifact without exposing its upload token.
func (s *Records) GetEvidenceUpload(ctx context.Context, actor *domain.Actor, artifactID string) (*domain.EvidenceUpload, error) {
	if actor == nil {
		return nil, domain.UnauthorizedError("authentication required")
	}
	if actor.Kind == domain.ActorAgent && !actor.HasScope(domain.ScopeCasesCapture) && !actor.HasScope(domain.ScopeCasesRead) {
		return nil, domain.ForbiddenError("requires cases:capture or cases:read scope")
	}
	row, err := s.q.GetEvidenceUploadByID(ctx, strings.TrimSpace(artifactID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("upload artifact not found")
	}
	if err != nil {
		return nil, err
	}
	if row.OwnerAccountID != actor.AccountID {
		return nil, domain.NotFoundError("upload artifact not found")
	}
	if row.CaseID.Valid && row.CaseID.String != "" {
		if _, _, err := requireCaseVisible(ctx, s.q, actor, row.CaseID.String); err != nil {
			return nil, err
		}
	}
	return s.toEvidenceUploadDomain(row, ""), nil
}

type maxSizeReader struct {
	r   io.Reader
	rem int64
}

func (m *maxSizeReader) Read(p []byte) (int, error) {
	if int64(len(p)) > m.rem+1 {
		p = p[:m.rem+1]
	}
	n, err := m.r.Read(p)
	m.rem -= int64(n)
	if m.rem < 0 {
		return n, storage.ErrTooLarge
	}
	return n, err
}

// CompleteEvidenceUpload stores the uploaded bytes and, when the artifact is bound to an
// existing record, attaches the evidence atomically without requiring a follow-up MCP call.
func (s *Records) CompleteEvidenceUpload(ctx context.Context, in CompleteEvidenceUploadInput) (*domain.EvidenceUpload, error) {
	artifactID := strings.TrimSpace(in.ArtifactID)
	if artifactID == "" {
		return nil, domain.NotFoundError("upload artifact not found")
	}
	row, err := s.q.GetEvidenceUploadByID(ctx, artifactID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("upload artifact not found")
	}
	if err != nil {
		return nil, err
	}

	// Authenticate via either exact presigned upload token or owner actor with cases:capture.
	sig := strings.TrimSpace(in.Signature)
	authorized := false
	if sig != "" {
		sigHash := hashSecret(sig)
		if subtle.ConstantTimeCompare([]byte(sigHash), []byte(row.TokenHash)) == 1 {
			authorized = true
		} else {
			return nil, domain.UnauthorizedError("invalid upload signature")
		}
	} else if in.Actor != nil {
		if err := requireScope(in.Actor, domain.ScopeCasesCapture); err != nil {
			return nil, err
		}
		if in.Actor.AccountID != row.OwnerAccountID {
			return nil, domain.ForbiddenError("not authorized for this upload artifact")
		}
		if row.CaseID.Valid && row.CaseID.String != "" {
			if _, _, err := requireCaseVisible(ctx, s.q, in.Actor, row.CaseID.String); err != nil {
				return nil, err
			}
		}
		authorized = true
	}
	if !authorized {
		return nil, domain.UnauthorizedError("upload signature or authentication required")
	}

	if in.Reader == nil {
		return nil, domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
	}

	headerSHA, err := normalizeExpectedSHA256(in.ExpectedSHA256)
	if err != nil {
		return nil, err
	}
	expectedSHA := row.ExpectedSha256
	if headerSHA != "" {
		if expectedSHA != "" && expectedSHA != headerSHA {
			return nil, domain.ValidationError("checksum_mismatch", "X-Content-SHA256 does not match prepared expected_sha256", nil)
		}
		expectedSHA = headerSHA
	}

	// Check expiry only for pending uploads; completed uploads allow idempotent same-bytes retry.
	if row.State == "pending" {
		if exp, pErr := time.Parse(time.RFC3339Nano, row.ExpiresAt); pErr == nil && s.now().After(exp) {
			return nil, domain.ValidationError("upload_expired", "upload URL has expired; request a new upload URL", nil)
		}
	}

	filename := nonEmptyStr(in.Filename, row.Filename)
	mimeType := nonEmptyStr(in.DeclaredMime, row.DeclaredMime)
	sb, err := s.blobs.Save(storage.Role(row.Role), filename, mimeType, &maxSizeReader{r: in.Reader, rem: row.MaxBytes})
	if err != nil {
		if errors.Is(err, storage.ErrTooLarge) {
			return nil, domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", row.MaxBytes), nil)
		}
		return nil, classifyBlobSaveError(err)
	}
	if sb.SizeBytes == 0 {
		return nil, domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
	}
	if expectedSHA != "" && sb.SHA256 != expectedSHA {
		return nil, domain.ValidationError("checksum_mismatch", fmt.Sprintf("uploaded SHA-256 %s does not match expected %s", sb.SHA256, expectedSHA), nil)
	}

	var result *domain.EvidenceUpload
	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		cur, err := q.GetEvidenceUploadByID(ctx, artifactID)
		if err != nil {
			return err
		}
		if cur.State == "uploaded" || cur.State == "attached" {
			if cur.Sha256 == sb.SHA256 {
				result = s.toEvidenceUploadDomain(cur, "")
				return nil
			}
			return domain.ConflictError("upload_already_completed", "upload already completed with different content", nil)
		}
		if exp, pErr := time.Parse(time.RFC3339Nano, cur.ExpiresAt); pErr == nil && s.now().After(exp) {
			return domain.ValidationError("upload_expired", "upload URL has expired; request a new upload URL", nil)
		}

		now := s.now().Format(time.RFC3339Nano)
		if cur.CaseID.Valid && cur.CaseID.String != "" {
			caseID := cur.CaseID.String
			currentRev, err := q.GetCaseCurrentRevisionID(ctx, caseID)
			if err != nil {
				return err
			}
			if cur.BaseRevisionID != "" && cur.BaseRevisionID != currentRev {
				return domain.ConflictError("revision_conflict", "record revision has changed; refresh before uploading", map[string]any{
					"current_revision_id": currentRev,
				})
			}
			if cur.DerivedFromID.Valid && cur.DerivedFromID.String != "" {
				cnt, err := q.CountAttachmentInCase(ctx, sqlc.CountAttachmentInCaseParams{
					ID:     cur.DerivedFromID.String,
					CaseID: caseID,
				})
				if err != nil {
					return err
				}
				if cnt == 0 {
					return domain.ValidationError("invalid_derived_from", "derived_from_id does not belong to this record", nil)
				}
			}
			attID := id.New()
			src := nonEmptyStr(in.Source, "upload_url")
			if err := q.InsertAttachment(ctx, sqlc.InsertAttachmentParams{
				ID:                     attID,
				CaseID:                 caseID,
				Role:                   cur.Role,
				DerivedFromID:          cur.DerivedFromID,
				EvidenceGroupID:        attID,
				SupersedesAttachmentID: sql.NullString{},
				IsPreferred:            1,
				TransformJson:          "",
				DisplayName:            sb.DisplayName,
				MimeType:               sb.MimeType,
				SizeBytes:              sb.SizeBytes,
				Sha256:                 sb.SHA256,
				Source:                 src,
				UploadedByActorID:      cur.OwnerAccountID,
				CreatedAt:              now,
			}); err != nil {
				return fmt.Errorf("insert attachment from upload: %w", err)
			}
			if err := q.UpdateCaseUpdatedAt(ctx, sqlc.UpdateCaseUpdatedAtParams{
				UpdatedAt: now,
				ID:        caseID,
			}); err != nil {
				return err
			}
			evActor := in.Actor
			if evActor == nil {
				evActor = &domain.Actor{
					Kind:      domain.ActorKind(cur.CreatedByActorKind),
					AccountID: cur.OwnerAccountID,
				}
			}
			if err := s.appendEventTx(ctx, q, caseID, currentRev, "", evActor, "attachment_added", "", map[string]any{
				"attachment_id": attID,
				"artifact_id":   artifactID,
				"role":          cur.Role,
				"name":          sb.DisplayName,
				"sha256":        sb.SHA256,
			}, now); err != nil {
				return err
			}
			if err := q.MarkEvidenceUploadAttached(ctx, sqlc.MarkEvidenceUploadAttachedParams{
				CaseID:       nullStr(caseID),
				AttachmentID: nullStr(attID),
				Sha256:       sb.SHA256,
				MimeType:     sb.MimeType,
				SizeBytes:    sb.SizeBytes,
				UploadedAt:   nullStr(now),
				AttachedAt:   nullStr(now),
				ID:           artifactID,
			}); err != nil {
				return fmt.Errorf("mark evidence upload attached: %w", err)
			}
		} else {
			if err := q.MarkEvidenceUploadUploaded(ctx, sqlc.MarkEvidenceUploadUploadedParams{
				Sha256:     sb.SHA256,
				MimeType:   sb.MimeType,
				SizeBytes:  sb.SizeBytes,
				UploadedAt: nullStr(now),
				ID:         artifactID,
			}); err != nil {
				return fmt.Errorf("mark evidence upload uploaded: %w", err)
			}
		}

		updated, err := q.GetEvidenceUploadByID(ctx, artifactID)
		if err != nil {
			return err
		}
		result = s.toEvidenceUploadDomain(updated, "")
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

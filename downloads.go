package records

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/storage"
)

const EvidenceDownloadTokenPrefix = "rec_dl_"

func (s *Records) evidenceDownloadURL(downloadID, rawSig string) string {
	rel := "/api/v1/downloads/" + url.PathEscape(downloadID) + "?sig=" + url.QueryEscape(rawSig)
	if base := s.PublicURL(); base != "" {
		return base + rel
	}
	return rel
}

// PrepareEvidenceDownload issues a short-lived, read-only signed HTTP download URL
// bound to a single authorized attachment without exposing bearer credentials.
func (s *Records) PrepareEvidenceDownload(ctx context.Context, actor *domain.Actor, caseID, attachmentID string) (*domain.EvidenceDownload, error) {
	if actor == nil {
		return nil, domain.UnauthorizedError("authentication required")
	}
	canReadOrig := actor.HasScope(domain.ScopeAttachmentsRead)
	canReadPrev := actor.HasScope(domain.ScopeAttachmentsPreviews)
	if !canReadOrig && !canReadPrev {
		return nil, domain.ForbiddenError("missing attachments:read or attachments:preview_only scope")
	}
	caseID = strings.TrimSpace(caseID)
	attachmentID = strings.TrimSpace(attachmentID)
	if caseID == "" || attachmentID == "" {
		return nil, domain.ValidationError("missing_attachment_ref", "record_id and attachment_id are required", nil)
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return nil, err
	}
	row, err := s.q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
		ID:     attachmentID,
		CaseID: caseID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("attachment not found")
	}
	if err != nil {
		return nil, err
	}
	if row.Role == string(storage.RoleOriginal) && !canReadOrig {
		return nil, domain.ForbiddenError("token is restricted to preview attachments only")
	}

	rawTok, err := randomToken(EvidenceDownloadTokenPrefix, 32)
	if err != nil {
		return nil, fmt.Errorf("generate download token: %w", err)
	}
	nowTime := s.now()
	now := nowTime.Format(time.RFC3339Nano)
	exp := nowTime.Add(s.cfg.UploadTTL).Format(time.RFC3339Nano)
	downloadID := id.New()
	actorKind := string(actor.Kind)
	if actorKind == "" {
		actorKind = string(domain.ActorAgent)
	}

	if err := s.q.InsertEvidenceDownload(ctx, sqlc.InsertEvidenceDownloadParams{
		ID:                 downloadID,
		OwnerAccountID:     actor.AccountID,
		CreatedByActorKind: actorKind,
		CreatedByTokenID:   actor.TokenID,
		CaseID:             caseID,
		AttachmentID:       attachmentID,
		TokenHash:          hashSecret(rawTok),
		ExpiresAt:          exp,
		CreatedAt:          now,
	}); err != nil {
		return nil, fmt.Errorf("insert evidence download: %w", err)
	}
	// Best-effort cleanup of expired download tokens.
	_ = s.q.DeleteExpiredEvidenceDownloads(ctx, now)

	return &domain.EvidenceDownload{
		DownloadID:   downloadID,
		RecordID:     caseID,
		AttachmentID: attachmentID,
		Role:         row.Role,
		Filename:     row.DisplayName,
		MimeType:     row.MimeType,
		SizeBytes:    row.SizeBytes,
		SHA256:       row.Sha256,
		DownloadURL:  s.evidenceDownloadURL(downloadID, rawTok),
		ExpiresAt:    exp,
		CreatedAt:    now,
	}, nil
}

// OpenEvidenceDownload verifies a short-lived signed download token and returns the
// verbatim attachment bytes without requiring a Bearer token header.
func (s *Records) OpenEvidenceDownload(ctx context.Context, downloadID, sig string) (*domain.Attachment, *os.File, error) {
	downloadID = strings.TrimSpace(downloadID)
	sig = strings.TrimSpace(sig)
	if downloadID == "" || sig == "" {
		return nil, nil, domain.UnauthorizedError("download signature required")
	}
	row, err := s.q.GetEvidenceDownloadByID(ctx, downloadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.NotFoundError("download link not found")
	}
	if err != nil {
		return nil, nil, err
	}
	sigHash := hashSecret(sig)
	if subtle.ConstantTimeCompare([]byte(sigHash), []byte(row.TokenHash)) != 1 {
		return nil, nil, domain.UnauthorizedError("invalid download signature")
	}
	if exp, pErr := time.Parse(time.RFC3339Nano, row.ExpiresAt); pErr == nil && s.now().After(exp) {
		return nil, nil, domain.UnauthorizedError("download link has expired")
	}
	if row.RevokedAt.Valid && row.RevokedAt.String != "" {
		return nil, nil, domain.UnauthorizedError("download link has been revoked")
	}

	// Verify issuing agent token / OAuth grant (and client) has not been revoked.
	if row.CreatedByActorKind == string(domain.ActorAgent) && row.CreatedByTokenID != "" {
		if strings.HasPrefix(row.CreatedByTokenID, "oauth:") {
			grantID := strings.TrimPrefix(row.CreatedByTokenID, "oauth:")
			gRow, gErr := s.q.GetOAuthGrantByID(ctx, grantID)
			if gErr != nil || (gRow.RevokedAt.Valid && gRow.RevokedAt.String != "") || (gRow.ClientRevokedAt.Valid && gRow.ClientRevokedAt.String != "") {
				return nil, nil, domain.UnauthorizedError("issuing OAuth grant has been revoked")
			}
		} else {
			tRow, tErr := s.q.GetAgentTokenByIDForAccount(ctx, sqlc.GetAgentTokenByIDForAccountParams{
				ID:        row.CreatedByTokenID,
				AccountID: row.OwnerAccountID,
			})
			if tErr != nil || (tRow.RevokedAt.Valid && tRow.RevokedAt.String != "") {
				return nil, nil, domain.UnauthorizedError("issuing agent token has been revoked")
			}
		}
	}

	// Re-check case ownership/membership and record policy in case access changed after link issuance.
	caseRow, err := s.q.GetCaseByID(ctx, row.CaseID)
	if err != nil {
		return nil, nil, domain.NotFoundError("record not found")
	}
	if caseRow.ScopeKind == string(domain.ScopeUncategorized) {
		if caseRow.OwnerAccountID != row.OwnerAccountID {
			return nil, nil, domain.ForbiddenError("not authorized for this record")
		}
	} else {
		if _, mErr := s.q.CheckGroupMembership(ctx, sqlc.CheckGroupMembershipParams{
			GroupID:   caseRow.GroupID.String,
			AccountID: nullStr(row.OwnerAccountID),
		}); mErr != nil {
			return nil, nil, domain.ForbiddenError("not authorized for this group record")
		}
	}
	if row.CreatedByActorKind == string(domain.ActorAgent) {
		if caseRow.ProcessingMode == string(domain.ModeHumanOnly) {
			return nil, nil, domain.ForbiddenError("record is marked human_only")
		}
		if caseRow.ProcessingMode == string(domain.ModeHumanFirst) && caseRow.AiReleased == 0 {
			return nil, nil, domain.ForbiddenError("record is human_first and has not been released to AI")
		}
	}

	attRow, err := s.q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
		ID:     row.AttachmentID,
		CaseID: row.CaseID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.NotFoundError("attachment not found")
	}
	if err != nil {
		return nil, nil, err
	}
	att := domain.Attachment{
		ID:                attRow.ID,
		CaseID:            attRow.CaseID,
		Role:              attRow.Role,
		DerivedFromID:     attRow.DerivedFromID.String,
		Name:              attRow.DisplayName,
		MimeType:          attRow.MimeType,
		SizeBytes:         attRow.SizeBytes,
		SHA256:            attRow.Sha256,
		Source:            attRow.Source,
		UploadedByActorID: attRow.UploadedByActorID,
		CreatedAt:         attRow.CreatedAt,
	}
	f, err := s.blobs.Open(storage.Role(att.Role), att.SHA256)
	if err != nil {
		return nil, nil, fmt.Errorf("open blob: %w", err)
	}
	return &att, f, nil
}

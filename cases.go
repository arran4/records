package records

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/search"
	"github.com/arran4/records/internal/storage"
)

type CaptureFileInput struct {
	Filename     string
	DeclaredMime string
	Reader       io.Reader
	Role         storage.Role
	DerivedFrom  string
	Source       string
}

type CaptureCaseInput struct {
	Scope          domain.Scope          `json:"scope"`
	ProcessingMode domain.ProcessingMode `json:"processing_mode"`
	CaptureNote    string                `json:"capture_note,omitempty"`
	Facts          *domain.RecordFacts   `json:"facts,omitempty"`
	Files          []CaptureFileInput    `json:"-"`
	ArtifactIDs    []string              `json:"artifact_ids,omitempty"`
	SeparateCases  bool                  `json:"separate_cases,omitempty"`
	Model          string                `json:"model,omitempty"`
	RawExtraction  map[string]any        `json:"raw_extraction,omitempty"`
	Questions      []string              `json:"questions,omitempty"`
	Comment        string                `json:"comment,omitempty"`
}

func (s *Records) CaptureCases(ctx context.Context, actor *domain.Actor, in CaptureCaseInput) ([]domain.Case, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	in.Scope.GroupID = strings.TrimSpace(in.Scope.GroupID)
	if in.Scope.GroupID != "" && in.Scope.Kind == "" {
		return nil, domain.ValidationError("ambiguous_scope", "group_id was supplied without scope_kind='group'; specify scope_kind='group' or omit group_id for a private uncategorized record", nil)
	}
	if in.Scope.Kind == domain.ScopeUncategorized && in.Scope.GroupID != "" {
		return nil, domain.ValidationError("conflicting_scope", "cannot specify group_id when scope_kind is 'uncategorized'", nil)
	}
	if in.Scope.Kind == domain.ScopeGroup && in.Scope.GroupID == "" {
		return nil, domain.ValidationError("missing_group_id", "group_id is required when scope_kind is 'group'", nil)
	}
	if in.Scope.Kind == "" {
		in.Scope.Kind = domain.ScopeUncategorized
	}
	if err := requireScopeAccess(ctx, s.q, actor, in.Scope); err != nil {
		return nil, err
	}
	if in.ProcessingMode == "" {
		in.ProcessingMode = domain.ModeNormal
	}
	switch in.ProcessingMode {
	case domain.ModeNormal, domain.ModeHumanFirst, domain.ModeHumanOnly:
	default:
		return nil, domain.ValidationError("invalid_processing_mode", fmt.Sprintf("invalid processing_mode %q", in.ProcessingMode), nil)
	}

	// Preflight file roles, staged artifact IDs, and facts validation BEFORE persisting any blob files.
	for _, f := range in.Files {
		role := nonEmptyRole(f.Role)
		if role != storage.RoleOriginal && role != storage.RolePreview {
			return nil, domain.ValidationError("invalid_role", "attachment role must be original or preview", nil)
		}
	}
	stagedMetas := make([]storedFileMeta, 0, len(in.ArtifactIDs))
	seenArtifacts := make(map[string]bool, len(in.ArtifactIDs))
	for _, rawID := range in.ArtifactIDs {
		artID := strings.TrimSpace(rawID)
		if artID == "" {
			continue
		}
		if seenArtifacts[artID] {
			return nil, domain.ValidationError("duplicate_artifact_id", fmt.Sprintf("duplicate artifact_id %q", artID), nil)
		}
		seenArtifacts[artID] = true
		uRow, err := s.q.GetEvidenceUploadByID(ctx, artID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ValidationError("artifact_not_found", fmt.Sprintf("upload artifact %q not found", artID), nil)
		}
		if err != nil {
			return nil, err
		}
		if uRow.OwnerAccountID != actor.AccountID {
			return nil, domain.ValidationError("artifact_not_found", fmt.Sprintf("upload artifact %q not found", artID), nil)
		}
		if uRow.CaseID.Valid && uRow.CaseID.String != "" {
			return nil, domain.ValidationError("artifact_already_attached", fmt.Sprintf("upload artifact %q is already bound to another record", artID), nil)
		}
		switch uRow.State {
		case "uploaded":
		case "pending":
			if exp, pErr := time.Parse(time.RFC3339Nano, uRow.ExpiresAt); pErr == nil && s.now().After(exp) {
				return nil, domain.ValidationError("upload_expired", fmt.Sprintf("upload artifact %q expired before upload completed", artID), nil)
			}
			return nil, domain.ValidationError("artifact_not_uploaded", fmt.Sprintf("upload artifact %q has not received file bytes yet", artID), nil)
		case "attached":
			return nil, domain.ValidationError("artifact_already_attached", fmt.Sprintf("upload artifact %q is already attached to a record", artID), nil)
		default:
			return nil, domain.ValidationError("invalid_artifact_state", fmt.Sprintf("upload artifact %q has invalid state %q", artID, uRow.State), nil)
		}
		if uRow.SizeBytes <= 0 || uRow.Sha256 == "" {
			return nil, domain.ValidationError("empty_file_payload", fmt.Sprintf("upload artifact %q has no stored bytes", artID), nil)
		}
		stagedMetas = append(stagedMetas, storedFileMeta{
			blob: &storage.StoredBlob{
				SHA256:      uRow.Sha256,
				SizeBytes:   uRow.SizeBytes,
				MimeType:    uRow.MimeType,
				DisplayName: uRow.Filename,
			},
			role:        storage.Role(uRow.Role),
			derivedFrom: uRow.DerivedFromID.String,
			source:      "upload_url",
			artifactID:  uRow.ID,
		})
	}
	if in.Facts != nil {
		raw, err := json.Marshal(in.Facts)
		if err != nil {
			return nil, fmt.Errorf("marshal facts for preflight: %w", err)
		}
		var factsCopy domain.RecordFacts
		if err := json.Unmarshal(raw, &factsCopy); err != nil {
			return nil, fmt.Errorf("unmarshal facts for preflight: %w", err)
		}
		validation := ValidateAndNormalizeFacts(&factsCopy, in.Scope)
		if len(validation.BlockingErrors) > 0 {
			return nil, domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}
	}

	// Store uploaded blobs first outside the DB transaction so we don't hold SQLite lock during IO,
	// and validate size/MIME before committing metadata. Unreferenced immutable blobs are intentionally
	// retained on failure rather than immediately deleted, because concurrent requests may deduplicate
	// onto the same content-addressed path before committing their attachment rows.
	storedFiles := make([]*storage.StoredBlob, 0, len(in.Files))
	for _, f := range in.Files {
		role := nonEmptyRole(f.Role)
		sb, err := s.blobs.Save(role, f.Filename, f.DeclaredMime, f.Reader)
		if err != nil {
			return nil, classifyBlobSaveError(err)
		}
		storedFiles = append(storedFiles, sb)
	}

	metas := make([]storedFileMeta, 0, len(storedFiles)+len(stagedMetas))
	for i, sb := range storedFiles {
		metas = append(metas, storedFileMeta{
			blob:        sb,
			role:        nonEmptyRole(in.Files[i].Role),
			derivedFrom: in.Files[i].DerivedFrom,
			source:      nonEmptyStr(in.Files[i].Source, "capture"),
		})
	}
	metas = append(metas, stagedMetas...)

	if in.SeparateCases && len(metas) > 1 {
		out := make([]domain.Case, 0, len(metas))
		for _, m := range metas {
			c, err := s.createSingleCase(ctx, actor, in, []storedFileMeta{m})
			if err != nil {
				return nil, err
			}
			out = append(out, *c)
		}
		return out, nil
	}
	c, err := s.createSingleCase(ctx, actor, in, metas)
	if err != nil {
		return nil, err
	}
	return []domain.Case{*c}, nil
}

type storedFileMeta struct {
	blob        *storage.StoredBlob
	role        storage.Role
	derivedFrom string
	source      string
	artifactID  string
}

func nonEmptyRole(r storage.Role) storage.Role {
	if r == "" {
		return storage.RoleOriginal
	}
	return r
}

func nonEmptyStr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

func (s *Records) createSingleCase(ctx context.Context, actor *domain.Actor, in CaptureCaseInput, files []storedFileMeta) (*domain.Case, error) {
	var created *domain.Case
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		now := nowUTC()
		caseID := id.New()
		revID := id.New()

		facts := domain.RecordFacts{
			DocumentKind:  domain.KindDocument,
			Currency:      "AUD",
			PaymentStatus: domain.PaymentUnknown,
		}
		if in.Facts != nil {
			facts = *in.Facts
		}
		if err := s.canonicalizeFactsVendorTx(ctx, q, actor, in.Scope, &facts); err != nil {
			return err
		}
		validation := ValidateAndNormalizeFacts(&facts, in.Scope)
		if len(validation.BlockingErrors) > 0 {
			return domain.ValidationError("invalid_facts", strings.Join(validation.BlockingErrors, "; "), map[string]any{
				"blocking_errors": validation.BlockingErrors,
			})
		}

		hasExtraction := in.Facts != nil
		approvalState := domain.StateDraft
		revKind := "capture"
		var inTriage, inReview, inAI, aiReleased, hasPending int64 = 1, 0, 0, 0, 0

		if hasExtraction {
			approvalState = domain.StatePendingReview
			if actor.Kind == domain.ActorAgent {
				revKind = "ai_proposal"
			} else {
				revKind = "human_edit"
			}
			inTriage = 0
			inReview = 1
			hasPending = 1
		} else if in.ProcessingMode == domain.ModeNormal {
			inAI = 1
			aiReleased = 1
		}

		var groupArg sql.NullString
		if in.Scope.Kind == domain.ScopeGroup {
			groupArg = nullStr(in.Scope.GroupID)
		}
		var splitInt int64
		if facts.SplitEnabled {
			splitInt = 1
		}

		if err := q.InsertCase(ctx, sqlc.InsertCaseParams{
			ID:                 caseID,
			OwnerAccountID:     actor.AccountID,
			ScopeKind:          string(in.Scope.Kind),
			GroupID:            groupArg,
			ProcessingMode:     string(in.ProcessingMode),
			ApprovalState:      string(approvalState),
			HasPendingProposal: hasPending,
			InHumanTriage:      inTriage,
			InHumanReview:      inReview,
			InAiProcessing:     inAI,
			InNeedsInfo:        0,
			AiReleased:         aiReleased,
			CurrentRevisionID:  revID,
			CaptureNote:        strings.TrimSpace(in.CaptureNote),
			OriginInstanceID:   s.instanceID,
			DocumentKind:       string(facts.DocumentKind),
			VendorID:           nullStr(facts.VendorID),
			VendorName:         facts.VendorName,
			VendorLocationID:   nullStr(facts.VendorLocationID),
			VendorLocationName: facts.VendorLocationName,
			RecordDate:         facts.RecordDate,
			Currency:           facts.Currency,
			TotalMinor:         nullInt64Ptr(facts.TotalMinor),
			Reference:          facts.Reference,
			LabelsJson:         encodeJSON(facts.Labels),
			SplitEnabled:       splitInt,
			CreatedAt:          now,
			UpdatedAt:          now,
		}); err != nil {
			return fmt.Errorf("insert case: %w", err)
		}

		attIDs := make([]string, 0, len(files))
		for _, f := range files {
			attID := id.New()
			attIDs = append(attIDs, attID)
			if f.artifactID != "" {
				curUpload, err := q.GetEvidenceUploadByID(ctx, f.artifactID)
				if err != nil {
					return err
				}
				if curUpload.OwnerAccountID != actor.AccountID || curUpload.State != "uploaded" || (curUpload.CaseID.Valid && curUpload.CaseID.String != "") {
					return domain.ConflictError("artifact_already_attached", fmt.Sprintf("upload artifact %q is no longer available to attach", f.artifactID), nil)
				}
			}
			if err := q.InsertAttachment(ctx, sqlc.InsertAttachmentParams{
				ID:                     attID,
				CaseID:                 caseID,
				Role:                   string(f.role),
				DerivedFromID:          nullStr(f.derivedFrom),
				EvidenceGroupID:        attID,
				SupersedesAttachmentID: sql.NullString{},
				IsPreferred:            1,
				TransformJson:          "",
				DisplayName:            f.blob.DisplayName,
				MimeType:               f.blob.MimeType,
				SizeBytes:              f.blob.SizeBytes,
				Sha256:                 f.blob.SHA256,
				Source:                 f.source,
				UploadedByActorID:      actor.AccountID,
				CreatedAt:              now,
			}); err != nil {
				return fmt.Errorf("insert attachment: %w", err)
			}
			if f.artifactID != "" {
				if err := q.MarkEvidenceUploadAttached(ctx, sqlc.MarkEvidenceUploadAttachedParams{
					CaseID:       nullStr(caseID),
					AttachmentID: nullStr(attID),
					Sha256:       f.blob.SHA256,
					MimeType:     f.blob.MimeType,
					SizeBytes:    f.blob.SizeBytes,
					UploadedAt:   nullStr(now),
					AttachedAt:   nullStr(now),
					ID:           f.artifactID,
				}); err != nil {
					return fmt.Errorf("mark staged artifact attached: %w", err)
				}
			}
		}

		if len(facts.ProposedContacts) > 0 {
			if err := s.syncProvisionalContactsTx(ctx, q, actor.AccountID, caseID, &facts, now); err != nil {
				return err
			}
		}
		if facts.VendorID != "" {
			if err := s.syncProvisionalMerchantSourcesTx(ctx, q, caseID, &facts, now); err != nil {
				return err
			}
		}
		rawJSON := "{}"
		if in.RawExtraction != nil {
			rawJSON = encodeJSON(in.RawExtraction)
		}
		if err := q.InsertRevision(ctx, sqlc.InsertRevisionParams{
			ID:                      revID,
			CaseID:                  caseID,
			RevisionNumber:          1,
			Kind:                    revKind,
			ActorID:                 actor.AccountID,
			ActorKind:               string(actor.Kind),
			OriginInstanceID:        s.instanceID,
			FactsJson:               encodeJSON(facts),
			RawExtractionJson:       nullStr(rawJSON),
			Model:                   in.Model,
			SourceAttachmentIdsJson: encodeJSON(attIDs),
			QuestionsJson:           encodeJSON(in.Questions),
			ValidationJson:          encodeJSON(validation),
			CreatedAt:               now,
		}); err != nil {
			return fmt.Errorf("insert initial revision: %w", err)
		}

		if inAI == 1 {
			if err := q.InsertAITask(ctx, sqlc.InsertAITaskParams{
				ID:                 id.New(),
				CaseID:             caseID,
				Kind:               "triage",
				State:              "queued",
				BaseRevisionID:     revID,
				Reason:             "Initial capture",
				RequestedByActorID: actor.AccountID,
				CreatedAt:          now,
				UpdatedAt:          now,
			}); err != nil {
				return fmt.Errorf("insert ai triage task: %w", err)
			}
		}

		evComment := strings.TrimSpace(in.Comment)
		if evComment == "" {
			evComment = strings.TrimSpace(in.CaptureNote)
		}
		if err := s.appendEventTx(ctx, q, caseID, revID, "", actor, "captured", evComment, map[string]any{
			"scope":           in.Scope,
			"processing_mode": in.ProcessingMode,
			"attachment_ids":  attIDs,
			"has_extraction":  hasExtraction,
		}, now); err != nil {
			return err
		}

		var err error
		created, err = s.loadCaseTx(ctx, q, actor, caseID)
		return err
	})
	if err == nil && created != nil {
		s.notifyCaseParticipants(ctx, actor, created.ID, created.OwnerAccountID, created.Scope, "captured", "New record captured")
	}
	return created, err
}

type AttachFileInput struct {
	CaseID                 string
	BaseRevisionID         string
	Role                   storage.Role
	DerivedFromID          string
	SupersedesAttachmentID string
	Transform              map[string]any
	Filename               string
	DeclaredMime           string
	Source                 string
	Reader                 io.Reader
}

func classifyBlobSaveError(err error) error {
	if errors.Is(err, storage.ErrTooLarge) || errors.Is(err, storage.ErrInvalidRole) {
		return domain.ValidationError("invalid_attachment", err.Error(), nil)
	}
	return fmt.Errorf("store attachment blob: %w", err)
}

func (s *Records) AttachFile(ctx context.Context, actor *domain.Actor, in AttachFileInput) (*domain.Attachment, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	if in.Role == "" {
		in.Role = storage.RoleOriginal
	}
	if in.Role != storage.RoleOriginal && in.Role != storage.RolePreview {
		return nil, domain.ValidationError("invalid_role", "attachment role must be original or preview", nil)
	}
	// Preflight authorization, optimistic revision, and derivation BEFORE any persistent blob write.
	if _, _, err := requireCaseVisible(ctx, s.q, actor, in.CaseID); err != nil {
		return nil, err
	}
	if in.BaseRevisionID != "" {
		currentRev, err := s.q.GetCaseCurrentRevisionID(ctx, in.CaseID)
		if err != nil {
			return nil, err
		}
		if in.BaseRevisionID != currentRev {
			return nil, domain.ConflictError("revision_conflict", "case revision has changed; refresh before attaching", map[string]any{
				"current_revision_id": currentRev,
			})
		}
	}
	if in.DerivedFromID != "" {
		cnt, err := s.q.CountAttachmentInCase(ctx, sqlc.CountAttachmentInCaseParams{
			ID:     in.DerivedFromID,
			CaseID: in.CaseID,
		})
		if err != nil {
			return nil, err
		}
		if cnt == 0 {
			return nil, domain.ValidationError("invalid_derived_from", "derived_from_id does not belong to this case", nil)
		}
	}

	supersedesID := strings.TrimSpace(in.SupersedesAttachmentID)
	if supersedesID != "" {
		if in.Role != storage.RoleOriginal {
			return nil, domain.ValidationError("retake_must_be_original", "retakes superseding an original must have role=original", nil)
		}
		state, sErr := s.loadCaseRevisionStateTx(ctx, s.q, in.CaseID)
		if sErr != nil {
			return nil, sErr
		}
		if state.ApprovalState == domain.StateArchived {
			return nil, domain.ConflictError("case_archived", "record is archived", nil)
		}
		targetRow, tErr := s.q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
			ID:     supersedesID,
			CaseID: in.CaseID,
		})
		if errors.Is(tErr, sql.ErrNoRows) {
			return nil, domain.ValidationError("invalid_supersedes", "supersedes_attachment_id does not belong to this record", nil)
		}
		if tErr != nil {
			return nil, tErr
		}
		if targetRow.Role != string(storage.RoleOriginal) {
			return nil, domain.ValidationError("invalid_supersedes", "supersedes_attachment_id must reference an original attachment", nil)
		}
	}

	sb, err := s.blobs.Save(in.Role, in.Filename, in.DeclaredMime, in.Reader)
	if err != nil {
		return nil, classifyBlobSaveError(err)
	}

	var att *domain.Attachment
	err = s.withTx(ctx, func(q *sqlc.Queries) error {
		if _, _, err := requireCaseVisible(ctx, q, actor, in.CaseID); err != nil {
			return err
		}
		currentRev, err := q.GetCaseCurrentRevisionID(ctx, in.CaseID)
		if err != nil {
			return err
		}
		if in.BaseRevisionID != "" && in.BaseRevisionID != currentRev {
			return domain.ConflictError("revision_conflict", "case revision has changed; refresh before attaching", map[string]any{
				"current_revision_id": currentRev,
			})
		}
		if in.DerivedFromID != "" {
			cnt, err := q.CountAttachmentInCase(ctx, sqlc.CountAttachmentInCaseParams{
				ID:     in.DerivedFromID,
				CaseID: in.CaseID,
			})
			if err != nil {
				return err
			}
			if cnt == 0 {
				return domain.ValidationError("invalid_derived_from", "derived_from_id does not belong to this case", nil)
			}
		}

		now := nowUTC()
		attID := id.New()
		src := nonEmptyStr(in.Source, "upload")
		evGroupID := attID
		evType := "attachment_added"
		if supersedesID != "" {
			targetRow, tErr := q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
				ID:     supersedesID,
				CaseID: in.CaseID,
			})
			if errors.Is(tErr, sql.ErrNoRows) {
				return domain.ValidationError("invalid_supersedes", "supersedes_attachment_id does not belong to this record", nil)
			}
			if tErr != nil {
				return tErr
			}
			if targetRow.Role != string(storage.RoleOriginal) {
				return domain.ValidationError("invalid_supersedes", "supersedes_attachment_id must reference an original attachment", nil)
			}
			evGroupID = targetRow.EvidenceGroupID
			if evGroupID == "" {
				evGroupID = targetRow.ID
				if err := q.SetAttachmentEvidenceGroup(ctx, sqlc.SetAttachmentEvidenceGroupParams{
					EvidenceGroupID: evGroupID,
					CaseID:          in.CaseID,
					ID:              targetRow.ID,
				}); err != nil {
					return err
				}
			}
			if err := q.ClearPreferredInEvidenceGroup(ctx, sqlc.ClearPreferredInEvidenceGroupParams{
				CaseID:          in.CaseID,
				EvidenceGroupID: evGroupID,
			}); err != nil {
				return err
			}
			evType = "attachment_retaken"
		}
		transformJSON := ""
		if len(in.Transform) > 0 {
			transformJSON = encodeJSON(in.Transform)
		}
		if err := q.InsertAttachment(ctx, sqlc.InsertAttachmentParams{
			ID:                     attID,
			CaseID:                 in.CaseID,
			Role:                   string(in.Role),
			DerivedFromID:          nullStr(in.DerivedFromID),
			EvidenceGroupID:        evGroupID,
			SupersedesAttachmentID: nullStr(supersedesID),
			IsPreferred:            1,
			TransformJson:          transformJSON,
			DisplayName:            sb.DisplayName,
			MimeType:               sb.MimeType,
			SizeBytes:              sb.SizeBytes,
			Sha256:                 sb.SHA256,
			Source:                 src,
			UploadedByActorID:      actor.AccountID,
			CreatedAt:              now,
		}); err != nil {
			return fmt.Errorf("insert attachment: %w", err)
		}
		if err := q.UpdateCaseUpdatedAt(ctx, sqlc.UpdateCaseUpdatedAtParams{
			UpdatedAt: now,
			ID:        in.CaseID,
		}); err != nil {
			return err
		}
		evPayload := map[string]any{
			"attachment_id":     attID,
			"evidence_group_id": evGroupID,
			"role":              in.Role,
			"name":              sb.DisplayName,
			"sha256":            sb.SHA256,
		}
		if supersedesID != "" {
			evPayload["supersedes_attachment_id"] = supersedesID
		}
		if err := s.appendEventTx(ctx, q, in.CaseID, currentRev, "", actor, evType, "", evPayload, now); err != nil {
			return err
		}
		built := attachmentFromRow(
			attID, in.CaseID, string(in.Role), in.DerivedFromID,
			evGroupID, supersedesID, 1, transformJSON,
			sb.DisplayName, sb.MimeType, sb.SizeBytes, sb.SHA256,
			src, actor.AccountID, now,
		)
		att = &built
		return nil
	})
	if err != nil {
		// Unreferenced immutable blobs are intentionally retained rather than immediately
		// deleted so concurrent deduplicating uploads cannot lose committed evidence.
		return nil, err
	}
	if vis, vErr := s.q.GetCaseVisibility(ctx, in.CaseID); vErr == nil {
		sc := domain.Scope{Kind: domain.ScopeKind(vis.ScopeKind)}
		if vis.GroupID.Valid {
			sc.GroupID = vis.GroupID.String
		}
		evKind := "evidence_added"
		msg := "Evidence attached to record"
		if in.SupersedesAttachmentID != "" {
			evKind = "evidence_retake"
			msg = "Replacement evidence photo uploaded"
		}
		s.notifyCaseParticipants(ctx, actor, in.CaseID, vis.OwnerAccountID, sc, evKind, msg)
	}
	return att, nil
}

func (s *Records) OpenAttachment(ctx context.Context, actor *domain.Actor, caseID, attachmentID string) (*domain.Attachment, *os.File, error) {
	if actor == nil {
		return nil, nil, domain.UnauthorizedError("authentication required")
	}
	canReadOrig := actor.HasScope(domain.ScopeAttachmentsRead)
	canReadPrev := actor.HasScope(domain.ScopeAttachmentsPreviews)
	if !canReadOrig && !canReadPrev {
		return nil, nil, domain.ForbiddenError("missing attachments:read or attachments:preview_only scope")
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return nil, nil, err
	}
	row, err := s.q.GetAttachmentByIDAndCase(ctx, sqlc.GetAttachmentByIDAndCaseParams{
		ID:     attachmentID,
		CaseID: caseID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.NotFoundError("attachment not found")
	}
	if err != nil {
		return nil, nil, err
	}
	att := attachmentFromRow(
		row.ID, row.CaseID, row.Role, row.DerivedFromID.String,
		row.EvidenceGroupID, row.SupersedesAttachmentID.String, row.IsPreferred, row.TransformJson,
		row.DisplayName, row.MimeType, row.SizeBytes, row.Sha256,
		row.Source, row.UploadedByActorID, row.CreatedAt,
	)

	if att.Role == string(storage.RoleOriginal) && !canReadOrig {
		return nil, nil, domain.ForbiddenError("token is restricted to preview attachments only")
	}

	f, err := s.blobs.Open(storage.Role(att.Role), att.SHA256)
	if err != nil {
		return nil, nil, fmt.Errorf("open blob: %w", err)
	}
	return &att, f, nil
}

type ListCasesFilter struct {
	View             string // all | uncategorized | group
	GroupID          string
	Queue            string // all_active | human_triage | human_review | ai_processing | needs_information | history
	ApprovalState    string
	DocumentKind     string
	Split            *bool
	HasWarranty      bool
	VendorID         string
	VendorLocationID string
	Label            string
	Labels           []string // exact normalized label filters (#79)
	LabelMatch       string   // any (default) | all
	Currency         string
	DateFrom         string
	DateTo           string
	Query            string
	FilterExpr       string // structured search expression (#87)
	SortBy           string // updated_at (default) | record_date | created_at | approved_at
	SortDir          string // desc (default) | asc
	Cursor           string
	Limit            int
	DismissedOnly    bool
	IncludeDismissed bool
}

func normalizeExactLabels(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		for _, part := range strings.Split(raw, ",") {
			l := strings.ToLower(strings.TrimSpace(part))
			if l != "" && !seen[l] {
				seen[l] = true
				out = append(out, l)
			}
		}
	}
	return out
}

func resolveCaseSort(sortBy, sortDir string) (col, expr, dir, key string, err error) {
	sb := strings.ToLower(strings.TrimSpace(sortBy))
	sd := strings.ToLower(strings.TrimSpace(sortDir))
	switch sb {
	case "", "updated_at":
		col, expr, key = "updated_at", "c.updated_at", "updated_at"
	case "record_date":
		col, expr, key = "record_date", "COALESCE(c.record_date, '')", "record_date"
	case "created_at":
		col, expr, key = "created_at", "c.created_at", "created_at"
	case "approved_at":
		col, expr, key = "approved_at", "COALESCE(apr.created_at, '')", "approved_at"
	default:
		return "", "", "", "", domain.ValidationError("invalid_sort_by", fmt.Sprintf("invalid sort_by %q (use updated_at, record_date, created_at, or approved_at)", sortBy), nil)
	}
	switch sd {
	case "", "desc":
		dir = "DESC"
	case "asc":
		dir = "ASC"
	default:
		return "", "", "", "", domain.ValidationError("invalid_sort_dir", fmt.Sprintf("invalid sort_dir %q (use asc or desc)", sortDir), nil)
	}
	return col, expr, dir, key, nil
}

func (s *Records) actorScopePredicate(ctx context.Context, actor *domain.Actor, view, groupID string) (string, []any, bool, error) {
	switch view {
	case "uncategorized":
		if !actor.CanAccessUncategorized() {
			return "", nil, true, nil
		}
		return `c.scope_kind = 'uncategorized' AND c.owner_account_id = ?`, []any{actor.AccountID}, false, nil
	case "group":
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return "", nil, false, err
		}
		return `c.scope_kind = 'group' AND c.group_id = ?`, []any{groupID}, false, nil
	case "all":
		var branches []string
		var branchArgs []any
		if actor.CanAccessUncategorized() {
			branches = append(branches, `(c.scope_kind = 'uncategorized' AND c.owner_account_id = ?)`)
			branchArgs = append(branchArgs, actor.AccountID)
		}
		if actor.Kind == domain.ActorHuman || !actor.HasGroupFilter {
			branches = append(branches, `(c.scope_kind = 'group' AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = ?
			))`)
			branchArgs = append(branchArgs, actor.AccountID)
		} else if len(actor.AllowedGroupIDs) > 0 {
			allowed := make([]string, 0, len(actor.AllowedGroupIDs))
			placeholders := make([]string, 0, len(actor.AllowedGroupIDs))
			for gid := range actor.AllowedGroupIDs {
				if gid == "" {
					continue
				}
				allowed = append(allowed, gid)
			}
			sort.Strings(allowed)
			for _, gid := range allowed {
				placeholders = append(placeholders, "?")
				branchArgs = append(branchArgs, gid)
			}
			if len(allowed) > 0 {
				branches = append(branches, fmt.Sprintf(`(c.scope_kind = 'group' AND c.group_id IN (%s) AND EXISTS (
					SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = ?
				))`, strings.Join(placeholders, ",")))
				branchArgs = append(branchArgs, actor.AccountID)
			}
		}
		if len(branches) == 0 {
			return "", nil, true, nil
		}
		where := `(` + strings.Join(branches, " OR ") + `)`
		if actor.Kind == domain.ActorAgent {
			where = `(` + where + `) AND ` + agentCaseEligibilitySQL
		}
		return where, branchArgs, false, nil
	default:
		return "", nil, false, domain.ValidationError("invalid_view", fmt.Sprintf("invalid view %q", view), nil)
	}
}

func (s *Records) ListCases(ctx context.Context, actor *domain.Actor, f ListCasesFilter) (*domain.CaseListResult, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if f.View == "" {
		f.View = "all"
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}

	scopeWhere, scopeArgs, emptyScope, err := s.actorScopePredicate(ctx, actor, f.View, f.GroupID)
	if err != nil {
		return nil, err
	}
	if emptyScope {
		return &domain.CaseListResult{Items: []domain.Case{}}, nil
	}
	if f.View != "all" && actor.Kind == domain.ActorAgent {
		scopeWhere = `(` + scopeWhere + `) AND ` + agentCaseEligibilitySQL
	}

	// Compute independent, non-mutually-exclusive queue counts for the active view.
	counts, err := s.computeQueueCounts(ctx, actor, f.View, f.GroupID)
	if err != nil {
		return nil, err
	}

	where := []string{scopeWhere}
	args := append([]any{}, scopeArgs...)

	if f.DismissedOnly {
		where = append(where, `c.dismissed_at IS NOT NULL`)
	} else if !f.IncludeDismissed {
		where = append(where, `c.dismissed_at IS NULL`)
	}

	switch f.Queue {
	case "", "all":
	case "all_active":
		where = append(where, `(c.approval_state IN ('draft', 'pending_review') OR c.has_pending_proposal = 1 OR c.in_human_triage = 1 OR c.in_human_review = 1 OR c.in_ai_processing = 1 OR c.in_needs_info = 1)`)
	case "human_triage":
		where = append(where, `c.in_human_triage = 1`)
	case "human_review":
		where = append(where, `c.in_human_review = 1`)
	case "ai_processing", "ai_queue":
		where = append(where, `c.in_ai_processing = 1`)
	case "needs_information":
		where = append(where, `c.in_needs_info = 1`)
	case "history":
		where = append(where, `c.approval_state IN ('approved', 'approved_with_discrepancy', 'archived')`)
	default:
		return nil, domain.ValidationError("invalid_queue", fmt.Sprintf("invalid queue filter %q", f.Queue), nil)
	}

	if f.ApprovalState != "" {
		if f.ApprovalState == "filed" {
			where = append(where, `c.approval_state IN ('approved', 'approved_with_discrepancy')`)
		} else {
			where = append(where, `c.approval_state = ?`)
			args = append(args, f.ApprovalState)
		}
	}
	if f.DocumentKind != "" {
		where = append(where, `c.document_kind = ?`)
		args = append(args, f.DocumentKind)
	}
	if f.Split != nil {
		if *f.Split {
			where = append(where, `c.split_enabled = 1`)
		} else {
			where = append(where, `c.split_enabled = 0`)
		}
	}
	if f.HasWarranty {
		where = append(where, `(LOWER(c.labels_json) LIKE '%warranty%' OR EXISTS (SELECT 1 FROM assets a WHERE a.case_id = c.id))`)
	}
	if f.VendorID != "" {
		where = append(where, `c.vendor_id = ?`)
		args = append(args, f.VendorID)
	}
	if f.VendorLocationID != "" {
		where = append(where, `c.vendor_location_id = ?`)
		args = append(args, f.VendorLocationID)
	}
	if f.Label != "" {
		pat := "%" + escapeLike(strings.ToLower(strings.TrimSpace(f.Label))) + "%"
		where = append(where, `LOWER(c.labels_json) LIKE ? ESCAPE '\'`)
		args = append(args, pat)
	}
	exactLabels := normalizeExactLabels(f.Labels)
	if len(exactLabels) > 0 {
		matchMode := strings.ToLower(strings.TrimSpace(f.LabelMatch))
		if matchMode == "" {
			matchMode = "any"
		}
		if matchMode != "any" && matchMode != "all" {
			return nil, domain.ValidationError("invalid_label_match", fmt.Sprintf("invalid label_match %q (use any or all)", f.LabelMatch), nil)
		}
		clauses := make([]string, 0, len(exactLabels))
		for _, lb := range exactLabels {
			clauses = append(clauses, `EXISTS (SELECT 1 FROM json_each(c.labels_json) je WHERE LOWER(TRIM(je.value)) = ?)`)
			args = append(args, lb)
		}
		joiner := " OR "
		if matchMode == "all" {
			joiner = " AND "
		}
		where = append(where, "("+strings.Join(clauses, joiner)+")")
	}
	if f.Currency != "" {
		where = append(where, `c.currency = ?`)
		args = append(args, strings.ToUpper(strings.TrimSpace(f.Currency)))
	}
	if f.DateFrom != "" {
		where = append(where, `c.record_date >= ?`)
		args = append(args, f.DateFrom)
	}
	if f.DateTo != "" {
		where = append(where, `c.record_date <= ?`)
		args = append(args, f.DateTo)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pat := "%" + escapeLike(strings.ToLower(q)) + "%"
		where = append(where, `(LOWER(c.vendor_name) LIKE ? ESCAPE '\' OR LOWER(c.vendor_location_name) LIKE ? ESCAPE '\' OR LOWER(c.reference) LIKE ? ESCAPE '\' OR LOWER(c.labels_json) LIKE ? ESCAPE '\' OR LOWER(c.capture_note) LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM case_revisions cr WHERE cr.id = c.current_revision_id AND LOWER(cr.facts_json) LIKE ? ESCAPE '\'))`)
		args = append(args, pat, pat, pat, pat, pat, pat)
	}
	needsApprovalJoin := false
	if strings.TrimSpace(f.FilterExpr) != "" {
		compiled, err := search.ParseAndCompile(f.FilterExpr)
		if err != nil {
			return nil, domain.ValidationError("invalid_search_expression", err.Error(), nil)
		}
		if compiled.SQL != "" {
			where = append(where, "("+compiled.SQL+")")
			args = append(args, compiled.Args...)
			needsApprovalJoin = compiled.NeedsApprovalJoin
		}
	}
	_, sortExpr, sortDir, sortKey, err := resolveCaseSort(f.SortBy, f.SortDir)
	if err != nil {
		return nil, err
	}
	missingExpr := fmt.Sprintf("CASE WHEN %s = '' THEN 1 ELSE 0 END", sortExpr)
	cmpOp := "<"
	if sortDir == "ASC" {
		cmpOp = ">"
	}
	if f.Cursor != "" {
		parts := strings.SplitN(f.Cursor, "|", 3)
		if len(parts) == 3 && (parts[0] == "0" || parts[0] == "1") {
			if parts[0] == "0" {
				where = append(where, fmt.Sprintf(`((%s) = 1 OR ((%s) = 0 AND (%s %s ? OR (%s = ? AND c.id %s ?))))`, missingExpr, missingExpr, sortExpr, cmpOp, sortExpr, cmpOp))
				args = append(args, parts[1], parts[1], parts[2])
			} else {
				where = append(where, fmt.Sprintf(`((%s) = 1 AND c.id %s ?)`, missingExpr, cmpOp))
				args = append(args, parts[2])
			}
		} else if legacy := strings.SplitN(f.Cursor, "|", 2); len(legacy) == 2 && sortKey == "updated_at" {
			where = append(where, fmt.Sprintf(`(c.updated_at %s ? OR (c.updated_at = ? AND c.id %s ?))`, cmpOp, cmpOp))
			args = append(args, legacy[0], legacy[0], legacy[1])
		}
	}

	joinSQL := ""
	if sortKey == "approved_at" || needsApprovalJoin {
		joinSQL = "LEFT JOIN case_revisions apr ON apr.id = c.approved_revision_id"
	}

	// Dynamic multi-facet filter/search/cursor query kept handwritten as a justified SQLC exception.
	// Scope, group membership, token group allowlist, and processing_mode privacy are applied before LIMIT.
	sqlQuery := fmt.Sprintf(`
		SELECT c.id
		FROM cases c
		%s
		WHERE %s
		ORDER BY %s ASC, %s %s, c.id %s
		LIMIT ?
	`, joinSQL, strings.Join(where, " AND "), missingExpr, sortExpr, sortDir, sortDir)
	args = append(args, f.Limit+1)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query cases: %w", err)
	}
	var candidateIDs []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			rows.Close()
			return nil, err
		}
		candidateIDs = append(candidateIDs, cid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hasMore := len(candidateIDs) > f.Limit
	if hasMore {
		candidateIDs = candidateIDs[:f.Limit]
	}

	items := make([]domain.Case, 0, len(candidateIDs))
	for _, cid := range candidateIDs {
		c, err := s.loadCaseTx(ctx, s.q, actor, cid)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		items = append(items, *c)
	}
	var nextCursor *string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		var cur string
		if sortKey == "updated_at" && sortDir == "DESC" {
			cur = last.UpdatedAt + "|" + last.ID
		} else {
			var sv string
			switch sortKey {
			case "record_date":
				sv = last.Facts.RecordDate
			case "created_at":
				sv = last.CreatedAt
			case "approved_at":
				sv = last.ApprovedAt
			default:
				sv = last.UpdatedAt
			}
			flag := "0"
			if sv == "" {
				flag = "1"
			}
			cur = flag + "|" + sv + "|" + last.ID
		}
		nextCursor = &cur
	}
	return &domain.CaseListResult{
		Items:      items,
		NextCursor: nextCursor,
		Counts:     counts,
	}, nil
}

func (s *Records) computeQueueCounts(ctx context.Context, actor *domain.Actor, view, groupID string) (domain.QueueCounts, error) {
	var counts domain.QueueCounts
	var agentOnly, allowUncat, hasGroupFilter int64
	if actor.Kind == domain.ActorAgent {
		agentOnly = 1
	}
	if actor.CanAccessUncategorized() {
		allowUncat = 1
	}
	allowedPipe := ""
	if actor.Kind == domain.ActorAgent && actor.HasGroupFilter {
		hasGroupFilter = 1
		gids := make([]string, 0, len(actor.AllowedGroupIDs))
		for gid := range actor.AllowedGroupIDs {
			if gid != "" {
				gids = append(gids, gid)
			}
		}
		sort.Strings(gids)
		if len(gids) > 0 {
			allowedPipe = "|" + strings.Join(gids, "|") + "|"
		}
	}
	rows, err := s.q.ListCaseQueueRows(ctx, sqlc.ListCaseQueueRowsParams{
		View:              view,
		AllowUncat:        allowUncat,
		AccountID:         actor.AccountID,
		GroupID:           nullStr(groupID),
		HasGroupFilter:    hasGroupFilter,
		AllowedGroupsPipe: allowedPipe,
		AgentOnly:         agentOnly,
	})
	if err != nil {
		return counts, err
	}

	for _, r := range rows {
		isActive := r.ApprovalState == string(domain.StateDraft) || r.ApprovalState == string(domain.StatePendingReview) ||
			r.HasPendingProposal == 1 || r.InHumanTriage == 1 || r.InHumanReview == 1 || r.InAiProcessing == 1 || r.InNeedsInfo == 1
		if isActive {
			counts.AllActive++
		}
		if r.InHumanTriage == 1 {
			counts.HumanTriage++
		}
		if r.InHumanReview == 1 {
			counts.HumanReview++
		}
		if r.InAiProcessing == 1 {
			counts.AIProcessing++
		}
		if r.InNeedsInfo == 1 {
			counts.NeedsInformation++
		}
		if r.ApprovalState == string(domain.StateApproved) || r.ApprovalState == string(domain.StateApprovedWithDiscrepancy) || r.ApprovalState == string(domain.StateArchived) {
			counts.History++
		}
	}
	return counts, nil
}

func (s *Records) GetCase(ctx context.Context, actor *domain.Actor, caseID string) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return nil, err
	}
	return s.loadCaseTx(ctx, s.q, actor, caseID)
}

func (s *Records) GetCaseHistory(ctx context.Context, actor *domain.Actor, caseID string) ([]domain.CaseEvent, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return nil, err
	}
	rows, err := s.q.ListCaseEvents(ctx, caseID)
	if err != nil {
		return nil, err
	}

	out := make([]domain.CaseEvent, 0, len(rows))
	for _, r := range rows {
		ev := domain.CaseEvent{
			ID:               r.ID,
			CaseID:           r.CaseID,
			RevisionID:       r.RevisionID,
			BaseRevisionID:   r.BaseRevisionID,
			ActorID:          r.ActorID,
			ActorKind:        r.ActorKind,
			ActorName:        r.ActorName,
			OriginInstanceID: r.OriginInstanceID,
			Type:             r.EventType,
			Comment:          r.Comment,
			CreatedAt:        r.CreatedAt,
		}
		_ = json.Unmarshal([]byte(r.PayloadJson), &ev.Payload)
		out = append(out, ev)
	}
	return out, nil
}

func (s *Records) ListCaseRevisions(ctx context.Context, actor *domain.Actor, caseID string) ([]domain.CaseRevision, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.q, actor, caseID); err != nil {
		return nil, err
	}
	rows, err := s.q.ListCaseRevisions(ctx, caseID)
	if err != nil {
		return nil, err
	}

	out := make([]domain.CaseRevision, 0, len(rows))
	for _, r := range rows {
		rev := domain.CaseRevision{
			ID:               r.ID,
			CaseID:           r.CaseID,
			ParentRevisionID: r.ParentRevisionID,
			RevisionNumber:   int(r.RevisionNumber),
			Kind:             r.Kind,
			ActorID:          r.ActorID,
			ActorKind:        r.ActorKind,
			OriginInstanceID: r.OriginInstanceID,
			Model:            r.Model,
			CreatedAt:        r.CreatedAt,
		}
		_ = json.Unmarshal([]byte(r.FactsJson), &rev.Facts)
		if r.SuggestedScopeJson != "" && r.SuggestedScopeJson != "null" {
			var sc domain.Scope
			if err := json.Unmarshal([]byte(r.SuggestedScopeJson), &sc); err == nil {
				rev.SuggestedScope = &sc
			}
		}
		if r.RawExtractionJson != "" && r.RawExtractionJson != "{}" && r.RawExtractionJson != "null" {
			_ = json.Unmarshal([]byte(r.RawExtractionJson), &rev.RawExtraction)
		}
		_ = json.Unmarshal([]byte(r.SourceAttachmentIdsJson), &rev.SourceAttachmentIDs)
		_ = json.Unmarshal([]byte(r.QuestionsJson), &rev.Questions)
		_ = json.Unmarshal([]byte(r.ValidationJson), &rev.Validation)
		out = append(out, rev)
	}
	return out, nil
}

func (s *Records) loadCaseTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, caseID string) (*domain.Case, error) {
	row, err := q.GetCaseByID(ctx, caseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("case not found")
	}
	if err != nil {
		return nil, err
	}

	c := domain.Case{
		ID:                  row.ID,
		OwnerAccountID:      row.OwnerAccountID,
		Scope:               domain.Scope{Kind: domain.ScopeKind(row.ScopeKind), GroupID: row.GroupID.String},
		ProcessingMode:      domain.ProcessingMode(row.ProcessingMode),
		ApprovalState:       domain.ApprovalState(row.ApprovalState),
		HasPendingProposal:  row.HasPendingProposal != 0,
		AIReleased:          row.AiReleased != 0,
		RevisionID:          row.CurrentRevisionID,
		ApprovedRevisionID:  row.ApprovedRevisionID.String,
		CaptureNote:         row.CaptureNote,
		FinancialUnresolved: row.FinancialUnresolved != 0,
		OriginInstanceID:    row.OriginInstanceID,
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
		QueueMemberships:    []string{},
	}

	// Fail closed at hydration in case visibility or processing_mode changed concurrently.
	if actor == nil {
		return nil, domain.UnauthorizedError("authentication required")
	}
	if c.Scope.Kind == domain.ScopeUncategorized {
		if c.OwnerAccountID != actor.AccountID || !actor.CanAccessUncategorized() {
			return nil, domain.NotFoundError("case not found")
		}
	} else if err := requireGroupAccess(ctx, q, actor, c.Scope.GroupID); err != nil {
		return nil, domain.NotFoundError("case not found")
	}
	if actor.Kind == domain.ActorAgent && !isCaseAgentEligible(c.ProcessingMode, c.AIReleased) {
		return nil, domain.NotFoundError("case not found")
	}
	_ = json.Unmarshal([]byte(row.DiscrepancySummaryJson), &c.Discrepancies)
	if ds, dsErr := q.GetCaseDismissState(ctx, caseID); dsErr == nil && ds.DismissedAt.Valid && ds.DismissedAt.String != "" {
		c.IsDismissed = true
		c.DismissedAt = ds.DismissedAt.String
		c.DismissReason = ds.DismissReason
	}

	if row.InHumanTriage == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "human_triage")
	}
	if row.InHumanReview == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "human_review")
	}
	if row.InAiProcessing == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "ai_processing")
	}
	if row.InNeedsInfo == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "needs_information")
	}

	if c.Scope.Kind == domain.ScopeUncategorized {
		c.ScopeDisplayName = "Uncategorized"
	} else {
		g, err := s.loadGroupByID(ctx, q, c.Scope.GroupID, actor.AccountID)
		if err == nil {
			c.ScopeDisplayName = g.DisplayName
		} else {
			c.ScopeDisplayName = "Group"
		}
	}

	// Load current revision facts, suggested scope, questions, validation.
	revRow, err := q.GetRevisionSummary(ctx, c.RevisionID)
	if err != nil {
		return nil, fmt.Errorf("load current revision: %w", err)
	}
	_ = json.Unmarshal([]byte(revRow.FactsJson), &c.Facts)
	if revRow.SuggestedScopeJson != "" && revRow.SuggestedScopeJson != "null" {
		var sc domain.Scope
		if err := json.Unmarshal([]byte(revRow.SuggestedScopeJson), &sc); err == nil {
			c.SuggestedScope = &sc
		}
	}
	_ = json.Unmarshal([]byte(revRow.QuestionsJson), &c.Questions)
	_ = json.Unmarshal([]byte(revRow.ValidationJson), &c.Validation)

	// Hydrate party labels for UI/API clarity, flagging proposed contact temp IDs
	// that have not yet been rewritten to their promoted contact ID on approval.
	proposedLabels := make(map[string]string, len(c.Facts.ProposedContacts))
	for _, pc := range c.Facts.ProposedContacts {
		if pc.TempID != "" && pc.DisplayName != "" {
			proposedLabels[pc.TempID] = fmt.Sprintf("%s (proposed contact)", pc.DisplayName)
		}
	}
	resolveRef := func(ref domain.PartyRef) domain.PartyRef {
		if ref.Kind == domain.PartyContact {
			if lbl, ok := proposedLabels[ref.ID]; ok {
				ref.Label = lbl
				return ref
			}
		}
		return s.resolvePartyLabel(ctx, q, ref)
	}
	for i := range c.Facts.Funding {
		c.Facts.Funding[i].Payer = resolveRef(c.Facts.Funding[i].Payer)
	}
	for i := range c.Facts.Allocations {
		c.Facts.Allocations[i].Participant = resolveRef(c.Facts.Allocations[i].Participant)
	}
	for i := range c.Facts.Lines {
		for j := range c.Facts.Lines[i].Allocations {
			c.Facts.Lines[i].Allocations[j].Participant = resolveRef(c.Facts.Lines[i].Allocations[j].Participant)
		}
	}
	for i := range c.Facts.AssetProposals {
		c.Facts.AssetProposals[i].Owner = resolveRef(c.Facts.AssetProposals[i].Owner)
	}

	// Load attachments.
	attRows, err := q.ListAttachmentsByCase(ctx, caseID)
	if err != nil {
		return nil, err
	}
	c.Attachments = make([]domain.Attachment, 0, len(attRows))
	for _, r := range attRows {
		c.Attachments = append(c.Attachments, attachmentFromRow(
			r.ID, r.CaseID, r.Role, r.DerivedFromID,
			r.EvidenceGroupID, r.SupersedesAttachmentID, r.IsPreferred, r.TransformJson,
			r.DisplayName, r.MimeType, r.SizeBytes, r.Sha256,
			r.Source, r.UploadedByActorID, r.CreatedAt,
		))
	}

	// Load linked assets and map asset_id back to matching asset proposals.
	assetRows, err := q.ListAssetsByCase(ctx, nullStr(caseID))
	if err == nil {
		linkedByLine := map[string]string{}
		for _, ar := range assetRows {
			as := domain.Asset{
				ID:                 ar.ID,
				OwnerAccountID:     ar.OwnerAccountID,
				Scope:              domain.Scope{Kind: domain.ScopeKind(ar.ScopeKind), GroupID: ar.GroupID},
				ScopeDisplayName:   c.ScopeDisplayName,
				Owner:              s.resolvePartyLabel(ctx, q, domain.PartyRef{Kind: domain.PartyKind(ar.OwnerPartyKind), ID: ar.OwnerPartyID, Label: ar.OwnerLabel}),
				CaseID:             ar.CaseID,
				LineID:             ar.LineID,
				Name:               ar.Name,
				Quantity:           ar.Quantity,
				Model:              ar.Model,
				Serial:             ar.Serial,
				VendorID:           ar.VendorID,
				VendorName:         ar.VendorName,
				VendorLocationName: ar.VendorLocationName,
				PurchaseDate:       ar.PurchaseDate,
				WarrantyUntil:      ar.WarrantyUntil,
				WarrantyDuration:   ar.WarrantyDuration,
				WarrantyNotes:      ar.WarrantyNotes,
				Notes:              ar.Notes,
				OriginInstanceID:   ar.OriginInstanceID,
				CreatedAt:          ar.CreatedAt,
				UpdatedAt:          ar.UpdatedAt,
			}
			_ = json.Unmarshal([]byte(ar.SourceAttachmentIdsJson), &as.SourceAttachmentIDs)
			c.LinkedAssets = append(c.LinkedAssets, as)
			if as.LineID != "" {
				linkedByLine[as.LineID] = as.ID
			}
		}
		for i := range c.Facts.AssetProposals {
			if aid, ok := linkedByLine[c.Facts.AssetProposals[i].LineID]; ok {
				c.Facts.AssetProposals[i].AssetID = aid
			}
		}
	}

	// Load latest active AI task if any.
	taskRow, err := q.GetActiveAITaskForCase(ctx, caseID)
	if err == nil {
		c.PendingAITask = &domain.AITask{
			ID:                  taskRow.ID,
			CaseID:              taskRow.CaseID,
			Kind:                taskRow.Kind,
			State:               taskRow.State,
			BaseRevisionID:      taskRow.BaseRevisionID,
			Reason:              taskRow.Reason,
			RequestedByActorID:  taskRow.RequestedByActorID,
			LeaseID:             taskRow.LeaseID.String,
			LeasedByActorID:     taskRow.LeasedByActorID.String,
			LeaseExpiresAt:      taskRow.LeaseExpiresAt.String,
			CompletedRevisionID: taskRow.CompletedRevisionID.String,
			ErrorMessage:        taskRow.ErrorMessage,
			CreatedAt:           taskRow.CreatedAt,
			UpdatedAt:           taskRow.UpdatedAt,
		}
	}

	aiPropCount, err := q.CountAIProposalRevisionsByCase(ctx, caseID)
	if err == nil && aiPropCount > 0 {
		c.HasAIProposal = true
	}
	c.AIStatus = computeCaseAIStatus(&c)
	if c.ApprovedRevisionID != "" {
		if revRows, rErr := q.ListCaseRevisions(ctx, caseID); rErr == nil {
			for _, rr := range revRows {
				if rr.ID == c.ApprovedRevisionID {
					c.ApprovedAt = rr.CreatedAt
					break
				}
			}
		}
	}

	c.AIEligible = c.ApprovalState != domain.StateArchived &&
		(c.ProcessingMode == domain.ModeNormal || (c.ProcessingMode == domain.ModeHumanFirst && c.AIReleased))

	if reqRows, rErr := q.ListInformationRequestsByCase(ctx, caseID); rErr == nil {
		for _, rr := range reqRows {
			ir := domain.InformationRequest{
				ID:                rr.ID,
				CaseID:            rr.CaseID,
				Question:          rr.Question,
				AuthorActorID:     rr.AuthorActorID,
				AuthorKind:        rr.AuthorKind,
				AuthorName:        rr.AuthorName,
				Blocking:          rr.Blocking == 1,
				Status:            rr.Status,
				ResolutionNote:    rr.ResolutionNote,
				ResolvedByActorID: rr.ResolvedByActorID,
				ResolvedByName:    rr.ResolvedByName,
				ResolvedAt:        rr.ResolvedAt,
				CreatedAt:         rr.CreatedAt,
				UpdatedAt:         rr.UpdatedAt,
			}
			if ir.Status == "open" {
				c.OpenInfoRequestCount++
			}
			c.InformationRequests = append(c.InformationRequests, ir)
		}
	}
	c.LifecycleStage = computeLifecycleStage(&c)
	c.SystemLabels = DeriveSystemLabels(&c)

	if evRows, evErr := q.ListCaseEvents(ctx, caseID); evErr == nil {
		for _, er := range evRows {
			ev := domain.CaseEvent{
				ActorID:   er.ActorID,
				ActorKind: er.ActorKind,
				ActorName: er.ActorName,
				Type:      er.EventType,
				CreatedAt: er.CreatedAt,
			}
			_ = json.Unmarshal([]byte(er.PayloadJson), &ev.Payload)
			switch er.EventType {
			case "captured", "case_captured":
				if c.CaptureProvenance == nil {
					c.CaptureProvenance = extractEventProvenance(ev, "unknown")
				}
			case "proposal_submitted", "draft_saved", "approved", "approved_with_discrepancy":
				c.LastProcessingProvenance = extractEventProvenance(ev, "unknown")
			}
		}
	}

	return &c, nil
}

func factsPopulated(f domain.RecordFacts) bool {
	return strings.TrimSpace(f.VendorName) != "" ||
		strings.TrimSpace(f.RecordDate) != "" ||
		f.TotalMinor != nil ||
		len(f.Lines) > 0
}

// DeriveSystemLabels returns canonical system labels derived directly from
// record lifecycle and queue state — never an independent state machine (#123).
func DeriveSystemLabels(c *domain.Case) []string {
	if c == nil {
		return nil
	}
	var out []string
	hasQueue := func(q string) bool {
		for _, m := range c.QueueMemberships {
			if m == q {
				return true
			}
		}
		return false
	}
	if hasQueue("ai_processing") {
		out = append(out, "sys:ai-evaluation")
	}
	if hasQueue("human_review") {
		out = append(out, "sys:human-review")
	}
	if hasQueue("needs_information") || c.OpenInfoRequestCount > 0 {
		out = append(out, "sys:needs-info")
	}
	if c.ApprovalState == domain.StateApproved || c.ApprovalState == domain.StateApprovedWithDiscrepancy {
		out = append(out, "sys:approved")
	}
	if c.ApprovalState == domain.StateArchived {
		out = append(out, "sys:archived")
	}
	if c.IsDismissed {
		out = append(out, "sys:trashed")
	}
	if c.ProcessingMode == domain.ModeHumanOnly {
		out = append(out, "sys:human-only")
	}
	return out
}

func computeLifecycleStage(c *domain.Case) string {
	switch c.ApprovalState {
	case domain.StateArchived:
		return domain.LifecycleArchived
	case domain.StateApproved:
		if !c.HasPendingProposal {
			return domain.LifecycleApproved
		}
	case domain.StateApprovedWithDiscrepancy:
		if !c.HasPendingProposal {
			return domain.LifecycleApprovedWithDiscrepancy
		}
	}
	if c.PendingAITask != nil && c.PendingAITask.State == "leased" {
		return domain.LifecycleProcessing
	}
	if (c.PendingAITask != nil && c.PendingAITask.State == "queued") || c.AIStatus == "queued" {
		return domain.LifecycleAIQueued
	}
	if c.HasPendingProposal || c.HasAIProposal || factsPopulated(c.Facts) {
		return domain.LifecycleReadyForReview
	}
	return domain.LifecycleAwaitingPopulation
}

func computeCaseAIStatus(c *domain.Case) string {
	if c.ProcessingMode == domain.ModeHumanOnly {
		return "disabled"
	}
	if c.PendingAITask != nil {
		if c.PendingAITask.State == "leased" {
			return "in_progress"
		}
		return "queued"
	}
	if c.ApprovalState == domain.StateApproved || c.ApprovalState == domain.StateApprovedWithDiscrepancy {
		if c.HasAIProposal {
			return "processed"
		}
		return "skipped"
	}
	if c.ProcessingMode == domain.ModeHumanFirst && !c.AIReleased && !c.HasAIProposal {
		return "awaiting_release"
	}
	if c.HasPendingProposal && c.HasAIProposal {
		return "proposal_ready"
	}
	if c.HasAIProposal {
		return "processed"
	}
	return "not_queued"
}

func (s *Records) appendEventTx(ctx context.Context, q *sqlc.Queries, caseID, revID, baseRevID string, actor *domain.Actor, evType, comment string, payload map[string]any, now string) error {
	merged := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		merged[k] = v
	}
	if prov, ok := ProvenanceFromContext(ctx); ok {
		pm := map[string]any{"channel": prov.Channel}
		if prov.ClientName != "" {
			pm["client_name"] = prov.ClientName
		}
		merged["provenance"] = pm
	}
	payloadStr := "{}"
	if len(merged) > 0 {
		payloadStr = encodeJSON(merged)
	}
	return q.InsertEvent(ctx, sqlc.InsertEventParams{
		ID:               id.New(),
		CaseID:           caseID,
		RevisionID:       nullStr(revID),
		BaseRevisionID:   nullStr(baseRevID),
		ActorID:          actor.AccountID,
		ActorKind:        string(actor.Kind),
		ActorName:        actor.DisplayName,
		OriginInstanceID: s.instanceID,
		EventType:        evType,
		Comment:          strings.TrimSpace(comment),
		PayloadJson:      payloadStr,
		CreatedAt:        now,
	})
}

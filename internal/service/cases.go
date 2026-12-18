package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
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
	SeparateCases  bool                  `json:"separate_cases,omitempty"`
	Model          string                `json:"model,omitempty"`
	RawExtraction  map[string]any        `json:"raw_extraction,omitempty"`
}

func (s *Service) CaptureCases(ctx context.Context, actor *domain.Actor, in CaptureCaseInput) ([]domain.Case, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	if in.Scope.Kind == "" {
		in.Scope.Kind = domain.ScopeUncategorized
	}
	if err := requireScopeAccess(ctx, s.db, actor, in.Scope); err != nil {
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

	// Store uploaded blobs first outside the DB transaction so we don't hold SQLite lock during IO,
	// and validate size/MIME before committing metadata.
	storedFiles := make([]*storage.StoredBlob, 0, len(in.Files))
	for _, f := range in.Files {
		role := f.Role
		if role == "" {
			role = storage.RoleOriginal
		}
		sb, err := s.blobs.Save(role, f.Filename, f.DeclaredMime, f.Reader)
		if err != nil {
			return nil, domain.ValidationError("invalid_attachment", err.Error(), nil)
		}
		storedFiles = append(storedFiles, sb)
	}

	if in.SeparateCases && len(storedFiles) > 1 {
		out := make([]domain.Case, 0, len(storedFiles))
		for i, sb := range storedFiles {
			c, err := s.createSingleCase(ctx, actor, in, []storedFileMeta{{
				blob:        sb,
				role:        nonEmptyRole(in.Files[i].Role),
				derivedFrom: in.Files[i].DerivedFrom,
				source:      nonEmptyStr(in.Files[i].Source, "capture"),
			}})
			if err != nil {
				return nil, err
			}
			out = append(out, *c)
		}
		return out, nil
	}

	metas := make([]storedFileMeta, 0, len(storedFiles))
	for i, sb := range storedFiles {
		metas = append(metas, storedFileMeta{
			blob:        sb,
			role:        nonEmptyRole(in.Files[i].Role),
			derivedFrom: in.Files[i].DerivedFrom,
			source:      nonEmptyStr(in.Files[i].Source, "capture"),
		})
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

func (s *Service) createSingleCase(ctx context.Context, actor *domain.Actor, in CaptureCaseInput, files []storedFileMeta) (*domain.Case, error) {
	var created *domain.Case
	err := s.withTx(ctx, func(tx *sql.Tx) error {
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
		if err := s.canonicalizeFactsVendorTx(ctx, tx, actor, in.Scope, &facts); err != nil {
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
		inTriage := 1
		inReview := 0
		inAI := 0
		aiReleased := 0
		hasPending := 0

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

		var groupArg any = nil
		if in.Scope.Kind == domain.ScopeGroup {
			groupArg = in.Scope.GroupID
		}
		var vendorIDArg, locIDArg, totalArg any
		if facts.VendorID != "" {
			vendorIDArg = facts.VendorID
		}
		if facts.VendorLocationID != "" {
			locIDArg = facts.VendorLocationID
		}
		if facts.TotalMinor != nil {
			totalArg = *facts.TotalMinor
		}
		splitInt := 0
		if facts.SplitEnabled {
			splitInt = 1
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO cases (
				id, owner_account_id, scope_kind, group_id, processing_mode, approval_state,
				has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released,
				current_revision_id, approved_revision_id, capture_note, financial_unresolved, discrepancy_summary_json,
				origin_instance_id, document_kind, vendor_id, vendor_name, vendor_location_id, vendor_location_name,
				record_date, currency, total_minor, reference, labels_json, split_enabled, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, NULL, ?, 0, '[]', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, caseID, actor.AccountID, string(in.Scope.Kind), groupArg, string(in.ProcessingMode), string(approvalState),
			hasPending, inTriage, inReview, inAI, aiReleased,
			revID, strings.TrimSpace(in.CaptureNote),
			s.instanceID, string(facts.DocumentKind), vendorIDArg, facts.VendorName, locIDArg, facts.VendorLocationName,
			facts.RecordDate, facts.Currency, totalArg, facts.Reference, encodeJSON(facts.Labels), splitInt, now, now,
		); err != nil {
			return fmt.Errorf("insert case: %w", err)
		}

		attIDs := make([]string, 0, len(files))
		for _, f := range files {
			attID := id.New()
			attIDs = append(attIDs, attID)
			var derivedArg any = nil
			if f.derivedFrom != "" {
				derivedArg = f.derivedFrom
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, case_id, role, derived_from_id, display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, attID, caseID, string(f.role), derivedArg, f.blob.DisplayName, f.blob.MimeType, f.blob.SizeBytes, f.blob.SHA256, f.source, actor.AccountID, now); err != nil {
				return fmt.Errorf("insert attachment: %w", err)
			}
		}

		rawJSON := "{}"
		if in.RawExtraction != nil {
			rawJSON = encodeJSON(in.RawExtraction)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO case_revisions (
				id, case_id, parent_revision_id, revision_number, kind, actor_id, actor_kind, origin_instance_id,
				facts_json, suggested_scope_json, raw_extraction_json, model, source_attachment_ids_json, questions_json, validation_json, created_at
			) VALUES (?, ?, NULL, 1, ?, ?, ?, ?, ?, NULL, ?, ?, ?, '[]', ?, ?)
		`, revID, caseID, revKind, actor.AccountID, string(actor.Kind), s.instanceID,
			encodeJSON(facts), rawJSON, in.Model, encodeJSON(attIDs), encodeJSON(validation), now,
		); err != nil {
			return fmt.Errorf("insert initial revision: %w", err)
		}

		if inAI == 1 {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ai_tasks (id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id, created_at, updated_at)
				VALUES (?, ?, 'triage', 'queued', ?, 'Initial capture', ?, ?, ?)
			`, id.New(), caseID, revID, actor.AccountID, now, now); err != nil {
				return fmt.Errorf("insert ai triage task: %w", err)
			}
		}

		if err := s.appendEventTx(ctx, tx, caseID, revID, "", actor, "captured", in.CaptureNote, map[string]any{
			"scope":           in.Scope,
			"processing_mode": in.ProcessingMode,
			"attachment_ids":  attIDs,
			"has_extraction":  hasExtraction,
		}, now); err != nil {
			return err
		}

		var err error
		created, err = s.loadCaseTx(ctx, tx, actor, caseID)
		return err
	})
	return created, err
}

type AttachFileInput struct {
	CaseID         string
	BaseRevisionID string
	Role           storage.Role
	DerivedFromID  string
	Filename       string
	DeclaredMime   string
	Source         string
	Reader         io.Reader
}

func (s *Service) AttachFile(ctx context.Context, actor *domain.Actor, in AttachFileInput) (*domain.Attachment, error) {
	if err := requireScope(actor, domain.ScopeCasesCapture); err != nil {
		return nil, err
	}
	if in.Role == "" {
		in.Role = storage.RoleOriginal
	}
	if in.Role != storage.RoleOriginal && in.Role != storage.RolePreview {
		return nil, domain.ValidationError("invalid_role", "attachment role must be original or preview", nil)
	}
	sb, err := s.blobs.Save(in.Role, in.Filename, in.DeclaredMime, in.Reader)
	if err != nil {
		return nil, domain.ValidationError("invalid_attachment", err.Error(), nil)
	}

	var att *domain.Attachment
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := requireCaseVisible(ctx, tx, actor, in.CaseID); err != nil {
			return err
		}
		var currentRev string
		if err := tx.QueryRowContext(ctx, `SELECT current_revision_id FROM cases WHERE id = ?`, in.CaseID).Scan(&currentRev); err != nil {
			return err
		}
		if in.BaseRevisionID != "" && in.BaseRevisionID != currentRev {
			return domain.ConflictError("revision_conflict", "case revision has changed; refresh before attaching", map[string]any{
				"current_revision_id": currentRev,
			})
		}
		var derivedArg any = nil
		if in.DerivedFromID != "" {
			var cnt int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE id = ? AND case_id = ?`, in.DerivedFromID, in.CaseID).Scan(&cnt); err != nil {
				return err
			}
			if cnt == 0 {
				return domain.ValidationError("invalid_derived_from", "derived_from_id does not belong to this case", nil)
			}
			derivedArg = in.DerivedFromID
		}

		now := nowUTC()
		attID := id.New()
		src := nonEmptyStr(in.Source, "upload")
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, case_id, role, derived_from_id, display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, attID, in.CaseID, string(in.Role), derivedArg, sb.DisplayName, sb.MimeType, sb.SizeBytes, sb.SHA256, src, actor.AccountID, now); err != nil {
			return fmt.Errorf("insert attachment: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cases SET updated_at = ? WHERE id = ?`, now, in.CaseID); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, in.CaseID, currentRev, "", actor, "attachment_added", "", map[string]any{
			"attachment_id": attID,
			"role":          in.Role,
			"name":          sb.DisplayName,
			"sha256":        sb.SHA256,
		}, now); err != nil {
			return err
		}
		att = &domain.Attachment{
			ID:                attID,
			CaseID:            in.CaseID,
			Role:              string(in.Role),
			DerivedFromID:     in.DerivedFromID,
			Name:              sb.DisplayName,
			MimeType:          sb.MimeType,
			SizeBytes:         sb.SizeBytes,
			SHA256:            sb.SHA256,
			Source:            src,
			UploadedByActorID: actor.AccountID,
			CreatedAt:         now,
		}
		return nil
	})
	return att, err
}

func (s *Service) OpenAttachment(ctx context.Context, actor *domain.Actor, caseID, attachmentID string) (*domain.Attachment, *os.File, error) {
	if actor == nil {
		return nil, nil, domain.UnauthorizedError("authentication required")
	}
	canReadOrig := actor.HasScope(domain.ScopeAttachmentsRead)
	canReadPrev := actor.HasScope(domain.ScopeAttachmentsPreviews)
	if !canReadOrig && !canReadPrev {
		return nil, nil, domain.ForbiddenError("missing attachments:read or attachments:preview_only scope")
	}
	if _, _, err := requireCaseVisible(ctx, s.db, actor, caseID); err != nil {
		return nil, nil, err
	}
	var att domain.Attachment
	var derived sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, case_id, role, derived_from_id, display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at
		FROM attachments WHERE id = ? AND case_id = ?
	`, attachmentID, caseID).Scan(
		&att.ID, &att.CaseID, &att.Role, &derived, &att.Name, &att.MimeType, &att.SizeBytes, &att.SHA256, &att.Source, &att.UploadedByActorID, &att.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, domain.NotFoundError("attachment not found")
	}
	if err != nil {
		return nil, nil, err
	}
	att.DerivedFromID = derived.String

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
	Currency         string
	DateFrom         string
	DateTo           string
	Query            string
	Cursor           string
	Limit            int
}

func (s *Service) ListCases(ctx context.Context, actor *domain.Actor, f ListCasesFilter) (*domain.CaseListResult, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if f.View == "" {
		f.View = "all"
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}

	var scopeWhere string
	var scopeArgs []any
	switch f.View {
	case "uncategorized":
		if !actor.CanAccessUncategorized() {
			return &domain.CaseListResult{Items: []domain.Case{}}, nil
		}
		scopeWhere = `c.scope_kind = 'uncategorized' AND c.owner_account_id = ?`
		scopeArgs = append(scopeArgs, actor.AccountID)
	case "group":
		if err := requireGroupAccess(ctx, s.db, actor, f.GroupID); err != nil {
			return nil, err
		}
		scopeWhere = `c.scope_kind = 'group' AND c.group_id = ?`
		scopeArgs = append(scopeArgs, f.GroupID)
	case "all":
		scopeWhere = `(
			(c.scope_kind = 'uncategorized' AND c.owner_account_id = ?)
			OR (c.scope_kind = 'group' AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = c.group_id AND gm.account_id = ?
			))
		)`
		scopeArgs = append(scopeArgs, actor.AccountID, actor.AccountID)
	default:
		return nil, domain.ValidationError("invalid_view", fmt.Sprintf("invalid view %q", f.View), nil)
	}

	if actor.Kind == domain.ActorAgent {
		scopeWhere = `(` + scopeWhere + `) AND ` + agentCaseEligibilitySQL
	}

	// Compute independent, non-mutually-exclusive queue counts for the active view.
	counts, err := s.computeQueueCounts(ctx, actor, f.View, scopeWhere, scopeArgs)
	if err != nil {
		return nil, err
	}

	where := []string{scopeWhere}
	args := append([]any{}, scopeArgs...)

	switch f.Queue {
	case "", "all":
	case "all_active":
		where = append(where, `(c.approval_state IN ('draft', 'pending_review') OR c.has_pending_proposal = 1 OR c.in_human_triage = 1 OR c.in_human_review = 1 OR c.in_ai_processing = 1 OR c.in_needs_info = 1)`)
	case "human_triage":
		where = append(where, `c.in_human_triage = 1`)
	case "human_review":
		where = append(where, `c.in_human_review = 1`)
	case "ai_processing":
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
		where = append(where, `(LOWER(c.vendor_name) LIKE ? ESCAPE '\' OR LOWER(c.vendor_location_name) LIKE ? ESCAPE '\' OR LOWER(c.reference) LIKE ? ESCAPE '\' OR LOWER(c.labels_json) LIKE ? ESCAPE '\' OR LOWER(c.capture_note) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat, pat)
	}
	if f.Cursor != "" {
		parts := strings.SplitN(f.Cursor, "|", 2)
		if len(parts) == 2 {
			where = append(where, `(c.updated_at < ? OR (c.updated_at = ? AND c.id < ?))`)
			args = append(args, parts[0], parts[0], parts[1])
		}
	}

	sqlQuery := fmt.Sprintf(`
		SELECT c.id, c.scope_kind, c.group_id
		FROM cases c
		WHERE %s
		ORDER BY c.updated_at DESC, c.id DESC
		LIMIT ?
	`, strings.Join(where, " AND "))
	args = append(args, f.Limit+1)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query cases: %w", err)
	}
	var candidateIDs []string
	for rows.Next() {
		var cid, sk string
		var gid sql.NullString
		if err := rows.Scan(&cid, &sk, &gid); err != nil {
			rows.Close()
			return nil, err
		}
		if sk == string(domain.ScopeUncategorized) && !actor.CanAccessUncategorized() {
			continue
		}
		if sk == string(domain.ScopeGroup) && !actor.CanAccessGroup(gid.String) {
			continue
		}
		candidateIDs = append(candidateIDs, cid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var nextCursor *string
	if len(candidateIDs) > f.Limit {
		candidateIDs = candidateIDs[:f.Limit]
	}

	items := make([]domain.Case, 0, len(candidateIDs))
	for _, cid := range candidateIDs {
		c, err := s.loadCaseTx(ctx, s.db, actor, cid)
		if err != nil {
			return nil, err
		}
		items = append(items, *c)
	}
	if len(items) == f.Limit && len(items) > 0 {
		last := items[len(items)-1]
		cur := last.UpdatedAt + "|" + last.ID
		nextCursor = &cur
	}
	return &domain.CaseListResult{
		Items:      items,
		NextCursor: nextCursor,
		Counts:     counts,
	}, nil
}

func (s *Service) computeQueueCounts(ctx context.Context, actor *domain.Actor, view, scopeWhere string, scopeArgs []any) (domain.QueueCounts, error) {
	var counts domain.QueueCounts
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT c.scope_kind, c.group_id, c.approval_state, c.has_pending_proposal,
		       c.in_human_triage, c.in_human_review, c.in_ai_processing, c.in_needs_info
		FROM cases c
		WHERE %s
	`, scopeWhere), scopeArgs...)
	if err != nil {
		return counts, err
	}
	defer rows.Close()

	for rows.Next() {
		var sk, state string
		var gid sql.NullString
		var hasPend, tri, rev, ai, info int
		if err := rows.Scan(&sk, &gid, &state, &hasPend, &tri, &rev, &ai, &info); err != nil {
			return counts, err
		}
		if view == "all" {
			if sk == string(domain.ScopeUncategorized) && !actor.CanAccessUncategorized() {
				continue
			}
			if sk == string(domain.ScopeGroup) && !actor.CanAccessGroup(gid.String) {
				continue
			}
		}
		isActive := state == string(domain.StateDraft) || state == string(domain.StatePendingReview) ||
			hasPend == 1 || tri == 1 || rev == 1 || ai == 1 || info == 1
		if isActive {
			counts.AllActive++
		}
		if tri == 1 {
			counts.HumanTriage++
		}
		if rev == 1 {
			counts.HumanReview++
		}
		if ai == 1 {
			counts.AIProcessing++
		}
		if info == 1 {
			counts.NeedsInformation++
		}
		if state == string(domain.StateApproved) || state == string(domain.StateApprovedWithDiscrepancy) || state == string(domain.StateArchived) {
			counts.History++
		}
	}
	return counts, rows.Err()
}

func (s *Service) GetCase(ctx context.Context, actor *domain.Actor, caseID string) (*domain.Case, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.db, actor, caseID); err != nil {
		return nil, err
	}
	return s.loadCaseTx(ctx, s.db, actor, caseID)
}

func (s *Service) GetCaseHistory(ctx context.Context, actor *domain.Actor, caseID string) ([]domain.CaseEvent, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.db, actor, caseID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, case_id, COALESCE(revision_id, ''), COALESCE(base_revision_id, ''), actor_id, actor_kind, actor_name, origin_instance_id, event_type, comment, payload_json, created_at
		FROM case_events
		WHERE case_id = ?
		ORDER BY created_at ASC, rowid ASC
	`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.CaseEvent
	for rows.Next() {
		var ev domain.CaseEvent
		var payloadJSON string
		if err := rows.Scan(&ev.ID, &ev.CaseID, &ev.RevisionID, &ev.BaseRevisionID, &ev.ActorID, &ev.ActorKind, &ev.ActorName, &ev.OriginInstanceID, &ev.Type, &ev.Comment, &payloadJSON, &ev.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadJSON), &ev.Payload)
		out = append(out, ev)
	}
	if out == nil {
		out = []domain.CaseEvent{}
	}
	return out, rows.Err()
}

func (s *Service) ListCaseRevisions(ctx context.Context, actor *domain.Actor, caseID string) ([]domain.CaseRevision, error) {
	if err := requireScope(actor, domain.ScopeCasesRead); err != nil {
		return nil, err
	}
	if _, _, err := requireCaseVisible(ctx, s.db, actor, caseID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, case_id, COALESCE(parent_revision_id, ''), revision_number, kind, actor_id, actor_kind, origin_instance_id,
		       facts_json, COALESCE(suggested_scope_json, ''), COALESCE(raw_extraction_json, ''), model,
		       source_attachment_ids_json, questions_json, validation_json, created_at
		FROM case_revisions
		WHERE case_id = ?
		ORDER BY revision_number DESC
	`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.CaseRevision
	for rows.Next() {
		var r domain.CaseRevision
		var factsJSON, scopeJSON, rawJSON, attIDsJSON, qJSON, valJSON string
		if err := rows.Scan(
			&r.ID, &r.CaseID, &r.ParentRevisionID, &r.RevisionNumber, &r.Kind, &r.ActorID, &r.ActorKind, &r.OriginInstanceID,
			&factsJSON, &scopeJSON, &rawJSON, &r.Model, &attIDsJSON, &qJSON, &valJSON, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(factsJSON), &r.Facts)
		if scopeJSON != "" && scopeJSON != "null" {
			var sc domain.Scope
			if err := json.Unmarshal([]byte(scopeJSON), &sc); err == nil {
				r.SuggestedScope = &sc
			}
		}
		if rawJSON != "" && rawJSON != "{}" && rawJSON != "null" {
			_ = json.Unmarshal([]byte(rawJSON), &r.RawExtraction)
		}
		_ = json.Unmarshal([]byte(attIDsJSON), &r.SourceAttachmentIDs)
		_ = json.Unmarshal([]byte(qJSON), &r.Questions)
		_ = json.Unmarshal([]byte(valJSON), &r.Validation)
		out = append(out, r)
	}
	if out == nil {
		out = []domain.CaseRevision{}
	}
	return out, rows.Err()
}

func (s *Service) loadCaseTx(ctx context.Context, q queryable, actor *domain.Actor, caseID string) (*domain.Case, error) {
	var c domain.Case
	var sk, pm, as, discJSON string
	var gid, appRev sql.NullString
	var hasPend, tri, rev, ai, info, rel, finUnres int

	err := q.QueryRowContext(ctx, `
		SELECT id, owner_account_id, scope_kind, group_id, processing_mode, approval_state,
		       has_pending_proposal, in_human_triage, in_human_review, in_ai_processing, in_needs_info, ai_released,
		       current_revision_id, approved_revision_id, capture_note, financial_unresolved, discrepancy_summary_json,
		       origin_instance_id, created_at, updated_at
		FROM cases WHERE id = ?
	`, caseID).Scan(
		&c.ID, &c.OwnerAccountID, &sk, &gid, &pm, &as,
		&hasPend, &tri, &rev, &ai, &info, &rel,
		&c.RevisionID, &appRev, &c.CaptureNote, &finUnres, &discJSON,
		&c.OriginInstanceID, &c.CreatedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("case not found")
	}
	if err != nil {
		return nil, err
	}

	c.Scope = domain.Scope{Kind: domain.ScopeKind(sk), GroupID: gid.String}
	c.ProcessingMode = domain.ProcessingMode(pm)
	c.ApprovalState = domain.ApprovalState(as)
	c.HasPendingProposal = hasPend != 0
	c.AIReleased = rel != 0
	c.ApprovedRevisionID = appRev.String
	c.FinancialUnresolved = finUnres != 0
	_ = json.Unmarshal([]byte(discJSON), &c.Discrepancies)

	c.QueueMemberships = []string{}
	if tri == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "human_triage")
	}
	if rev == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "human_review")
	}
	if ai == 1 {
		c.QueueMemberships = append(c.QueueMemberships, "ai_processing")
	}
	if info == 1 {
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
	var factsJSON, scopeJSON, qJSON, valJSON string
	if err := q.QueryRowContext(ctx, `
		SELECT facts_json, COALESCE(suggested_scope_json, ''), questions_json, validation_json
		FROM case_revisions WHERE id = ?
	`, c.RevisionID).Scan(&factsJSON, &scopeJSON, &qJSON, &valJSON); err != nil {
		return nil, fmt.Errorf("load current revision: %w", err)
	}
	_ = json.Unmarshal([]byte(factsJSON), &c.Facts)
	if scopeJSON != "" && scopeJSON != "null" {
		var sc domain.Scope
		if err := json.Unmarshal([]byte(scopeJSON), &sc); err == nil {
			c.SuggestedScope = &sc
		}
	}
	_ = json.Unmarshal([]byte(qJSON), &c.Questions)
	_ = json.Unmarshal([]byte(valJSON), &c.Validation)

	// Hydrate party labels for UI/API clarity.
	for i := range c.Facts.Funding {
		c.Facts.Funding[i].Payer = s.resolvePartyLabel(ctx, q, c.Facts.Funding[i].Payer)
	}
	for i := range c.Facts.Allocations {
		c.Facts.Allocations[i].Participant = s.resolvePartyLabel(ctx, q, c.Facts.Allocations[i].Participant)
	}
	for i := range c.Facts.Lines {
		for j := range c.Facts.Lines[i].Allocations {
			c.Facts.Lines[i].Allocations[j].Participant = s.resolvePartyLabel(ctx, q, c.Facts.Lines[i].Allocations[j].Participant)
		}
	}
	for i := range c.Facts.AssetProposals {
		c.Facts.AssetProposals[i].Owner = s.resolvePartyLabel(ctx, q, c.Facts.AssetProposals[i].Owner)
	}

	// Load attachments.
	attRows, err := q.QueryContext(ctx, `
		SELECT id, case_id, role, COALESCE(derived_from_id, ''), display_name, mime_type, size_bytes, sha256, source, uploaded_by_actor_id, created_at
		FROM attachments
		WHERE case_id = ?
		ORDER BY created_at ASC, rowid ASC
	`, caseID)
	if err != nil {
		return nil, err
	}
	c.Attachments = []domain.Attachment{}
	for attRows.Next() {
		var a domain.Attachment
		if err := attRows.Scan(&a.ID, &a.CaseID, &a.Role, &a.DerivedFromID, &a.Name, &a.MimeType, &a.SizeBytes, &a.SHA256, &a.Source, &a.UploadedByActorID, &a.CreatedAt); err != nil {
			attRows.Close()
			return nil, err
		}
		c.Attachments = append(c.Attachments, a)
	}
	attRows.Close()

	// Load linked assets and map asset_id back to matching asset proposals.
	assetRows, err := q.QueryContext(ctx, `
		SELECT id, owner_account_id, scope_kind, COALESCE(group_id, ''), owner_party_kind, owner_party_id, owner_label,
		       COALESCE(case_id, ''), line_id, name, quantity, model, serial, COALESCE(vendor_id, ''), vendor_name, vendor_location_name,
		       purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes, origin_instance_id, created_at, updated_at
		FROM assets WHERE case_id = ?
		ORDER BY created_at ASC
	`, caseID)
	if err == nil {
		linkedByLine := map[string]string{}
		for assetRows.Next() {
			var as domain.Asset
			var sk2, gid2, opk, opid, olab, srcJSON string
			if err := assetRows.Scan(
				&as.ID, &as.OwnerAccountID, &sk2, &gid2, &opk, &opid, &olab,
				&as.CaseID, &as.LineID, &as.Name, &as.Quantity, &as.Model, &as.Serial,
				&as.VendorID, &as.VendorName, &as.VendorLocationName, &as.PurchaseDate, &as.WarrantyUntil,
				&as.WarrantyDuration, &as.WarrantyNotes, &srcJSON, &as.Notes, &as.OriginInstanceID, &as.CreatedAt, &as.UpdatedAt,
			); err != nil {
				continue
			}
			as.Scope = domain.Scope{Kind: domain.ScopeKind(sk2), GroupID: gid2}
			as.ScopeDisplayName = c.ScopeDisplayName
			as.Owner = domain.PartyRef{Kind: domain.PartyKind(opk), ID: opid, Label: olab}
			_ = json.Unmarshal([]byte(srcJSON), &as.SourceAttachmentIDs)
			c.LinkedAssets = append(c.LinkedAssets, as)
			if as.LineID != "" {
				linkedByLine[as.LineID] = as.ID
			}
		}
		_ = assetRows.Close()
		for i := range c.LinkedAssets {
			c.LinkedAssets[i].Owner = s.resolvePartyLabel(ctx, q, c.LinkedAssets[i].Owner)
		}
		for i := range c.Facts.AssetProposals {
			if aid, ok := linkedByLine[c.Facts.AssetProposals[i].LineID]; ok {
				c.Facts.AssetProposals[i].AssetID = aid
			}
		}
	}

	// Load latest active AI task if any.
	var t domain.AITask
	var leaseID, leasedBy, leaseExp, compRev sql.NullString
	err = q.QueryRowContext(ctx, `
		SELECT id, case_id, kind, state, base_revision_id, reason, requested_by_actor_id,
		       lease_id, leased_by_actor_id, lease_expires_at, completed_revision_id, error_message, created_at, updated_at
		FROM ai_tasks
		WHERE case_id = ? AND state IN ('queued', 'leased')
		ORDER BY created_at DESC LIMIT 1
	`, caseID).Scan(
		&t.ID, &t.CaseID, &t.Kind, &t.State, &t.BaseRevisionID, &t.Reason, &t.RequestedByActorID,
		&leaseID, &leasedBy, &leaseExp, &compRev, &t.ErrorMessage, &t.CreatedAt, &t.UpdatedAt,
	)
	if err == nil {
		t.LeaseID = leaseID.String
		t.LeasedByActorID = leasedBy.String
		t.LeaseExpiresAt = leaseExp.String
		t.CompletedRevisionID = compRev.String
		c.PendingAITask = &t
	}

	return &c, nil
}

func (s *Service) appendEventTx(ctx context.Context, tx *sql.Tx, caseID, revID, baseRevID string, actor *domain.Actor, evType, comment string, payload map[string]any, now string) error {
	var revArg, baseArg any
	if revID != "" {
		revArg = revID
	}
	if baseRevID != "" {
		baseArg = baseRevID
	}
	payloadStr := "{}"
	if payload != nil {
		payloadStr = encodeJSON(payload)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO case_events (id, case_id, revision_id, base_revision_id, actor_id, actor_kind, actor_name, origin_instance_id, event_type, comment, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id.New(), caseID, revArg, baseArg, actor.AccountID, string(actor.Kind), actor.DisplayName, s.instanceID, evType, strings.TrimSpace(comment), payloadStr, now)
	return err
}

package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

const defaultInboxGuideBody = `# Inbox Processing Guide

This living guide tells assistants how you want receipts and documents processed. It is editable by you and separate from built-in protocol instructions.

## Labels vs Metadata
- **User labels** are a **set** for broad categories (e.g. ` + "`car-expense`" + `, ` + "`fuel`" + `, ` + "`groceries`" + `, ` + "`tax`" + `).
- **Metadata** (` + "`facts.attributes`" + `) holds **key/value** facts (e.g. ` + "`utility.nmi`" + `, ` + "`card.last4`" + ` as a 4-digit string only, ` + "`vehicle.odometer`" + `, ` + "`fuel.litres`" + `, ` + "`service.address`" + `).
- Never store full card numbers or put a customer/service address into the merchant branch field.
- System labels (` + "`sys:*`" + `) reflect canonical workflow state and are managed by Records actions.

## Conventions
- Keep titles short and content-based (do not repeat merchant, branch, or date unless helpful).
- Normalize abbreviated merchant item names into ` + "`normalized_name`" + ` while preserving verbatim printed text in ` + "`observed_description`" + `.
- Do not assign a group or split unless the user, a guide, or a standing rule requests it.
`

// GuideTemplate is an explicitly selectable starter template for processing guides (#124).
type GuideTemplate struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

// GuideStarterTemplates returns built-in editable starter templates. Applying a
// template is always explicit and appends rather than silently overwriting user text.
func GuideStarterTemplates() []GuideTemplate {
	return []GuideTemplate{
		{
			ID:          "household_bills",
			Name:        "Household bills & utilities",
			Description: "Extract NMI, account references, billing period, and service vs merchant address roles.",
			Body: "## Household bills & utilities\n" +
				"- Extract `utility.nmi`, `utility.account_reference`, `billing.period_start`, `billing.period_end`, and `service.address` into metadata.\n" +
				"- Keep the customer supply address in `service.address` — never in merchant branch.\n" +
				"- Label with `utility` (and `electricity`, `gas`, or `water` as appropriate).\n",
		},
		{
			ID:          "shared_meals",
			Name:        "Shared meals & delivery",
			Description: "Itemise dishes, delivery fees, and discounts cleanly for per-item or overall splits.",
			Body: "## Shared meals & delivery\n" +
				"- Itemise every dish, beverage, and fee/delivery line separately (set `kind='delivery'` or `kind='fee'`).\n" +
				"- Record discounts as `kind='discount'` or `discount_minor`.\n" +
				"- Propose participants only when the user or notes specify a split.\n",
		},
		{
			ID:          "vehicle_fuel",
			Name:        "Vehicle & fuel expenses",
			Description: "Track fuel litres, odometer readings, and visible card last four digits.",
			Body: "## Vehicle & fuel expenses\n" +
				"- Label with `car-expense` and `fuel`.\n" +
				"- Extract `fuel.litres`, `vehicle.odometer` (with units), and `card.last4` (4-digit string only) into metadata.\n" +
				"- Never store full payment card numbers.\n",
		},
		{
			ID:          "business_expenses",
			Name:        "Business expenses",
			Description: "Capture tax amounts, invoice references, and reimbursable indicators.",
			Body: "## Business expenses\n" +
				"- Label with `business` (and `reimbursable` if noted).\n" +
				"- Ensure tax (`tax_minor`), invoice/reference number, and payment method are extracted.\n" +
				"- Ask a blocking question if business vs personal purpose is ambiguous.\n",
		},
	}
}

// GuideProposal represents a proposed edit to a living processing guide reviewed like a PR (#124).
type GuideProposal struct {
	ID                string           `json:"id"`
	NoteID            string           `json:"note_id"`
	BaseVersion       int64            `json:"base_version"`
	ProposalKind      string           `json:"proposal_kind"` // append | replace
	ProposedBody      string           `json:"proposed_body"`
	ResultBody        string           `json:"result_body,omitempty"`
	Diff              string           `json:"diff,omitempty"`
	Rationale         string           `json:"rationale,omitempty"`
	AuthorActorID     string           `json:"author_actor_id"`
	AuthorKind        domain.ActorKind `json:"author_kind"`
	AuthorName        string           `json:"author_name"`
	Status            string           `json:"status"` // pending | accepted | rejected
	ReviewedByActorID string           `json:"reviewed_by_actor_id,omitempty"`
	ReviewedAt        string           `json:"reviewed_at,omitempty"`
	CreatedAt         string           `json:"created_at"`
}

// GuideDocument represents the single living working document for a scope (#124).
type GuideDocument struct {
	NoteID         string                      `json:"note_id,omitempty"`
	ContextKind    string                      `json:"context_kind"` // queue | record | group | vendor | account
	TargetID       string                      `json:"target_id,omitempty"`
	Body           string                      `json:"body"`
	CurrentVersion int64                       `json:"current_version"`
	LegacyCount    int                         `json:"legacy_count,omitempty"`
	Versions       []domain.ContextNoteVersion `json:"versions,omitempty"`
	Proposals      []GuideProposal             `json:"proposals,omitempty"`
	UpdatedAt      string                      `json:"updated_at,omitempty"`
}

// SaveGuideInput updates the single living processing guide for a scope.
type SaveGuideInput struct {
	ContextKind     string `json:"context_kind"`
	TargetID        string `json:"target_id,omitempty"`
	Body            string `json:"body"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// ProposeGuideEditInput proposes an append or replacement edit to a processing guide.
type ProposeGuideEditInput struct {
	ContextKind  string `json:"context_kind,omitempty"`
	TargetID     string `json:"target_id,omitempty"`
	BaseVersion  int64  `json:"base_version"`
	ProposalKind string `json:"proposal_kind"` // append | replace
	ProposedBody string `json:"proposed_body"`
	Rationale    string `json:"rationale,omitempty"`
}

func normalizeGuideScope(contextKind, targetID string) (string, string, error) {
	ck := strings.ToLower(strings.TrimSpace(contextKind))
	if ck == "" {
		ck = "queue"
	}
	tid := strings.TrimSpace(targetID)
	switch ck {
	case "queue", "account":
		return ck, "", nil
	case "group", "record", "vendor":
		if tid == "" {
			return "", "", domain.ValidationError("missing_target_id", fmt.Sprintf("target_id is required for %s guide", ck), nil)
		}
		return ck, tid, nil
	default:
		return "", "", domain.ValidationError("invalid_context_kind", fmt.Sprintf("invalid guide context_kind %q", contextKind), nil)
	}
}

func applyGuideProposalBody(current, kind, proposed string) string {
	if kind == "append" {
		c := strings.TrimRight(current, "\n")
		p := strings.TrimSpace(proposed)
		if c == "" {
			return p + "\n"
		}
		if p == "" {
			return current
		}
		return c + "\n\n" + p + "\n"
	}
	return proposed
}

// DiffGuideText produces a compact deterministic line diff between oldText and newText.
func DiffGuideText(oldText, newText string) string {
	oldLines := strings.Split(strings.TrimRight(oldText, "\n"), "\n")
	newLines := strings.Split(strings.TrimRight(newText, "\n"), "\n")
	if strings.TrimSpace(oldText) == "" {
		oldLines = nil
	}
	if strings.TrimSpace(newText) == "" {
		newLines = nil
	}
	oldSet := map[string]int{}
	for _, l := range oldLines {
		oldSet[l]++
	}
	newSet := map[string]int{}
	for _, l := range newLines {
		newSet[l]++
	}
	var out []string
	i, j := 0, 0
	for i < len(oldLines) || j < len(newLines) {
		if i < len(oldLines) && j < len(newLines) && oldLines[i] == newLines[j] {
			out = append(out, "  "+oldLines[i])
			i++
			j++
			continue
		}
		if i < len(oldLines) && newSet[oldLines[i]] == 0 {
			out = append(out, "- "+oldLines[i])
			i++
			continue
		}
		if j < len(newLines) {
			out = append(out, "+ "+newLines[j])
			j++
			continue
		}
		out = append(out, "- "+oldLines[i])
		i++
	}
	return strings.Join(out, "\n")
}

// GetScopeGuide returns the single living untitled working document for a scope.
// Legacy titled notes in the scope are consolidated non-destructively in view.
// For the inbox (`queue`) scope, a useful editable starter guide is seeded once per account.
func (s *Records) GetScopeGuide(ctx context.Context, actor *domain.Actor, contextKind, targetID string) (*GuideDocument, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	ck, tid, err := normalizeGuideScope(contextKind, targetID)
	if err != nil {
		return nil, err
	}
	if ck == "group" {
		if err := requireGroupAccess(ctx, s.q, actor, tid); err != nil {
			return nil, err
		}
	}
	if ck == "record" {
		if _, _, err := requireCaseVisible(ctx, s.q, actor, tid); err != nil {
			return nil, err
		}
	}
	if ck == "vendor" && !s.vendorVisibleToActor(ctx, s.q, actor, tid) {
		return nil, domain.NotFoundError("vendor not found")
	}

	notes, err := s.ListNotesFiltered(ctx, actor, ListNotesFilter{
		ContextKind: ck,
		TargetID:    tid,
	})
	if err != nil {
		return nil, err
	}

	// Seed the editable default inbox guide ONCE per account when no inbox guide exists yet.
	if ck == "queue" && len(notes) == 0 && actor.Kind == domain.ActorHuman {
		if seeded, sErr := s.q.GetAccountDefaultGuideSeeded(ctx, actor.AccountID); sErr == nil && seeded == 0 {
			saved, saveErr := s.SaveScopeGuide(ctx, actor, SaveGuideInput{
				ContextKind: "queue",
				Body:        defaultInboxGuideBody,
			})
			if saveErr == nil {
				_ = s.q.MarkAccountDefaultGuideSeeded(ctx, actor.AccountID)
				return saved, nil
			}
		}
	}

	doc := &GuideDocument{
		ContextKind: ck,
		TargetID:    tid,
	}
	if len(notes) == 0 {
		return doc, nil
	}

	// If a canonical untitled guide already exists, use it exclusively (do not re-concatenate legacy titled notes).
	var primary *domain.ContextNote
	var untitledIdx = -1
	for i := range notes {
		if strings.TrimSpace(notes[i].Title) == "" {
			untitledIdx = i
			break
		}
	}
	if untitledIdx >= 0 {
		primary = &notes[untitledIdx]
		doc.NoteID = primary.ID
		doc.CurrentVersion = primary.CurrentVersion
		doc.UpdatedAt = primary.UpdatedAt
		doc.LegacyCount = len(notes) - 1
		doc.Body = primary.Body
	} else {
		// Consolidate legacy titled notes non-destructively in view until the user saves the unified guide.
		primary = &notes[0]
		legacy := notes[1:]
		doc.NoteID = primary.ID
		doc.CurrentVersion = primary.CurrentVersion
		doc.UpdatedAt = primary.UpdatedAt
		doc.LegacyCount = len(legacy)

		var bodyParts []string
		if strings.TrimSpace(primary.Body) != "" {
			if strings.TrimSpace(primary.Title) != "" {
				bodyParts = append(bodyParts, "## "+strings.TrimSpace(primary.Title)+"\n"+strings.TrimSpace(primary.Body))
			} else {
				bodyParts = append(bodyParts, strings.TrimSpace(primary.Body))
			}
		}
		for _, ln := range legacy {
			if strings.TrimSpace(ln.Body) == "" {
				continue
			}
			if strings.TrimSpace(ln.Title) != "" {
				bodyParts = append(bodyParts, "## "+strings.TrimSpace(ln.Title)+"\n"+strings.TrimSpace(ln.Body))
			} else {
				bodyParts = append(bodyParts, strings.TrimSpace(ln.Body))
			}
		}
		doc.Body = strings.Join(bodyParts, "\n\n")
	}

	if full, fErr := s.GetNote(ctx, actor, primary.ID); fErr == nil && full != nil {
		doc.Versions = full.Versions
	}
	propRows, pErr := s.q.ListGuideProposalsByNote(ctx, primary.ID)
	if pErr == nil {
		for _, pr := range propRows {
			resBody := applyGuideProposalBody(doc.Body, pr.ProposalKind, pr.ProposedBody)
			doc.Proposals = append(doc.Proposals, GuideProposal{
				ID:                pr.ID,
				NoteID:            pr.NoteID,
				BaseVersion:       pr.BaseVersion,
				ProposalKind:      pr.ProposalKind,
				ProposedBody:      pr.ProposedBody,
				ResultBody:        resBody,
				Diff:              DiffGuideText(doc.Body, resBody),
				Rationale:         pr.Rationale,
				AuthorActorID:     pr.AuthorActorID,
				AuthorKind:        domain.ActorKind(pr.AuthorKind),
				AuthorName:        pr.AuthorName,
				Status:            pr.Status,
				ReviewedByActorID: pr.ReviewedByActorID,
				ReviewedAt:        pr.ReviewedAt,
				CreatedAt:         pr.CreatedAt,
			})
		}
	}
	return doc, nil
}

// SaveScopeGuide saves the single living untitled processing guide for a scope as a new immutable version.
func (s *Records) SaveScopeGuide(ctx context.Context, actor *domain.Actor, in SaveGuideInput) (*GuideDocument, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	ck, tid, err := normalizeGuideScope(in.ContextKind, in.TargetID)
	if err != nil {
		return nil, err
	}
	var gidPtr *string
	if ck == "group" {
		gidPtr = &tid
	}
	// Reuse existing primary untitled guide note for this scope if one exists.
	existing, err := s.ListNotesFiltered(ctx, actor, ListNotesFilter{ContextKind: ck, TargetID: tid})
	if err != nil {
		return nil, err
	}
	noteID := ""
	for _, n := range existing {
		if strings.TrimSpace(n.Title) == "" {
			noteID = n.ID
			break
		}
	}
	// Preserve version continuity when converting a single legacy note; when multiple
	// legacy titled notes exist, create a new untitled guide so all originals stay intact.
	if noteID == "" && len(existing) == 1 {
		noteID = existing[0].ID
	}
	saved, err := s.UpsertNote(ctx, actor, UpsertNoteInput{
		ID:              noteID,
		GroupID:         gidPtr,
		ContextKind:     ck,
		TargetID:        tid,
		Title:           "",
		Body:            strings.TrimSpace(in.Body),
		ExpectedVersion: in.ExpectedVersion,
		AllowUntitled:   true,
	})
	if err != nil {
		return nil, err
	}
	if ck == "queue" {
		_ = s.q.MarkAccountDefaultGuideSeeded(ctx, actor.AccountID)
	}
	return s.GetScopeGuide(ctx, actor, saved.ContextKind, saved.TargetID)
}

// AppendGuideTemplate explicitly appends a built-in starter template to a scope's
// processing guide without overwriting existing user text.
func (s *Records) AppendGuideTemplate(ctx context.Context, actor *domain.Actor, contextKind, targetID, templateID string) (*GuideDocument, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	templateID = strings.TrimSpace(templateID)
	var tpl *GuideTemplate
	for _, t := range GuideStarterTemplates() {
		if t.ID == templateID {
			tc := t
			tpl = &tc
			break
		}
	}
	if tpl == nil {
		return nil, domain.ValidationError("invalid_template", fmt.Sprintf("unknown guide starter template %q", templateID), nil)
	}
	doc, err := s.GetScopeGuide(ctx, actor, contextKind, targetID)
	if err != nil {
		return nil, err
	}
	newBody := applyGuideProposalBody(doc.Body, "append", tpl.Body)
	var exp *int64
	if doc.NoteID != "" {
		v := doc.CurrentVersion
		exp = &v
	}
	return s.SaveScopeGuide(ctx, actor, SaveGuideInput{
		ContextKind:     doc.ContextKind,
		TargetID:        doc.TargetID,
		Body:            newBody,
		ExpectedVersion: exp,
	})
}

// RestoreGuideVersion restores a historical version of a processing guide as a NEW immutable revision.
func (s *Records) RestoreGuideVersion(ctx context.Context, actor *domain.Actor, noteID string, version int64, expectedVersion *int64) (*GuideDocument, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	note, err := s.GetNote(ctx, actor, noteID)
	if err != nil {
		return nil, err
	}
	vRow, err := s.q.GetContextNoteVersionByNumber(ctx, sqlc.GetContextNoteVersionByNumberParams{
		NoteID:  note.ID,
		Version: version,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("guide version not found")
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.UpsertNote(ctx, actor, UpsertNoteInput{
		ID:              note.ID,
		GroupID:         note.GroupID,
		ContextKind:     note.ContextKind,
		TargetID:        note.TargetID,
		Title:           "",
		Body:            vRow.Body,
		ExpectedVersion: expectedVersion,
		AllowUntitled:   true,
	}); err != nil {
		return nil, err
	}
	return s.GetScopeGuide(ctx, actor, note.ContextKind, note.TargetID)
}

// ProposeGuideEdit creates a PR-style pending edit proposal against a processing guide.
// Agents and humans may propose edits without silently overwriting standing guidance.
func (s *Records) ProposeGuideEdit(ctx context.Context, actor *domain.Actor, noteID string, in ProposeGuideEditInput) (*GuideProposal, error) {
	if actor == nil {
		return nil, domain.UnauthorizedError("authentication required")
	}
	if actor.Kind != domain.ActorHuman {
		if err := requireScope(actor, domain.ScopeProposalsWrite); err != nil {
			return nil, err
		}
	}
	kind := strings.ToLower(strings.TrimSpace(in.ProposalKind))
	if kind != "append" && kind != "replace" {
		return nil, domain.ValidationError("invalid_proposal_kind", "proposal_kind must be append or replace", nil)
	}
	if strings.TrimSpace(in.ProposedBody) == "" {
		return nil, domain.ValidationError("missing_proposed_body", "proposed_body is required", nil)
	}
	noteID = strings.TrimSpace(noteID)
	var note *domain.ContextNote
	if noteID == "" {
		if strings.TrimSpace(in.ContextKind) == "" {
			return nil, domain.ValidationError("missing_note_or_scope", "note_id or context_kind is required", nil)
		}
		ck, tid, err := normalizeGuideScope(in.ContextKind, in.TargetID)
		if err != nil {
			return nil, err
		}
		scopeKind := "account"
		ownerID := actor.AccountID
		var cleanGID *string
		switch ck {
		case "group":
			if err := requireGroupAccess(ctx, s.q, actor, tid); err != nil {
				return nil, err
			}
			scopeKind = "group"
			g := tid
			cleanGID = &g
		case "record":
			own, sc, err := requireCaseVisible(ctx, s.q, actor, tid)
			if err != nil {
				return nil, err
			}
			ownerID = own
			if sc.Kind == domain.ScopeGroup && sc.GroupID != "" {
				scopeKind = "group"
				g := sc.GroupID
				cleanGID = &g
			}
		case "vendor":
			v, err := s.q.GetVendorVisibility(ctx, tid)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, domain.NotFoundError("vendor not found")
			}
			if err != nil {
				return nil, err
			}
			if v.GroupID.Valid && v.GroupID.String != "" {
				if err := requireGroupAccess(ctx, s.q, actor, v.GroupID.String); err != nil {
					return nil, err
				}
				scopeKind = "group"
				g := v.GroupID.String
				cleanGID = &g
			} else if v.OwnerAccountID != actor.AccountID {
				return nil, domain.NotFoundError("vendor not found")
			}
			ownerID = v.OwnerAccountID
		}
		// Reuse existing note for this scope if one exists; otherwise insert a v0 untitled anchor.
		existing, err := s.ListNotesFiltered(ctx, actor, ListNotesFilter{ContextKind: ck, TargetID: tid})
		if err != nil {
			return nil, err
		}
		if len(existing) > 0 {
			chosen := existing[0].ID
			for _, n := range existing {
				if strings.TrimSpace(n.Title) == "" {
					chosen = n.ID
					break
				}
			}
			note, err = s.GetNote(ctx, actor, chosen)
			if err != nil {
				return nil, err
			}
		} else {
			now := nowUTC()
			anchorID := id.New()
			if err := s.q.InsertContextNote(ctx, sqlc.InsertContextNoteParams{
				ID:               anchorID,
				ScopeKind:        scopeKind,
				ContextKind:      ck,
				TargetID:         tid,
				OwnerAccountID:   ownerID,
				GroupID:          nullStrPtr(cleanGID),
				Title:            "",
				Body:             "",
				CurrentVersion:   0,
				UpdatedByActorID: actor.AccountID,
				CreatedAt:        now,
				UpdatedAt:        now,
			}); err != nil {
				return nil, fmt.Errorf("create guide anchor: %w", err)
			}
			note, err = s.GetNote(ctx, actor, anchorID)
			if err != nil {
				return nil, err
			}
		}
	} else {
		var err error
		note, err = s.GetNote(ctx, actor, noteID)
		if err != nil {
			return nil, err
		}
	}
	baseVer := in.BaseVersion
	if baseVer <= 0 && note.CurrentVersion > 0 {
		baseVer = note.CurrentVersion
	}
	if baseVer != note.CurrentVersion {
		return nil, domain.ConflictError("guide_version_conflict", fmt.Sprintf("proposal base_version %d is stale (current is %d)", baseVer, note.CurrentVersion), map[string]any{
			"current_version": note.CurrentVersion,
		})
	}
	now := nowUTC()
	pid := id.New()
	if err := s.q.InsertGuideProposal(ctx, sqlc.InsertGuideProposalParams{
		ID:            pid,
		NoteID:        note.ID,
		BaseVersion:   baseVer,
		ProposalKind:  kind,
		ProposedBody:  strings.TrimSpace(in.ProposedBody),
		Rationale:     strings.TrimSpace(in.Rationale),
		AuthorActorID: actor.AccountID,
		AuthorKind:    string(actor.Kind),
		AuthorName:    actor.DisplayName,
		CreatedAt:     now,
	}); err != nil {
		return nil, err
	}
	resBody := applyGuideProposalBody(note.Body, kind, strings.TrimSpace(in.ProposedBody))
	return &GuideProposal{
		ID:            pid,
		NoteID:        note.ID,
		BaseVersion:   baseVer,
		ProposalKind:  kind,
		ProposedBody:  strings.TrimSpace(in.ProposedBody),
		ResultBody:    resBody,
		Diff:          DiffGuideText(note.Body, resBody),
		Rationale:     strings.TrimSpace(in.Rationale),
		AuthorActorID: actor.AccountID,
		AuthorKind:    actor.Kind,
		AuthorName:    actor.DisplayName,
		Status:        "pending",
		CreatedAt:     now,
	}, nil
}

// AcceptGuideProposal applies a pending guide proposal as a new immutable version
// if and only if its base_version still matches the guide's current version.
func (s *Records) AcceptGuideProposal(ctx context.Context, actor *domain.Actor, proposalID string) (*GuideDocument, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	pr, err := s.q.GetGuideProposalByID(ctx, proposalID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("guide proposal not found")
	}
	if err != nil {
		return nil, err
	}
	if pr.Status != "pending" {
		return nil, domain.ConflictError("proposal_already_reviewed", fmt.Sprintf("proposal is already %s", pr.Status), nil)
	}
	note, err := s.GetNote(ctx, actor, pr.NoteID)
	if err != nil {
		return nil, err
	}
	if pr.BaseVersion != note.CurrentVersion {
		return nil, domain.ConflictError("guide_version_conflict", fmt.Sprintf("proposal base_version %d is stale (current is %d); reject and re-propose against the latest guide", pr.BaseVersion, note.CurrentVersion), map[string]any{
			"current_version": note.CurrentVersion,
		})
	}
	newBody := applyGuideProposalBody(note.Body, pr.ProposalKind, pr.ProposedBody)
	expected := pr.BaseVersion
	if _, err := s.UpsertNote(ctx, actor, UpsertNoteInput{
		ID:              note.ID,
		GroupID:         note.GroupID,
		ContextKind:     note.ContextKind,
		TargetID:        note.TargetID,
		Title:           "",
		Body:            newBody,
		ExpectedVersion: &expected,
		AllowUntitled:   true,
	}); err != nil {
		return nil, err
	}
	if err := s.q.UpdateGuideProposalStatus(ctx, sqlc.UpdateGuideProposalStatusParams{
		Status:            "accepted",
		ReviewedByActorID: nullStr(actor.AccountID),
		ReviewedAt:        nullStr(nowUTC()),
		ID:                pr.ID,
	}); err != nil {
		return nil, err
	}
	return s.GetScopeGuide(ctx, actor, note.ContextKind, note.TargetID)
}

// RejectGuideProposal marks a pending guide proposal as rejected without altering the guide.
func (s *Records) RejectGuideProposal(ctx context.Context, actor *domain.Actor, proposalID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	pr, err := s.q.GetGuideProposalByID(ctx, proposalID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("guide proposal not found")
	}
	if err != nil {
		return err
	}
	if _, err := s.GetNote(ctx, actor, pr.NoteID); err != nil {
		return err
	}
	if pr.Status != "pending" {
		return domain.ConflictError("proposal_already_reviewed", fmt.Sprintf("proposal is already %s", pr.Status), nil)
	}
	return s.q.UpdateGuideProposalStatus(ctx, sqlc.UpdateGuideProposalStatusParams{
		Status:            "rejected",
		ReviewedByActorID: nullStr(actor.AccountID),
		ReviewedAt:        nullStr(nowUTC()),
		ID:                pr.ID,
	})
}

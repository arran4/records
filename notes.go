package records

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type UpsertNoteInput struct {
	ID              string  `json:"id,omitempty"`
	GroupID         *string `json:"group_id,omitempty"`
	ContextKind     string  `json:"context_kind,omitempty"` // account | group | vendor | record | queue
	TargetID        string  `json:"target_id,omitempty"`
	Title           string  `json:"title"`
	Body            string  `json:"body"`
	ExpectedVersion *int64  `json:"expected_version,omitempty"`
	AllowUntitled   bool    `json:"-"`
}

type ListNotesFilter struct {
	GroupID     string
	ContextKind string
	TargetID    string
}

type UpsertRuleInput struct {
	ID      string  `json:"id,omitempty"`
	GroupID *string `json:"group_id,omitempty"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
	Enabled *bool   `json:"enabled,omitempty"`
}

func effectiveContextKind(scopeKind, contextKind string) string {
	ck := strings.ToLower(strings.TrimSpace(contextKind))
	if ck != "" {
		return ck
	}
	if scopeKind == "group" {
		return "group"
	}
	return "account"
}

func noteFromRow(idStr, scopeKind, contextKind, targetID, ownerAccountID string, groupID sql.NullString, title, body string, currentVersion int64, createdAt, updatedAt string) domain.ContextNote {
	ck := effectiveContextKind(scopeKind, contextKind)
	tid := strings.TrimSpace(targetID)
	if tid == "" && ck == "group" && groupID.Valid {
		tid = groupID.String
	}
	if currentVersion < 0 {
		currentVersion = 0
	}
	n := domain.ContextNote{
		ID:             idStr,
		ScopeKind:      scopeKind,
		ContextKind:    ck,
		TargetID:       tid,
		OwnerAccountID: ownerAccountID,
		Title:          title,
		Body:           body,
		CurrentVersion: currentVersion,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
	if groupID.Valid && groupID.String != "" {
		g := groupID.String
		n.GroupID = &g
	}
	return n
}

func (s *Records) noteVisibleToActor(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, n domain.ContextNote) bool {
	if n.GroupID != nil && *n.GroupID != "" {
		if !actor.CanAccessGroup(*n.GroupID) {
			return false
		}
	} else if !actor.CanAccessUncategorized() {
		return false
	}
	if n.ContextKind == "record" && n.TargetID != "" {
		if _, _, err := requireCaseVisible(ctx, q, actor, n.TargetID); err != nil {
			return false
		}
	}
	if n.ContextKind == "vendor" && n.TargetID != "" {
		if !s.vendorVisibleToActor(ctx, q, actor, n.TargetID) {
			return false
		}
	}
	return true
}

func (s *Records) vendorVisibleToActor(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, vendorID string) bool {
	v, err := q.GetVendorVisibility(ctx, vendorID)
	if err != nil {
		return false
	}
	if v.GroupID.Valid && v.GroupID.String != "" {
		return actor.CanAccessGroup(v.GroupID.String) && requireGroupAccess(ctx, q, actor, v.GroupID.String) == nil
	}
	return actor.CanAccessUncategorized() && v.OwnerAccountID == actor.AccountID
}

func (s *Records) ListNotes(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.ContextNote, error) {
	return s.ListNotesFiltered(ctx, actor, ListNotesFilter{GroupID: groupID})
}

func (s *Records) ListNotesFiltered(ctx context.Context, actor *domain.Actor, f ListNotesFilter) ([]domain.ContextNote, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	groupID := strings.TrimSpace(f.GroupID)
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}
	ckFilter := strings.ToLower(strings.TrimSpace(f.ContextKind))
	tidFilter := strings.TrimSpace(f.TargetID)
	if ckFilter != "" {
		switch ckFilter {
		case "account", "group", "vendor", "record", "queue":
		default:
			return nil, domain.ValidationError("invalid_context_kind", fmt.Sprintf("invalid context_kind %q", f.ContextKind), nil)
		}
	}
	rows, err := s.q.ListVisibleNotes(ctx, sqlc.ListVisibleNotesParams{
		OwnerAccountID: actor.AccountID,
		AccountID:      nullStr(actor.AccountID),
	})
	if err != nil {
		return nil, err
	}

	var out []domain.ContextNote
	for _, r := range rows {
		n := noteFromRow(r.ID, r.ScopeKind, r.ContextKind, r.TargetID, r.OwnerAccountID, r.GroupID, r.Title, r.Body, r.CurrentVersion, r.CreatedAt, r.UpdatedAt)
		if !s.noteVisibleToActor(ctx, s.q, actor, n) {
			continue
		}
		if groupID != "" && (n.GroupID == nil || *n.GroupID != groupID) {
			continue
		}
		if ckFilter != "" && n.ContextKind != ckFilter {
			continue
		}
		if tidFilter != "" && n.TargetID != tidFilter {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// GetNote returns a single visible contextual note together with its immutable version history.
func (s *Records) GetNote(ctx context.Context, actor *domain.Actor, noteID string) (*domain.ContextNote, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	noteID = strings.TrimSpace(noteID)
	if noteID == "" {
		return nil, domain.NotFoundError("note not found")
	}
	r, err := s.q.GetContextNoteByID(ctx, noteID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("note not found")
	}
	if err != nil {
		return nil, err
	}
	n := noteFromRow(r.ID, r.ScopeKind, r.ContextKind, r.TargetID, r.OwnerAccountID, r.GroupID, r.Title, r.Body, r.CurrentVersion, r.CreatedAt, r.UpdatedAt)
	if n.GroupID != nil && *n.GroupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, *n.GroupID); err != nil {
			return nil, domain.NotFoundError("note not found")
		}
	} else if n.OwnerAccountID != actor.AccountID {
		return nil, domain.NotFoundError("note not found")
	}
	if !s.noteVisibleToActor(ctx, s.q, actor, n) {
		return nil, domain.NotFoundError("note not found")
	}

	vRows, err := s.q.ListContextNoteVersions(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	n.Versions = make([]domain.ContextNoteVersion, 0, len(vRows))
	for _, vr := range vRows {
		n.Versions = append(n.Versions, domain.ContextNoteVersion{
			ID:            vr.ID,
			NoteID:        vr.NoteID,
			Version:       vr.Version,
			Title:         vr.Title,
			Body:          vr.Body,
			AuthorActorID: vr.AuthorActorID,
			AuthorName:    vr.AuthorName,
			CreatedAt:     vr.CreatedAt,
		})
	}
	return &n, nil
}

// ResolveContextualNotes returns visible notes applicable to the given context,
// deduplicated by ID and ordered deterministically by specificity:
// record > vendor > group > queue > account.
func (s *Records) ResolveContextualNotes(ctx context.Context, actor *domain.Actor, scopeKind, groupID, vendorID, caseID string, includeQueue bool) ([]domain.ContextNote, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	all, err := s.ListNotesFiltered(ctx, actor, ListNotesFilter{})
	if err != nil {
		return nil, err
	}
	type ranked struct {
		rank int
		note domain.ContextNote
	}
	// Once a canonical untitled processing guide exists for a scope, legacy titled
	// notes in that same scope are superseded and must not continue independently
	// influencing agent processing context (#124).
	supersededScopes := map[string]bool{}
	for _, n := range all {
		if strings.TrimSpace(n.Title) == "" {
			supersededScopes[noteScopeKey(n)] = true
		}
	}
	seen := map[string]bool{}
	var matches []ranked
	for _, n := range all {
		if seen[n.ID] {
			continue
		}
		if strings.TrimSpace(n.Title) != "" && supersededScopes[noteScopeKey(n)] {
			continue
		}
		rank := 0
		switch n.ContextKind {
		case "record":
			if caseID != "" && n.TargetID == caseID {
				rank = 1
			}
		case "vendor":
			if vendorID != "" && n.TargetID == vendorID {
				rank = 2
			}
		case "group":
			if groupID != "" && ((n.GroupID != nil && *n.GroupID == groupID) || n.TargetID == groupID) {
				rank = 3
			}
		case "queue":
			if includeQueue && (n.GroupID == nil || *n.GroupID == "" || (groupID != "" && *n.GroupID == groupID)) {
				rank = 4
			}
		case "account":
			if n.GroupID == nil || *n.GroupID == "" {
				rank = 5
			}
		}
		if rank > 0 {
			seen[n.ID] = true
			matches = append(matches, ranked{rank: rank, note: n})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		return matches[i].note.UpdatedAt > matches[j].note.UpdatedAt
	})
	out := make([]domain.ContextNote, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.note)
	}
	return out, nil
}

func filterSupersededNotes(notes []domain.ContextNote) []domain.ContextNote {
	supersededScopes := map[string]bool{}
	for _, n := range notes {
		if strings.TrimSpace(n.Title) == "" {
			supersededScopes[noteScopeKey(n)] = true
		}
	}
	if len(supersededScopes) == 0 {
		return notes
	}
	out := make([]domain.ContextNote, 0, len(notes))
	for _, n := range notes {
		if strings.TrimSpace(n.Title) != "" && supersededScopes[noteScopeKey(n)] {
			continue
		}
		out = append(out, n)
	}
	return out
}

func noteScopeKey(n domain.ContextNote) string {
	tid := n.TargetID
	if n.ContextKind == "group" && tid == "" && n.GroupID != nil {
		tid = *n.GroupID
	}
	gid := ""
	if n.GroupID != nil {
		gid = *n.GroupID
	}
	return n.ContextKind + "\x00" + gid + "\x00" + tid
}

func (s *Records) UpsertNote(ctx context.Context, actor *domain.Actor, in UpsertNoteInput) (*domain.ContextNote, error) {
	var out *domain.ContextNote
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		var txErr error
		out, txErr = s.upsertNoteTx(ctx, q, actor, in)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Records) upsertNoteTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, in UpsertNoteInput) (*domain.ContextNote, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	if !in.AllowUntitled {
		if in.Title == "" && in.Body == "" {
			return nil, domain.ValidationError("invalid_note", "title or body is required", nil)
		}
		if in.Title == "" {
			in.Title = "Context note"
		}
	}

	ck := strings.ToLower(strings.TrimSpace(in.ContextKind))
	tid := strings.TrimSpace(in.TargetID)
	scopeKind := "account"
	var cleanGID *string
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		cleanGID = &g
	}
	if ck == "" {
		if cleanGID != nil {
			ck = "group"
		} else {
			ck = "account"
		}
	}
	switch ck {
	case "account":
		if cleanGID != nil {
			scopeKind = "group"
		}
		tid = ""
	case "queue":
		if cleanGID != nil {
			if err := requireGroupAccess(ctx, q, actor, *cleanGID); err != nil {
				return nil, err
			}
			scopeKind = "group"
		}
		tid = ""
	case "group":
		if cleanGID == nil && tid != "" {
			g := tid
			cleanGID = &g
		}
		if cleanGID == nil {
			return nil, domain.ValidationError("invalid_note", "group_id or target_id is required for group notes", nil)
		}
		if err := requireGroupAccess(ctx, q, actor, *cleanGID); err != nil {
			return nil, err
		}
		scopeKind = "group"
		tid = *cleanGID
	case "record":
		if tid == "" {
			return nil, domain.ValidationError("invalid_note", "target_id (record id) is required for record notes", nil)
		}
		_, sc, err := requireCaseVisible(ctx, q, actor, tid)
		if err != nil {
			return nil, err
		}
		if sc.Kind == domain.ScopeGroup && sc.GroupID != "" {
			g := sc.GroupID
			cleanGID = &g
			scopeKind = "group"
		} else {
			cleanGID = nil
			scopeKind = "account"
		}
	case "vendor":
		if tid == "" {
			return nil, domain.ValidationError("invalid_note", "target_id (vendor id) is required for vendor notes", nil)
		}
		v, err := q.GetVendorVisibility(ctx, tid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("vendor not found")
		}
		if err != nil {
			return nil, err
		}
		if v.GroupID.Valid && v.GroupID.String != "" {
			if err := requireGroupAccess(ctx, q, actor, v.GroupID.String); err != nil {
				return nil, err
			}
			g := v.GroupID.String
			cleanGID = &g
			scopeKind = "group"
		} else if v.OwnerAccountID != actor.AccountID {
			return nil, domain.NotFoundError("vendor not found")
		} else {
			cleanGID = nil
			scopeKind = "account"
		}
	default:
		return nil, domain.ValidationError("invalid_context_kind", fmt.Sprintf("invalid context_kind %q (use account, group, vendor, record, or queue)", in.ContextKind), nil)
	}

	if scopeKind == "group" && cleanGID != nil {
		if err := requireGroupAccess(ctx, q, actor, *cleanGID); err != nil {
			return nil, err
		}
	}

	now := nowUTC()
	if in.ID != "" {
		existing, err := q.GetContextNoteScope(ctx, in.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("note not found")
		}
		if err != nil {
			return nil, err
		}
		if existing.GroupID.Valid && existing.GroupID.String != "" {
			if err := requireGroupAccess(ctx, q, actor, existing.GroupID.String); err != nil {
				return nil, err
			}
		} else if existing.OwnerAccountID != actor.AccountID {
			return nil, domain.NotFoundError("note not found")
		}
		if in.ExpectedVersion != nil && existing.CurrentVersion != *in.ExpectedVersion {
			return nil, domain.ConflictError("note_version_conflict", "note was modified by someone else; reload and retry", map[string]any{
				"current_version": existing.CurrentVersion,
			})
		}

		// Preserve existing context target when caller only updates title/body without specifying context_kind/target_id.
		effCK := ck
		effTID := tid
		if strings.TrimSpace(in.ContextKind) == "" && strings.TrimSpace(in.TargetID) == "" && existing.ContextKind != "" {
			effCK = existing.ContextKind
			effTID = existing.TargetID
		}

		rowsAffected, err := q.UpdateContextNoteVersioned(ctx, sqlc.UpdateContextNoteVersionedParams{
			Title:            in.Title,
			Body:             in.Body,
			ContextKind:      effCK,
			TargetID:         effTID,
			UpdatedByActorID: actor.AccountID,
			UpdatedAt:        now,
			ID:               in.ID,
			CurrentVersion:   existing.CurrentVersion,
		})
		if err != nil {
			return nil, err
		}
		if rowsAffected != 1 {
			return nil, domain.ConflictError("note_version_conflict", "note was modified concurrently; reload and retry", nil)
		}
		nextVer := existing.CurrentVersion + 1
		if err := q.InsertContextNoteVersion(ctx, sqlc.InsertContextNoteVersionParams{
			ID:            id.New(),
			NoteID:        in.ID,
			Version:       nextVer,
			Title:         in.Title,
			Body:          in.Body,
			AuthorActorID: actor.AccountID,
			AuthorName:    actor.DisplayName,
			CreatedAt:     now,
		}); err != nil {
			return nil, fmt.Errorf("insert note version: %w", err)
		}
		n := noteFromRow(in.ID, existing.ScopeKind, effCK, effTID, existing.OwnerAccountID, existing.GroupID, in.Title, in.Body, nextVer, now, now)
		return &n, nil
	}

	nid := id.New()
	if err := q.InsertContextNote(ctx, sqlc.InsertContextNoteParams{
		ID:               nid,
		ScopeKind:        scopeKind,
		ContextKind:      ck,
		TargetID:         tid,
		OwnerAccountID:   actor.AccountID,
		GroupID:          nullStrPtr(cleanGID),
		Title:            in.Title,
		Body:             in.Body,
		CurrentVersion:   1,
		UpdatedByActorID: actor.AccountID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}); err != nil {
		return nil, fmt.Errorf("insert note: %w", err)
	}
	if err := q.InsertContextNoteVersion(ctx, sqlc.InsertContextNoteVersionParams{
		ID:            id.New(),
		NoteID:        nid,
		Version:       1,
		Title:         in.Title,
		Body:          in.Body,
		AuthorActorID: actor.AccountID,
		AuthorName:    actor.DisplayName,
		CreatedAt:     now,
	}); err != nil {
		return nil, fmt.Errorf("insert note version: %w", err)
	}
	n := noteFromRow(nid, scopeKind, ck, tid, actor.AccountID, nullStrPtr(cleanGID), in.Title, in.Body, 1, now, now)
	return &n, nil
}

func (s *Records) ListRules(ctx context.Context, actor *domain.Actor, groupID string) ([]domain.StandingRule, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}
	rows, err := s.q.ListVisibleRules(ctx, sqlc.ListVisibleRulesParams{
		OwnerAccountID: actor.AccountID,
		AccountID:      nullStr(actor.AccountID),
	})
	if err != nil {
		return nil, err
	}

	var out []domain.StandingRule
	for _, r := range rows {
		rule := domain.StandingRule{
			ID:             r.ID,
			ScopeKind:      r.ScopeKind,
			OwnerAccountID: r.OwnerAccountID,
			Title:          r.Title,
			Body:           r.Body,
			Enabled:        r.Enabled != 0,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		}
		if r.GroupID.Valid && r.GroupID.String != "" {
			if !actor.CanAccessGroup(r.GroupID.String) {
				continue
			}
			if groupID != "" && r.GroupID.String != groupID {
				continue
			}
			g := r.GroupID.String
			rule.GroupID = &g
		} else if !actor.CanAccessUncategorized() {
			continue
		}
		out = append(out, rule)
	}
	return out, nil
}

func (s *Records) UpsertRule(ctx context.Context, actor *domain.Actor, in UpsertRuleInput) (*domain.StandingRule, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	if in.Title == "" || in.Body == "" {
		return nil, domain.ValidationError("invalid_rule", "title and body are required", nil)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	var enabledInt int64
	if enabled {
		enabledInt = 1
	}

	scopeKind := "account"
	var cleanGID *string
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.q, actor, g); err != nil {
			return nil, err
		}
		scopeKind = "group"
		cleanGID = &g
	}

	now := nowUTC()
	if in.ID != "" {
		existing, err := s.q.GetStandingRuleScope(ctx, in.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.NotFoundError("rule not found")
		}
		if err != nil {
			return nil, err
		}
		if existing.GroupID.Valid && existing.GroupID.String != "" {
			if err := requireGroupAccess(ctx, s.q, actor, existing.GroupID.String); err != nil {
				return nil, err
			}
		} else if existing.OwnerAccountID != actor.AccountID {
			return nil, domain.NotFoundError("rule not found")
		}
		if err := s.q.UpdateStandingRule(ctx, sqlc.UpdateStandingRuleParams{
			Title:            in.Title,
			Body:             in.Body,
			Enabled:          enabledInt,
			UpdatedByActorID: actor.AccountID,
			UpdatedAt:        now,
			ID:               in.ID,
		}); err != nil {
			return nil, err
		}
		return &domain.StandingRule{
			ID:             in.ID,
			ScopeKind:      scopeKind,
			OwnerAccountID: existing.OwnerAccountID,
			GroupID:        cleanGID,
			Title:          in.Title,
			Body:           in.Body,
			Enabled:        enabled,
			CreatedAt:      now,
			UpdatedAt:      now,
		}, nil
	}

	rid := id.New()
	if err := s.q.InsertStandingRule(ctx, sqlc.InsertStandingRuleParams{
		ID:               rid,
		ScopeKind:        scopeKind,
		OwnerAccountID:   actor.AccountID,
		GroupID:          nullStrPtr(cleanGID),
		Title:            in.Title,
		Body:             in.Body,
		Enabled:          enabledInt,
		UpdatedByActorID: actor.AccountID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}); err != nil {
		return nil, fmt.Errorf("insert rule: %w", err)
	}
	return &domain.StandingRule{
		ID:             rid,
		ScopeKind:      scopeKind,
		OwnerAccountID: actor.AccountID,
		GroupID:        cleanGID,
		Title:          in.Title,
		Body:           in.Body,
		Enabled:        enabled,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

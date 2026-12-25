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
	"github.com/arran4/records/internal/money"
)

type CreateContactInput struct {
	DisplayName     string `json:"display_name"`
	Email           string `json:"email,omitempty"`
	Phone           string `json:"phone,omitempty"`
	Notes           string `json:"notes,omitempty"`
	LinkedAccountID string `json:"linked_account_id,omitempty"`
}

func (s *Records) ListContacts(ctx context.Context, actor *domain.Actor) ([]domain.Contact, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	rows, err := s.q.ListContactsByOwner(ctx, actor.AccountID)
	if err != nil {
		return nil, err
	}
	sourcesByContact := map[string][]string{}
	if srcRows, sErr := s.q.ListActiveContactSourcesByOwner(ctx, actor.AccountID); sErr == nil {
		for _, sr := range srcRows {
			sourcesByContact[sr.ContactID] = append(sourcesByContact[sr.ContactID], sr.CaseID)
		}
	}
	out := make([]domain.Contact, 0, len(rows))
	for _, r := range rows {
		st := r.Status
		if st == "" {
			st = "active"
		}
		srcs := sourcesByContact[r.ID]
		out = append(out, domain.Contact{
			ID:              r.ID,
			OwnerAccountID:  r.OwnerAccountID,
			LinkedAccountID: r.LinkedAccountID,
			DisplayName:     r.DisplayName,
			Email:           r.Email,
			Phone:           r.Phone,
			Notes:           r.Notes,
			Status:          st,
			SourceCaseIDs:   srcs,
			CanDelete:       st == "provisional" && len(srcs) == 0,
			CreatedAt:       r.CreatedAt,
			UpdatedAt:       r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Records) CreateContact(ctx context.Context, actor *domain.Actor, in CreateContactInput) (*domain.Contact, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	in.Phone = strings.TrimSpace(in.Phone)
	in.Notes = strings.TrimSpace(in.Notes)
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_contact", "display_name is required", nil)
	}
	if in.LinkedAccountID != "" {
		exists, err := s.q.CountAccountByID(ctx, in.LinkedAccountID)
		if err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, domain.ValidationError("invalid_linked_account", "linked_account_id does not exist", nil)
		}
	}

	now := nowUTC()
	cid := id.New()
	if err := s.q.InsertContact(ctx, sqlc.InsertContactParams{
		ID:              cid,
		OwnerAccountID:  actor.AccountID,
		LinkedAccountID: nullStr(in.LinkedAccountID),
		DisplayName:     in.DisplayName,
		Email:           in.Email,
		Phone:           in.Phone,
		Notes:           in.Notes,
		Status:          "active",
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		return nil, fmt.Errorf("insert contact: %w", err)
	}
	return &domain.Contact{
		ID:              cid,
		OwnerAccountID:  actor.AccountID,
		LinkedAccountID: in.LinkedAccountID,
		DisplayName:     in.DisplayName,
		Email:           in.Email,
		Phone:           in.Phone,
		Notes:           in.Notes,
		Status:          "active",
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

// LinkContactToAccount explicitly links (or unlinks when accountID is empty)
// an owner's contact to an existing real account. Never silently matches by
// name/email and never sends invitations (#125).
func (s *Records) LinkContactToAccount(ctx context.Context, actor *domain.Actor, contactID, accountID string) (*domain.Contact, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	contactID = strings.TrimSpace(contactID)
	accountID = strings.TrimSpace(accountID)
	if contactID == "" {
		return nil, domain.NotFoundError("contact not found")
	}
	if _, err := s.q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
		ID:             contactID,
		OwnerAccountID: actor.AccountID,
	}); errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("contact not found")
	} else if err != nil {
		return nil, err
	}
	if accountID != "" {
		exists, err := s.q.CountAccountByID(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, domain.ValidationError("invalid_linked_account", "linked_account_id does not exist", nil)
		}
	}
	now := nowUTC()
	if err := s.q.UpdateContactLink(ctx, sqlc.UpdateContactLinkParams{
		LinkedAccountID: nullStr(accountID),
		UpdatedAt:       now,
		ID:              contactID,
		OwnerAccountID:  actor.AccountID,
	}); err != nil {
		return nil, err
	}
	return s.getContactByID(ctx, actor, contactID)
}

// PromoteProvisionalContact promotes a provisional contact to an active contact
// in place on the same ID so all existing record references stay valid. Never
// sends invitations (#125).
func (s *Records) PromoteProvisionalContact(ctx context.Context, actor *domain.Actor, contactID string) (*domain.Contact, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	contactID = strings.TrimSpace(contactID)
	row, err := s.q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
		ID:             contactID,
		OwnerAccountID: actor.AccountID,
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && row.Status == "deleted") {
		return nil, domain.NotFoundError("contact not found")
	} else if err != nil {
		return nil, err
	}
	if err := s.q.PromoteContact(ctx, sqlc.PromoteContactParams{
		UpdatedAt:      nowUTC(),
		ID:             contactID,
		OwnerAccountID: actor.AccountID,
	}); err != nil {
		return nil, err
	}
	return s.getContactByID(ctx, actor, contactID)
}

// MatchProvisionalContact explicitly resolves an unaccepted provisional contact
// into an existing active contact owned by actor, preserving canonical references
// via a merged tombstone and migrating source links without mutating the target (#125).
func (s *Records) MatchProvisionalContact(ctx context.Context, actor *domain.Actor, provisionalID, targetContactID string) (*domain.Contact, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	provisionalID = strings.TrimSpace(provisionalID)
	targetContactID = strings.TrimSpace(targetContactID)
	if provisionalID == "" || targetContactID == "" {
		return nil, domain.ValidationError("invalid_match", "provisional and target contact IDs are required", nil)
	}
	if provisionalID == targetContactID {
		return nil, domain.ValidationError("invalid_match", "cannot match a contact to itself", nil)
	}
	var out *domain.Contact
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		prov, err := q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
			ID:             provisionalID,
			OwnerAccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("provisional contact not found")
		}
		if err != nil {
			return err
		}
		if prov.Status != "provisional" {
			return domain.ConflictError("contact_not_provisional", "only unaccepted provisional contacts can be matched into an existing contact", nil)
		}
		target, err := q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
			ID:             targetContactID,
			OwnerAccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("target contact not found")
		}
		if err != nil {
			return err
		}
		if target.Status != "active" {
			return domain.ConflictError("target_not_active", "target contact must be an active contact", nil)
		}
		now := nowUTC()
		updated, err := q.MergeProvisionalContactInto(ctx, sqlc.MergeProvisionalContactIntoParams{
			DeletedAt:           nullStr(now),
			MergedIntoContactID: nullStr(targetContactID),
			UpdatedAt:           now,
			ID:                  provisionalID,
			OwnerAccountID:      actor.AccountID,
		})
		if err != nil {
			return err
		}
		if updated == 0 {
			return domain.ConflictError("contact_not_provisional", "provisional contact could not be matched", nil)
		}
		if err := q.MigrateContactSources(ctx, sqlc.MigrateContactSourcesParams{
			TargetContactID: targetContactID,
			SourceContactID: provisionalID,
		}); err != nil {
			return err
		}
		if err := q.DeleteContactSourcesForContact(ctx, provisionalID); err != nil {
			return err
		}
		out, err = s.getContactByIDTx(ctx, q, actor, targetContactID)
		return err
	})
	return out, err
}

// DeleteProvisionalContact safely removes an unaccepted provisional contact only
// when it has zero active (non-trashed) source records and zero approved case
// references. When referenced only by dismissed (trashed) records, it leaves a
// recoverable tombstone so restoring from Trash preserves referential integrity (#125).
func (s *Records) DeleteProvisionalContact(ctx context.Context, actor *domain.Actor, contactID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	contactID = strings.TrimSpace(contactID)
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
			ID:             contactID,
			OwnerAccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("contact not found")
		}
		if err != nil {
			return err
		}
		if row.Status != "provisional" {
			return domain.ConflictError("contact_not_provisional", "only unaccepted provisional contacts can be deleted", nil)
		}
		activeCount, err := q.CountActiveSourcesForContact(ctx, contactID)
		if err != nil {
			return err
		}
		if activeCount > 0 {
			return domain.ConflictError("contact_still_referenced", fmt.Sprintf("contact is still referenced by %d active inbox record(s)", activeCount), nil)
		}
		approvedCount, err := q.CountApprovedCasesReferencingContact(ctx, sqlc.CountApprovedCasesReferencingContactParams{
			OwnerAccountID: actor.AccountID,
			Column2:        nullStr(contactID),
		})
		if err != nil {
			return err
		}
		if approvedCount > 0 {
			return domain.ConflictError("contact_historically_referenced", "contact is referenced by approved record history and cannot be deleted", nil)
		}
		allCount, err := q.CountAllSourcesForContact(ctx, contactID)
		if err != nil {
			return err
		}
		if allCount > 0 {
			now := nowUTC()
			updated, err := q.SoftDeleteProvisionalContactByID(ctx, sqlc.SoftDeleteProvisionalContactByIDParams{
				DeletedAt:      nullStr(now),
				UpdatedAt:      now,
				ID:             contactID,
				OwnerAccountID: actor.AccountID,
			})
			if err != nil {
				return err
			}
			if updated == 0 {
				return domain.ConflictError("contact_not_provisional", "contact could not be deleted", nil)
			}
			return nil
		}
		deleted, err := q.DeleteProvisionalContactByID(ctx, sqlc.DeleteProvisionalContactByIDParams{
			ID:             contactID,
			OwnerAccountID: actor.AccountID,
		})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return domain.ConflictError("contact_not_provisional", "contact could not be deleted", nil)
		}
		return nil
	})
}

func (s *Records) getContactByID(ctx context.Context, actor *domain.Actor, contactID string) (*domain.Contact, error) {
	return s.getContactByIDTx(ctx, s.q, actor, contactID)
}

func (s *Records) getContactByIDTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, contactID string) (*domain.Contact, error) {
	r, err := q.GetContactByIDAndOwnerFull(ctx, sqlc.GetContactByIDAndOwnerFullParams{
		ID:             contactID,
		OwnerAccountID: actor.AccountID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("contact not found")
	}
	if err != nil {
		return nil, err
	}
	var srcs []string
	if srcRows, sErr := q.ListActiveContactSourcesByOwner(ctx, actor.AccountID); sErr == nil {
		for _, sr := range srcRows {
			if sr.ContactID == r.ID {
				srcs = append(srcs, sr.CaseID)
			}
		}
	}
	st := r.Status
	if st == "" {
		st = "active"
	}
	return &domain.Contact{
		ID:              r.ID,
		OwnerAccountID:  r.OwnerAccountID,
		LinkedAccountID: r.LinkedAccountID,
		DisplayName:     r.DisplayName,
		Email:           r.Email,
		Phone:           r.Phone,
		Notes:           r.Notes,
		Status:          st,
		SourceCaseIDs:   srcs,
		CanDelete:       st == "provisional" && len(srcs) == 0,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
	}, nil
}

type GroupMemberInput struct {
	PartyKind   domain.PartyKind `json:"party_kind"` // member | contact
	PartyID     string           `json:"party_id"`
	DisplayName string           `json:"display_name,omitempty"`
	Role        string           `json:"role,omitempty"`
}

type CreateGroupInput struct {
	Name            *string            `json:"name,omitempty"`
	ParentID        *string            `json:"parent_id,omitempty"`
	DefaultCurrency string             `json:"default_currency,omitempty"`
	ApprovalPolicy  string             `json:"approval_policy,omitempty"`
	Members         []GroupMemberInput `json:"members,omitempty"`
}

func (s *Records) ListGroups(ctx context.Context, actor *domain.Actor) ([]domain.Group, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	rows, err := s.q.ListGroupsForAccount(ctx, nullStr(actor.AccountID))
	if err != nil {
		return nil, err
	}

	var groups []domain.Group
	for _, r := range rows {
		if !actor.CanAccessGroup(r.ID) {
			continue
		}
		g := domain.Group{
			ID:                 r.ID,
			IsPersonal:         r.IsPersonal != 0,
			CreatedByAccountID: r.CreatedByAccountID,
			ApprovalPolicy:     r.ApprovalPolicy,
			DefaultCurrency:    r.DefaultCurrency,
			CreatedAt:          r.CreatedAt,
			UpdatedAt:          r.UpdatedAt,
		}
		if r.ParentID.Valid && r.ParentID.String != "" {
			p := r.ParentID.String
			g.ParentID = &p
		}
		if r.Name.Valid && strings.TrimSpace(r.Name.String) != "" {
			n := r.Name.String
			g.Name = &n
		}
		groups = append(groups, g)
	}

	for i := range groups {
		members, err := s.loadGroupMembers(ctx, s.q, groups[i].ID)
		if err != nil {
			return nil, err
		}
		groups[i].Members = members
		groups[i].IsDirect = groups[i].Name == nil && !groups[i].IsPersonal
		groups[i].DisplayName = ComputeGroupDisplayName(groups[i].Name, groups[i].IsPersonal, members, actor.AccountID)
	}
	return groups, nil
}

func (s *Records) GetGroup(ctx context.Context, actor *domain.Actor, groupID string) (*domain.Group, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
		return nil, err
	}
	return s.loadGroupByID(ctx, s.q, groupID, actor.AccountID)
}

func (s *Records) loadGroupByID(ctx context.Context, q *sqlc.Queries, groupID, viewerAccountID string) (*domain.Group, error) {
	r, err := q.GetGroupByID(ctx, groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("group not found")
	}
	if err != nil {
		return nil, err
	}
	g := domain.Group{
		ID:                 r.ID,
		IsPersonal:         r.IsPersonal != 0,
		CreatedByAccountID: r.CreatedByAccountID,
		ApprovalPolicy:     r.ApprovalPolicy,
		DefaultCurrency:    r.DefaultCurrency,
		CreatedAt:          r.CreatedAt,
		UpdatedAt:          r.UpdatedAt,
	}
	if r.ParentID.Valid && r.ParentID.String != "" {
		p := r.ParentID.String
		g.ParentID = &p
	}
	if r.Name.Valid && strings.TrimSpace(r.Name.String) != "" {
		n := r.Name.String
		g.Name = &n
	}
	members, err := s.loadGroupMembers(ctx, q, g.ID)
	if err != nil {
		return nil, err
	}
	g.Members = members
	g.IsDirect = g.Name == nil && !g.IsPersonal
	g.DisplayName = ComputeGroupDisplayName(g.Name, g.IsPersonal, members, viewerAccountID)
	return &g, nil
}

func (s *Records) loadGroupMembers(ctx context.Context, q *sqlc.Queries, groupID string) ([]domain.GroupMember, error) {
	rows, err := q.ListGroupMembers(ctx, groupID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.GroupMember, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.GroupMember{
			ID:          r.ID,
			GroupID:     r.GroupID,
			PartyKind:   domain.PartyKind(r.PartyKind),
			PartyID:     r.PartyID,
			AccountID:   r.AccountID,
			DisplayName: r.DisplayName,
			Role:        r.Role,
			CreatedAt:   r.CreatedAt,
		})
	}
	return out, nil
}

// ComputeGroupDisplayName computes the viewer-relative display name for unnamed groups
// ("With Alex", "With Alex and Alana", "With Alex, Alana and Sam").
func ComputeGroupDisplayName(explicitName *string, isPersonal bool, members []domain.GroupMember, viewerAccountID string) string {
	if explicitName != nil && strings.TrimSpace(*explicitName) != "" {
		return strings.TrimSpace(*explicitName)
	}
	if isPersonal {
		return "Personal"
	}
	var others []string
	for _, m := range members {
		if m.AccountID != "" && m.AccountID == viewerAccountID {
			continue
		}
		if m.DisplayName != "" {
			others = append(others, m.DisplayName)
		}
	}
	switch len(others) {
	case 0:
		return "Personal group"
	case 1:
		return "With " + others[0]
	case 2:
		return "With " + others[0] + " and " + others[1]
	default:
		return "With " + strings.Join(others[:len(others)-1], ", ") + " and " + others[len(others)-1]
	}
}

func (s *Records) CreateGroup(ctx context.Context, actor *domain.Actor, in CreateGroupInput) (*domain.Group, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	cur := strings.ToUpper(strings.TrimSpace(in.DefaultCurrency))
	if cur == "" {
		cur = "AUD"
	}
	if err := money.ValidateCurrency(cur); err != nil {
		return nil, domain.ValidationError("invalid_currency", err.Error(), nil)
	}
	policy := strings.TrimSpace(in.ApprovalPolicy)
	if policy == "" {
		policy = "single_member"
	}

	var cleanName *string
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		n := strings.TrimSpace(*in.Name)
		cleanName = &n
	}

	var cleanParent *string
	if in.ParentID != nil && strings.TrimSpace(*in.ParentID) != "" {
		p := strings.TrimSpace(*in.ParentID)
		cleanParent = &p
	}

	var created *domain.Group
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if cleanParent != nil {
			if err := requireGroupAccess(ctx, q, actor, *cleanParent); err != nil {
				return domain.ForbiddenError("cannot nest under an inaccessible parent group")
			}
		}

		now := nowUTC()
		gid := id.New()
		if err := q.InsertGroup(ctx, sqlc.InsertGroupParams{
			ID:                 gid,
			ParentID:           nullStrPtr(cleanParent),
			Name:               nullStrPtr(cleanName),
			IsPersonal:         0,
			CreatedByAccountID: actor.AccountID,
			ApprovalPolicy:     policy,
			DefaultCurrency:    cur,
			CreatedAt:          now,
			UpdatedAt:          now,
		}); err != nil {
			return fmt.Errorf("insert group: %w", err)
		}

		// Creator is always added as owner member.
		if err := q.InsertGroupMember(ctx, sqlc.InsertGroupMemberParams{
			ID:          id.New(),
			GroupID:     gid,
			PartyKind:   "member",
			PartyID:     actor.AccountID,
			AccountID:   nullStr(actor.AccountID),
			DisplayName: actor.DisplayName,
			Role:        "owner",
			CreatedAt:   now,
		}); err != nil {
			return fmt.Errorf("insert creator member: %w", err)
		}

		for _, m := range in.Members {
			if err := s.insertGroupMemberTx(ctx, q, actor, gid, m, now); err != nil {
				return err
			}
		}

		var err error
		created, err = s.loadGroupByID(ctx, q, gid, actor.AccountID)
		return err
	})
	return created, err
}

func (s *Records) insertGroupMemberTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, groupID string, m GroupMemberInput, now string) error {
	role := strings.TrimSpace(m.Role)
	if role == "" {
		role = "member"
	}
	if role != "owner" && role != "member" && role != "viewer" {
		return domain.ValidationError("invalid_role", fmt.Sprintf("invalid group role %q", role), nil)
	}
	if m.PartyKind != domain.PartyMember && m.PartyKind != domain.PartyContact {
		return domain.ValidationError("invalid_party_kind", "group member party_kind must be member or contact", nil)
	}
	if m.PartyID == "" {
		return domain.ValidationError("invalid_party_id", "party_id is required", nil)
	}
	if m.PartyKind == domain.PartyMember && m.PartyID == actor.AccountID {
		return nil // creator already inserted
	}

	var accountID string
	displayName := strings.TrimSpace(m.DisplayName)

	if m.PartyKind == domain.PartyMember {
		accName, err := q.GetAccountDisplayName(ctx, m.PartyID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ValidationError("member_not_found", fmt.Sprintf("account %q not found", m.PartyID), nil)
		}
		if err != nil {
			return err
		}
		accountID = m.PartyID
		if displayName == "" {
			displayName = accName
		}
	} else {
		ct, err := q.GetContactByIDAndOwner(ctx, sqlc.GetContactByIDAndOwnerParams{
			ID:             m.PartyID,
			OwnerAccountID: actor.AccountID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ValidationError("contact_not_found", fmt.Sprintf("contact %q not found", m.PartyID), nil)
		}
		if err != nil {
			return err
		}
		if displayName == "" {
			displayName = ct.DisplayName
		}
		if ct.LinkedAccountID.Valid && ct.LinkedAccountID.String != "" {
			if ct.LinkedAccountID.String == actor.AccountID {
				return nil
			}
			accountID = ct.LinkedAccountID.String
		}
	}

	return q.InsertGroupMember(ctx, sqlc.InsertGroupMemberParams{
		ID:          id.New(),
		GroupID:     groupID,
		PartyKind:   string(m.PartyKind),
		PartyID:     m.PartyID,
		AccountID:   nullStr(accountID),
		DisplayName: displayName,
		Role:        role,
		CreatedAt:   now,
	})
}

type UpdateGroupInput struct {
	Name            *string `json:"name,omitempty"`
	ParentID        *string `json:"parent_id,omitempty"`
	DefaultCurrency *string `json:"default_currency,omitempty"`
	ApprovalPolicy  *string `json:"approval_policy,omitempty"`
}

func (s *Records) UpdateGroup(ctx context.Context, actor *domain.Actor, groupID string, in UpdateGroupInput) (*domain.Group, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	var updated *domain.Group
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := requireGroupAccess(ctx, q, actor, groupID); err != nil {
			return err
		}
		cur, err := s.loadGroupByID(ctx, q, groupID, actor.AccountID)
		if err != nil {
			return err
		}
		if in.ParentID != nil {
			p := strings.TrimSpace(*in.ParentID)
			if p == "" {
				cur.ParentID = nil
			} else {
				if p == groupID {
					return domain.ValidationError("group_cycle", "a group cannot be its own parent", nil)
				}
				if err := requireGroupAccess(ctx, q, actor, p); err != nil {
					return domain.ForbiddenError("cannot move under an inaccessible parent group")
				}
				if err := checkGroupNoCycleTx(ctx, q, groupID, p); err != nil {
					return err
				}
				cur.ParentID = &p
			}
		}
		if in.Name != nil {
			n := strings.TrimSpace(*in.Name)
			if n == "" {
				cur.Name = nil
			} else {
				cur.Name = &n
			}
		}
		if in.DefaultCurrency != nil {
			c := strings.ToUpper(strings.TrimSpace(*in.DefaultCurrency))
			if err := money.ValidateCurrency(c); err != nil {
				return domain.ValidationError("invalid_currency", err.Error(), nil)
			}
			cur.DefaultCurrency = c
		}
		if in.ApprovalPolicy != nil && strings.TrimSpace(*in.ApprovalPolicy) != "" {
			cur.ApprovalPolicy = strings.TrimSpace(*in.ApprovalPolicy)
		}

		if err := q.UpdateGroup(ctx, sqlc.UpdateGroupParams{
			ParentID:        nullStrPtr(cur.ParentID),
			Name:            nullStrPtr(cur.Name),
			DefaultCurrency: cur.DefaultCurrency,
			ApprovalPolicy:  cur.ApprovalPolicy,
			UpdatedAt:       nowUTC(),
			ID:              groupID,
		}); err != nil {
			return err
		}
		updated, err = s.loadGroupByID(ctx, q, groupID, actor.AccountID)
		return err
	})
	return updated, err
}

func checkGroupNoCycleTx(ctx context.Context, q *sqlc.Queries, groupID, candidateParentID string) error {
	curr := candidateParentID
	visited := map[string]bool{groupID: true}
	for curr != "" {
		if visited[curr] {
			return domain.ValidationError("group_cycle", "parent_id would create a group nesting cycle", nil)
		}
		visited[curr] = true
		next, err := q.GetGroupParentID(ctx, curr)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		curr = next.String
	}
	return nil
}

func (s *Records) AddGroupMember(ctx context.Context, actor *domain.Actor, groupID string, in GroupMemberInput) (*domain.Group, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	var g *domain.Group
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := requireGroupAccess(ctx, q, actor, groupID); err != nil {
			return err
		}
		isPersonal, err := q.GetGroupIsPersonal(ctx, groupID)
		if err != nil {
			return err
		}
		if isPersonal != 0 {
			return domain.ValidationError("personal_group_fixed", "Personal group is a one-member group; create a shared group instead", nil)
		}
		if err := s.insertGroupMemberTx(ctx, q, actor, groupID, in, nowUTC()); err != nil {
			return err
		}
		g, err = s.loadGroupByID(ctx, q, groupID, actor.AccountID)
		return err
	})
	return g, err
}

// GetContext returns only authorized groups, contacts, vendors+locations, notes, and standing rules
// relevant to the caller and optional target groupID/caseID.
func (s *Records) GetContext(ctx context.Context, actor *domain.Actor, groupID, caseID string) (*domain.ContextPayload, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if caseID != "" {
		_, sc, err := requireCaseVisible(ctx, s.q, actor, caseID)
		if err != nil {
			return nil, err
		}
		if sc.Kind == domain.ScopeGroup && groupID == "" {
			groupID = sc.GroupID
		}
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}

	groups, err := s.ListGroups(ctx, actor)
	if err != nil {
		return nil, err
	}
	contacts, err := s.ListContacts(ctx, actor)
	if err != nil {
		return nil, err
	}
	vendors, err := s.ListVendors(ctx, actor, "", groupID)
	if err != nil {
		return nil, err
	}
	var notes []domain.ContextNote
	if caseID != "" || groupID != "" {
		vendorID := ""
		scopeKind := string(domain.ScopeUncategorized)
		if groupID != "" {
			scopeKind = string(domain.ScopeGroup)
		}
		if caseID != "" && actor.HasScope(domain.ScopeCasesRead) {
			if c, cErr := s.GetCase(ctx, actor, caseID); cErr == nil {
				vendorID = c.Facts.VendorID
				scopeKind = string(c.Scope.Kind)
			}
		}
		notes, err = s.ResolveContextualNotes(ctx, actor, scopeKind, groupID, vendorID, caseID, caseID != "")
	} else {
		notes, err = s.ListNotes(ctx, actor, "")
		if err == nil {
			notes = filterSupersededNotes(notes)
		}
	}
	if err != nil {
		return nil, err
	}
	rules, err := s.ListRules(ctx, actor, groupID)
	if err != nil {
		return nil, err
	}

	if groups == nil {
		groups = []domain.Group{}
	}
	if contacts == nil {
		contacts = []domain.Contact{}
	}
	if vendors == nil {
		vendors = []domain.Vendor{}
	}
	if notes == nil {
		notes = []domain.ContextNote{}
	}
	if rules == nil {
		rules = []domain.StandingRule{}
	}

	return &domain.ContextPayload{
		Groups:   groups,
		Contacts: contacts,
		Vendors:  vendors,
		Notes:    notes,
		Rules:    rules,
	}, nil
}

func resolveMergedContactTx(ctx context.Context, q *sqlc.Queries, contactID string) (sqlc.GetContactResolutionByIDRow, error) {
	cur := strings.TrimSpace(contactID)
	seen := map[string]bool{}
	for i := 0; i < 8 && cur != ""; i++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		row, err := q.GetContactResolutionByID(ctx, cur)
		if err != nil {
			return sqlc.GetContactResolutionByIDRow{}, err
		}
		if row.MergedIntoContactID == "" {
			return row, nil
		}
		cur = row.MergedIntoContactID
	}
	return sqlc.GetContactResolutionByIDRow{}, sql.ErrNoRows
}

func (s *Records) resolvePartyLabel(ctx context.Context, q *sqlc.Queries, ref domain.PartyRef) domain.PartyRef {
	if ref.Label != "" {
		return ref
	}
	switch ref.Kind {
	case domain.PartyUnknown:
		ref.Label = "Unknown"
	case domain.PartyMember:
		if name, err := q.GetAccountDisplayName(ctx, ref.ID); err == nil {
			ref.Label = name
		}
	case domain.PartyContact:
		if row, err := resolveMergedContactTx(ctx, q, ref.ID); err == nil {
			if row.Status == "deleted" && row.MergedIntoContactID == "" {
				ref.Label = row.DisplayName + " (deleted)"
			} else {
				ref.Label = row.DisplayName
			}
		}
	case domain.PartyGroup:
		if name, err := q.GetGroupName(ctx, ref.ID); err == nil {
			if name.Valid && name.String != "" {
				ref.Label = name.String
			} else {
				ref.Label = "Group"
			}
		}
	}
	if ref.Label == "" && ref.ID != "" {
		ref.Label = ref.ID
	}
	return ref
}

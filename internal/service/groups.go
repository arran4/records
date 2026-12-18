package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
	"github.com/arran4/records/internal/money"
)

type CreateContactInput struct {
	DisplayName     string `json:"display_name"`
	Email           string `json:"email,omitempty"`
	Notes           string `json:"notes,omitempty"`
	LinkedAccountID string `json:"linked_account_id,omitempty"`
}

func (s *Service) ListContacts(ctx context.Context, actor *domain.Actor) ([]domain.Contact, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, owner_account_id, COALESCE(linked_account_id, ''), display_name, email, notes, created_at, updated_at
		FROM contacts
		WHERE owner_account_id = ?
		ORDER BY display_name ASC, created_at ASC
	`, actor.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Contact
	for rows.Next() {
		var c domain.Contact
		if err := rows.Scan(&c.ID, &c.OwnerAccountID, &c.LinkedAccountID, &c.DisplayName, &c.Email, &c.Notes, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) CreateContact(ctx context.Context, actor *domain.Actor, in CreateContactInput) (*domain.Contact, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	in.Notes = strings.TrimSpace(in.Notes)
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_contact", "display_name is required", nil)
	}
	if in.LinkedAccountID != "" {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE id = ?`, in.LinkedAccountID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, domain.ValidationError("invalid_linked_account", "linked_account_id does not exist", nil)
		}
	}

	now := nowUTC()
	cid := id.New()
	var linked any = nil
	if in.LinkedAccountID != "" {
		linked = in.LinkedAccountID
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO contacts (id, owner_account_id, linked_account_id, display_name, email, notes, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, cid, actor.AccountID, linked, in.DisplayName, in.Email, in.Notes, now, now); err != nil {
		return nil, fmt.Errorf("insert contact: %w", err)
	}
	return &domain.Contact{
		ID:              cid,
		OwnerAccountID:  actor.AccountID,
		LinkedAccountID: in.LinkedAccountID,
		DisplayName:     in.DisplayName,
		Email:           in.Email,
		Notes:           in.Notes,
		CreatedAt:       now,
		UpdatedAt:       now,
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

func (s *Service) ListGroups(ctx context.Context, actor *domain.Actor) ([]domain.Group, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT g.id, g.parent_id, g.name, g.is_personal, g.created_by_account_id, g.approval_policy, g.default_currency, g.created_at, g.updated_at
		FROM groups g
		WHERE EXISTS (
			SELECT 1 FROM group_members gm
			WHERE gm.group_id = g.id AND gm.account_id = ?
		)
		ORDER BY g.is_personal DESC, g.created_at ASC
	`, actor.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []domain.Group
	for rows.Next() {
		var g domain.Group
		var parentID, name sql.NullString
		var isPersonalInt int
		if err := rows.Scan(&g.ID, &parentID, &name, &isPersonalInt, &g.CreatedByAccountID, &g.ApprovalPolicy, &g.DefaultCurrency, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, err
		}
		if !actor.CanAccessGroup(g.ID) {
			continue
		}
		if parentID.Valid && parentID.String != "" {
			p := parentID.String
			g.ParentID = &p
		}
		if name.Valid && strings.TrimSpace(name.String) != "" {
			n := name.String
			g.Name = &n
		}
		g.IsPersonal = isPersonalInt != 0
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	for i := range groups {
		members, err := s.loadGroupMembers(ctx, s.db, groups[i].ID)
		if err != nil {
			return nil, err
		}
		groups[i].Members = members
		groups[i].IsDirect = groups[i].Name == nil && !groups[i].IsPersonal
		groups[i].DisplayName = ComputeGroupDisplayName(groups[i].Name, groups[i].IsPersonal, members, actor.AccountID)
	}
	return groups, nil
}

func (s *Service) GetGroup(ctx context.Context, actor *domain.Actor, groupID string) (*domain.Group, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
		return nil, err
	}
	return s.loadGroupByID(ctx, s.db, groupID, actor.AccountID)
}

func (s *Service) loadGroupByID(ctx context.Context, q queryable, groupID, viewerAccountID string) (*domain.Group, error) {
	var g domain.Group
	var parentID, name sql.NullString
	var isPersonalInt int
	err := q.QueryRowContext(ctx, `
		SELECT id, parent_id, name, is_personal, created_by_account_id, approval_policy, default_currency, created_at, updated_at
		FROM groups WHERE id = ?
	`, groupID).Scan(&g.ID, &parentID, &name, &isPersonalInt, &g.CreatedByAccountID, &g.ApprovalPolicy, &g.DefaultCurrency, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFoundError("group not found")
	}
	if err != nil {
		return nil, err
	}
	if parentID.Valid && parentID.String != "" {
		p := parentID.String
		g.ParentID = &p
	}
	if name.Valid && strings.TrimSpace(name.String) != "" {
		n := name.String
		g.Name = &n
	}
	g.IsPersonal = isPersonalInt != 0
	members, err := s.loadGroupMembers(ctx, q, g.ID)
	if err != nil {
		return nil, err
	}
	g.Members = members
	g.IsDirect = g.Name == nil && !g.IsPersonal
	g.DisplayName = ComputeGroupDisplayName(g.Name, g.IsPersonal, members, viewerAccountID)
	return &g, nil
}

func (s *Service) loadGroupMembers(ctx context.Context, q queryable, groupID string) ([]domain.GroupMember, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, group_id, party_kind, party_id, COALESCE(account_id, ''), display_name, role, created_at
		FROM group_members
		WHERE group_id = ?
		ORDER BY created_at ASC
	`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.GroupMember
	for rows.Next() {
		var m domain.GroupMember
		var pk string
		if err := rows.Scan(&m.ID, &m.GroupID, &pk, &m.PartyID, &m.AccountID, &m.DisplayName, &m.Role, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.PartyKind = domain.PartyKind(pk)
		out = append(out, m)
	}
	return out, rows.Err()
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

func (s *Service) CreateGroup(ctx context.Context, actor *domain.Actor, in CreateGroupInput) (*domain.Group, error) {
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if cleanParent != nil {
			if err := requireGroupAccess(ctx, tx, actor, *cleanParent); err != nil {
				return domain.ForbiddenError("cannot nest under an inaccessible parent group")
			}
		}

		now := nowUTC()
		gid := id.New()
		var parentArg, nameArg any
		if cleanParent != nil {
			parentArg = *cleanParent
		}
		if cleanName != nil {
			nameArg = *cleanName
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO groups (id, parent_id, name, is_personal, created_by_account_id, approval_policy, default_currency, created_at, updated_at)
			VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?)
		`, gid, parentArg, nameArg, actor.AccountID, policy, cur, now, now); err != nil {
			return fmt.Errorf("insert group: %w", err)
		}

		// Creator is always added as owner member.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO group_members (id, group_id, party_kind, party_id, account_id, display_name, role, created_at)
			VALUES (?, ?, 'member', ?, ?, ?, 'owner', ?)
		`, id.New(), gid, actor.AccountID, actor.AccountID, actor.DisplayName, now); err != nil {
			return fmt.Errorf("insert creator member: %w", err)
		}

		for _, m := range in.Members {
			if err := s.insertGroupMemberTx(ctx, tx, actor, gid, m, now); err != nil {
				return err
			}
		}

		var err error
		created, err = s.loadGroupByID(ctx, tx, gid, actor.AccountID)
		return err
	})
	return created, err
}

func (s *Service) insertGroupMemberTx(ctx context.Context, tx *sql.Tx, actor *domain.Actor, groupID string, m GroupMemberInput, now string) error {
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

	var accountID any = nil
	displayName := strings.TrimSpace(m.DisplayName)

	if m.PartyKind == domain.PartyMember {
		var accName string
		err := tx.QueryRowContext(ctx, `SELECT display_name FROM accounts WHERE id = ?`, m.PartyID).Scan(&accName)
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
		var cName string
		var linked sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT display_name, linked_account_id
			FROM contacts
			WHERE id = ? AND owner_account_id = ?
		`, m.PartyID, actor.AccountID).Scan(&cName, &linked)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ValidationError("contact_not_found", fmt.Sprintf("contact %q not found", m.PartyID), nil)
		}
		if err != nil {
			return err
		}
		if displayName == "" {
			displayName = cName
		}
		if linked.Valid && linked.String != "" {
			if linked.String == actor.AccountID {
				return nil
			}
			accountID = linked.String
		}
	}

	_, err := tx.ExecContext(ctx, `
		INSERT INTO group_members (id, group_id, party_kind, party_id, account_id, display_name, role, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(group_id, party_kind, party_id) DO NOTHING
	`, id.New(), groupID, string(m.PartyKind), m.PartyID, accountID, displayName, role, now)
	return err
}

type UpdateGroupInput struct {
	Name            *string `json:"name,omitempty"`
	ParentID        *string `json:"parent_id,omitempty"`
	DefaultCurrency *string `json:"default_currency,omitempty"`
	ApprovalPolicy  *string `json:"approval_policy,omitempty"`
}

func (s *Service) UpdateGroup(ctx context.Context, actor *domain.Actor, groupID string, in UpdateGroupInput) (*domain.Group, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	var updated *domain.Group
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireGroupAccess(ctx, tx, actor, groupID); err != nil {
			return err
		}
		cur, err := s.loadGroupByID(ctx, tx, groupID, actor.AccountID)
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
				if err := requireGroupAccess(ctx, tx, actor, p); err != nil {
					return domain.ForbiddenError("cannot move under an inaccessible parent group")
				}
				if err := checkGroupNoCycleTx(ctx, tx, groupID, p); err != nil {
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

		var parentArg, nameArg any
		if cur.ParentID != nil {
			parentArg = *cur.ParentID
		}
		if cur.Name != nil {
			nameArg = *cur.Name
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE groups SET parent_id = ?, name = ?, default_currency = ?, approval_policy = ?, updated_at = ?
			WHERE id = ?
		`, parentArg, nameArg, cur.DefaultCurrency, cur.ApprovalPolicy, nowUTC(), groupID); err != nil {
			return err
		}
		updated, err = s.loadGroupByID(ctx, tx, groupID, actor.AccountID)
		return err
	})
	return updated, err
}

func checkGroupNoCycleTx(ctx context.Context, tx *sql.Tx, groupID, candidateParentID string) error {
	curr := candidateParentID
	visited := map[string]bool{groupID: true}
	for curr != "" {
		if visited[curr] {
			return domain.ValidationError("group_cycle", "parent_id would create a group nesting cycle", nil)
		}
		visited[curr] = true
		var next sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT parent_id FROM groups WHERE id = ?`, curr).Scan(&next)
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

func (s *Service) AddGroupMember(ctx context.Context, actor *domain.Actor, groupID string, in GroupMemberInput) (*domain.Group, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	var g *domain.Group
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireGroupAccess(ctx, tx, actor, groupID); err != nil {
			return err
		}
		var isPersonal int
		if err := tx.QueryRowContext(ctx, `SELECT is_personal FROM groups WHERE id = ?`, groupID).Scan(&isPersonal); err != nil {
			return err
		}
		if isPersonal != 0 {
			return domain.ValidationError("personal_group_fixed", "Personal group is a one-member group; create a shared group instead", nil)
		}
		if err := s.insertGroupMemberTx(ctx, tx, actor, groupID, in, nowUTC()); err != nil {
			return err
		}
		var err error
		g, err = s.loadGroupByID(ctx, tx, groupID, actor.AccountID)
		return err
	})
	return g, err
}

// GetContext returns only authorized groups, contacts, vendors+locations, notes, and standing rules
// relevant to the caller and optional target groupID/caseID.
func (s *Service) GetContext(ctx context.Context, actor *domain.Actor, groupID, caseID string) (*domain.ContextPayload, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if caseID != "" {
		_, sc, err := requireCaseVisible(ctx, s.db, actor, caseID)
		if err != nil {
			return nil, err
		}
		if sc.Kind == domain.ScopeGroup && groupID == "" {
			groupID = sc.GroupID
		}
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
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
	notes, err := s.ListNotes(ctx, actor, groupID)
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

func (s *Service) resolvePartyLabel(ctx context.Context, q queryable, ref domain.PartyRef) domain.PartyRef {
	if ref.Label != "" {
		return ref
	}
	switch ref.Kind {
	case domain.PartyUnknown:
		ref.Label = "Unknown"
	case domain.PartyMember:
		var name string
		if err := q.QueryRowContext(ctx, `SELECT display_name FROM accounts WHERE id = ?`, ref.ID).Scan(&name); err == nil {
			ref.Label = name
		}
	case domain.PartyContact:
		var name string
		if err := q.QueryRowContext(ctx, `SELECT display_name FROM contacts WHERE id = ?`, ref.ID).Scan(&name); err == nil {
			ref.Label = name
		}
	case domain.PartyGroup:
		var name sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT name FROM groups WHERE id = ?`, ref.ID).Scan(&name); err == nil {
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

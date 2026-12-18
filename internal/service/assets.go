package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/id"
)

type ListAssetsFilter struct {
	View           string // all | uncategorized | group
	GroupID        string
	Query          string
	VendorID       string
	OwnerID        string
	WarrantyActive bool
}

func (s *Service) ListAssets(ctx context.Context, actor *domain.Actor, f ListAssetsFilter) ([]domain.Asset, error) {
	if err := requireScope(actor, domain.ScopeAssetsRead); err != nil {
		return nil, err
	}
	if f.View == "" {
		f.View = "all"
	}

	var scopeWhere string
	var args []any
	switch f.View {
	case "uncategorized":
		if !actor.CanAccessUncategorized() {
			return []domain.Asset{}, nil
		}
		scopeWhere = `a.scope_kind = 'uncategorized' AND a.owner_account_id = ?`
		args = append(args, actor.AccountID)
	case "group":
		if err := requireGroupAccess(ctx, s.db, actor, f.GroupID); err != nil {
			return nil, err
		}
		scopeWhere = `a.scope_kind = 'group' AND a.group_id = ?`
		args = append(args, f.GroupID)
	case "all":
		scopeWhere = `(
			(a.scope_kind = 'uncategorized' AND a.owner_account_id = ?)
			OR (a.scope_kind = 'group' AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = a.group_id AND gm.account_id = ?
			))
		)`
		args = append(args, actor.AccountID, actor.AccountID)
	default:
		return nil, domain.ValidationError("invalid_view", fmt.Sprintf("invalid view %q", f.View), nil)
	}

	where := []string{scopeWhere}
	if actor.Kind == domain.ActorAgent {
		where = append(where, `(a.case_id IS NULL OR EXISTS (SELECT 1 FROM cases c WHERE c.id = a.case_id AND `+agentCaseEligibilitySQL+`))`)
	}
	if f.VendorID != "" {
		where = append(where, `a.vendor_id = ?`)
		args = append(args, f.VendorID)
	}
	if f.OwnerID != "" {
		where = append(where, `a.owner_party_id = ?`)
		args = append(args, f.OwnerID)
	}
	if f.WarrantyActive {
		where = append(where, `a.warranty_until >= ?`)
		args = append(args, nowUTC()[:10])
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pat := "%" + escapeLike(strings.ToLower(q)) + "%"
		where = append(where, `(LOWER(a.name) LIKE ? ESCAPE '\' OR LOWER(a.model) LIKE ? ESCAPE '\' OR LOWER(a.serial) LIKE ? ESCAPE '\' OR LOWER(a.vendor_name) LIKE ? ESCAPE '\' OR LOWER(a.vendor_location_name) LIKE ? ESCAPE '\' OR LOWER(a.owner_label) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat, pat, pat)
	}

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT a.id, a.owner_account_id, a.scope_kind, COALESCE(a.group_id, ''), a.owner_party_kind, a.owner_party_id, a.owner_label,
		       COALESCE(a.case_id, ''), a.line_id, a.name, a.quantity, a.model, a.serial, COALESCE(a.vendor_id, ''), a.vendor_name, a.vendor_location_name,
		       a.purchase_date, a.warranty_until, a.warranty_duration, a.warranty_notes, a.source_attachment_ids_json, a.notes,
		       a.origin_instance_id, a.created_at, a.updated_at
		FROM assets a
		WHERE %s
		ORDER BY a.created_at DESC
	`, strings.Join(where, " AND ")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Asset
	for rows.Next() {
		var as domain.Asset
		var sk, gid, opk, opid, olab, srcJSON string
		if err := rows.Scan(
			&as.ID, &as.OwnerAccountID, &sk, &gid, &opk, &opid, &olab,
			&as.CaseID, &as.LineID, &as.Name, &as.Quantity, &as.Model, &as.Serial, &as.VendorID, &as.VendorName, &as.VendorLocationName,
			&as.PurchaseDate, &as.WarrantyUntil, &as.WarrantyDuration, &as.WarrantyNotes, &srcJSON, &as.Notes,
			&as.OriginInstanceID, &as.CreatedAt, &as.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if sk == string(domain.ScopeUncategorized) && !actor.CanAccessUncategorized() {
			continue
		}
		if sk == string(domain.ScopeGroup) && !actor.CanAccessGroup(gid) {
			continue
		}
		as.Scope = domain.Scope{Kind: domain.ScopeKind(sk), GroupID: gid}
		as.Owner = domain.PartyRef{Kind: domain.PartyKind(opk), ID: opid, Label: olab}
		_ = json.Unmarshal([]byte(srcJSON), &as.SourceAttachmentIDs)
		out = append(out, as)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	groupNames := map[string]string{}
	for i := range out {
		if out[i].Scope.Kind == domain.ScopeUncategorized {
			out[i].ScopeDisplayName = "Uncategorized"
		} else {
			gid := out[i].Scope.GroupID
			if dn, ok := groupNames[gid]; ok {
				out[i].ScopeDisplayName = dn
			} else if g, err := s.loadGroupByID(ctx, s.db, gid, actor.AccountID); err == nil {
				groupNames[gid] = g.DisplayName
				out[i].ScopeDisplayName = g.DisplayName
			}
		}
		out[i].Owner = s.resolvePartyLabel(ctx, s.db, out[i].Owner)
	}
	if out == nil {
		out = []domain.Asset{}
	}
	return out, nil
}

type CreateAssetInput struct {
	Scope              domain.Scope    `json:"scope"`
	Owner              domain.PartyRef `json:"owner"`
	CaseID             string          `json:"case_id,omitempty"`
	LineID             string          `json:"line_id,omitempty"`
	Name               string          `json:"name"`
	Quantity           string          `json:"quantity,omitempty"`
	Model              string          `json:"model,omitempty"`
	Serial             string          `json:"serial,omitempty"`
	VendorName         string          `json:"vendor_name,omitempty"`
	VendorLocationName string          `json:"vendor_location_name,omitempty"`
	PurchaseDate       string          `json:"purchase_date,omitempty"`
	WarrantyUntil      string          `json:"warranty_until,omitempty"`
	WarrantyDuration   string          `json:"warranty_duration,omitempty"`
	WarrantyNotes      string          `json:"warranty_notes,omitempty"`
	Notes              string          `json:"notes,omitempty"`
}

func (s *Service) CreateAsset(ctx context.Context, actor *domain.Actor, in CreateAssetInput) (*domain.Asset, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return nil, domain.ValidationError("invalid_asset", "asset name is required", nil)
	}
	if in.Scope.Kind == "" {
		in.Scope.Kind = domain.ScopeUncategorized
	}
	if err := requireScopeAccess(ctx, s.db, actor, in.Scope); err != nil {
		return nil, err
	}
	if in.Owner.Kind == "" {
		in.Owner = domain.PartyRef{Kind: domain.PartyUnknown, Label: "Unknown"}
	}
	if err := validatePartyRef(in.Owner, true); err != nil {
		return nil, domain.ValidationError("invalid_owner", err.Error(), nil)
	}
	qty := nonEmptyStr(in.Quantity, "1")

	var created *domain.Asset
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if in.CaseID != "" {
			if _, _, err := requireCaseVisible(ctx, tx, actor, in.CaseID); err != nil {
				return err
			}
			if in.LineID != "" {
				var existing string
				err := tx.QueryRowContext(ctx, `SELECT id FROM assets WHERE case_id = ? AND line_id = ?`, in.CaseID, in.LineID).Scan(&existing)
				if err == nil && existing != "" {
					return domain.ConflictError("asset_already_exists", "an asset already exists for this purchase line", map[string]any{
						"asset_id": existing,
					})
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
		}

		now := nowUTC()
		aid := id.New()
		owner := s.resolvePartyLabel(ctx, tx, in.Owner)
		var gidArg, caseArg any
		if in.Scope.Kind == domain.ScopeGroup {
			gidArg = in.Scope.GroupID
		}
		if in.CaseID != "" {
			caseArg = in.CaseID
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO assets (
				id, owner_account_id, scope_kind, group_id, owner_party_kind, owner_party_id, owner_label,
				case_id, line_id, name, quantity, model, serial, vendor_id, vendor_name, vendor_location_name,
				purchase_date, warranty_until, warranty_duration, warranty_notes, source_attachment_ids_json, notes,
				created_by_actor_id, origin_instance_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, '[]', ?, ?, ?, ?, ?)
		`, aid, actor.AccountID, string(in.Scope.Kind), gidArg, string(owner.Kind), owner.ID, owner.Label,
			caseArg, in.LineID, in.Name, qty, strings.TrimSpace(in.Model), strings.TrimSpace(in.Serial),
			strings.TrimSpace(in.VendorName), strings.TrimSpace(in.VendorLocationName),
			strings.TrimSpace(in.PurchaseDate), strings.TrimSpace(in.WarrantyUntil), strings.TrimSpace(in.WarrantyDuration),
			strings.TrimSpace(in.WarrantyNotes), strings.TrimSpace(in.Notes), actor.AccountID, s.instanceID, now, now,
		); err != nil {
			return fmt.Errorf("insert asset: %w", err)
		}

		scopeDN := "Uncategorized"
		if in.Scope.Kind == domain.ScopeGroup {
			if g, err := s.loadGroupByID(ctx, tx, in.Scope.GroupID, actor.AccountID); err == nil {
				scopeDN = g.DisplayName
			}
		}
		created = &domain.Asset{
			ID:                 aid,
			OwnerAccountID:     actor.AccountID,
			Scope:              in.Scope,
			ScopeDisplayName:   scopeDN,
			Owner:              owner,
			CaseID:             in.CaseID,
			LineID:             in.LineID,
			Name:               in.Name,
			Quantity:           qty,
			Model:              strings.TrimSpace(in.Model),
			Serial:             strings.TrimSpace(in.Serial),
			VendorName:         strings.TrimSpace(in.VendorName),
			VendorLocationName: strings.TrimSpace(in.VendorLocationName),
			PurchaseDate:       strings.TrimSpace(in.PurchaseDate),
			WarrantyUntil:      strings.TrimSpace(in.WarrantyUntil),
			WarrantyDuration:   strings.TrimSpace(in.WarrantyDuration),
			WarrantyNotes:      strings.TrimSpace(in.WarrantyNotes),
			Notes:              strings.TrimSpace(in.Notes),
			OriginInstanceID:   s.instanceID,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		return nil
	})
	return created, err
}

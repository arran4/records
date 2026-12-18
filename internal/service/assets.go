package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/arran4/records/internal/db/sqlc"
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

	switch f.View {
	case "uncategorized":
		if !actor.CanAccessUncategorized() {
			return []domain.Asset{}, nil
		}
	case "group":
		if err := requireGroupAccess(ctx, s.q, actor, f.GroupID); err != nil {
			return nil, err
		}
	case "all":
	default:
		return nil, domain.ValidationError("invalid_view", fmt.Sprintf("invalid view %q", f.View), nil)
	}

	var agentOnly int64
	if actor.Kind == domain.ActorAgent {
		agentOnly = 1
	}
	var warrantyMin string
	if f.WarrantyActive {
		warrantyMin = nowUTC()[:10]
	}

	rows, err := s.q.ListAssetsFiltered(ctx, sqlc.ListAssetsFilteredParams{
		View:            f.View,
		AccountID:       actor.AccountID,
		GroupID:         nullStr(f.GroupID),
		AgentOnly:       agentOnly,
		VendorID:        f.VendorID,
		OwnerID:         f.OwnerID,
		WarrantyMinDate: warrantyMin,
		SearchLower:     strings.ToLower(strings.TrimSpace(f.Query)),
	})
	if err != nil {
		return nil, err
	}

	out := make([]domain.Asset, 0, len(rows))
	groupNames := map[string]string{}
	for _, r := range rows {
		if r.ScopeKind == string(domain.ScopeUncategorized) && !actor.CanAccessUncategorized() {
			continue
		}
		if r.ScopeKind == string(domain.ScopeGroup) && !actor.CanAccessGroup(r.GroupID) {
			continue
		}
		as := domain.Asset{
			ID:                 r.ID,
			OwnerAccountID:     r.OwnerAccountID,
			Scope:              domain.Scope{Kind: domain.ScopeKind(r.ScopeKind), GroupID: r.GroupID},
			Owner:              s.resolvePartyLabel(ctx, s.q, domain.PartyRef{Kind: domain.PartyKind(r.OwnerPartyKind), ID: r.OwnerPartyID, Label: r.OwnerLabel}),
			CaseID:             r.CaseID,
			LineID:             r.LineID,
			Name:               r.Name,
			Quantity:           r.Quantity,
			Model:              r.Model,
			Serial:             r.Serial,
			VendorID:           r.VendorID,
			VendorName:         r.VendorName,
			VendorLocationName: r.VendorLocationName,
			PurchaseDate:       r.PurchaseDate,
			WarrantyUntil:      r.WarrantyUntil,
			WarrantyDuration:   r.WarrantyDuration,
			WarrantyNotes:      r.WarrantyNotes,
			Notes:              r.Notes,
			OriginInstanceID:   r.OriginInstanceID,
			CreatedAt:          r.CreatedAt,
			UpdatedAt:          r.UpdatedAt,
		}
		_ = json.Unmarshal([]byte(r.SourceAttachmentIdsJson), &as.SourceAttachmentIDs)

		if as.Scope.Kind == domain.ScopeUncategorized {
			as.ScopeDisplayName = "Uncategorized"
		} else {
			if dn, ok := groupNames[as.Scope.GroupID]; ok {
				as.ScopeDisplayName = dn
			} else if g, err := s.loadGroupByID(ctx, s.q, as.Scope.GroupID, actor.AccountID); err == nil {
				groupNames[as.Scope.GroupID] = g.DisplayName
				as.ScopeDisplayName = g.DisplayName
			}
		}
		out = append(out, as)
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
	if err := requireScopeAccess(ctx, s.q, actor, in.Scope); err != nil {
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
	err := s.withTx(ctx, func(q *sqlc.Queries) error {
		if in.CaseID != "" {
			if _, _, err := requireCaseVisible(ctx, q, actor, in.CaseID); err != nil {
				return err
			}
			if in.LineID != "" {
				existing, err := q.GetAssetIDByCaseLine(ctx, sqlc.GetAssetIDByCaseLineParams{
					CaseID: nullStr(in.CaseID),
					LineID: in.LineID,
				})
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
		owner := s.resolvePartyLabel(ctx, q, in.Owner)
		var gid string
		if in.Scope.Kind == domain.ScopeGroup {
			gid = in.Scope.GroupID
		}

		if err := q.InsertAsset(ctx, sqlc.InsertAssetParams{
			ID:                      aid,
			OwnerAccountID:          actor.AccountID,
			ScopeKind:               string(in.Scope.Kind),
			GroupID:                 nullStr(gid),
			OwnerPartyKind:          string(owner.Kind),
			OwnerPartyID:            owner.ID,
			OwnerLabel:              owner.Label,
			CaseID:                  nullStr(in.CaseID),
			LineID:                  in.LineID,
			Name:                    in.Name,
			Quantity:                qty,
			Model:                   strings.TrimSpace(in.Model),
			Serial:                  strings.TrimSpace(in.Serial),
			VendorName:              strings.TrimSpace(in.VendorName),
			VendorLocationName:      strings.TrimSpace(in.VendorLocationName),
			PurchaseDate:            strings.TrimSpace(in.PurchaseDate),
			WarrantyUntil:           strings.TrimSpace(in.WarrantyUntil),
			WarrantyDuration:        strings.TrimSpace(in.WarrantyDuration),
			WarrantyNotes:           strings.TrimSpace(in.WarrantyNotes),
			SourceAttachmentIdsJson: "[]",
			Notes:                   strings.TrimSpace(in.Notes),
			CreatedByActorID:        actor.AccountID,
			OriginInstanceID:        s.instanceID,
			CreatedAt:               now,
			UpdatedAt:               now,
		}); err != nil {
			return fmt.Errorf("insert asset: %w", err)
		}

		scopeDN := "Uncategorized"
		if in.Scope.Kind == domain.ScopeGroup {
			if g, err := s.loadGroupByID(ctx, q, in.Scope.GroupID, actor.AccountID); err == nil {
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

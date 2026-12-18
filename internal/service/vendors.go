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

type CreateVendorInput struct {
	CanonicalName string   `json:"canonical_name"`
	Aliases       []string `json:"aliases,omitempty"`
	GroupID       *string  `json:"group_id,omitempty"`
}

type CreateVendorLocationInput struct {
	DisplayName string `json:"display_name"`
	Address     string `json:"address,omitempty"`
	Locality    string `json:"locality,omitempty"`
	Country     string `json:"country,omitempty"`
	StoreNumber string `json:"store_number,omitempty"`
}

func (s *Service) ListVendors(ctx context.Context, actor *domain.Actor, query, groupID string) ([]domain.Vendor, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if groupID != "" {
		if err := requireGroupAccess(ctx, s.db, actor, groupID); err != nil {
			return nil, err
		}
	}

	var args []any
	sqlStr := `
		SELECT v.id, v.owner_account_id, v.group_id, v.canonical_name, v.aliases_json, v.created_at, v.updated_at
		FROM vendors v
		WHERE (
			(v.group_id IS NULL AND v.owner_account_id = ?)
			OR (v.group_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = v.group_id AND gm.account_id = ?
			))
		)
	`
	args = append(args, actor.AccountID, actor.AccountID)

	if groupID != "" {
		sqlStr += ` AND (v.group_id IS NULL OR v.group_id = ?)`
		args = append(args, groupID)
	}
	if q := strings.TrimSpace(query); q != "" {
		pat := "%" + escapeLike(strings.ToLower(q)) + "%"
		sqlStr += ` AND (LOWER(v.canonical_name) LIKE ? ESCAPE '\' OR LOWER(v.aliases_json) LIKE ? ESCAPE '\')`
		args = append(args, pat, pat)
	}
	sqlStr += ` ORDER BY v.canonical_name ASC`

	rows, err := s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Vendor
	for rows.Next() {
		var v domain.Vendor
		var gid sql.NullString
		var aliasesJSON string
		if err := rows.Scan(&v.ID, &v.OwnerAccountID, &gid, &v.CanonicalName, &aliasesJSON, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, err
		}
		if gid.Valid && gid.String != "" {
			if !actor.CanAccessGroup(gid.String) {
				continue
			}
			g := gid.String
			v.GroupID = &g
		} else if !actor.CanAccessUncategorized() {
			// Private account-level vendor aliases are not leaked to group-only tokens.
			continue
		}
		_ = json.Unmarshal([]byte(aliasesJSON), &v.Aliases)
		if v.Aliases == nil {
			v.Aliases = []string{}
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	for i := range out {
		locs, err := s.loadVendorLocations(ctx, s.db, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Locations = locs
	}
	return out, nil
}

func (s *Service) ListVendorLocations(ctx context.Context, actor *domain.Actor, vendorID string) ([]domain.VendorLocation, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.db, actor, vendorID); err != nil {
		return nil, err
	}
	return s.loadVendorLocations(ctx, s.db, vendorID)
}

func (s *Service) requireVendorVisible(ctx context.Context, q queryable, actor *domain.Actor, vendorID string) error {
	var ownerID string
	var gid sql.NullString
	err := q.QueryRowContext(ctx, `SELECT owner_account_id, group_id FROM vendors WHERE id = ?`, vendorID).Scan(&ownerID, &gid)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("vendor not found")
	}
	if err != nil {
		return err
	}
	if gid.Valid && gid.String != "" {
		return requireGroupAccess(ctx, q, actor, gid.String)
	}
	if ownerID != actor.AccountID || !actor.CanAccessUncategorized() {
		return domain.NotFoundError("vendor not found")
	}
	return nil
}

func (s *Service) loadVendorLocations(ctx context.Context, q queryable, vendorID string) ([]domain.VendorLocation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, vendor_id, display_name, address, locality, country, store_number, created_at, updated_at
		FROM vendor_locations
		WHERE vendor_id = ?
		ORDER BY display_name ASC
	`, vendorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.VendorLocation
	for rows.Next() {
		var loc domain.VendorLocation
		if err := rows.Scan(&loc.ID, &loc.VendorID, &loc.DisplayName, &loc.Address, &loc.Locality, &loc.Country, &loc.StoreNumber, &loc.CreatedAt, &loc.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, loc)
	}
	return out, rows.Err()
}

func (s *Service) CreateVendor(ctx context.Context, actor *domain.Actor, in CreateVendorInput) (*domain.Vendor, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	in.CanonicalName = strings.TrimSpace(in.CanonicalName)
	if in.CanonicalName == "" {
		return nil, domain.ValidationError("invalid_vendor", "canonical_name is required", nil)
	}
	var cleanGroupID *string
	var gidArg any = nil
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.db, actor, g); err != nil {
			return nil, err
		}
		cleanGroupID = &g
		gidArg = g
	}
	aliases := cleanStrings(in.Aliases)
	now := nowUTC()
	vid := id.New()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO vendors (id, owner_account_id, group_id, canonical_name, aliases_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, vid, actor.AccountID, gidArg, in.CanonicalName, encodeJSON(aliases), now, now); err != nil {
		return nil, fmt.Errorf("insert vendor: %w", err)
	}
	return &domain.Vendor{
		ID:             vid,
		OwnerAccountID: actor.AccountID,
		GroupID:        cleanGroupID,
		CanonicalName:  in.CanonicalName,
		Aliases:        aliases,
		Locations:      []domain.VendorLocation{},
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *Service) CreateVendorLocation(ctx context.Context, actor *domain.Actor, vendorID string, in CreateVendorLocationInput) (*domain.VendorLocation, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.db, actor, vendorID); err != nil {
		return nil, err
	}
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_vendor_location", "display_name is required", nil)
	}
	now := nowUTC()
	lid := id.New()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO vendor_locations (id, vendor_id, display_name, address, locality, country, store_number, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, lid, vendorID, in.DisplayName, strings.TrimSpace(in.Address), strings.TrimSpace(in.Locality), strings.TrimSpace(in.Country), strings.TrimSpace(in.StoreNumber), now, now); err != nil {
		return nil, fmt.Errorf("insert vendor location: %w", err)
	}
	return &domain.VendorLocation{
		ID:          lid,
		VendorID:    vendorID,
		DisplayName: in.DisplayName,
		Address:     strings.TrimSpace(in.Address),
		Locality:    strings.TrimSpace(in.Locality),
		Country:     strings.TrimSpace(in.Country),
		StoreNumber: strings.TrimSpace(in.StoreNumber),
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// canonicalizeFactsVendorTx normalizes vendor aliases/locations against caller-visible vendors
// without ever leaking private vendor aliases across accounts.
func (s *Service) canonicalizeFactsVendorTx(ctx context.Context, tx *sql.Tx, actor *domain.Actor, scope domain.Scope, facts *domain.RecordFacts) error {
	if facts.VendorID != "" {
		if err := s.requireVendorVisible(ctx, tx, actor, facts.VendorID); err != nil {
			facts.VendorID = ""
		} else {
			var cname string
			if err := tx.QueryRowContext(ctx, `SELECT canonical_name FROM vendors WHERE id = ?`, facts.VendorID).Scan(&cname); err == nil && cname != "" {
				facts.VendorName = cname
			}
		}
	}
	if facts.VendorID == "" && strings.TrimSpace(facts.VendorName) != "" {
		target := strings.ToLower(strings.TrimSpace(facts.VendorName))
		rows, err := tx.QueryContext(ctx, `
			SELECT id, group_id, canonical_name, aliases_json
			FROM vendors
			WHERE (group_id IS NULL AND owner_account_id = ?)
			   OR (group_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM group_members gm WHERE gm.group_id = vendors.group_id AND gm.account_id = ?
			   ))
		`, actor.AccountID, actor.AccountID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var vid, cname, aliasesJSON string
				var gid sql.NullString
				if err := rows.Scan(&vid, &gid, &cname, &aliasesJSON); err != nil {
					continue
				}
				if gid.Valid && gid.String != "" && !actor.CanAccessGroup(gid.String) {
					continue
				}
				if !gid.Valid && !actor.CanAccessUncategorized() {
					continue
				}
				if strings.ToLower(cname) == target {
					facts.VendorID = vid
					facts.VendorName = cname
					break
				}
				var aliases []string
				_ = json.Unmarshal([]byte(aliasesJSON), &aliases)
				matched := false
				for _, a := range aliases {
					if strings.ToLower(strings.TrimSpace(a)) == target {
						matched = true
						break
					}
				}
				if matched {
					facts.VendorID = vid
					facts.VendorName = cname
					break
				}
			}
		}
	}
	if facts.VendorID != "" && facts.VendorLocationID != "" {
		var lname string
		err := tx.QueryRowContext(ctx, `SELECT display_name FROM vendor_locations WHERE id = ? AND vendor_id = ?`, facts.VendorLocationID, facts.VendorID).Scan(&lname)
		if err == nil {
			facts.VendorLocationName = lname
		} else {
			facts.VendorLocationID = ""
		}
	} else if facts.VendorID != "" && facts.VendorLocationID == "" && strings.TrimSpace(facts.VendorLocationName) != "" {
		var lid, lname string
		err := tx.QueryRowContext(ctx, `
			SELECT id, display_name FROM vendor_locations
			WHERE vendor_id = ? AND LOWER(display_name) = ?
			LIMIT 1
		`, facts.VendorID, strings.ToLower(strings.TrimSpace(facts.VendorLocationName))).Scan(&lid, &lname)
		if err == nil {
			facts.VendorLocationID = lid
			facts.VendorLocationName = lname
		}
	}
	_ = scope
	return nil
}

func cleanStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	return out
}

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
		if err := requireGroupAccess(ctx, s.q, actor, groupID); err != nil {
			return nil, err
		}
	}

	rows, err := s.q.ListVisibleVendors(ctx, sqlc.ListVisibleVendorsParams{
		AccountID:     actor.AccountID,
		FilterGroupID: groupID,
		SearchLower:   strings.ToLower(strings.TrimSpace(query)),
	})
	if err != nil {
		return nil, err
	}

	var out []domain.Vendor
	for _, r := range rows {
		v := domain.Vendor{
			ID:             r.ID,
			OwnerAccountID: r.OwnerAccountID,
			CanonicalName:  r.CanonicalName,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		}
		if r.GroupID.Valid && r.GroupID.String != "" {
			if !actor.CanAccessGroup(r.GroupID.String) {
				continue
			}
			g := r.GroupID.String
			v.GroupID = &g
		} else if !actor.CanAccessUncategorized() {
			// Private account-level vendor aliases are not leaked to group-only tokens.
			continue
		}
		_ = json.Unmarshal([]byte(r.AliasesJson), &v.Aliases)
		if v.Aliases == nil {
			v.Aliases = []string{}
		}
		out = append(out, v)
	}

	for i := range out {
		locs, err := s.loadVendorLocations(ctx, s.q, out[i].ID)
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
	if err := s.requireVendorVisible(ctx, s.q, actor, vendorID); err != nil {
		return nil, err
	}
	return s.loadVendorLocations(ctx, s.q, vendorID)
}

func (s *Service) requireVendorVisible(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, vendorID string) error {
	vis, err := q.GetVendorVisibility(ctx, vendorID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotFoundError("vendor not found")
	}
	if err != nil {
		return err
	}
	if vis.GroupID.Valid && vis.GroupID.String != "" {
		return requireGroupAccess(ctx, q, actor, vis.GroupID.String)
	}
	if vis.OwnerAccountID != actor.AccountID || !actor.CanAccessUncategorized() {
		return domain.NotFoundError("vendor not found")
	}
	return nil
}

func (s *Service) loadVendorLocations(ctx context.Context, q *sqlc.Queries, vendorID string) ([]domain.VendorLocation, error) {
	rows, err := q.ListVendorLocations(ctx, vendorID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.VendorLocation, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.VendorLocation{
			ID:          r.ID,
			VendorID:    r.VendorID,
			DisplayName: r.DisplayName,
			Address:     r.Address,
			Locality:    r.Locality,
			Country:     r.Country,
			StoreNumber: r.StoreNumber,
			CreatedAt:   r.CreatedAt,
			UpdatedAt:   r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Service) CreateVendor(ctx context.Context, actor *domain.Actor, in CreateVendorInput) (*domain.Vendor, error) {
	if err := requireScope(actor, domain.ScopeVendorsWrite); err != nil {
		return nil, err
	}
	in.CanonicalName = strings.TrimSpace(in.CanonicalName)
	if in.CanonicalName == "" {
		return nil, domain.ValidationError("invalid_vendor", "canonical_name is required", nil)
	}
	var cleanGroupID *string
	if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
		g := strings.TrimSpace(*in.GroupID)
		if err := requireGroupAccess(ctx, s.q, actor, g); err != nil {
			return nil, err
		}
		cleanGroupID = &g
	} else if !actor.CanAccessUncategorized() {
		return nil, domain.ForbiddenError("private uncategorized vendor creation is not permitted for this token")
	}
	in.GroupID = cleanGroupID
	return insertVendor(ctx, s.q, actor.AccountID, in)
}

func insertVendor(ctx context.Context, q *sqlc.Queries, accountID string, in CreateVendorInput) (*domain.Vendor, error) {
	aliases := cleanStrings(in.Aliases)
	now := nowUTC()
	vid := id.New()

	if err := q.InsertVendor(ctx, sqlc.InsertVendorParams{
		ID:             vid,
		OwnerAccountID: accountID,
		GroupID:        nullStrPtr(in.GroupID),
		CanonicalName:  in.CanonicalName,
		AliasesJson:    encodeJSON(aliases),
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		return nil, fmt.Errorf("insert vendor: %w", err)
	}
	return &domain.Vendor{
		ID:             vid,
		OwnerAccountID: accountID,
		GroupID:        in.GroupID,
		CanonicalName:  in.CanonicalName,
		Aliases:        aliases,
		Locations:      []domain.VendorLocation{},
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *Service) CreateVendorLocation(ctx context.Context, actor *domain.Actor, vendorID string, in CreateVendorLocationInput) (*domain.VendorLocation, error) {
	if err := requireScope(actor, domain.ScopeVendorsWrite); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.q, actor, vendorID); err != nil {
		return nil, err
	}
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.DisplayName == "" {
		return nil, domain.ValidationError("invalid_vendor_location", "display_name is required", nil)
	}
	return insertVendorLocation(ctx, s.q, vendorID, in)
}

func insertVendorLocation(ctx context.Context, q *sqlc.Queries, vendorID string, in CreateVendorLocationInput) (*domain.VendorLocation, error) {
	now := nowUTC()
	lid := id.New()
	addr := strings.TrimSpace(in.Address)
	loc := strings.TrimSpace(in.Locality)
	ctry := strings.TrimSpace(in.Country)
	store := strings.TrimSpace(in.StoreNumber)
	if err := q.InsertVendorLocation(ctx, sqlc.InsertVendorLocationParams{
		ID:          lid,
		VendorID:    vendorID,
		DisplayName: in.DisplayName,
		Address:     addr,
		Locality:    loc,
		Country:     ctry,
		StoreNumber: store,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		return nil, fmt.Errorf("insert vendor location: %w", err)
	}
	return &domain.VendorLocation{
		ID:          lid,
		VendorID:    vendorID,
		DisplayName: in.DisplayName,
		Address:     addr,
		Locality:    loc,
		Country:     ctry,
		StoreNumber: store,
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// canonicalizeFactsVendorTx normalizes vendor aliases/locations against caller-visible vendors
// without ever leaking private vendor aliases across accounts.
func (s *Service) canonicalizeFactsVendorTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, scope domain.Scope, facts *domain.RecordFacts) error {
	if facts.VendorID != "" {
		if err := s.requireVendorVisible(ctx, q, actor, facts.VendorID); err != nil {
			facts.VendorID = ""
		} else if cname, err := q.GetVendorCanonicalName(ctx, facts.VendorID); err == nil && cname != "" {
			facts.VendorName = cname
		}
	}
	if facts.VendorID == "" && strings.TrimSpace(facts.VendorName) != "" {
		target := strings.ToLower(strings.TrimSpace(facts.VendorName))
		rows, err := q.ListVisibleVendors(ctx, sqlc.ListVisibleVendorsParams{
			AccountID:     actor.AccountID,
			FilterGroupID: "",
			SearchLower:   "",
		})
		if err == nil {
			for _, r := range rows {
				if r.GroupID.Valid && r.GroupID.String != "" && !actor.CanAccessGroup(r.GroupID.String) {
					continue
				}
				if !r.GroupID.Valid && !actor.CanAccessUncategorized() {
					continue
				}
				if strings.ToLower(r.CanonicalName) == target {
					facts.VendorID = r.ID
					facts.VendorName = r.CanonicalName
					break
				}
				var aliases []string
				_ = json.Unmarshal([]byte(r.AliasesJson), &aliases)
				matched := false
				for _, a := range aliases {
					if strings.ToLower(strings.TrimSpace(a)) == target {
						matched = true
						break
					}
				}
				if matched {
					facts.VendorID = r.ID
					facts.VendorName = r.CanonicalName
					break
				}
			}
		}
	}
	if facts.VendorID != "" && facts.VendorLocationID != "" {
		lname, err := q.GetVendorLocationByIDAndVendor(ctx, sqlc.GetVendorLocationByIDAndVendorParams{
			ID:       facts.VendorLocationID,
			VendorID: facts.VendorID,
		})
		if err == nil {
			facts.VendorLocationName = lname
		} else {
			facts.VendorLocationID = ""
		}
	} else if facts.VendorID != "" && facts.VendorLocationID == "" && strings.TrimSpace(facts.VendorLocationName) != "" {
		loc, err := q.FindVendorLocationByName(ctx, sqlc.FindVendorLocationByNameParams{
			VendorID:    facts.VendorID,
			DisplayName: strings.ToLower(strings.TrimSpace(facts.VendorLocationName)),
		})
		if err == nil {
			facts.VendorLocationID = loc.ID
			facts.VendorLocationName = loc.DisplayName
		}
	}
	_ = scope
	return nil
}

// recordProposalMerchantTx permits only incidental creation in the current case's
// authorized scope. It never edits another merchant or creates in a suggested destination.
func recordProposalMerchantTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, scope domain.Scope, facts *domain.RecordFacts) error {
	if actor.Kind != domain.ActorAgent {
		return nil
	}
	if facts.VendorID == "" && strings.TrimSpace(facts.VendorName) != "" {
		in := CreateVendorInput{CanonicalName: strings.TrimSpace(facts.VendorName)}
		if scope.Kind == domain.ScopeGroup {
			in.GroupID = &scope.GroupID
		}
		vendor, err := insertVendor(ctx, q, actor.AccountID, in)
		if err != nil {
			return err
		}
		facts.VendorID = vendor.ID
	}
	if facts.VendorID == "" || facts.VendorLocationID != "" || strings.TrimSpace(facts.VendorLocationName) == "" {
		return nil
	}
	vis, err := q.GetVendorVisibility(ctx, facts.VendorID)
	if err != nil {
		return err
	}
	if scope.Kind == domain.ScopeGroup {
		if vis.GroupID.String != scope.GroupID {
			return nil
		}
	} else if vis.GroupID.Valid || vis.OwnerAccountID != actor.AccountID {
		return nil
	}
	location, err := insertVendorLocation(ctx, q, facts.VendorID, CreateVendorLocationInput{DisplayName: strings.TrimSpace(facts.VendorLocationName)})
	if err != nil {
		return err
	}
	facts.VendorLocationID = location.ID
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

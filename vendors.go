package records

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

func (s *Records) ListVendors(ctx context.Context, actor *domain.Actor, query, groupID string) ([]domain.Vendor, error) {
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

	vendorSrcs := map[string][]string{}
	if sRows, sErr := s.q.ListActiveVendorSources(ctx, actor.AccountID); sErr == nil {
		for _, sr := range sRows {
			vendorSrcs[sr.VendorID] = append(vendorSrcs[sr.VendorID], sr.CaseID)
		}
	}
	locSrcs := map[string][]string{}
	if lRows, lErr := s.q.ListActiveVendorLocationSources(ctx, actor.AccountID); lErr == nil {
		for _, lr := range lRows {
			locSrcs[lr.LocationID] = append(locSrcs[lr.LocationID], lr.CaseID)
		}
	}

	var out []domain.Vendor
	for _, r := range rows {
		st := r.Status
		if st == "" {
			st = "active"
		}
		srcs := vendorSrcs[r.ID]
		v := domain.Vendor{
			ID:             r.ID,
			OwnerAccountID: r.OwnerAccountID,
			CanonicalName:  r.CanonicalName,
			Status:         st,
			SourceCaseIDs:  srcs,
			CanDelete:      st == "provisional" && len(srcs) == 0,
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
		locs, err := s.loadVendorLocations(ctx, s.q, out[i].ID, locSrcs)
		if err != nil {
			return nil, err
		}
		out[i].Locations = locs
	}
	return out, nil
}

func (s *Records) ListVendorLocations(ctx context.Context, actor *domain.Actor, vendorID string) ([]domain.VendorLocation, error) {
	if err := requireScope(actor, domain.ScopeContextRead); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.q, actor, vendorID); err != nil {
		return nil, err
	}
	locSrcs := map[string][]string{}
	if lRows, lErr := s.q.ListActiveVendorLocationSources(ctx, actor.AccountID); lErr == nil {
		for _, lr := range lRows {
			locSrcs[lr.LocationID] = append(locSrcs[lr.LocationID], lr.CaseID)
		}
	}
	return s.loadVendorLocations(ctx, s.q, vendorID, locSrcs)
}

func (s *Records) requireVendorVisible(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, vendorID string) error {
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

func (s *Records) loadVendorLocations(ctx context.Context, q *sqlc.Queries, vendorID string, locSrcs map[string][]string) ([]domain.VendorLocation, error) {
	rows, err := q.ListVendorLocations(ctx, vendorID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.VendorLocation, 0, len(rows))
	for _, r := range rows {
		st := r.Status
		if st == "" {
			st = "active"
		}
		var srcs []string
		if locSrcs != nil {
			srcs = locSrcs[r.ID]
		}
		out = append(out, domain.VendorLocation{
			ID:            r.ID,
			VendorID:      r.VendorID,
			DisplayName:   r.DisplayName,
			Address:       r.Address,
			Locality:      r.Locality,
			Country:       r.Country,
			StoreNumber:   r.StoreNumber,
			Status:        st,
			SourceCaseIDs: srcs,
			CanDelete:     st == "provisional" && len(srcs) == 0,
			CreatedAt:     r.CreatedAt,
			UpdatedAt:     r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Records) CreateVendor(ctx context.Context, actor *domain.Actor, in CreateVendorInput) (*domain.Vendor, error) {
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
	return insertVendor(ctx, s.q, actor.AccountID, in, "active")
}

func insertVendor(ctx context.Context, q *sqlc.Queries, accountID string, in CreateVendorInput, status string) (*domain.Vendor, error) {
	if status == "" {
		status = "active"
	}
	aliases := cleanStrings(in.Aliases)
	now := nowUTC()
	vid := id.New()

	if err := q.InsertVendor(ctx, sqlc.InsertVendorParams{
		ID:             vid,
		OwnerAccountID: accountID,
		GroupID:        nullStrPtr(in.GroupID),
		CanonicalName:  in.CanonicalName,
		AliasesJson:    encodeJSON(aliases),
		Status:         status,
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
		Status:         status,
		Locations:      []domain.VendorLocation{},
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *Records) CreateVendorLocation(ctx context.Context, actor *domain.Actor, vendorID string, in CreateVendorLocationInput) (*domain.VendorLocation, error) {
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
	return insertVendorLocation(ctx, s.q, vendorID, in, "active")
}

func insertVendorLocation(ctx context.Context, q *sqlc.Queries, vendorID string, in CreateVendorLocationInput, status string) (*domain.VendorLocation, error) {
	if status == "" {
		status = "active"
	}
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
		Status:      status,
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
		Status:      status,
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// canonicalizeFactsVendorTx normalizes vendor aliases/locations against caller-visible vendors
// without ever leaking private vendor aliases across accounts.
func (s *Records) canonicalizeFactsVendorTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, scope domain.Scope, facts *domain.RecordFacts) error {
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

// isCustomerSupplyAddress guards against misclassifying a customer supply,
// billing, or shipping address as a merchant branch/location (#126).
func isCustomerSupplyAddress(facts *domain.RecordFacts, candidate string) bool {
	cand := strings.ToLower(strings.TrimSpace(candidate))
	if cand == "" || facts == nil || len(facts.Attributes) == 0 {
		return false
	}
	for _, key := range []string{"service.address", "billing.address", "shipping.address"} {
		attr, ok := facts.Attributes[key]
		if !ok {
			continue
		}
		if s, ok := attr.Value.(string); ok && strings.ToLower(strings.TrimSpace(s)) == cand {
			return true
		}
	}
	return false
}

// recordProposalMerchantTx permits only incidental provisional creation in the
// current case's authorized scope. It never edits another merchant, never
// creates in a suggested destination, and never treats a customer supply
// address as a merchant branch (#126).
func recordProposalMerchantTx(ctx context.Context, q *sqlc.Queries, actor *domain.Actor, scope domain.Scope, facts *domain.RecordFacts) error {
	if actor.Kind != domain.ActorAgent {
		return nil
	}
	if facts.VendorID == "" && strings.TrimSpace(facts.VendorName) != "" {
		in := CreateVendorInput{CanonicalName: strings.TrimSpace(facts.VendorName)}
		if scope.Kind == domain.ScopeGroup {
			in.GroupID = &scope.GroupID
		}
		vendor, err := insertVendor(ctx, q, actor.AccountID, in, "provisional")
		if err != nil {
			return err
		}
		facts.VendorID = vendor.ID
	}
	if facts.VendorID == "" || facts.VendorLocationID != "" || strings.TrimSpace(facts.VendorLocationName) == "" {
		return nil
	}
	if isCustomerSupplyAddress(facts, facts.VendorLocationName) {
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
	location, err := insertVendorLocation(ctx, q, facts.VendorID, CreateVendorLocationInput{DisplayName: strings.TrimSpace(facts.VendorLocationName)}, "provisional")
	if err != nil {
		return err
	}
	facts.VendorLocationID = location.ID
	return nil
}

// syncProvisionalMerchantSourcesTx reconciles vendor_sources and
// vendor_location_sources for caseID without mutating existing active entries (#126).
func (s *Records) syncProvisionalMerchantSourcesTx(ctx context.Context, q *sqlc.Queries, caseID string, facts *domain.RecordFacts, now string) error {
	if err := q.DeleteVendorSourcesForCase(ctx, caseID); err != nil {
		return fmt.Errorf("clear vendor sources: %w", err)
	}
	if err := q.DeleteVendorLocationSourcesForCase(ctx, caseID); err != nil {
		return fmt.Errorf("clear vendor location sources: %w", err)
	}
	if facts.VendorID != "" {
		if err := q.UpsertVendorSource(ctx, sqlc.UpsertVendorSourceParams{
			VendorID:  facts.VendorID,
			CaseID:    caseID,
			CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("upsert vendor source: %w", err)
		}
		if facts.VendorLocationID != "" && !isCustomerSupplyAddress(facts, facts.VendorLocationName) {
			if err := q.UpsertVendorLocationSource(ctx, sqlc.UpsertVendorLocationSourceParams{
				LocationID: facts.VendorLocationID,
				CaseID:     caseID,
				CreatedAt:  now,
			}); err != nil {
				return fmt.Errorf("upsert vendor location source: %w", err)
			}
		}
	}
	return nil
}

// promoteProvisionalMerchantTx promotes a provisional merchant and/or branch
// referenced by facts in place on approval, keeping stable IDs across all
// referring pending records (#126).
func (s *Records) promoteProvisionalMerchantTx(ctx context.Context, q *sqlc.Queries, facts *domain.RecordFacts, now string) error {
	if facts.VendorID != "" {
		if v, err := q.GetVendorByID(ctx, facts.VendorID); err == nil && v.Status == "provisional" {
			if err := q.PromoteVendor(ctx, sqlc.PromoteVendorParams{
				UpdatedAt: now,
				ID:        facts.VendorID,
			}); err != nil {
				return fmt.Errorf("promote provisional vendor: %w", err)
			}
		}
	}
	if facts.VendorID != "" && facts.VendorLocationID != "" {
		if loc, err := q.GetVendorLocationByID(ctx, sqlc.GetVendorLocationByIDParams{
			ID:       facts.VendorLocationID,
			VendorID: facts.VendorID,
		}); err == nil && loc.Status == "provisional" {
			if err := q.PromoteVendorLocation(ctx, sqlc.PromoteVendorLocationParams{
				UpdatedAt: now,
				ID:        facts.VendorLocationID,
			}); err != nil {
				return fmt.Errorf("promote provisional vendor location: %w", err)
			}
		}
	}
	return nil
}

// PromoteProvisionalVendor explicitly promotes a visible provisional merchant to active in place (#126).
func (s *Records) PromoteProvisionalVendor(ctx context.Context, actor *domain.Actor, vendorID string) (*domain.Vendor, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.q, actor, vendorID); err != nil {
		return nil, err
	}
	v, err := s.q.GetVendorByID(ctx, vendorID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && v.Status == "deleted") {
		return nil, domain.NotFoundError("vendor not found")
	} else if err != nil {
		return nil, err
	}
	if err := s.q.PromoteVendor(ctx, sqlc.PromoteVendorParams{
		UpdatedAt: nowUTC(),
		ID:        vendorID,
	}); err != nil {
		return nil, err
	}
	vendors, err := s.ListVendors(ctx, actor, "", "")
	if err != nil {
		return nil, err
	}
	for i := range vendors {
		if vendors[i].ID == vendorID {
			return &vendors[i], nil
		}
	}
	return nil, domain.NotFoundError("vendor not found")
}

// PromoteProvisionalVendorLocation explicitly promotes a visible provisional branch to active in place (#126).
func (s *Records) PromoteProvisionalVendorLocation(ctx context.Context, actor *domain.Actor, vendorID, locationID string) (*domain.VendorLocation, error) {
	if err := requireHuman(actor); err != nil {
		return nil, err
	}
	if err := s.requireVendorVisible(ctx, s.q, actor, vendorID); err != nil {
		return nil, err
	}
	loc, err := s.q.GetVendorLocationByID(ctx, sqlc.GetVendorLocationByIDParams{
		ID:       locationID,
		VendorID: vendorID,
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && loc.Status == "deleted") {
		return nil, domain.NotFoundError("vendor location not found")
	} else if err != nil {
		return nil, err
	}
	if err := s.q.PromoteVendorLocation(ctx, sqlc.PromoteVendorLocationParams{
		UpdatedAt: nowUTC(),
		ID:        locationID,
	}); err != nil {
		return nil, err
	}
	locs, err := s.ListVendorLocations(ctx, actor, vendorID)
	if err != nil {
		return nil, err
	}
	for i := range locs {
		if locs[i].ID == locationID {
			return &locs[i], nil
		}
	}
	return nil, domain.NotFoundError("vendor location not found")
}

// DeleteProvisionalVendor safely removes an unaccepted provisional merchant only
// when it has zero active (non-trashed) source records and zero approved case references.
// When referenced only by dismissed (trashed) records, it leaves a recoverable
// tombstone so restoring from Trash preserves referential integrity (#126).
func (s *Records) DeleteProvisionalVendor(ctx context.Context, actor *domain.Actor, vendorID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := s.requireVendorVisible(ctx, q, actor, vendorID); err != nil {
			return err
		}
		v, err := q.GetVendorByID(ctx, vendorID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("vendor not found")
		}
		if err != nil {
			return err
		}
		if v.Status != "provisional" {
			return domain.ConflictError("vendor_not_provisional", "only unaccepted provisional merchants can be deleted", nil)
		}
		activeCount, err := q.CountActiveSourcesForVendor(ctx, vendorID)
		if err != nil {
			return err
		}
		if activeCount > 0 {
			return domain.ConflictError("vendor_still_referenced", fmt.Sprintf("merchant is still referenced by %d active inbox record(s)", activeCount), nil)
		}
		approvedCount, err := q.CountApprovedCasesReferencingVendor(ctx, nullStr(vendorID))
		if err != nil {
			return err
		}
		if approvedCount > 0 {
			return domain.ConflictError("vendor_historically_referenced", "merchant is referenced by approved record history and cannot be deleted", nil)
		}
		allCount, err := q.CountAllSourcesForVendor(ctx, vendorID)
		if err != nil {
			return err
		}
		if allCount > 0 {
			now := nowUTC()
			updated, err := q.SoftDeleteProvisionalVendorByID(ctx, sqlc.SoftDeleteProvisionalVendorByIDParams{
				DeletedAt: nullStr(now),
				UpdatedAt: now,
				ID:        vendorID,
			})
			if err != nil {
				return err
			}
			if updated == 0 {
				return domain.ConflictError("vendor_not_provisional", "merchant could not be deleted", nil)
			}
			return nil
		}
		deleted, err := q.DeleteProvisionalVendorByID(ctx, vendorID)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return domain.ConflictError("vendor_not_provisional", "merchant could not be deleted", nil)
		}
		return nil
	})
}

// DeleteProvisionalVendorLocation safely removes an unaccepted provisional branch
// only when it has zero active source records and zero approved case references.
// When referenced only by dismissed (trashed) records, it leaves a recoverable
// tombstone so restoring from Trash preserves referential integrity (#126).
func (s *Records) DeleteProvisionalVendorLocation(ctx context.Context, actor *domain.Actor, vendorID, locationID string) error {
	if err := requireHuman(actor); err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlc.Queries) error {
		if err := s.requireVendorVisible(ctx, q, actor, vendorID); err != nil {
			return err
		}
		loc, err := q.GetVendorLocationByID(ctx, sqlc.GetVendorLocationByIDParams{
			ID:       locationID,
			VendorID: vendorID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFoundError("vendor location not found")
		}
		if err != nil {
			return err
		}
		if loc.Status != "provisional" {
			return domain.ConflictError("vendor_location_not_provisional", "only unaccepted provisional branches can be deleted", nil)
		}
		activeCount, err := q.CountActiveSourcesForVendorLocation(ctx, locationID)
		if err != nil {
			return err
		}
		if activeCount > 0 {
			return domain.ConflictError("vendor_location_still_referenced", fmt.Sprintf("branch is still referenced by %d active inbox record(s)", activeCount), nil)
		}
		approvedCount, err := q.CountApprovedCasesReferencingVendorLocation(ctx, nullStr(locationID))
		if err != nil {
			return err
		}
		if approvedCount > 0 {
			return domain.ConflictError("vendor_location_historically_referenced", "branch is referenced by approved record history and cannot be deleted", nil)
		}
		allCount, err := q.CountAllSourcesForVendorLocation(ctx, locationID)
		if err != nil {
			return err
		}
		if allCount > 0 {
			now := nowUTC()
			updated, err := q.SoftDeleteProvisionalVendorLocationByID(ctx, sqlc.SoftDeleteProvisionalVendorLocationByIDParams{
				DeletedAt: nullStr(now),
				UpdatedAt: now,
				ID:        locationID,
				VendorID:  vendorID,
			})
			if err != nil {
				return err
			}
			if updated == 0 {
				return domain.ConflictError("vendor_location_not_provisional", "branch could not be deleted", nil)
			}
			return nil
		}
		deleted, err := q.DeleteProvisionalVendorLocationByID(ctx, sqlc.DeleteProvisionalVendorLocationByIDParams{
			ID:       locationID,
			VendorID: vendorID,
		})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return domain.ConflictError("vendor_location_not_provisional", "branch could not be deleted", nil)
		}
		return nil
	})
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

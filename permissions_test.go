package records_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func TestStoryBasedPermissionsAndExplicitGroupSelection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 16<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "pass-owner-123",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	gName := "Home"
	grp, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	if _, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "empty", PermissionStories: []string{}, Scopes: []string{}}); err == nil {
		t.Fatal("explicit empty permission selection silently granted defaults")
	}
	// Empty selected-groups list must be rejected (never silently widens to all groups).
	if _, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:              "Bad empty selected",
		PermissionStories: []string{"find_records"},
		GroupAccessMode:   "selected",
		AllowedGroupIDs:   []string{},
	}); err == nil {
		t.Fatalf("expected error for group_access_mode=selected with empty group list")
	}

	// Unimplemented placeholder story must be rejected rather than silently granting permissions.
	if _, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:              "Future story",
		PermissionStories: []string{"organise_records"},
	}); err == nil {
		t.Fatalf("expected error for unimplemented story organise_records")
	}

	// 1. upload_receipts: can capture, cannot read existing cases or create vendors.
	upRaw, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:              "Uploader",
		PermissionStories: []string{"upload_receipts"},
		GroupAccessMode:   "selected",
		AllowedGroupIDs:   []string{grp.ID},
		AllowUncategorized: func() *bool {
			b := false
			return &b
		}(),
	})
	if err != nil {
		t.Fatalf("create upload token: %v", err)
	}
	uploader, _ := svc.AuthenticateBearerToken(ctx, upRaw)
	created, err := svc.CaptureCases(ctx, uploader, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Files: []records.CaptureFileInput{{Filename: "r.txt", Reader: bytes.NewReader([]byte("receipt")), Source: "upload"}},
	})
	if err != nil {
		t.Fatalf("upload_receipts should permit capture: %v", err)
	}
	if _, err := svc.GetCase(ctx, uploader, created[0].ID); err == nil {
		t.Fatalf("upload_receipts must not permit reading cases")
	}
	if _, err := svc.CreateVendor(ctx, uploader, records.CreateVendorInput{CanonicalName: "X", GroupID: &grp.ID}); err == nil {
		t.Fatalf("upload_receipts must not permit creating vendors")
	}

	// 2. process_inbox: can propose vendor name in proposal, CANNOT independently create vendors.
	inRaw, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:              "Processor",
		PermissionStories: []string{"process_inbox"},
		GroupAccessMode:   "selected",
		AllowedGroupIDs:   []string{grp.ID},
		AllowUncategorized: func() *bool {
			b := false
			return &b
		}(),
	})
	if err != nil {
		t.Fatalf("create inbox token: %v", err)
	}
	processor, _ := svc.AuthenticateBearerToken(ctx, inRaw)
	if _, err := svc.GetCase(ctx, processor, created[0].ID); err != nil {
		t.Fatalf("process_inbox should read eligible case: %v", err)
	}
	if _, err := svc.CreateVendor(ctx, processor, records.CreateVendorInput{CanonicalName: "Standalone", GroupID: &grp.ID}); err == nil {
		t.Fatalf("process_inbox must not permit standalone vendor creation without vendors:write")
	}
	groupScope := domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID}
	otherName := "Restricted"
	otherGroup, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &otherName})
	if err != nil {
		t.Fatal(err)
	}
	otherScope := domain.Scope{Kind: domain.ScopeGroup, GroupID: otherGroup.ID}
	if _, err := svc.SubmitProposal(ctx, processor, created[0].ID, records.SubmitProposalInput{
		BaseRevisionID: created[0].RevisionID, SuggestedScope: &otherScope,
		Facts: domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Outside scope", Currency: "AUD"}, CreateMissingMerchant: true,
	}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("inaccessible destination accepted: %v", err)
	}
	proposed, err := svc.SubmitProposal(ctx, processor, created[0].ID, records.SubmitProposalInput{
		BaseRevisionID: created[0].RevisionID, SuggestedScope: &groupScope, CreateMissingMerchant: true,
		Facts: domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Suggested Hardware", VendorLocationName: "Local branch", Currency: "AUD"},
	})
	if err != nil {
		t.Fatalf("process_inbox should permit incidental merchant and branch on proposal: %v", err)
	}
	if proposed.Facts.VendorID == "" || proposed.Facts.VendorLocationID == "" || proposed.ApprovedRevisionID != "" || proposed.Scope != groupScope {
		t.Fatal("proposal did not preserve human review and original scope with new merchant/location")
	}
	if _, err := svc.MoveCaseScope(ctx, processor, proposed.ID, records.MoveCaseScopeInput{BaseRevisionID: proposed.RevisionID, Scope: groupScope}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("processor could move case: %v", err)
	}
	if _, err := svc.ApproveRevision(ctx, processor, proposed.ID, records.ApproveInput{BaseRevisionID: proposed.RevisionID}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("processor could approve case: %v", err)
	}
	for _, mode := range []domain.ProcessingMode{domain.ModeHumanOnly, domain.ModeHumanFirst} {
		hidden, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{Scope: groupScope, ProcessingMode: mode, CaptureNote: "private evidence"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.GetCase(ctx, processor, hidden[0].ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("processor could read hidden %s case: %v", mode, err)
		}
	}

	// Find records is read-only, including proof and warranty information.
	findRaw, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "Finder", PermissionStories: []string{"find_records"}, GroupAccessMode: "selected", AllowedGroupIDs: []string{grp.ID}, AllowUncategorized: boolPointer(false)})
	if err != nil {
		t.Fatal(err)
	}
	finder, err := svc.AuthenticateBearerToken(ctx, findRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetCase(ctx, finder, proposed.ID); err != nil {
		t.Fatal(err)
	}
	if !finder.HasScope(domain.ScopeAttachmentsRead) || finder.HasScope(domain.ScopeTasksClaim) {
		t.Fatal("finder attachment and task scopes are incorrect")
	}
	asset, err := svc.CreateAsset(ctx, human, records.CreateAssetInput{Scope: groupScope, Name: "Warranty fixture"})
	if err != nil {
		t.Fatal(err)
	}
	assets, err := svc.ListAssets(ctx, finder, records.ListAssetsFilter{View: "all"})
	if err != nil || !slices.ContainsFunc(assets, func(item domain.Asset) bool { return item.ID == asset.ID }) {
		t.Fatalf("finder cannot read asset: %v", err)
	}
	if _, err := svc.CaptureCases(ctx, finder, records.CaptureCaseInput{Scope: groupScope}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finder can upload: %v", err)
	}
	if _, err := svc.SubmitProposal(ctx, finder, proposed.ID, records.SubmitProposalInput{BaseRevisionID: proposed.RevisionID}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finder can propose: %v", err)
	}

	// Private-only is distinct from unrestricted and survives rotation.
	private, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{CaptureNote: "private"})
	if err != nil {
		t.Fatal(err)
	}
	privateRaw, privateToken, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "Private finder", PermissionStories: []string{"find_records"}, GroupAccessMode: "none", AllowUncategorized: boolPointer(true)})
	if err != nil {
		t.Fatal(err)
	}
	privateActor, err := svc.AuthenticateBearerToken(ctx, privateRaw)
	if err != nil {
		t.Fatal(err)
	}
	if privateActor.CanAccessGroup(grp.ID) || !privateActor.CanAccessUncategorized() {
		t.Fatal("private-only credential has incorrect boundaries")
	}
	if _, err := svc.GetCase(ctx, privateActor, private[0].ID); err != nil {
		t.Fatalf("private-only credential cannot read private record: %v", err)
	}
	if _, err := svc.GetCase(ctx, privateActor, proposed.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("private-only credential read group record: %v", err)
	}
	groups, err := svc.ListGroups(ctx, privateActor)
	if err != nil || len(groups) != 0 {
		t.Fatalf("private-only credential saw groups: %v", err)
	}
	rotatedRaw, rotated, err := svc.RotateAgentToken(ctx, human, privateToken.ID)
	if err != nil || rotated.GroupAccessMode != "none" || !slices.Equal(rotated.Scopes, privateToken.Scopes) {
		t.Fatalf("rotation changed permissions: %v", err)
	}
	privateActor, err = svc.AuthenticateBearerToken(ctx, rotatedRaw)
	if err != nil || privateActor.CanAccessGroup(grp.ID) {
		t.Fatal("rotation widened group access")
	}

	// 3. manage_merchants: can create group vendor + location, cannot create private vendor when allow_uncategorized=false.
	mRaw, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:              "Merchants",
		PermissionStories: []string{"manage_merchants"},
		GroupAccessMode:   "selected",
		AllowedGroupIDs:   []string{grp.ID},
		AllowUncategorized: func() *bool {
			b := false
			return &b
		}(),
	})
	if err != nil {
		t.Fatalf("create merchants token: %v", err)
	}
	merchMgr, _ := svc.AuthenticateBearerToken(ctx, mRaw)
	v, err := svc.CreateVendor(ctx, merchMgr, records.CreateVendorInput{CanonicalName: "Bunnings", GroupID: &grp.ID})
	if err != nil {
		t.Fatalf("manage_merchants should permit group vendor creation: %v", err)
	}
	if _, err := svc.CreateVendorLocation(ctx, merchMgr, v.ID, records.CreateVendorLocationInput{DisplayName: "Ringwood"}); err != nil {
		t.Fatalf("manage_merchants should permit vendor location creation: %v", err)
	}
	if _, err := svc.CreateVendor(ctx, merchMgr, records.CreateVendorInput{CanonicalName: "Private Vendor"}); err == nil {
		t.Fatalf("group-only manage_merchants token must not create private account-level vendors")
	}
	if _, err := svc.GetCase(ctx, merchMgr, created[0].ID); err == nil {
		t.Fatalf("manage_merchants must not read cases")
	}
}

func TestProposalMerchantCreationScopeBoundaries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 16<<20)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "pass-owner-123",
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	nameA, nameB := "GroupA", "GroupB"
	grpA, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &nameA, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	grpB, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &nameB, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	scopeA := domain.Scope{Kind: domain.ScopeGroup, GroupID: grpA.ID}
	scopeB := domain.Scope{Kind: domain.ScopeGroup, GroupID: grpB.ID}

	// Pre-existing vendor in GroupB and private vendor owned by human.
	vendorB, err := svc.CreateVendor(ctx, human, records.CreateVendorInput{CanonicalName: "VendorBOnly", GroupID: &grpB.ID})
	if err != nil {
		t.Fatal(err)
	}
	privVendor, err := svc.CreateVendor(ctx, human, records.CreateVendorInput{CanonicalName: "PrivateOnlyVendor"})
	if err != nil {
		t.Fatal(err)
	}

	cA, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{Scope: scopeA, CaptureNote: "merchant test"})
	if err != nil {
		t.Fatal(err)
	}

	// Agent has process_inbox for BOTH GroupA and GroupB, no vendors:write, no uncategorized.
	rawTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:               "InboxBoth",
		PermissionStories:  []string{"process_inbox"},
		GroupAccessMode:    "selected",
		AllowedGroupIDs:    []string{grpA.ID, grpB.ID},
		AllowUncategorized: boolPointer(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default CreateMissingMerchant=false creates ZERO persistent vendors.
	p1, err := svc.SubmitProposal(ctx, agent, cA[0].ID, records.SubmitProposalInput{
		BaseRevisionID: cA[0].RevisionID,
		Facts:          domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "NotPersisted", Currency: "AUD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Facts.VendorID != "" {
		t.Fatalf("expected no vendor created when CreateMissingMerchant=false, got %q", p1.Facts.VendorID)
	}

	// 2. CreateMissingMerchant=true creates ONLY in current case scope (GroupA), NEVER in SuggestedScope (GroupB).
	p2, err := svc.SubmitProposal(ctx, agent, cA[0].ID, records.SubmitProposalInput{
		BaseRevisionID:        p1.RevisionID,
		SuggestedScope:        &scopeB,
		CreateMissingMerchant: true,
		Facts:                 domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "CaseScopedShop", VendorLocationName: "Main St", Currency: "AUD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p2.Facts.VendorID == "" {
		t.Fatal("expected vendor created in case scope")
	}
	vA, err := svc.ListVendors(ctx, human, "CaseScopedShop", grpA.ID)
	if err != nil || len(vA) != 1 || vA[0].GroupID == nil || *vA[0].GroupID != grpA.ID {
		t.Fatalf("expected vendor strictly in GroupA, got %+v err=%v", vA, err)
	}
	vB, err := svc.ListVendors(ctx, human, "CaseScopedShop", grpB.ID)
	if err != nil || len(vB) != 0 {
		t.Fatalf("vendor leaked into SuggestedScope GroupB: %+v err=%v", vB, err)
	}

	// 3. Cannot add branch locations onto another group's or private vendor via a GroupA proposal.
	p3, err := svc.SubmitProposal(ctx, agent, cA[0].ID, records.SubmitProposalInput{
		BaseRevisionID:        p2.RevisionID,
		CreateMissingMerchant: true,
		Facts:                 domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorID: vendorB.ID, VendorLocationName: "InjectedBranchB", Currency: "AUD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	locsB, err := svc.ListVendorLocations(ctx, human, vendorB.ID)
	if err != nil || len(locsB) != 0 {
		t.Fatalf("proposal must not inject branch into another group's vendor: %+v err=%v", locsB, err)
	}
	if _, err := svc.SubmitProposal(ctx, agent, cA[0].ID, records.SubmitProposalInput{
		BaseRevisionID:        p3.RevisionID,
		CreateMissingMerchant: true,
		Facts:                 domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorID: privVendor.ID, VendorLocationName: "InjectedPrivateBranch", Currency: "AUD"},
	}); err != nil {
		t.Fatal(err)
	}
	locsPriv, err := svc.ListVendorLocations(ctx, human, privVendor.ID)
	if err != nil || len(locsPriv) != 0 {
		t.Fatalf("proposal must not inject branch into private vendor: %+v err=%v", locsPriv, err)
	}

	// 4. Standalone CreateVendor / CreateVendorLocation still forbidden without vendors:write.
	if _, err := svc.CreateVendor(ctx, agent, records.CreateVendorInput{CanonicalName: "DirectFail", GroupID: &grpA.ID}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected forbidden standalone CreateVendor, got %v", err)
	}
	if _, err := svc.CreateVendorLocation(ctx, agent, vA[0].ID, records.CreateVendorLocationInput{DisplayName: "DirectLocFail"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected forbidden standalone CreateVendorLocation, got %v", err)
	}
}

func boolPointer(value bool) *bool { return &value }

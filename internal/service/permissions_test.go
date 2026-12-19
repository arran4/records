package service_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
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
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{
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
	grp, err := svc.CreateGroup(ctx, human, service.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}

	// Empty selected-groups list must be rejected (never silently widens to all groups).
	if _, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
		Name:              "Bad empty selected",
		PermissionStories: []string{"find_records"},
		GroupAccessMode:   "selected",
		AllowedGroupIDs:   []string{},
	}); err == nil {
		t.Fatalf("expected error for group_access_mode=selected with empty group list")
	}

	// Unimplemented placeholder story must be rejected rather than silently granting permissions.
	if _, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
		Name:              "Future story",
		PermissionStories: []string{"organise_records"},
	}); err == nil {
		t.Fatalf("expected error for unimplemented story organise_records")
	}

	// 1. upload_receipts: can capture, cannot read existing cases or create vendors.
	upRaw, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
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
	created, err := svc.CaptureCases(ctx, uploader, service.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Files: []service.CaptureFileInput{{Filename: "r.txt", Reader: bytes.NewReader([]byte("receipt")), Source: "upload"}},
	})
	if err != nil {
		t.Fatalf("upload_receipts should permit capture: %v", err)
	}
	if _, err := svc.GetCase(ctx, uploader, created[0].ID); err == nil {
		t.Fatalf("upload_receipts must not permit reading cases")
	}
	if _, err := svc.CreateVendor(ctx, uploader, service.CreateVendorInput{CanonicalName: "X", GroupID: &grp.ID}); err == nil {
		t.Fatalf("upload_receipts must not permit creating vendors")
	}

	// 2. process_inbox: can propose vendor name in proposal, CANNOT independently create vendors.
	inRaw, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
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
	if _, err := svc.CreateVendor(ctx, processor, service.CreateVendorInput{CanonicalName: "Standalone", GroupID: &grp.ID}); err == nil {
		t.Fatalf("process_inbox must not permit standalone vendor creation without vendors:write")
	}
	if _, err := svc.SubmitProposal(ctx, processor, created[0].ID, service.SubmitProposalInput{
		BaseRevisionID: created[0].RevisionID,
		Facts:          domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Suggested Hardware", Currency: "AUD"},
	}); err != nil {
		t.Fatalf("process_inbox should allow suggesting vendor_name inside proposal: %v", err)
	}

	// 3. manage_merchants: can create group vendor + location, cannot create private vendor when allow_uncategorized=false.
	mRaw, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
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
	v, err := svc.CreateVendor(ctx, merchMgr, service.CreateVendorInput{CanonicalName: "Bunnings", GroupID: &grp.ID})
	if err != nil {
		t.Fatalf("manage_merchants should permit group vendor creation: %v", err)
	}
	if _, err := svc.CreateVendorLocation(ctx, merchMgr, v.ID, service.CreateVendorLocationInput{DisplayName: "Ringwood"}); err != nil {
		t.Fatalf("manage_merchants should permit vendor location creation: %v", err)
	}
	if _, err := svc.CreateVendor(ctx, merchMgr, service.CreateVendorInput{CanonicalName: "Private Vendor"}); err == nil {
		t.Fatalf("group-only manage_merchants token must not create private account-level vendors")
	}
	if _, err := svc.GetCase(ctx, merchMgr, created[0].ID); err == nil {
		t.Fatalf("manage_merchants must not read cases")
	}
}

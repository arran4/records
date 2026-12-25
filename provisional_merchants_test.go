package records_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/web"
)

func TestProvisionalMerchantsAndLocations_LifecycleGuardsAndSupplyAddress(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "pm-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	agentActor := &domain.Actor{
		AccountID:   owner.ID,
		DisplayName: "Bot",
		Kind:        domain.ActorAgent,
		Scopes: map[string]bool{
			domain.ScopeCasesRead:      true,
			domain.ScopeContextRead:    true,
			domain.ScopeProposalsWrite: true,
		},
		AllowUncategorized: true,
	}

	// 1. Capture two records and submit agent proposals with create_missing_merchant=true.
	r1List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Hardware run 1",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(4200),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Hardware run 2",
			RecordDate:    "2026-12-21",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(1800),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := r1List[0], r2List[0]

	p1, err := svc.SubmitProposal(ctx, agentActor, r1.ID, records.SubmitProposalInput{
		BaseRevisionID:        r1.RevisionID,
		CreateMissingMerchant: true,
		Facts: domain.RecordFacts{
			DocumentKind:       domain.KindReceipt,
			Title:              "Hardware run 1",
			VendorName:         "Fresh Hardware Co",
			VendorLocationName: "Ringwood",
			RecordDate:         "2026-12-20",
			Itemisation:        "summary_only",
			PaymentStatus:      "paid",
			Currency:           "AUD",
			TotalMinor:         int64Ptr(4200),
		},
	})
	if err != nil {
		t.Fatalf("submit proposal 1: %v", err)
	}
	p2, err := svc.SubmitProposal(ctx, agentActor, r2.ID, records.SubmitProposalInput{
		BaseRevisionID:        r2.RevisionID,
		CreateMissingMerchant: true,
		Facts: domain.RecordFacts{
			DocumentKind:       domain.KindReceipt,
			Title:              "Hardware run 2",
			VendorName:         "Fresh Hardware Co",
			VendorLocationName: "Ringwood",
			RecordDate:         "2026-12-21",
			Itemisation:        "summary_only",
			PaymentStatus:      "paid",
			Currency:           "AUD",
			TotalMinor:         int64Ptr(1800),
		},
	})
	if err != nil {
		t.Fatalf("submit proposal 2: %v", err)
	}
	if p1.Facts.VendorID == "" || p1.Facts.VendorID != p2.Facts.VendorID {
		t.Fatalf("expected both proposals to share the same provisional vendor ID, got %q and %q", p1.Facts.VendorID, p2.Facts.VendorID)
	}
	vid := p1.Facts.VendorID
	lid := p1.Facts.VendorLocationID

	// Merchant & branch are provisional and linked to BOTH source records.
	vendors, err := svc.ListVendors(ctx, ownerActor, "Fresh Hardware", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(vendors) != 1 || vendors[0].Status != "provisional" || len(vendors[0].SourceCaseIDs) != 2 || vendors[0].CanDelete {
		t.Fatalf("expected provisional vendor with 2 sources & CanDelete=false, got %+v", vendors)
	}
	if len(vendors[0].Locations) != 1 || vendors[0].Locations[0].Status != "provisional" || len(vendors[0].Locations[0].SourceCaseIDs) != 2 {
		t.Fatalf("expected provisional location with 2 sources, got %+v", vendors[0].Locations)
	}
	if err := svc.DeleteProvisionalVendor(ctx, ownerActor, vid); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict deleting referenced provisional vendor, got %v", err)
	}

	// SSR /merchants and /merchants/{id} display Provisional badge and source links.
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "pm-owner@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/merchants/"+vid, nil)
	req.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	rw := httptest.NewRecorder()
	webH.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "Provisional") || !strings.Contains(rw.Body.String(), r1.ID) || !strings.Contains(rw.Body.String(), "Ringwood") {
		t.Fatalf("SSR merchant detail missing provisional badge/source/branch: %d", rw.Code)
	}

	// 2. Customer supply address must NOT create a provisional branch location.
	r3List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindInvoice,
			Title:         "Power bill",
			RecordDate:    "2026-12-22",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(12000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, err := svc.SubmitProposal(ctx, agentActor, r3List[0].ID, records.SubmitProposalInput{
		BaseRevisionID:        r3List[0].RevisionID,
		CreateMissingMerchant: true,
		Facts: domain.RecordFacts{
			DocumentKind:       domain.KindInvoice,
			Title:              "Power bill",
			VendorName:         "Power Utility Co",
			VendorLocationName: "123 Customer St, Melbourne",
			RecordDate:         "2026-12-22",
			Itemisation:        "summary_only",
			PaymentStatus:      "paid",
			Currency:           "AUD",
			TotalMinor:         int64Ptr(12000),
			Attributes: map[string]domain.AttributeValue{
				"service.address": {Value: "123 Customer St, Melbourne"},
			},
		},
	})
	if err != nil {
		t.Fatalf("submit utility proposal: %v", err)
	}
	if p3.Facts.VendorLocationID != "" {
		t.Fatalf("customer service.address must not create a merchant branch, got location ID %q", p3.Facts.VendorLocationID)
	}
	utilVID := p3.Facts.VendorID

	// 3. Approving r1 promotes Fresh Hardware Co & Ringwood in place (same IDs).
	if _, err := svc.ApproveRevision(ctx, ownerActor, r1.ID, records.ApproveInput{BaseRevisionID: p1.RevisionID}); err != nil {
		t.Fatalf("approve r1: %v", err)
	}
	vendorsAfter, _ := svc.ListVendors(ctx, ownerActor, "Fresh Hardware", "")
	if len(vendorsAfter) != 1 || vendorsAfter[0].ID != vid || vendorsAfter[0].Status != "active" {
		t.Fatalf("expected vendor promoted in place, got %+v", vendorsAfter)
	}
	if vendorsAfter[0].Locations[0].ID != lid || vendorsAfter[0].Locations[0].Status != "active" {
		t.Fatalf("expected branch promoted in place, got %+v", vendorsAfter[0].Locations)
	}
	if err := svc.DeleteProvisionalVendor(ctx, ownerActor, vid); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict deleting promoted active vendor, got %v", err)
	}

	// 4. Dismissing r3 makes Power Utility Co deletable; restoring blocks deletion; dismissing again allows deletion.
	if _, err := svc.DismissRecord(ctx, ownerActor, r3List[0].ID, records.DismissRecordInput{Reason: "dup"}); err != nil {
		t.Fatal(err)
	}
	uv, _ := svc.ListVendors(ctx, ownerActor, "Power Utility", "")
	if len(uv) != 1 || !uv[0].CanDelete {
		t.Fatalf("expected unreferenced provisional vendor CanDelete=true, got %+v", uv)
	}
	if _, err := svc.RestoreRecord(ctx, ownerActor, r3List[0].ID, records.RestoreRecordInput{}); err != nil {
		t.Fatal(err)
	}
	uv, _ = svc.ListVendors(ctx, ownerActor, "Power Utility", "")
	if len(uv) != 1 || uv[0].CanDelete {
		t.Fatalf("expected restored source to block vendor deletion, got %+v", uv)
	}
	if _, err := svc.DismissRecord(ctx, ownerActor, r3List[0].ID, records.DismissRecordInput{Reason: "cleanup"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteProvisionalVendor(ctx, ownerActor, utilVID); err != nil {
		t.Fatalf("delete unreferenced provisional vendor: %v", err)
	}
	uv, _ = svc.ListVendors(ctx, ownerActor, "Power Utility", "")
	if len(uv) != 0 {
		t.Fatalf("expected tombstoned Power Utility Co hidden from ListVendors, got %+v", uv)
	}
	// Restoring r3 revives the tombstoned provisional merchant with intact references.
	restoredR3, err := svc.RestoreRecord(ctx, ownerActor, r3List[0].ID, records.RestoreRecordInput{})
	if err != nil {
		t.Fatalf("restore r3 after tombstone delete: %v", err)
	}
	if restoredR3.Facts.VendorID != utilVID {
		t.Fatalf("expected restored r3 VendorID=%s, got %q", utilVID, restoredR3.Facts.VendorID)
	}
	uv, _ = svc.ListVendors(ctx, ownerActor, "Power Utility", "")
	if len(uv) != 1 || uv[0].ID != utilVID || uv[0].Status != "provisional" || uv[0].CanDelete || len(uv[0].SourceCaseIDs) != 1 || uv[0].SourceCaseIDs[0] != r3List[0].ID {
		t.Fatalf("expected revived provisional Power Utility Co with source %s & CanDelete=false, got %+v", r3List[0].ID, uv)
	}

	// 5. Merchant + branch tombstone/restore preserves both VendorID and VendorLocationID.
	r4List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Branch coffee",
			RecordDate:    "2026-12-23",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(650),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p4, err := svc.SubmitProposal(ctx, agentActor, r4List[0].ID, records.SubmitProposalInput{
		BaseRevisionID:        r4List[0].RevisionID,
		CreateMissingMerchant: true,
		Facts: domain.RecordFacts{
			DocumentKind:       domain.KindReceipt,
			Title:              "Branch coffee",
			VendorName:         "Roast House",
			VendorLocationName: "Fitzroy",
			RecordDate:         "2026-12-23",
			Itemisation:        "summary_only",
			PaymentStatus:      "paid",
			Currency:           "AUD",
			TotalMinor:         int64Ptr(650),
		},
	})
	if err != nil {
		t.Fatalf("submit r4 proposal: %v", err)
	}
	rhVID, rhLID := p4.Facts.VendorID, p4.Facts.VendorLocationID
	if rhVID == "" || rhLID == "" {
		t.Fatalf("expected provisional merchant & branch IDs, got vendor=%q loc=%q", rhVID, rhLID)
	}
	if _, err := svc.DismissRecord(ctx, ownerActor, r4List[0].ID, records.DismissRecordInput{Reason: "oops"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteProvisionalVendorLocation(ctx, ownerActor, rhVID, rhLID); err != nil {
		t.Fatalf("tombstone delete provisional branch: %v", err)
	}
	if err := svc.DeleteProvisionalVendor(ctx, ownerActor, rhVID); err != nil {
		t.Fatalf("tombstone delete provisional merchant: %v", err)
	}
	if rv, _ := svc.ListVendors(ctx, ownerActor, "Roast House", ""); len(rv) != 0 {
		t.Fatalf("expected tombstoned Roast House hidden from ListVendors, got %+v", rv)
	}
	restoredR4, err := svc.RestoreRecord(ctx, ownerActor, r4List[0].ID, records.RestoreRecordInput{})
	if err != nil {
		t.Fatalf("restore r4 after merchant+branch tombstone: %v", err)
	}
	if restoredR4.Facts.VendorID != rhVID || restoredR4.Facts.VendorLocationID != rhLID {
		t.Fatalf("expected intact VendorID=%s & VendorLocationID=%s, got %q/%q", rhVID, rhLID, restoredR4.Facts.VendorID, restoredR4.Facts.VendorLocationID)
	}
	rv, _ := svc.ListVendors(ctx, ownerActor, "Roast House", "")
	if len(rv) != 1 || rv[0].ID != rhVID || rv[0].Status != "provisional" || rv[0].CanDelete {
		t.Fatalf("expected revived provisional Roast House, got %+v", rv)
	}
	if len(rv[0].Locations) != 1 || rv[0].Locations[0].ID != rhLID || rv[0].Locations[0].Status != "provisional" || rv[0].Locations[0].CanDelete {
		t.Fatalf("expected revived provisional Fitzroy branch, got %+v", rv[0].Locations)
	}
}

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

func TestProvisionalContacts_MultiSourcePromotionTrashAndDeleteGuards(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "prov-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	gName := "Shared House"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Capture two inbox records proposing the same new contact (by name, no invite).
	c1List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Lunch 1",
			VendorName:    "Cafe One",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, AmountMinor: int64Ptr(3000)}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-sam"}, Method: "shares", Value: "1"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-sam", DisplayName: "Sam Provisional", Phone: "+61400000001"},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture case 1: %v", err)
	}
	c2List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Coffee 2",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(1000),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-sam-2", DisplayName: "Sam Provisional"},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture case 2: %v", err)
	}
	c1, c2 := c1List[0], c2List[0]

	// Provisional contact appears in ListContacts tied to BOTH source records, not deletable.
	contacts, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	var sam *domain.Contact
	for i := range contacts {
		if contacts[i].DisplayName == "Sam Provisional" {
			sam = &contacts[i]
			break
		}
	}
	if sam == nil {
		t.Fatalf("expected Sam Provisional in ListContacts, got %+v", contacts)
	}
	if sam.Status != "provisional" || sam.CanDelete || len(sam.SourceCaseIDs) != 2 {
		t.Fatalf("expected provisional contact with 2 active sources & CanDelete=false, got %+v", sam)
	}
	samID := sam.ID
	if err := svc.DeleteProvisionalContact(ctx, ownerActor, samID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict deleting referenced provisional contact, got %v", err)
	}

	// SSR /contacts shows Provisional badge and source record links.
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "prov-owner@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/contacts", nil)
	req.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	rw := httptest.NewRecorder()
	webH.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "Provisional") || !strings.Contains(rw.Body.String(), c1.ID) || !strings.Contains(rw.Body.String(), c2.ID) {
		t.Fatalf("SSR /contacts missing provisional badge or source links: %d", rw.Code)
	}

	// 2. Approving first record promotes Sam in place (same ID); second record reference remains valid.
	approved, err := svc.ApproveRevision(ctx, ownerActor, c1.ID, records.ApproveInput{
		BaseRevisionID: c1.RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve case 1: %v (discrepancies=%+v)", err, c1.Validation.Discrepancies)
	}
	if approved.ApprovalState != domain.StateApproved {
		t.Fatalf("expected approved state, got %s", approved.ApprovalState)
	}
	contactsAfter, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	foundPromoted := false
	for _, ct := range contactsAfter {
		if ct.ID == samID {
			foundPromoted = true
			if ct.Status != "active" {
				t.Fatalf("expected Sam promoted to active in place, got %s", ct.Status)
			}
		}
	}
	if !foundPromoted {
		t.Fatalf("expected Sam ID %s preserved after promotion", samID)
	}
	// Active contact cannot be deleted via provisional deletion guard.
	if err := svc.DeleteProvisionalContact(ctx, ownerActor, samID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict deleting promoted active contact, got %v", err)
	}

	// 3. Unaccepted provisional contact lifecycle with Trash/restore & safe manual delete.
	c3List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Snack",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(500),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-ghost", DisplayName: "Temp Ghost"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c3 := c3List[0]
	var ghostID string
	cts, _ := svc.ListContacts(ctx, ownerActor)
	for _, ct := range cts {
		if ct.DisplayName == "Temp Ghost" {
			ghostID = ct.ID
		}
	}
	if ghostID == "" {
		t.Fatal("expected Temp Ghost provisional contact")
	}

	// Dismissing source record to Trash makes Temp Ghost eligible for manual delete.
	if _, err := svc.DismissRecord(ctx, ownerActor, c3.ID, records.DismissRecordInput{Reason: "mistake"}); err != nil {
		t.Fatalf("dismiss c3: %v", err)
	}
	cts, _ = svc.ListContacts(ctx, ownerActor)
	for _, ct := range cts {
		if ct.ID == ghostID && !ct.CanDelete {
			t.Fatalf("expected Temp Ghost CanDelete=true after dismissing sole source, got %+v", ct)
		}
	}
	// Restoring from Trash makes Temp Ghost referenced again (not deletable).
	if _, err := svc.RestoreRecord(ctx, ownerActor, c3.ID, records.RestoreRecordInput{}); err != nil {
		t.Fatalf("restore c3: %v", err)
	}
	cts, _ = svc.ListContacts(ctx, ownerActor)
	for _, ct := range cts {
		if ct.ID == ghostID && ct.CanDelete {
			t.Fatalf("expected Temp Ghost CanDelete=false after restoring source from Trash")
		}
	}
	// Dismiss again and manually delete unreferenced provisional contact.
	if _, err := svc.DismissRecord(ctx, ownerActor, c3.ID, records.DismissRecordInput{Reason: "cleanup"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteProvisionalContact(ctx, ownerActor, ghostID); err != nil {
		t.Fatalf("delete unreferenced provisional contact: %v", err)
	}
	cts, _ = svc.ListContacts(ctx, ownerActor)
	for _, ct := range cts {
		if ct.ID == ghostID {
			t.Fatalf("expected Temp Ghost deleted")
		}
	}
}

func TestLinkedSelfContactAndAccountDeduplicatedInLedgerAndSSR(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "dedup-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	// Explicit manual link to owner's account (never silently matched by name/email).
	otherCt, err := svc.CreateContact(ctx, ownerActor, records.CreateContactInput{
		DisplayName: "Owner Alias",
	})
	if err != nil {
		t.Fatal(err)
	}
	linked, err := svc.LinkContactToAccount(ctx, ownerActor, otherCt.ID, owner.ID)
	if err != nil {
		t.Fatalf("LinkContactToAccount: %v", err)
	}
	if linked.LinkedAccountID != owner.ID {
		t.Fatalf("expected linked_account_id=%s, got %s", owner.ID, linked.LinkedAccountID)
	}
	friend, err := svc.CreateContact(ctx, ownerActor, records.CreateContactInput{DisplayName: "Jamie"})
	if err != nil {
		t.Fatal(err)
	}
	gName := "Dedup Group"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}

	// Capture $30 receipt: Owner pays as member:<owner.ID>, allocates $14 to contact:<linked.ID> and $16 to Jamie.
	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Shared lunch",
			VendorName:    "Lunch Spot",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, AmountMinor: int64Ptr(3000)}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: linked.ID}, Method: "amount", Value: "1400"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: friend.ID}, Method: "amount", Value: "1600"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, ownerActor, caps[0].ID, records.ApproveInput{BaseRevisionID: caps[0].RevisionID, SkipAI: true}); err != nil {
		t.Fatal(err)
	}

	ledger, err := svc.GetGroupLedger(ctx, ownerActor, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger.Balances) != 2 {
		t.Fatalf("expected 2 canonical participants (no duplicate self-contact/account), got %d: %+v", len(ledger.Balances), ledger.Balances)
	}
	for _, b := range ledger.Balances {
		if b.Party.Kind == domain.PartyMember && b.Party.ID == owner.ID {
			if b.ContributedMinor != 3000 || b.AllocatedMinor != 1400 || b.NetMinor != 1600 {
				t.Fatalf("unexpected canonical owner balance: %+v", b)
			}
		} else if b.Party.Kind == domain.PartyContact && b.Party.ID == friend.ID {
			if b.ContributedMinor != 0 || b.AllocatedMinor != 1600 || b.NetMinor != -1600 {
				t.Fatalf("unexpected friend balance: %+v", b)
			}
		} else {
			t.Fatalf("unexpected duplicate/unknown party bucket: %+v", b)
		}
	}

	// SSR record detail picker must NOT list linked alias as a separate participant.
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "dedup-owner@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/records/"+caps[0].ID, nil)
	req.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	rw := httptest.NewRecorder()
	webH.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("GET record detail = %d", rw.Code)
	}
	if strings.Contains(rw.Body.String(), "Owner Alias (Contact)") {
		t.Fatalf("linked contact 'Owner Alias' must be deduplicated from participant options")
	}
}

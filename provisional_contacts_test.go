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
				{TempID: "tmp-sam-2", DisplayName: "Sam Provisional", Phone: "+61400000001"},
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
	// Dismiss again and manually delete provisional contact -> tombstoned (hidden from ListContacts).
	if _, err := svc.DismissRecord(ctx, ownerActor, c3.ID, records.DismissRecordInput{Reason: "cleanup"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteProvisionalContact(ctx, ownerActor, ghostID); err != nil {
		t.Fatalf("delete unreferenced provisional contact: %v", err)
	}
	cts, _ = svc.ListContacts(ctx, ownerActor)
	for _, ct := range cts {
		if ct.ID == ghostID {
			t.Fatalf("expected tombstoned Temp Ghost hidden from ListContacts")
		}
	}
	// Restoring c3 from Trash revives the tombstoned provisional contact with intact references.
	if _, err := svc.RestoreRecord(ctx, ownerActor, c3.ID, records.RestoreRecordInput{}); err != nil {
		t.Fatalf("restore c3 after tombstone delete: %v", err)
	}
	cts, _ = svc.ListContacts(ctx, ownerActor)
	var revived *domain.Contact
	for i := range cts {
		if cts[i].ID == ghostID {
			revived = &cts[i]
			break
		}
	}
	if revived == nil {
		t.Fatalf("expected tombstoned Temp Ghost %s revived after restoring c3 from Trash", ghostID)
	}
	if revived.Status != "provisional" || revived.CanDelete || len(revived.SourceCaseIDs) != 1 || revived.SourceCaseIDs[0] != c3.ID {
		t.Fatalf("unexpected revived provisional contact: %+v", revived)
	}
}

func TestProvisionalContacts_NoSilentConflationAndExplicitMatch(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "nomatch-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	baseContacts, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	existing, err := svc.CreateContact(ctx, ownerActor, records.CreateContactInput{
		DisplayName: "Jordan",
		Email:       "jordan@example.test",
		Phone:       "+61411111111",
		Notes:       "canonical-notes",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 1. Same display name, no email/phone -> must NOT silently match existing active Jordan.
	sameNameRes, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Same name lunch",
			VendorName:    "Lunch Cafe",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(1200),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-j1", DisplayName: "Jordan"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Unverified matching email, different name -> must NOT silently match existing active Jordan.
	sameEmailRes, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Email match coffee",
			VendorName:    "Cafe",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(2000),
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, AmountMinor: int64Ptr(2000)}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-j2"}, Method: "shares", Value: "1"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-j2", DisplayName: "Jordan Work", Email: "JORDAN@EXAMPLE.TEST", Notes: "do-not-overwrite"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Two provisional contacts with same name but different phones -> must NOT silently conflate.
	if _, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Phone A",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(500),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-pa", DisplayName: "Alex", Phone: "+61400000001"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Phone B",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(600),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-pb", DisplayName: "Alex", Phone: "+61400000002"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cts, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	if len(cts) != len(baseContacts)+5 {
		t.Fatalf("expected %d distinct contacts (base + 1 active Jordan + 4 provisional), got %d: %+v", len(baseContacts)+5, len(cts), cts)
	}
	var j2ProvID string
	for _, ct := range cts {
		if ct.DisplayName == "Jordan Work" {
			j2ProvID = ct.ID
		}
	}
	if j2ProvID == "" {
		t.Fatal("expected provisional Jordan Work")
	}

	// SSR /contacts shows explicit Match control for provisional contacts.
	webH := web.NewAppHandler(svc, web.Config{})
	sessTok, _, _, err := svc.Login(ctx, "nomatch-owner@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/contacts", nil)
	req.AddCookie(&http.Cookie{Name: "records_session", Value: sessTok})
	rw := httptest.NewRecorder()
	webH.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "/contacts/"+j2ProvID+"/match") {
		t.Fatalf("expected Match form on SSR /contacts for provisional contact %s, code=%d", j2ProvID, rw.Code)
	}

	// Explicit match resolves Jordan Work into canonical active Jordan without mutating target.
	matched, err := svc.MatchProvisionalContact(ctx, ownerActor, j2ProvID, existing.ID)
	if err != nil {
		t.Fatalf("MatchProvisionalContact: %v", err)
	}
	if matched.ID != existing.ID || matched.DisplayName != "Jordan" || matched.Notes != "canonical-notes" {
		t.Fatalf("target contact mutated or wrong ID returned: %+v", matched)
	}
	// Approving the matched record rewrites allocations to canonical existing.ID.
	approved, err := svc.ApproveRevision(ctx, ownerActor, sameEmailRes[0].ID, records.ApproveInput{
		BaseRevisionID: sameEmailRes[0].RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve matched record: %v", err)
	}
	foundCanonical := false
	for _, a := range approved.Facts.Allocations {
		if a.Participant.Kind == domain.PartyContact {
			if a.Participant.ID != existing.ID || a.Participant.Label != "Jordan" {
				t.Fatalf("expected canonical Jordan reference after approval, got %+v", a.Participant)
			}
			foundCanonical = true
		}
	}
	if !foundCanonical {
		t.Fatalf("expected canonical Jordan allocation after approval, got %+v", approved.Facts.Allocations)
	}
	// Approving the same-name record without explicit match keeps it as a distinct active contact.
	approvedSameName, err := svc.ApproveRevision(ctx, ownerActor, sameNameRes[0].ID, records.ApproveInput{
		BaseRevisionID: sameNameRes[0].RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve same-name record: %v", err)
	}
	if len(approvedSameName.Facts.ProposedContacts) != 1 || approvedSameName.Facts.ProposedContacts[0].ResolvedContactID == existing.ID {
		t.Fatalf("same-name unlinked contact must not silently resolve to existing Jordan: %+v", approvedSameName.Facts.ProposedContacts)
	}
}

func TestProvisionalContacts_NameOnlyNeverAutoMatched(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "nameonly-owner@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	baseContacts, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}

	// Capture two separate records proposing name-only "Taylor" (empty email and phone).
	r1List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Title:         "Taylor lunch 1",
			VendorName:    "Cafe A",
			RecordDate:    "2026-12-20",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(2000),
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, AmountMinor: int64Ptr(2000)}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-t1"}, Method: "shares", Value: "1"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-t1", DisplayName: "Taylor"},
			},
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
			Title:         "Taylor coffee 2",
			VendorName:    "Cafe B",
			RecordDate:    "2026-12-21",
			Itemisation:   "summary_only",
			PaymentStatus: "paid",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(1000),
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, AmountMinor: int64Ptr(1000)}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-t2"}, Method: "shares", Value: "1"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-t2", DisplayName: "taylor"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := r1List[0], r2List[0]
	t1ID := r1.Facts.ProposedContacts[0].ResolvedContactID
	t2ID := r2.Facts.ProposedContacts[0].ResolvedContactID
	if t1ID == "" || t2ID == "" {
		t.Fatalf("expected resolved provisional contact IDs, got t1=%q t2=%q", t1ID, t2ID)
	}
	if t1ID == t2ID {
		t.Fatalf("two name-only provisional contacts with empty email and phone must not auto-match, both got %s", t1ID)
	}

	cts, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	if len(cts) != len(baseContacts)+2 {
		t.Fatalf("expected %d contacts (base + 2 distinct provisional Taylors), got %d: %+v", len(baseContacts)+2, len(cts), cts)
	}

	// Approving r1 promotes t1ID in place, keeping its stable ID without duplicating.
	approved1, err := svc.ApproveRevision(ctx, ownerActor, r1.ID, records.ApproveInput{
		BaseRevisionID: r1.RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve r1: %v", err)
	}
	if approved1.Facts.ProposedContacts[0].ResolvedContactID != t1ID {
		t.Fatalf("expected stable resolved ID %s on r1 approval, got %q", t1ID, approved1.Facts.ProposedContacts[0].ResolvedContactID)
	}

	// Explicitly matching t2ID into promoted t1ID preserves canonical reference on r2 approval.
	matched, err := svc.MatchProvisionalContact(ctx, ownerActor, t2ID, t1ID)
	if err != nil {
		t.Fatalf("MatchProvisionalContact(t2, t1): %v", err)
	}
	if matched.ID != t1ID || matched.Status != "active" {
		t.Fatalf("expected canonical active contact %s, got %+v", t1ID, matched)
	}
	approved2, err := svc.ApproveRevision(ctx, ownerActor, r2.ID, records.ApproveInput{
		BaseRevisionID: r2.RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve r2: %v", err)
	}
	foundCanonical := false
	for _, a := range approved2.Facts.Allocations {
		if a.Participant.Kind == domain.PartyContact {
			if a.Participant.ID != t1ID {
				t.Fatalf("expected canonical Taylor ID %s after explicit match, got %+v", t1ID, a.Participant)
			}
			foundCanonical = true
		}
	}
	if !foundCanonical {
		t.Fatalf("expected canonical Taylor allocation after r2 approval, got %+v", approved2.Facts.Allocations)
	}

	// Capturing a third record with an explicit ResolvedContactID reuses t1ID directly.
	r3List, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			Title:        "Taylor tea 3",
			Currency:     "AUD",
			TotalMinor:   int64Ptr(500),
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-t3", DisplayName: "Taylor", ResolvedContactID: t1ID},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r3List[0].Facts.ProposedContacts[0].ResolvedContactID != t1ID {
		t.Fatalf("expected explicit ResolvedContactID %s preserved on capture, got %q", t1ID, r3List[0].Facts.ProposedContacts[0].ResolvedContactID)
	}
	ctsAfter, err := svc.ListContacts(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	if len(ctsAfter) != len(baseContacts)+1 {
		t.Fatalf("expected %d contacts after explicit match and reuse, got %d: %+v", len(baseContacts)+1, len(ctsAfter), ctsAfter)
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

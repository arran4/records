package records_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func int64Ptr(v int64) *int64 { return &v }

func TestFilingIndependentSplitsAndProposedContacts(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "you@example.test",
		DisplayName: "You",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	alexAcc, err := svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       "alex@example.test",
		DisplayName: "Alex",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	samAcc, err := svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       "sam@example.test",
		DisplayName: "Sam",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	you := humanActor(youAcc)
	alex := humanActor(alexAcc)

	existingContact, err := svc.CreateContact(ctx, you, records.CreateContactInput{
		DisplayName: "Jordan",
		Email:       "jordan@example.test",
		Notes:       "keep-me-unmodified",
	})
	if err != nil {
		t.Fatal(err)
	}
	baseContacts, err := svc.ListContacts(ctx, you)
	if err != nil {
		t.Fatal(err)
	}
	baseContactCount := len(baseContacts)

	// Shared group used both as shorthand and for post-approval membership change checks.
	gName := "Dinner Crew"
	grp, err := svc.CreateGroup(ctx, you, records.CreateGroupInput{
		Name:    &gName,
		Members: []records.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: alexAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Private (uncategorized) whole-expense split with unequal weights (2:1) and proposed contacts.
	// Neither proposed contact is silently conflated into existing Jordan (#125);
	// Jordan Alt is explicitly matched to Jordan before approval while Pat is promoted.
	privRes, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Private Bistro",
			RecordDate:    "2026-12-20",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(9000),
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
			SplitEnabled:  true,
			Funding: []domain.Contribution{
				{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, AmountMinor: int64Ptr(9000), Provenance: "explicit"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp-jordan", DisplayName: "Jordan Alt", Email: "JORDAN@EXAMPLE.TEST", Notes: "must-not-overwrite"},
				{TempID: "tmp-pat", DisplayName: "Pat", Email: "pat@example.test", Notes: "new-friend"},
			},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, Method: "shares", Value: "2"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-jordan"}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: "tmp-pat"}, Method: "shares", Value: "1"},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture private split failed: %v", err)
	}
	if len(privRes) != 1 {
		t.Fatalf("expected 1 case, got %d", len(privRes))
	}
	priv := &privRes[0]
	if priv.Scope.Kind != domain.ScopeUncategorized {
		t.Fatalf("expected uncategorized scope, got %s", priv.Scope.Kind)
	}
	if len(priv.Validation.BlockingErrors) != 0 || !priv.Validation.Valid {
		t.Fatalf("expected valid private split, got %+v", priv.Validation)
	}
	// Check exact 2:1:1 resolution of 9000 minor units -> 4500, 2250, 2250.
	gotAlloc := map[string]int64{}
	for _, a := range priv.Facts.Allocations {
		if a.ResolvedMinor == nil {
			t.Fatalf("expected resolved_minor for %+v", a)
		}
		gotAlloc[a.Participant.ID] = *a.ResolvedMinor
	}
	if gotAlloc[youAcc.ID] != 4500 || gotAlloc["tmp-jordan"] != 2250 || gotAlloc["tmp-pat"] != 2250 {
		t.Fatalf("unexpected 2:1:1 allocation resolution: %v", gotAlloc)
	}
	// Unresolved proposed contacts must be labeled as proposed before approval.
	foundProposedLabel := false
	for _, a := range priv.Facts.Allocations {
		if a.Participant.ID == "tmp-pat" && strings.Contains(a.Participant.Label, "proposed contact") {
			foundProposedLabel = true
		}
	}
	if !foundProposedLabel {
		t.Fatalf("expected proposed contact label before approval, got %+v", priv.Facts.Allocations)
	}
	// Proposed contacts Jordan Alt and Pat both appear as provisional prior to approval (#125):
	// matching unverified email alone must never silently conflate Jordan Alt with active Jordan.
	contactsBefore, err := svc.ListContacts(ctx, you)
	if err != nil {
		t.Fatal(err)
	}
	if len(contactsBefore) != baseContactCount+2 {
		t.Fatalf("expected %d contacts before approval (including provisional Jordan Alt and Pat), got %d", baseContactCount+2, len(contactsBefore))
	}
	var jordanAltID, patBeforeID string
	for _, ct := range contactsBefore {
		if ct.DisplayName == "Jordan Alt" {
			jordanAltID = ct.ID
			if ct.Status != "provisional" {
				t.Fatalf("expected provisional Jordan Alt, got %+v", ct)
			}
		} else if ct.DisplayName == "Pat" {
			patBeforeID = ct.ID
			if ct.Status != "provisional" || len(ct.SourceCaseIDs) != 1 || ct.SourceCaseIDs[0] != priv.ID {
				t.Fatalf("expected provisional Pat linked to %s, got %+v", priv.ID, ct)
			}
		}
	}
	if jordanAltID == "" || patBeforeID == "" {
		t.Fatalf("expected provisional Jordan Alt and Pat before approval, got %+v", contactsBefore)
	}
	if _, err := svc.MatchProvisionalContact(ctx, you, jordanAltID, existingContact.ID); err != nil {
		t.Fatalf("explicit MatchProvisionalContact failed: %v", err)
	}

	// Approve private split (skip_ai=true since no AI proposal).
	privApproved, err := svc.ApproveRevision(ctx, you, priv.ID, records.ApproveInput{
		BaseRevisionID: priv.RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve private split failed: %v", err)
	}
	if privApproved.Scope.Kind != domain.ScopeUncategorized {
		t.Fatalf("approving private split must not move scope, got %s", privApproved.Scope.Kind)
	}
	contactsAfter, err := svc.ListContacts(ctx, you)
	if err != nil {
		t.Fatal(err)
	}
	if len(contactsAfter) != baseContactCount+1 {
		t.Fatalf("expected %d contacts after approval (matched Jordan + promoted Pat), got %d", baseContactCount+1, len(contactsAfter))
	}
	var patID string
	for _, ct := range contactsAfter {
		if ct.ID == existingContact.ID {
			if ct.DisplayName != "Jordan" || ct.Notes != "keep-me-unmodified" {
				t.Fatalf("existing contact was mutated: %+v", ct)
			}
		} else if ct.DisplayName == "Pat" {
			if ct.ID != patBeforeID || ct.Status != "active" {
				t.Fatalf("expected Pat promoted in place (id=%s, status=active), got %+v", patBeforeID, ct)
			}
			patID = ct.ID
		}
	}
	if patID == "" {
		t.Fatalf("expected newly created Pat contact")
	}
	// Allocation PartyRef IDs must be rewritten from temp_id to resolved contact IDs.
	for _, a := range privApproved.Facts.Allocations {
		if strings.HasPrefix(a.Participant.ID, "tmp-") {
			t.Fatalf("allocation kept temp_id after approval: %+v", a)
		}
	}
	// Alex must still NOT see the private record even though it is split.
	if _, err := svc.GetCase(ctx, alex, priv.ID); err == nil {
		t.Fatalf("expected Alex to be denied access to private split record")
	}

	// 2. Private split using group shorthand members (You + Alex) + per-line allocations, fixed amount and percent.
	shorthandRes, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Cafe",
			RecordDate:    "2026-12-21",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "complete",
			SplitEnabled:  true,
			Funding: []domain.Contribution{
				{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, AmountMinor: int64Ptr(3000), Provenance: "explicit"},
			},
			Lines: []domain.LineItem{
				{
					ID:             "ln-coffee",
					Description:    "Coffee",
					LineTotalMinor: int64Ptr(1000),
					Allocations: []domain.Allocation{
						{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, Method: "amount", Value: "600"},
						{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: alexAcc.ID}, Method: "amount", Value: "400"},
					},
				},
				{
					ID:             "ln-cake",
					Description:    "Cake",
					LineTotalMinor: int64Ptr(2000),
					Allocations: []domain.Allocation{
						{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, Method: "percent", Value: "25"},
						{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: alexAcc.ID}, Method: "percent", Value: "75"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture shorthand private split failed: %v", err)
	}
	sc := &shorthandRes[0]
	if sc.Scope.Kind != domain.ScopeUncategorized || !sc.Validation.Valid {
		t.Fatalf("expected valid uncategorized per-line split, got scope=%s val=%+v", sc.Scope.Kind, sc.Validation)
	}
	if sc.Validation.AllocationByParty["member:"+alexAcc.ID] != 1900 {
		t.Fatalf("expected Alex allocated 1900 (400+1500), got %v", sc.Validation.AllocationByParty)
	}
	// Alex still cannot read or discover the private record even though included as a participant.
	if _, err := svc.GetCase(ctx, alex, sc.ID); !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected forbidden/not found for Alex on private record, got %v", err)
	}
	// And the group ledger must NOT include private uncategorized splits.
	grpLedger, err := svc.GetGroupLedger(ctx, you, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(grpLedger.Balances) != 0 {
		t.Fatalf("expected private splits excluded from group ledger, got %+v", grpLedger.Balances)
	}

	// 3. Group-filed UNSPLIT itemised receipt creates zero debt.
	unsplitGrpRes, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Hardware",
			RecordDate:    "2026-12-21",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(5000),
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "complete",
			SplitEnabled:  false,
			Lines: []domain.LineItem{
				{ID: "ln-1", Description: "Tape", LineTotalMinor: int64Ptr(5000)},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture unsplit group receipt failed: %v", err)
	}
	if _, err := svc.ApproveRevision(ctx, you, unsplitGrpRes[0].ID, records.ApproveInput{
		BaseRevisionID: unsplitGrpRes[0].RevisionID,
		SkipAI:         true,
	}); err != nil {
		t.Fatalf("approve unsplit group receipt failed: %v", err)
	}
	grpLedger, err = svc.GetGroupLedger(ctx, you, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(grpLedger.Balances) != 0 {
		t.Fatalf("expected unsplit group receipt to create zero debt, got %+v", grpLedger.Balances)
	}

	// 4. Approved group split is NOT mutated by later group membership changes,
	// and moving it to uncategorized preserves split_enabled & allocations.
	grpSplitRes, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Grocer",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(4000),
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
			SplitEnabled:  true,
			Funding: []domain.Contribution{
				{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, AmountMinor: int64Ptr(4000), Provenance: "explicit"},
			},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: alexAcc.ID}, Method: "shares", Value: "1"},
			},
		},
	})
	if err != nil {
		t.Fatalf("capture group split failed: %v", err)
	}
	grpSplit, err := svc.ApproveRevision(ctx, you, grpSplitRes[0].ID, records.ApproveInput{
		BaseRevisionID: grpSplitRes[0].RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatalf("approve group split failed: %v", err)
	}

	// Add Sam to the group after approval.
	if _, err := svc.AddGroupMember(ctx, you, grp.ID, records.GroupMemberInput{
		PartyKind: domain.PartyMember,
		PartyID:   samAcc.ID,
	}); err != nil {
		t.Fatalf("add group member failed: %v", err)
	}
	afterAdd, err := svc.GetCase(ctx, you, grpSplit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterAdd.Facts.Allocations) != 2 {
		t.Fatalf("group membership change altered stored allocations: %+v", afterAdd.Facts.Allocations)
	}
	grpLedger, err = svc.GetGroupLedger(ctx, you, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range grpLedger.Balances {
		if b.Party.ID == samAcc.ID {
			t.Fatalf("new group member Sam should have no balance on pre-existing split: %+v", b)
		}
	}

	// Move split record to uncategorized: split_enabled and allocations MUST be preserved.
	moved, err := svc.MoveCaseScope(ctx, you, grpSplit.ID, records.MoveCaseScopeInput{
		BaseRevisionID: grpSplit.RevisionID,
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
	})
	if err != nil {
		t.Fatalf("move split record to uncategorized failed: %v", err)
	}
	if !moved.Facts.SplitEnabled || len(moved.Facts.Allocations) != 2 {
		t.Fatalf("moving to uncategorized stripped split state: split=%v allocs=%+v", moved.Facts.SplitEnabled, moved.Facts.Allocations)
	}
}

func TestExplicitSplitModeExcludesDormantAllocationsAndSupportsInheritedPerItem(t *testing.T) {
	you := domain.PartyRef{Kind: domain.PartyMember, ID: "acc_you"}
	sam := domain.PartyRef{Kind: domain.PartyContact, ID: "ct_sam"}
	scope := domain.Scope{Kind: domain.ScopeUncategorized}

	baseLines := func() []domain.LineItem {
		return []domain.LineItem{
			{
				ID:             "l1",
				Description:    "Burger",
				Quantity:       "1",
				LineTotalMinor: int64Ptr(1200),
				Allocations:    []domain.Allocation{{LineID: "l1", Participant: you, Method: "shares", Value: "1"}},
			},
			{
				ID:             "l2",
				Description:    "Pizza",
				Quantity:       "1",
				LineTotalMinor: int64Ptr(1400),
				Allocations:    []domain.Allocation{{LineID: "l2", Participant: sam, Method: "shares", Value: "1"}},
			},
			{
				ID:             "l3",
				Kind:           "delivery",
				Description:    "Delivery",
				Quantity:       "1",
				LineTotalMinor: int64Ptr(400),
				FeePolicy:      "equal",
			},
		}
	}

	// 1. Explicit per_item: You gets Burger $12 + half Delivery $2 = $14; Sam gets Pizza $14 + half Delivery $2 = $16.
	perItem := domain.RecordFacts{
		DocumentKind:  domain.KindReceipt,
		Currency:      "AUD",
		TotalMinor:    int64Ptr(3000),
		PaymentStatus: domain.PaymentPaid,
		SplitEnabled:  true,
		SplitMode:     "per_item",
		Funding:       []domain.Contribution{{Payer: you, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
		Lines:         baseLines(),
		Allocations: []domain.Allocation{
			{Participant: you, Method: "shares", Value: "1"},
			{Participant: sam, Method: "shares", Value: "1"},
		},
	}
	res := records.CalculateAllocationPreview(records.AllocationPreviewInput{Facts: perItem, Scope: scope})
	if len(res.Validation.BlockingErrors) > 0 || res.Validation.HasFinancialMismatch {
		t.Fatalf("per_item preview unexpected errors: %+v", res.Validation)
	}
	if res.AllocationByParty["member:acc_you"] != 1400 || res.AllocationByParty["contact:ct_sam"] != 1600 {
		t.Fatalf("per_item totals = %+v, want you=1400 sam=1600", res.AllocationByParty)
	}

	// 2. Explicit overall with dormant per-item line allocations: dormant lines MUST NOT affect totals or double-count.
	overall := perItem
	overall.SplitMode = "overall"
	overall.Lines = baseLines()
	resOverall := records.CalculateAllocationPreview(records.AllocationPreviewInput{Facts: overall, Scope: scope})
	if resOverall.Validation.HasFinancialMismatch {
		t.Fatalf("overall preview unexpected mismatch: %+v", resOverall.Validation)
	}
	if resOverall.AllocationByParty["member:acc_you"] != 1500 || resOverall.AllocationByParty["contact:ct_sam"] != 1500 {
		t.Fatalf("overall totals = %+v, want you=1500 sam=1500", resOverall.AllocationByParty)
	}
	if resOverall.AllocatedMinor != 3000 {
		t.Fatalf("overall allocated = %d, want 3000", resOverall.AllocatedMinor)
	}

	// 3. Inherited-only per_item mode (no line overrides yet) resolves cleanly using default participants.
	inherited := domain.RecordFacts{
		DocumentKind:  domain.KindReceipt,
		Currency:      "AUD",
		TotalMinor:    int64Ptr(3000),
		PaymentStatus: domain.PaymentPaid,
		SplitEnabled:  true,
		SplitMode:     "per_item",
		Funding:       []domain.Contribution{{Payer: you, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
		Lines: []domain.LineItem{
			{ID: "i1", Description: "Burger", Quantity: "1", LineTotalMinor: int64Ptr(1200)},
			{ID: "i2", Description: "Pizza", Quantity: "1", LineTotalMinor: int64Ptr(1400)},
			{ID: "i3", Kind: "delivery", Description: "Delivery", Quantity: "1", LineTotalMinor: int64Ptr(400)},
		},
		Allocations: []domain.Allocation{
			{Participant: you, Method: "shares", Value: "1"},
			{Participant: sam, Method: "shares", Value: "1"},
		},
	}
	resInh := records.CalculateAllocationPreview(records.AllocationPreviewInput{Facts: inherited, Scope: scope})
	if resInh.Validation.HasFinancialMismatch || resInh.AllocatedMinor != 3000 {
		t.Fatalf("inherited-only per_item failed: %+v", resInh)
	}

	// 4. Explicit none mode excludes all dormant allocations.
	none := perItem
	none.SplitEnabled = false
	none.SplitMode = "none"
	resNone := records.CalculateAllocationPreview(records.AllocationPreviewInput{Facts: none, Scope: scope})
	if resNone.AllocatedMinor != 0 || len(resNone.AllocationByParty) != 0 {
		t.Fatalf("none mode must not calculate dormant allocations: %+v", resNone)
	}
}

func TestApprovedLedgerUsesAuthoritativeEffectiveAllocations(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	arranAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "arran-ledger@example.test",
		DisplayName: "Arran",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	arran := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          arranAcc.ID,
		DisplayName:        arranAcc.DisplayName,
		Email:              arranAcc.Email,
		SelfContactID:      arranAcc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	sam, err := svc.CreateContact(ctx, arran, records.CreateContactInput{DisplayName: "Sam"})
	if err != nil {
		t.Fatal(err)
	}
	arranRef := domain.PartyRef{Kind: domain.PartyMember, ID: arranAcc.ID}
	samRef := domain.PartyRef{Kind: domain.PartyContact, ID: sam.ID}

	captureAndApprove := func(groupName string, facts domain.RecordFacts) *domain.Ledger {
		t.Helper()
		gn := groupName
		grp, gErr := svc.CreateGroup(ctx, arran, records.CreateGroupInput{
			Name: &gn,
			Members: []records.GroupMemberInput{
				{PartyKind: domain.PartyMember, PartyID: arranAcc.ID},
				{PartyKind: domain.PartyContact, PartyID: sam.ID},
			},
		})
		if gErr != nil {
			t.Fatal(gErr)
		}
		capRes, cErr := svc.CaptureCases(ctx, arran, records.CaptureCaseInput{
			Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
			ProcessingMode: domain.ModeNormal,
			Facts:          &facts,
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if _, aErr := svc.ApproveRevision(ctx, arran, capRes[0].ID, records.ApproveInput{
			BaseRevisionID: capRes[0].RevisionID,
			SkipAI:         true,
		}); aErr != nil {
			t.Fatalf("approve %s: %v", groupName, aErr)
		}
		ledger, lErr := svc.GetGroupLedger(ctx, arran, grp.ID)
		if lErr != nil {
			t.Fatal(lErr)
		}
		return ledger
	}

	assertBal := func(t *testing.T, l *domain.Ledger, partyID string, wantContrib, wantAlloc, wantNet int64) {
		t.Helper()
		for _, b := range l.Balances {
			if b.Party.ID == partyID {
				if b.ContributedMinor != wantContrib || b.AllocatedMinor != wantAlloc || b.NetMinor != wantNet {
					t.Fatalf("party %s: got contrib=%d alloc=%d net=%d, want contrib=%d alloc=%d net=%d",
						partyID, b.ContributedMinor, b.AllocatedMinor, b.NetMinor, wantContrib, wantAlloc, wantNet)
				}
				return
			}
		}
		t.Fatalf("party %s not found in ledger balances: %+v", partyID, l.Balances)
	}

	// 1. Canonical $30 shared lunch: explicit per_item with default participants in facts.Allocations
	//    (carrying stale ResolvedMinor values to prove dormant overall totals are ignored),
	//    Burger $12 (Arran), Pizza $14 (Sam), Delivery $4 (equal).
	//    Expect: Arran paid $30, allocated $14, net +$16; Sam allocated $16, net -$16; Sam owes $16.
	t.Run("shared_lunch_per_item_with_stale_default_and_equal_fee", func(t *testing.T) {
		l := captureAndApprove("Lunch $30", domain.RecordFacts{
			Title:         "$30 Shared Lunch",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Bistro",
			RecordDate:    "2026-12-23",
			Itemisation:   "complete",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			SplitMode:     "per_item",
			FeePolicy:     "equal",
			Funding:       []domain.Contribution{{Payer: arranRef, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: arranRef, Method: "shares", Value: "1", ResolvedMinor: int64Ptr(1500)},
				{Participant: samRef, Method: "shares", Value: "1", ResolvedMinor: int64Ptr(1500)},
			},
			Lines: []domain.LineItem{
				{ID: "l1", Description: "Burger", Quantity: "1", LineTotalMinor: int64Ptr(1200),
					Allocations: []domain.Allocation{{LineID: "l1", Participant: arranRef, Method: "shares", Value: "1", ResolvedMinor: int64Ptr(999)}}},
				{ID: "l2", Description: "Pizza", Quantity: "1", LineTotalMinor: int64Ptr(1400),
					Allocations: []domain.Allocation{{LineID: "l2", Participant: samRef, Method: "shares", Value: "1", ResolvedMinor: int64Ptr(999)}}},
				{ID: "l3", Kind: "delivery", Description: "Delivery", Quantity: "1", LineTotalMinor: int64Ptr(400)},
			},
		})
		assertBal(t, l, arranAcc.ID, 3000, 1400, 1600)
		assertBal(t, l, sam.ID, 0, 1600, -1600)
		if len(l.PairwiseSummaries) != 1 || l.PairwiseSummaries[0].Debtor.ID != sam.ID || l.PairwiseSummaries[0].Creditor.ID != arranAcc.ID || l.PairwiseSummaries[0].AmountMinor != 1600 {
			t.Fatalf("expected Sam owes Arran 1600, got %+v", l.PairwiseSummaries)
		}
	})

	// 2. Inherited-only per_item with proportional_value fee policy (no explicit line overrides).
	t.Run("inherited_only_per_item_and_fee_policy", func(t *testing.T) {
		l := captureAndApprove("Inherited Per Item", domain.RecordFacts{
			Title:         "Inherited Lunch",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Bistro",
			RecordDate:    "2026-12-23",
			Itemisation:   "complete",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			SplitMode:     "per_item",
			FeePolicy:     "payer_pays_all",
			Funding:       []domain.Contribution{{Payer: arranRef, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: arranRef, Method: "shares", Value: "1"},
				{Participant: samRef, Method: "shares", Value: "1"},
			},
			Lines: []domain.LineItem{
				{ID: "l1", Description: "Burger", Quantity: "1", LineTotalMinor: int64Ptr(1200)},
				{ID: "l2", Description: "Pizza", Quantity: "1", LineTotalMinor: int64Ptr(1400)},
				{ID: "l3", Kind: "delivery", Description: "Delivery", Quantity: "1", LineTotalMinor: int64Ptr(400)},
			},
		})
		// Items $26 split equally ($13 each) + Delivery $4 paid by payer Arran -> Arran $17, Sam $13.
		assertBal(t, l, arranAcc.ID, 3000, 1700, 1300)
		assertBal(t, l, sam.ID, 0, 1300, -1300)
	})

	// 3. Explicit overall mode ignores dormant per-item line allocations.
	t.Run("overall_mode_ignores_dormant_line_allocations", func(t *testing.T) {
		l := captureAndApprove("Overall With Dormant", domain.RecordFacts{
			Title:         "Switched Overall",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Bistro",
			RecordDate:    "2026-12-23",
			Itemisation:   "complete",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			SplitMode:     "overall",
			Funding:       []domain.Contribution{{Payer: arranRef, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: arranRef, Method: "shares", Value: "1"},
				{Participant: samRef, Method: "shares", Value: "1"},
			},
			Lines: []domain.LineItem{
				{ID: "l1", Description: "Burger", Quantity: "1", LineTotalMinor: int64Ptr(1200),
					Allocations: []domain.Allocation{{LineID: "l1", Participant: arranRef, Method: "shares", Value: "1"}}},
				{ID: "l2", Description: "Pizza", Quantity: "1", LineTotalMinor: int64Ptr(1800),
					Allocations: []domain.Allocation{{LineID: "l2", Participant: samRef, Method: "shares", Value: "1"}}},
			},
		})
		assertBal(t, l, arranAcc.ID, 3000, 1500, 1500)
		assertBal(t, l, sam.ID, 0, 1500, -1500)
	})

	// 4. Legacy records with empty SplitMode: both overall-only and per-item-only.
	t.Run("legacy_overall_and_per_item_empty_split_mode", func(t *testing.T) {
		lOver := captureAndApprove("Legacy Overall", domain.RecordFacts{
			Title:         "Legacy Overall",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Cafe",
			RecordDate:    "2026-12-23",
			Itemisation:   "summary_only",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(2000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: arranRef, AmountMinor: int64Ptr(2000), Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: arranRef, Method: "shares", Value: "1"},
				{Participant: samRef, Method: "shares", Value: "1"},
			},
		})
		assertBal(t, lOver, arranAcc.ID, 2000, 1000, 1000)
		assertBal(t, lOver, sam.ID, 0, 1000, -1000)

		lItem := captureAndApprove("Legacy Per Item", domain.RecordFacts{
			Title:         "Legacy Per Item",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Cafe",
			RecordDate:    "2026-12-23",
			Itemisation:   "complete",
			Currency:      "AUD",
			TotalMinor:    int64Ptr(3000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: arranRef, AmountMinor: int64Ptr(3000), Provenance: "explicit"}},
			Lines: []domain.LineItem{
				{ID: "l1", Description: "Burger", Quantity: "1", LineTotalMinor: int64Ptr(1200),
					Allocations: []domain.Allocation{{LineID: "l1", Participant: arranRef, Method: "shares", Value: "1"}}},
				{ID: "l2", Description: "Pizza", Quantity: "1", LineTotalMinor: int64Ptr(1800),
					Allocations: []domain.Allocation{{LineID: "l2", Participant: samRef, Method: "shares", Value: "1"}}},
			},
		})
		assertBal(t, lItem, arranAcc.ID, 3000, 1200, 1800)
		assertBal(t, lItem, sam.ID, 0, 1800, -1800)
	})
}

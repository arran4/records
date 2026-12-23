package records_test

import (
	"context"
	"errors"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestDismissAndRestoreRecordLifecycleAndLedgerSafety(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "trash-owner@example.test",
		DisplayName: "Owner",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAcc, err := svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       "trash-other@example.test",
		DisplayName: "Other",
		Password:    "StrongPass-1234!",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          ownerAcc.ID,
		DisplayName:        ownerAcc.DisplayName,
		Email:              ownerAcc.Email,
		SelfContactID:      ownerAcc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	other := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          otherAcc.ID,
		DisplayName:        otherAcc.DisplayName,
		Email:              otherAcc.Email,
		SelfContactID:      otherAcc.SelfContactID,
		AllowUncategorized: true,
	}
	agentNoDismiss := &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          ownerAcc.ID,
		DisplayName:        "ProcessBot",
		AllowUncategorized: true,
		Scopes: map[string]bool{
			domain.ScopeContextRead:    true,
			domain.ScopeCasesRead:      true,
			domain.ScopeTasksClaim:     true,
			domain.ScopeProposalsWrite: true,
		},
	}

	// 1. Capture duplicate record and confirm agent without cases:dismiss cannot dismiss it.
	capDup, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Duplicate coffee receipt",
	})
	if err != nil {
		t.Fatal(err)
	}
	dup := capDup[0]

	if _, err := svc.DismissRecord(ctx, agentNoDismiss, dup.ID, records.DismissRecordInput{Reason: "dup"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected agent without cases:dismiss to be forbidden, got %v", err)
	}

	// Claim AI task before owner dismisses.
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agentNoDismiss, dup.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !prep.Claimed || prep.LeaseID == "" {
		t.Fatalf("expected claimed task with lease, got %+v", prep)
	}

	// 2. Dismiss while agent holds active lease; verify hidden from active inbox and visible in Trash.
	dismissed, err := svc.DismissRecord(ctx, owner, dup.ID, records.DismissRecordInput{Reason: "duplicate"})
	if err != nil {
		t.Fatal(err)
	}
	if !dismissed.IsDismissed || dismissed.DismissReason != "duplicate" {
		t.Fatalf("expected dismissed state, got %+v", dismissed)
	}
	// Idempotent repeat dismiss.
	if _, err := svc.DismissRecord(ctx, owner, dup.ID, records.DismissRecordInput{Reason: "second"}); err != nil {
		t.Fatalf("repeat dismiss should be idempotent, got %v", err)
	}

	activeList, err := svc.ListCases(ctx, owner, records.ListCasesFilter{View: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(activeList.Items) != 0 {
		t.Fatalf("dismissed record must be hidden from active inbox, got %d items", len(activeList.Items))
	}
	trashList, err := svc.ListCases(ctx, owner, records.ListCasesFilter{View: "all", DismissedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(trashList.Items) != 1 || trashList.Items[0].ID != dup.ID {
		t.Fatalf("expected dup in Trash, got %+v", trashList.Items)
	}

	// Other user cannot see or restore owner's dismissed record.
	otherTrash, err := svc.ListCases(ctx, other, records.ListCasesFilter{View: "all", DismissedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(otherTrash.Items) != 0 {
		t.Fatalf("other user must not see owner's Trash items")
	}
	if _, err := svc.RestoreRecord(ctx, other, dup.ID, records.RestoreRecordInput{}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other user restore must fail closed with not found, got %v", err)
	}

	// Late proposal from agent on dismissed record must fail safely without mutating/requeuing.
	_, err = svc.SubmitProposal(ctx, agentNoDismiss, dup.ID, records.SubmitProposalInput{
		BaseRevisionID: dup.RevisionID,
		LeaseID:        prep.LeaseID,
		Facts:          dup.Facts,
	})
	if err == nil || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected conflict on late proposal for dismissed record, got %v", err)
	}

	// 3. Restore recovers active inbox visibility safely and is idempotent.
	restored, err := svc.RestoreRecord(ctx, owner, dup.ID, records.RestoreRecordInput{})
	if err != nil {
		t.Fatal(err)
	}
	if restored.IsDismissed {
		t.Fatalf("expected restored record to clear IsDismissed")
	}
	if _, err := svc.RestoreRecord(ctx, owner, dup.ID, records.RestoreRecordInput{}); err != nil {
		t.Fatalf("repeat restore should be idempotent, got %v", err)
	}
	activeAfter, err := svc.ListCases(ctx, owner, records.ListCasesFilter{View: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(activeAfter.Items) != 1 {
		t.Fatalf("expected restored record back in active inbox, got %d", len(activeAfter.Items))
	}

	// 4. human_only record never releases to AI on dismiss -> restore.
	hoRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private medical",
	})
	if err != nil {
		t.Fatal(err)
	}
	ho := hoRes[0]
	if _, err := svc.DismissRecord(ctx, owner, ho.ID, records.DismissRecordInput{}); err != nil {
		t.Fatal(err)
	}
	hoRestored, err := svc.RestoreRecord(ctx, owner, ho.ID, records.RestoreRecordInput{})
	if err != nil {
		t.Fatal(err)
	}
	if hoRestored.AIEligible {
		t.Fatalf("human_only record must never become AI eligible after restore")
	}

	// 5. Dismissing an approved/posted record leaves group ledger balances completely unchanged.
	alex, err := svc.CreateContact(ctx, owner, records.CreateContactInput{DisplayName: "Alex"})
	if err != nil {
		t.Fatal(err)
	}
	grpName := "Ledger Group"
	grp, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{
		Name: &grpName,
		Members: []records.GroupMemberInput{
			{PartyKind: domain.PartyMember, PartyID: ownerAcc.ID},
			{PartyKind: domain.PartyContact, PartyID: alex.ID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	tot := int64(2000)
	splitRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:         "Shared coffee",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Cafe",
			RecordDate:    "2026-12-23",
			Itemisation:   "summary_only",
			Currency:      "AUD",
			TotalMinor:    &tot,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			SplitMode:     "overall",
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: alex.ID}, Method: "shares", Value: "1"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	approved, err := svc.ApproveRevision(ctx, owner, splitRes[0].ID, records.ApproveInput{
		BaseRevisionID: splitRes[0].RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeLedger, err := svc.GetGroupLedger(ctx, owner, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DismissRecord(ctx, owner, approved.ID, records.DismissRecordInput{Reason: "hide from inbox"}); err != nil {
		t.Fatal(err)
	}
	afterLedger, err := svc.GetGroupLedger(ctx, owner, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeLedger.Balances) != len(afterLedger.Balances) || len(afterLedger.PairwiseSummaries) != len(beforeLedger.PairwiseSummaries) {
		t.Fatalf("dismissing approved record must not change ledger entries/balances")
	}
	for i := range beforeLedger.Balances {
		if beforeLedger.Balances[i].NetMinor != afterLedger.Balances[i].NetMinor || beforeLedger.Balances[i].Party != afterLedger.Balances[i].Party {
			t.Fatalf("balance changed after dismiss: before=%+v after=%+v", beforeLedger.Balances[i], afterLedger.Balances[i])
		}
	}
}

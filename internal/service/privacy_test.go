package service_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
)

func TestIssue8_AgentProcessingModePrivacyIsolation(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, service.BootstrapInput{
		Email:       "you@example.test",
		DisplayName: "You",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	alexAcc, err := svc.CreateUser(ctx, nil, service.BootstrapInput{
		Email:       "alex@example.test",
		DisplayName: "Alex",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)

	// Shared group for ledger + group case checks.
	gName := "Shared"
	grp, err := svc.CreateGroup(ctx, you, service.CreateGroupInput{
		Name:    &gName,
		Members: []service.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: alexAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Issue two same-account tokens:
	// 1) standard agent token WITH human:approve (to prove even delegated approve cannot bypass privacy)
	// 2) preview-only agent token
	rawFullTok, _, err := svc.CreateAgentToken(ctx, you, service.CreateAgentTokenInput{
		Name:   "full-plus-approve",
		Scopes: service.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agentFull, err := svc.AuthenticateBearerToken(ctx, rawFullTok)
	if err != nil {
		t.Fatal(err)
	}

	rawPrevTok, _, err := svc.CreateAgentToken(ctx, you, service.CreateAgentTokenInput{
		Name: "preview-only",
		Scopes: []string{
			domain.ScopeContextRead,
			domain.ScopeCasesRead,
			domain.ScopeAttachmentsPreviews,
			domain.ScopeAssetsRead,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentPrev, err := svc.AuthenticateBearerToken(ctx, rawPrevTok)
	if err != nil {
		t.Fatal(err)
	}

	// Create 3 cases for the SAME account:
	// 1) human_only approved split + promoted asset (in shared group)
	youRef := domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}
	alexRef := domain.PartyRef{Kind: domain.PartyMember, ID: alexAcc.ID}
	hoList, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private medical/tax shared item",
		Files:          []service.CaptureFileInput{{Filename: "ho.txt", Reader: bytes.NewReader([]byte("SECRET HUMAN ONLY"))}},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Private Clinic",
			RecordDate:    "2026-12-14",
			Currency:      "AUD",
			TotalMinor:    ptrInt64(10000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Lines: []domain.LineItem{{
				ID:             "ho-l1",
				Description:    "Private device",
				LineTotalMinor: ptrInt64(10000),
				Allocations: []domain.Allocation{
					{Participant: youRef, Method: "percent", Value: "50"},
					{Participant: alexRef, Method: "percent", Value: "50"},
				},
			}},
			Funding: []domain.Contribution{{Payer: youRef, AmountMinor: ptrInt64(10000)}},
			AssetProposals: []domain.AssetProposal{{
				LineID:  "ho-l1",
				Promote: true,
				Name:    "Secret Medical Device",
				Owner:   youRef,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hoCase, err := svc.ApproveRevision(ctx, you, hoList[0].ID, service.ApproveInput{BaseRevisionID: hoList[0].RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	// Also attach a preview on hoCase to prove even previews of human_only cases are blocked.
	hoPrevAtt, err := svc.AttachFile(ctx, you, service.AttachFileInput{
		CaseID:   hoCase.ID,
		Role:     storage.RolePreview,
		Filename: "ho-preview.txt",
		Reader:   bytes.NewReader([]byte("SECRET PREVIEW")),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2) human_first unreleased case in Uncategorized
	hfList, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Unreleased human-first draft",
		Files:          []service.CaptureFileInput{{Filename: "hf.txt", Reader: bytes.NewReader([]byte("UNRELEASED HUMAN FIRST"))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hfCase := hfList[0]

	// 3) normal eligible case with both original and derived preview
	normList, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Visible normal case",
		Files:          []service.CaptureFileInput{{Filename: "norm.txt", Reader: bytes.NewReader([]byte("NORMAL ORIGINAL"))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	normCase := normList[0]
	normPrev, err := svc.AttachFile(ctx, you, service.AttachFileInput{
		CaseID:        normCase.ID,
		Role:          storage.RolePreview,
		DerivedFromID: normCase.Attachments[0].ID,
		Filename:      "norm-preview.txt",
		Reader:        bytes.NewReader([]byte("NORMAL PREVIEW")),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Record a repayment linked to the human_only split case AND an unreleased human_first split case in grp.
	// Neither the protected cases nor their linked repayments may appear in an agent's ledger view.
	if _, err := svc.RecordRepayment(ctx, you, grp.ID, service.RecordRepaymentInput{
		From:         alexRef,
		To:           youRef,
		Currency:     "AUD",
		AmountMinor:  5000,
		LinkedCaseID: hoCase.ID,
		Reference:    "SECRET-HO-REPAY",
		Note:         "Confidential clinic settlement",
	}); err != nil {
		t.Fatal(err)
	}
	hfGroupList, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Unreleased human-first shared receipt",
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Local Hardware",
			RecordDate:    "2026-12-15",
			Currency:      "AUD",
			TotalMinor:    ptrInt64(4000),
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Allocations: []domain.Allocation{
				{Participant: youRef, Method: "percent", Value: "50"},
				{Participant: alexRef, Method: "percent", Value: "50"},
			},
			Funding: []domain.Contribution{{Payer: youRef, AmountMinor: ptrInt64(4000)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Approve hfGroup case explicitly as human (simulating filed unreleased human_first record skipping AI) with linked repayment.
	hfGroupApproved, err := svc.ApproveRevision(ctx, you, hfGroupList[0].ID, service.ApproveInput{
		BaseRevisionID: hfGroupList[0].RevisionID,
		SkipAI:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordRepayment(ctx, you, grp.ID, service.RecordRepaymentInput{
		From:         alexRef,
		To:           youRef,
		Currency:     "AUD",
		AmountMinor:  2000,
		LinkedCaseID: hfGroupApproved.ID,
		Reference:    "HF-REPAY",
		Note:         "Hardware repayment",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify human sees full settled ledger (Balances net 0, 2 repayments, PartialView false).
	humanLedger, err := svc.GetGroupLedger(ctx, you, grp.ID)
	if err != nil || len(humanLedger.Balances) == 0 || len(humanLedger.Repayments) != 2 || humanLedger.PartialView {
		t.Fatalf("human should see full group ledger with 2 repayments and partial_view=false, got %+v (err=%v)", humanLedger, err)
	}
	for _, b := range humanLedger.Balances {
		if b.NetMinor != 0 {
			t.Fatalf("expected human net balance settled to 0, got %+v", b)
		}
	}

	// Verify same-account agent ONLY sees normCase (count=1, items=1) and CANNOT see/read/mutate hoCase, hfCase, or hfGroupApproved.
	for _, ag := range []*domain.Actor{agentFull, agentPrev} {
		list, err := svc.ListCases(ctx, ag, service.ListCasesFilter{View: "all"})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 1 || list.Items[0].ID != normCase.ID {
			t.Fatalf("agent %s should only list normal case, got %+v", ag.TokenID, list.Items)
		}
		if list.Counts.AllActive != 1 || list.Counts.History != 0 {
			t.Fatalf("agent counts leaked protected cases: %+v", list.Counts)
		}
		assets, err := svc.ListAssets(ctx, ag, service.ListAssetsFilter{View: "all"})
		if err != nil || len(assets) != 0 {
			t.Fatalf("agent should not see asset linked to human_only case, got %+v (err=%v)", assets, err)
		}
		for _, protected := range []domain.Case{*hoCase, hfCase, *hfGroupApproved} {
			if _, err := svc.GetCase(ctx, ag, protected.ID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("GetCase(%s) expected ErrNotFound, got %v", protected.ID, err)
			}
			if _, err := svc.GetCaseHistory(ctx, ag, protected.ID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("GetCaseHistory(%s) expected ErrNotFound, got %v", protected.ID, err)
			}
			if _, err := svc.ListCaseRevisions(ctx, ag, protected.ID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("ListCaseRevisions(%s) expected ErrNotFound, got %v", protected.ID, err)
			}
			if _, err := svc.GetContext(ctx, ag, "", protected.ID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("GetContext(%s) expected ErrNotFound, got %v", protected.ID, err)
			}
			if len(protected.Attachments) > 0 {
				if _, _, err := svc.OpenAttachment(ctx, ag, protected.ID, protected.Attachments[0].ID); !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("OpenAttachment(%s) expected ErrNotFound, got %v", protected.ID, err)
				}
			}
		}
		if _, _, err := svc.OpenAttachment(ctx, ag, hoCase.ID, hoPrevAtt.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("OpenAttachment(hoPreview) expected ErrNotFound, got %v", err)
		}
	}

	// Verify agentFull with human:approve + cases:capture + proposals:write still gets ErrNotFound on mutations & ledger hide (cases AND linked repayments).
	if _, err := svc.AddComment(ctx, agentFull, hoCase.ID, "probe"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("AddComment on human_only expected ErrNotFound, got %v", err)
	}
	if _, err := svc.ApproveRevision(ctx, agentFull, hfCase.ID, service.ApproveInput{BaseRevisionID: hfCase.RevisionID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ApproveRevision on unreleased human_first expected ErrNotFound, got %v", err)
	}
	if _, err := svc.AttachFile(ctx, agentFull, service.AttachFileInput{
		CaseID:   hfCase.ID,
		Filename: "x.txt",
		Reader:   bytes.NewReader([]byte("x")),
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("AttachFile on unreleased human_first expected ErrNotFound, got %v", err)
	}
	agLedger, err := svc.GetGroupLedger(ctx, agentFull, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !agLedger.PartialView || len(agLedger.Balances) != 0 || len(agLedger.UnresolvedCaseIDs) != 0 || len(agLedger.Repayments) != 0 {
		t.Fatalf("agent ledger leaked protected split case or linked repayment: %+v", agLedger)
	}

	// Release hfGroupApproved explicitly -> agent sees hfGroupApproved AND its linked repayment, while hoCase & hoCase repayment remain hidden.
	releasedHFGroup, err := svc.QueueAI(ctx, you, hfGroupApproved.ID, service.RevisionActionInput{
		BaseRevisionID: hfGroupApproved.RevisionID,
		Comment:        "Released for post-filing check",
	})
	if err != nil {
		t.Fatal(err)
	}
	agLedgerAfter, err := svc.GetGroupLedger(ctx, agentFull, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !agLedgerAfter.PartialView || len(agLedgerAfter.Repayments) != 1 || agLedgerAfter.Repayments[0].LinkedCaseID != releasedHFGroup.ID {
		t.Fatalf("expected only released human_first repayment in agent ledger, got %+v", agLedgerAfter)
	}
	for _, b := range agLedgerAfter.Balances {
		if b.NetMinor != 0 {
			t.Fatalf("expected released case+repayment net balance 0 (excluding hidden hoCase), got %+v", b)
		}
	}

	// Verify preview_only token CAN read derived preview of normal case while denied original (403).
	if _, _, err := svc.OpenAttachment(ctx, agentPrev, normCase.ID, normCase.Attachments[0].ID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("preview_only reading original expected ErrForbidden, got %v", err)
	}
	attMeta, f, err := svc.OpenAttachment(ctx, agentPrev, normCase.ID, normPrev.ID)
	if err != nil {
		t.Fatalf("preview_only reading preview failed: %v", err)
	}
	_ = f.Close()
	if attMeta.ID != normPrev.ID {
		t.Fatalf("unexpected preview attachment %+v", attMeta)
	}

	// Release human_first -> now agentFull CAN read it, list count increases to 3, while human_only stays hidden.
	released, err := svc.QueueAI(ctx, you, hfCase.ID, service.RevisionActionInput{
		BaseRevisionID: hfCase.RevisionID,
		Comment:        "Released for agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	gotHF, err := svc.GetCase(ctx, agentFull, released.ID)
	if err != nil || gotHF.ID != hfCase.ID {
		t.Fatalf("expected agent to read released human_first case, got err=%v", err)
	}
	listAfter, err := svc.ListCases(ctx, agentFull, service.ListCasesFilter{View: "all"})
	if err != nil || len(listAfter.Items) != 3 {
		t.Fatalf("expected 3 cases visible to agent after release, got %d (err=%v)", len(listAfter.Items), err)
	}
}

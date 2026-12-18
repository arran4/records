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

	// Verify human sees all 3 cases, asset, and ledger entry.
	humanCases, err := svc.ListCases(ctx, you, service.ListCasesFilter{View: "all"})
	if err != nil || len(humanCases.Items) != 3 {
		t.Fatalf("human should see 3 cases, got %d (err=%v)", len(humanCases.Items), err)
	}
	humanAssets, err := svc.ListAssets(ctx, you, service.ListAssetsFilter{View: "all"})
	if err != nil || len(humanAssets) != 1 {
		t.Fatalf("human should see 1 asset, got %d (err=%v)", len(humanAssets), err)
	}
	humanLedger, err := svc.GetGroupLedger(ctx, you, grp.ID)
	if err != nil || len(humanLedger.Balances) == 0 {
		t.Fatalf("human should see group ledger balance, got %+v (err=%v)", humanLedger, err)
	}

	// Verify same-account agent ONLY sees normCase (count=1, items=1) and CANNOT see/read/mutate hoCase or hfCase.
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
		for _, protected := range []domain.Case{*hoCase, hfCase} {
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
			if _, _, err := svc.OpenAttachment(ctx, ag, protected.ID, protected.Attachments[0].ID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("OpenAttachment(%s) expected ErrNotFound, got %v", protected.ID, err)
			}
		}
		if _, _, err := svc.OpenAttachment(ctx, ag, hoCase.ID, hoPrevAtt.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("OpenAttachment(hoPreview) expected ErrNotFound, got %v", err)
		}
	}

	// Verify agentFull with human:approve + cases:capture + proposals:write still gets ErrNotFound on mutations & ledger hide.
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
	if len(agLedger.Balances) != 0 || len(agLedger.UnresolvedCaseIDs) != 0 {
		t.Fatalf("agent ledger leaked human_only split case: %+v", agLedger)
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

	// Release human_first -> now agentFull CAN read it, list count increases to 2, while human_only stays hidden.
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
	if err != nil || len(listAfter.Items) != 2 {
		t.Fatalf("expected 2 cases visible to agent after release, got %d (err=%v)", len(listAfter.Items), err)
	}
}

package records_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestWorkflowLifecycleAndInformationRequests(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "life@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)
	rawTok, _, err := svc.CreateAgentToken(ctx, you, records.CreateAgentTokenInput{
		Name:   "full-agent",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Evidence-only human_first capture starts awaiting_population and NOT AI-eligible.
	cap1, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanFirst,
		Files: []records.CaptureFileInput{{
			Filename:     "r.txt",
			DeclaredMime: "text/plain",
			Reader:       bytes.NewReader([]byte("Corner Cafe $8.50")),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &cap1[0]
	if rec.LifecycleStage != domain.LifecycleAwaitingPopulation || rec.AIEligible {
		t.Fatalf("expected awaiting_population & ai_eligible=false, got stage=%s eligible=%v", rec.LifecycleStage, rec.AIEligible)
	}

	// 2. Release to AI -> ai_queued and AIEligible=true.
	rec, err = svc.QueueAI(ctx, you, rec.ID, records.RevisionActionInput{BaseRevisionID: rec.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if rec.LifecycleStage != domain.LifecycleAIQueued || !rec.AIEligible {
		t.Fatalf("expected ai_queued & ai_eligible=true, got stage=%s eligible=%v", rec.LifecycleStage, rec.AIEligible)
	}

	// 3. Adding an information request must NOT cancel or strand the queued AI task!
	q1, err := svc.CreateInformationRequest(ctx, you, rec.ID, records.CreateInformationRequestInput{
		Question: "Was this a work lunch?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	afterQ, err := svc.GetCase(ctx, you, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterQ.OpenInfoRequestCount != 1 || afterQ.PendingAITask == nil || afterQ.PendingAITask.State != "queued" {
		t.Fatalf("info request stranded queued task: open=%d task=%+v", afterQ.OpenInfoRequestCount, afterQ.PendingAITask)
	}
	if afterQ.LifecycleStage != domain.LifecycleAIQueued {
		t.Fatalf("expected lifecycle to remain ai_queued while info request is open, got %s", afterQ.LifecycleStage)
	}

	// Queue alias ai_queue matches ai_processing.
	qList, err := svc.ListCases(ctx, you, records.ListCasesFilter{Queue: "ai_queue"})
	if err != nil || len(qList.Items) != 1 || qList.Items[0].ID != rec.ID {
		t.Fatalf("expected queue=ai_queue to find queued record, got err=%v len=%d", err, len(qList.Items))
	}

	// 4. Agent claims task -> lifecycle becomes processing.
	claimed, err := svc.ClaimAITask(ctx, agent, afterQ.PendingAITask.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Case.LifecycleStage != domain.LifecycleProcessing {
		t.Fatalf("expected processing while leased, got %s", claimed.Case.LifecycleStage)
	}

	// Agent adds non-blocking info request; resolve one, verify flag stays set until both resolved.
	q2, err := svc.CreateInformationRequest(ctx, agent, rec.ID, records.CreateInformationRequestInput{
		Question: "Receipt bottom slightly faded",
		Blocking: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResolveInformationRequest(ctx, you, rec.ID, q1.ID, records.ResolveInformationRequestInput{Resolve: true, ResolutionNote: "Personal"}); err != nil {
		t.Fatal(err)
	}
	mid, _ := svc.GetCase(ctx, you, rec.ID)
	if mid.OpenInfoRequestCount != 1 {
		t.Fatalf("expected 1 open info request remaining, got %d", mid.OpenInfoRequestCount)
	}
	if _, err := svc.ResolveInformationRequest(ctx, you, rec.ID, q2.ID, records.ResolveInformationRequestInput{Resolve: true, ResolutionNote: "Confirmed $8.50"}); err != nil {
		t.Fatal(err)
	}
	doneInfo, _ := svc.GetCase(ctx, you, rec.ID)
	if doneInfo.OpenInfoRequestCount != 0 {
		t.Fatalf("expected 0 open info requests, got %d", doneInfo.OpenInfoRequestCount)
	}
	// Reopen restores open count.
	if _, err := svc.ResolveInformationRequest(ctx, you, rec.ID, q2.ID, records.ResolveInformationRequestInput{Resolve: false}); err != nil {
		t.Fatal(err)
	}
	reopened, _ := svc.GetCase(ctx, you, rec.ID)
	if reopened.OpenInfoRequestCount != 1 {
		t.Fatalf("expected 1 open info request after reopen, got %d", reopened.OpenInfoRequestCount)
	}

	// 5. Submit proposal -> ready_for_review; approve -> approved.
	tot := int64(850)
	proposed, err := svc.SubmitProposal(ctx, agent, rec.ID, records.SubmitProposalInput{
		BaseRevisionID: claimed.Case.RevisionID,
		LeaseID:        claimed.Task.LeaseID,
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Cafe",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &tot,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if proposed.LifecycleStage != domain.LifecycleReadyForReview {
		t.Fatalf("expected ready_for_review after proposal, got %s", proposed.LifecycleStage)
	}
	approved, err := svc.ApproveRevision(ctx, you, rec.ID, records.ApproveInput{BaseRevisionID: proposed.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if approved.LifecycleStage != domain.LifecycleApproved {
		t.Fatalf("expected approved lifecycle stage, got %s", approved.LifecycleStage)
	}

	// 6. Human population without AI transitions awaiting_population -> ready_for_review.
	cap2, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Manual entry",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cap2[0].LifecycleStage != domain.LifecycleAwaitingPopulation {
		t.Fatalf("expected awaiting_population for empty human_only capture, got %s", cap2[0].LifecycleStage)
	}
	f2 := cap2[0].Facts
	f2.VendorName = "Local Hardware"
	populated, err := svc.SaveDraft(ctx, you, cap2[0].ID, records.RevisionActionInput{
		BaseRevisionID: cap2[0].RevisionID,
		Facts:          &f2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if populated.LifecycleStage != domain.LifecycleReadyForReview {
		t.Fatalf("expected ready_for_review after human population, got %s", populated.LifecycleStage)
	}
}

func TestDecoupledAccessMatrix_Issue80(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner80@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)
	otherAcc, err := svc.CreateUser(ctx, owner, records.BootstrapInput{
		Email:       "other80@example.test",
		DisplayName: "Other",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	other := humanActor(otherAcc)

	g1Name, g2Name := "Household", "Work"
	grp1, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{Name: &g1Name})
	if err != nil {
		t.Fatal(err)
	}
	grp2, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{Name: &g2Name})
	if err != nil {
		t.Fatal(err)
	}

	// Capture private Uncategorized, group1, human_only, and unreleased human_first records.
	privCap, _ := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Private uncategorized receipt",
		Files:          []records.CaptureFileInput{{Filename: "p.txt", Reader: bytes.NewReader([]byte("priv"))}},
	})
	grpCap, _ := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp1.ID},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Household receipt",
		Files:          []records.CaptureFileInput{{Filename: "g.txt", Reader: bytes.NewReader([]byte("grp"))}},
	})
	hoCap, _ := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Confidential human_only",
	})
	hfCap, _ := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Unreleased human_first",
	})

	// Full-access token (all groups + uncategorized) accesses private Uncategorized AND grp1 without moving to Personal.
	allowTrue, allowFalse := true, false
	fullTok, fullMeta, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:               "full",
		Scopes:             records.AllAgentScopes(),
		GroupAccessMode:    "all",
		AllowUncategorized: &allowTrue,
	})
	if err != nil {
		t.Fatal(err)
	}
	fullAgent, _ := svc.AuthenticateBearerToken(ctx, fullTok)

	if _, err := svc.GetCase(ctx, fullAgent, privCap[0].ID); err != nil {
		t.Fatalf("full-access agent must read private Uncategorized record: %v", err)
	}
	if _, err := svc.GetCase(ctx, fullAgent, grpCap[0].ID); err != nil {
		t.Fatalf("full-access agent must read group record: %v", err)
	}
	if _, err := svc.GetCase(ctx, fullAgent, hoCap[0].ID); err == nil {
		t.Fatal("full-access agent must NOT access human_only record")
	}
	if _, err := svc.GetCase(ctx, fullAgent, hfCap[0].ID); err == nil {
		t.Fatal("full-access agent must NOT access unreleased human_first record")
	}
	if _, err := svc.ApproveRevision(ctx, fullAgent, privCap[0].ID, records.ApproveInput{BaseRevisionID: privCap[0].RevisionID}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("full-access agent must NEVER approve, got %v", err)
	}

	// Restricted group2-only token cannot see Uncategorized or group1.
	restTok, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:               "restricted",
		Scopes:             records.AllAgentScopes(),
		GroupAccessMode:    "selected",
		AllowedGroupIDs:    []string{grp2.ID},
		AllowUncategorized: &allowFalse,
	})
	if err != nil {
		t.Fatal(err)
	}
	restAgent, _ := svc.AuthenticateBearerToken(ctx, restTok)
	if _, err := svc.GetCase(ctx, restAgent, privCap[0].ID); err == nil {
		t.Fatal("restricted token must not read Uncategorized")
	}
	if _, err := svc.GetCase(ctx, restAgent, grpCap[0].ID); err == nil {
		t.Fatal("restricted token must not read ungranted group1")
	}

	// Other user cannot see owner's private Uncategorized or unjoined group1.
	if _, err := svc.GetCase(ctx, other, privCap[0].ID); err == nil {
		t.Fatal("other user must not see owner's private record")
	}
	if _, err := svc.GetCase(ctx, other, grpCap[0].ID); err == nil {
		t.Fatal("other user must not see owner's unjoined group record")
	}

	// Revoked token is rejected immediately.
	if err := svc.RevokeAgentToken(ctx, owner, fullMeta.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AuthenticateBearerToken(ctx, fullTok); err == nil {
		t.Fatal("revoked token must fail authentication")
	}
}

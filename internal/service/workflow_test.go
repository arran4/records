package service_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/service"
)

func TestIssue12_InitialTriageAIStatusAndSkipSemantics(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, service.BootstrapInput{
		Email:       "triage@example.test",
		DisplayName: "You",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)

	rawTok, _, err := svc.CreateAgentToken(ctx, you, service.CreateAgentTokenInput{
		Name:   "triage-agent",
		Scopes: service.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fresh Normal capture without extraction is queued as initial triage (NOT redo).
	normCap, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Uploaded phone receipt",
		Files:          []service.CaptureFileInput{{Filename: "r1.txt", Reader: bytes.NewReader([]byte("receipt 1"))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	norm := normCap[0]
	if norm.HasAIProposal || norm.AIStatus != "queued" || norm.PendingAITask == nil || norm.PendingAITask.Kind != "triage" {
		t.Fatalf("expected queued triage case with has_ai_proposal=false, got status=%q hasProp=%v task=%+v", norm.AIStatus, norm.HasAIProposal, norm.PendingAITask)
	}

	// Calling QueueAI again with no edits/comment must be idempotent and never create a duplicate task.
	normRequeued, err := svc.QueueAI(ctx, you, norm.ID, service.RevisionActionInput{BaseRevisionID: norm.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if normRequeued.PendingAITask == nil || normRequeued.PendingAITask.ID != norm.PendingAITask.ID {
		t.Fatalf("expected idempotent QueueAI to preserve task %s, got %+v", norm.PendingAITask.ID, normRequeued.PendingAITask)
	}

	// 2. Unrelated human edit + comment BEFORE any AI proposal must keep task kind as 'triage' (not 'redo').
	if _, err := svc.AddComment(ctx, you, norm.ID, "Human pre-AI note"); err != nil {
		t.Fatal(err)
	}
	draftFacts := normRequeued.Facts
	draftFacts.VendorName = "Corner Bakery"
	savedDraft, err := svc.SaveDraft(ctx, you, normRequeued.ID, service.RevisionActionInput{
		BaseRevisionID: normRequeued.RevisionID,
		Comment:        "Fix merchant name",
		Facts:          &draftFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	requeuedWithFacts, err := svc.QueueAI(ctx, you, savedDraft.ID, service.RevisionActionInput{
		BaseRevisionID: savedDraft.RevisionID,
		Comment:        "Please extract line items",
	})
	if err != nil {
		t.Fatal(err)
	}
	if requeuedWithFacts.PendingAITask == nil || requeuedWithFacts.PendingAITask.Kind != "triage" {
		t.Fatalf("expected task kind 'triage' before any AI proposal (even after human edits/comments), got %+v", requeuedWithFacts.PendingAITask)
	}

	// 3. Ordinary ApproveRevision before initial AI processing must fail; explicit SkipAI=true succeeds, audits skip, and invalidates leased tasks.
	if _, err := svc.ApproveRevision(ctx, you, requeuedWithFacts.ID, service.ApproveInput{
		BaseRevisionID: requeuedWithFacts.RevisionID,
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation blocking implicit pre-AI approval on normal case, got %v", err)
	}
	claimedForSkip, err := svc.ClaimAITask(ctx, agent, requeuedWithFacts.PendingAITask.ID, service.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if fetched, err := svc.GetCase(ctx, you, norm.ID); err != nil || fetched.AIStatus != "in_progress" {
		t.Fatalf("expected ai_status=in_progress while leased, got %v (err=%v)", fetched, err)
	}

	skippedApproved, err := svc.ApproveRevision(ctx, you, norm.ID, service.ApproveInput{
		BaseRevisionID: claimedForSkip.Case.RevisionID,
		SkipAI:         true,
		Reason:         "Simple total, filing manually",
	})
	if err != nil {
		t.Fatal(err)
	}
	if skippedApproved.AIStatus != "skipped" || skippedApproved.PendingAITask != nil {
		t.Fatalf("expected ai_status=skipped and cancelled pending task, got status=%q task=%+v", skippedApproved.AIStatus, skippedApproved.PendingAITask)
	}
	// Previously leased task MUST be rejected on SubmitProposal without overwriting approved data.
	if _, err := svc.SubmitProposal(ctx, agent, norm.ID, service.SubmitProposalInput{
		BaseRevisionID: claimedForSkip.Case.RevisionID,
		LeaseID:        claimedForSkip.Task.LeaseID,
		Facts:          domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Overwritten"},
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict rejecting stale proposal after SkipAI approval, got %v", err)
	}
	// Verify skipped_ai audited on history.
	hist, err := svc.GetCaseHistory(ctx, you, norm.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundSkippedAudit := false
	for _, ev := range hist {
		if ev.Type == "approved" && ev.Payload["skipped_ai"] == true {
			foundSkippedAudit = true
		}
	}
	if !foundSkippedAudit {
		t.Fatalf("expected audited skipped_ai=true payload on approved event, got %+v", hist)
	}

	// 4. Human-first: hidden from agent and requires Release before ordinary approval (unless SkipAI=true).
	hfCap, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Check before AI",
		Files:          []service.CaptureFileInput{{Filename: "hf.txt", Reader: bytes.NewReader([]byte("hf receipt"))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hf := hfCap[0]
	if hf.AIStatus != "awaiting_release" || hf.AIReleased {
		t.Fatalf("expected awaiting_release for human_first, got %+v", hf)
	}
	if _, err := svc.GetCase(ctx, agent, hf.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unreleased human_first, got %v", err)
	}
	if _, err := svc.ApproveRevision(ctx, you, hf.ID, service.ApproveInput{BaseRevisionID: hf.RevisionID}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation when approving unreleased human_first without SkipAI, got %v", err)
	}

	// Primary release queues triage and makes it visible to agent.
	hfReleased, err := svc.QueueAI(ctx, you, hf.ID, service.RevisionActionInput{BaseRevisionID: hf.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if !hfReleased.AIReleased || hfReleased.AIStatus != "queued" || hfReleased.PendingAITask.Kind != "triage" {
		t.Fatalf("expected released queued triage task, got %+v", hfReleased)
	}
	claimedHF, err := svc.ClaimAITask(ctx, agent, hfReleased.PendingAITask.ID, service.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	proposedHF, err := svc.SubmitProposal(ctx, agent, hf.ID, service.SubmitProposalInput{
		BaseRevisionID: claimedHF.Case.RevisionID,
		LeaseID:        claimedHF.Task.LeaseID,
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Hardware Depot",
			RecordDate:    "2026-12-18",
			Currency:      "AUD",
			TotalMinor:    ptrInt64(1500),
			PaymentStatus: domain.PaymentPaid,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !proposedHF.HasAIProposal || proposedHF.AIStatus != "proposal_ready" {
		t.Fatalf("expected has_ai_proposal=true and proposal_ready, got %+v", proposedHF)
	}

	// Request AI redo AFTER real proposal -> task kind IS 'redo'.
	redoReq, err := svc.QueueAI(ctx, you, hf.ID, service.RevisionActionInput{
		BaseRevisionID: proposedHF.RevisionID,
		Comment:        "Check date",
	})
	if err != nil {
		t.Fatal(err)
	}
	if redoReq.PendingAITask == nil || redoReq.PendingAITask.Kind != "redo" {
		t.Fatalf("expected redo task after real ai_proposal, got %+v", redoReq.PendingAITask)
	}

	// 5. Ordinary approval succeeds once an AI proposal exists, and subsequent QueueAI becomes 'enhance'.
	approvedHF, err := svc.ApproveRevision(ctx, you, hf.ID, service.ApproveInput{BaseRevisionID: redoReq.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if approvedHF.AIStatus != "processed" {
		t.Fatalf("expected ai_status=processed after proposal+approval, got %q", approvedHF.AIStatus)
	}
	enhReq, err := svc.QueueAI(ctx, you, hf.ID, service.RevisionActionInput{
		BaseRevisionID: approvedHF.RevisionID,
		Comment:        "Add SKU codes",
	})
	if err != nil {
		t.Fatal(err)
	}
	if enhReq.PendingAITask == nil || enhReq.PendingAITask.Kind != "enhance" {
		t.Fatalf("expected enhance task on filed case, got %+v", enhReq.PendingAITask)
	}

	// 6. Human-only never queued, cannot be queued, and approves directly without SkipAI.
	hoCap, err := svc.CaptureCases(ctx, you, service.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private medical",
	})
	if err != nil {
		t.Fatal(err)
	}
	ho := hoCap[0]
	if ho.AIStatus != "disabled" || ho.PendingAITask != nil {
		t.Fatalf("expected human_only disabled with no task, got %+v", ho)
	}
	if _, err := svc.QueueAI(ctx, you, ho.ID, service.RevisionActionInput{BaseRevisionID: ho.RevisionID}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation when queueing human_only, got %v", err)
	}
	hoApproved, err := svc.ApproveRevision(ctx, you, ho.ID, service.ApproveInput{BaseRevisionID: ho.RevisionID})
	if err != nil || hoApproved.AIStatus != "disabled" {
		t.Fatalf("expected direct approval of human_only without skip_ai, got %+v (err=%v)", hoApproved, err)
	}
}

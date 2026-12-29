package records_test

import (
	"context"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestUnifiedTimelineCommentsQuestionsAndExplicitRequeue(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "timeline@example.test",
		DisplayName: "Owner",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	agent := &domain.Actor{
		Kind:               domain.ActorAgent,
		AccountID:          acc.ID,
		DisplayName:        "Agent",
		AllowUncategorized: true,
		Scopes: map[string]bool{
			domain.ScopeContextRead: true,
			domain.ScopeCasesRead:   true,
			domain.ScopeTasksClaim:  true,
		},
	}

	capRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Timeline test receipt",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := capRes[0]

	// 1. Ordinary comment does NOT requeue or cancel AI work.
	if _, err := svc.AddTimelineComment(ctx, owner, rec.ID, records.AddTimelineCommentInput{
		Comment: "Bought for the team",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Question retains open/blocking attributes without cancelling work.
	if _, err := svc.AddTimelineComment(ctx, owner, rec.ID, records.AddTimelineCommentInput{
		Comment:    "Is the delivery fee reimbursable?",
		IsQuestion: true,
		Blocking:   true,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Explicit requeue queues AI evaluation cleanly.
	afterRequeue, err := svc.AddTimelineComment(ctx, owner, rec.ID, records.AddTimelineCommentInput{
		Comment:   "Please re-check the receipt total",
		RequeueAI: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterRequeue.OpenInfoRequestCount != 1 {
		t.Fatalf("expected 1 open question, got %d", afterRequeue.OpenInfoRequestCount)
	}

	// 4. PrepareRecordForAIProcessing returns chronological Comments and OpenQuestions distinct from ApplicableNotes.
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agent, rec.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prep.Comments) < 2 {
		t.Fatalf("expected chronological comments in agent context, got %+v", prep.Comments)
	}
	if len(prep.OpenQuestions) != 1 || !prep.OpenQuestions[0].Blocking {
		t.Fatalf("expected 1 blocking open question in agent context, got %+v", prep.OpenQuestions)
	}

	// 5. Requeue on human_only record MUST fail closed.
	hoRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private human-only",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddTimelineComment(ctx, owner, hoRes[0].ID, records.AddTimelineCommentInput{
		Comment:   "Do not send to AI",
		RequeueAI: true,
	}); err == nil {
		t.Fatalf("expected explicit requeue on human_only record to fail")
	}
}

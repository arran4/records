package records_test

import (
	"context"
	"sync"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestAgentWorkflowV050_CanonicalURLsAndNextIterator(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	svc, err := records.Open(ctx, records.OpenOptions{
		DatabasePath:   dir + "/records.db",
		BlobsPath:      dir + "/blobs",
		MaxUploadBytes: 10 << 20,
		Config: records.Config{
			PublicURL: "https://records.example.test/app/",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	// 1. Canonical URLs preserve base path and use /records/{id}.
	if got := svc.RecordURL("abc-123"); got != "https://records.example.test/app/records/abc-123" {
		t.Fatalf("RecordURL=%q", got)
	}
	if got := svc.AttachURL("abc-123"); got != "https://records.example.test/app/records/abc-123?attach=1" {
		t.Fatalf("AttachURL=%q", got)
	}

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "iter@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	tok, _, err := svc.CreateAgentToken(ctx, ownerActor, records.CreateAgentTokenInput{
		Name:   "worker",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeTasksClaim, domain.ScopeContextRead, domain.ScopeProposalsWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentActor, err := svc.AuthenticateBearerToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Empty queue returns queue_empty=true with nil error.
	emptyRes, err := svc.PrepareNextRecordForAIProcessing(ctx, agentActor, records.PrepareNextRecordInput{})
	if err != nil || !emptyRes.QueueEmpty || emptyRes.Record != nil {
		t.Fatalf("expected queue_empty=true, got %+v err=%v", emptyRes, err)
	}

	// 3. Seed human_only (must be skipped without starvation) + 2 eligible queued tasks.
	if _, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "hidden",
	}); err != nil {
		t.Fatal(err)
	}
	firstList, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "oldest eligible",
	})
	if err != nil {
		t.Fatal(err)
	}
	first := firstList[0]
	secondList, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "second eligible",
	})
	if err != nil {
		t.Fatal(err)
	}
	second := secondList[0]

	// 4. Concurrent agents claim distinct tasks — never double-claimed.
	var wg sync.WaitGroup
	results := make([]*records.PrepareNextRecordResult, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.PrepareNextRecordForAIProcessing(ctx, agentActor, records.PrepareNextRecordInput{})
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent next errors: %v, %v", errs[0], errs[1])
	}
	claimedIDs := map[string]bool{}
	for _, r := range results {
		if r.QueueEmpty || r.Record == nil || !r.Record.Claimed {
			t.Fatalf("expected claimed record, got %+v", r)
		}
		if r.Record.RecordURL != svc.RecordURL(r.Record.RecordID) {
			t.Fatalf("unexpected record_url: %q", r.Record.RecordURL)
		}
		claimedIDs[r.Record.RecordID] = true
	}
	if !claimedIDs[first.ID] || !claimedIDs[second.ID] {
		t.Fatalf("expected both distinct records claimed, got %v", claimedIDs)
	}

	// Queue is now empty.
	afterEmpty, err := svc.PrepareNextRecordForAIProcessing(ctx, agentActor, records.PrepareNextRecordInput{})
	if err != nil || !afterEmpty.QueueEmpty {
		t.Fatalf("expected queue_empty after claiming all, got %+v err=%v", afterEmpty, err)
	}

	// 5. Defer first task cleanly back to queued; next call re-claims it.
	var firstRes *records.PrepareNextRecordResult
	for _, r := range results {
		if r.Record.RecordID == first.ID {
			firstRes = r
		}
	}
	if err := svc.DeferAITask(ctx, agentActor, firstRes.Record.Task.ID, records.DeferAITaskInput{
		LeaseID: firstRes.Record.LeaseID,
		Reason:  "need retry",
	}); err != nil {
		t.Fatalf("DeferAITask: %v", err)
	}
	reclaimed, err := svc.PrepareNextRecordForAIProcessing(ctx, agentActor, records.PrepareNextRecordInput{})
	if err != nil || reclaimed.QueueEmpty || reclaimed.Record.RecordID != first.ID {
		t.Fatalf("expected deferred task %s reclaimed, got %+v err=%v", first.ID, reclaimed, err)
	}
}

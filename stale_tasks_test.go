package records_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
)

func TestStaleQueuedTasks_AdvanceAcrossHumanMutationsAndStartupHeal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "records.db")
	blobsPath := filepath.Join(tmp, "blobs")

	sqlDB, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(blobsPath, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{LeaseDuration: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	youAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)
	gName := "Household"
	grp, err := svc.CreateGroup(ctx, you, records.CreateGroupInput{
		Name:            &gName,
		DefaultCurrency: "AUD",
	})
	if err != nil {
		t.Fatal(err)
	}

	rawTok, _, err := svc.CreateAgentToken(ctx, you, records.CreateAgentTokenInput{
		Name:   "agent",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// Capture a synthetic receipt in normal mode (queues initial triage task).
	receiptBytes := []byte("synthetic receipt payload v1")
	sum := sha256.Sum256(receiptBytes)
	wantSHA := hex.EncodeToString(sum[:])

	captured, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Manual browser upload",
		Files: []records.CaptureFileInput{{
			Filename:     "receipt.txt",
			DeclaredMime: "text/plain",
			Source:       "web",
			Reader:       bytes.NewReader(receiptBytes),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &captured[0]
	if c.PendingAITask == nil || c.PendingAITask.State != "queued" {
		t.Fatalf("expected queued task, got %+v", c.PendingAITask)
	}
	origTaskID := c.PendingAITask.ID

	// 1. MoveCaseScope must advance the queued task's base_revision_id.
	c, err = svc.MoveCaseScope(ctx, you, c.ID, records.MoveCaseScopeInput{
		BaseRevisionID: c.RevisionID,
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.PendingAITask == nil || c.PendingAITask.BaseRevisionID != c.RevisionID {
		t.Fatalf("MoveCaseScope left queued task stale: task=%+v caseRev=%s", c.PendingAITask, c.RevisionID)
	}

	// 2. SaveDraft must advance the queued task's base_revision_id.
	draft := c.Facts
	draft.VendorName = "Corner Market"
	c, err = svc.SaveDraft(ctx, you, c.ID, records.RevisionActionInput{
		BaseRevisionID: c.RevisionID,
		Facts:          &draft,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.PendingAITask == nil || c.PendingAITask.BaseRevisionID != c.RevisionID {
		t.Fatalf("SaveDraft left queued task stale: task=%+v caseRev=%s", c.PendingAITask, c.RevisionID)
	}

	// 3. NeedsInformation with facts edit must advance the queued task's base_revision_id.
	draft2 := c.Facts
	draft2.Reference = "INV-100"
	c, err = svc.NeedsInformation(ctx, you, c.ID, records.RevisionActionInput{
		BaseRevisionID: c.RevisionID,
		Comment:        "Check line item tax",
		Facts:          &draft2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.PendingAITask == nil || c.PendingAITask.ID != origTaskID || c.PendingAITask.BaseRevisionID != c.RevisionID {
		t.Fatalf("NeedsInformation left queued task stale: task=%+v caseRev=%s", c.PendingAITask, c.RevisionID)
	}

	// 4. Simulate a pre-existing stale queued row from an older server version.
	if _, err := sqlDB.ExecContext(ctx, `UPDATE ai_tasks SET base_revision_id = 'legacy-stale-rev' WHERE id = ?`, origTaskID); err != nil {
		t.Fatal(err)
	}
	// Re-opening Records heals stale queued rows automatically.
	restarted, err := records.New(ctx, sqlDB, blobs, records.Config{LeaseDuration: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	afterRestart, err := restarted.GetCase(ctx, you, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRestart.PendingAITask == nil || afterRestart.PendingAITask.BaseRevisionID != c.RevisionID {
		t.Fatalf("startup heal did not advance stale queued task: task=%+v caseRev=%s", afterRestart.PendingAITask, c.RevisionID)
	}

	// 5. Even if a queued row is stale at claim time, ClaimAITask aligns it atomically and records audit metadata.
	if _, err := sqlDB.ExecContext(ctx, `UPDATE ai_tasks SET base_revision_id = 'still-stale-rev' WHERE id = ?`, origTaskID); err != nil {
		t.Fatal(err)
	}
	// Passing an explicit wrong base_revision_id must still return revision_conflict with actionable details.
	_, conflictErr := restarted.ClaimAITask(ctx, agent, origTaskID, records.ClaimAITaskInput{BaseRevisionID: "wrong-rev"})
	var apiErr *domain.APIError
	if !errors.As(conflictErr, &apiErr) || apiErr.Code != "revision_conflict" {
		t.Fatalf("expected revision_conflict for mismatched explicit base_revision_id, got %v", conflictErr)
	}
	if apiErr.Details["record_id"] != c.ID || apiErr.Details["current_revision_id"] != c.RevisionID || apiErr.Details["task_id"] != origTaskID {
		t.Fatalf("missing structured conflict details: %+v", apiErr.Details)
	}

	// PrepareRecordForAIProcessing claims the task directly by record_id without listing/searching first!
	prep, err := restarted.PrepareRecordForAIProcessing(ctx, agent, c.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatalf("PrepareRecordForAIProcessing failed: %v", err)
	}
	if !prep.Claimed || prep.LeaseID == "" || prep.RevisionID != c.RevisionID {
		t.Fatalf("expected claimed task at current revision, got %+v", prep)
	}
	if len(prep.Evidence) != 1 || prep.Evidence[0].SHA256 != wantSHA {
		t.Fatalf("unexpected evidence summary: %+v", prep.Evidence)
	}
	if len(prep.NextActions) == 0 {
		t.Fatalf("expected actionable next_actions")
	}

	// Another agent calling PrepareRecordForAIProcessing sees AlreadyLeased without stealing lease_id.
	prep2, err := restarted.PrepareRecordForAIProcessing(ctx, agent, c.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatal(err)
	}
	if prep2.Claimed || !prep2.AlreadyLeased || prep2.LeaseID != "" {
		t.Fatalf("expected already_leased without leaking lease_id, got claimed=%v already=%v lease=%q", prep2.Claimed, prep2.AlreadyLeased, prep2.LeaseID)
	}

	// Read evidence and verify exact SHA-256.
	_, f, err := restarted.OpenAttachment(ctx, agent, c.ID, prep.Evidence[0].AttachmentID)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(gotBytes, receiptBytes) {
		t.Fatalf("evidence bytes mismatch")
	}

	// 6. Concurrent human edit AFTER lease MUST keep the leased task's base revision unchanged
	// so the agent cannot silently overwrite human edits.
	humanEdit := prep.Record.Facts
	humanEdit.VendorName = "Human Corrected Market"
	afterHuman, err := restarted.SaveDraft(ctx, you, c.ID, records.RevisionActionInput{
		BaseRevisionID: prep.RevisionID,
		Comment:        "Human edited while agent held lease",
		Facts:          &humanEdit,
	})
	if err != nil {
		t.Fatal(err)
	}
	var leasedBase string
	if err := sqlDB.QueryRowContext(ctx, `SELECT base_revision_id FROM ai_tasks WHERE id = ?`, origTaskID).Scan(&leasedBase); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if leasedBase != prep.RevisionID {
		t.Fatalf("leased task base_revision_id was unexpectedly mutated from %s to %s", prep.RevisionID, leasedBase)
	}
	if _, err := restarted.SubmitProposal(ctx, agent, c.ID, records.SubmitProposalInput{
		BaseRevisionID: prep.RevisionID,
		LeaseID:        prep.LeaseID,
		Facts:          domain.RecordFacts{DocumentKind: domain.KindReceipt, VendorName: "Stale Agent Write"},
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict when submitting stale proposal over human edit, got %v", err)
	}

	// Agent refreshes and submits proposal against the latest revision, then human approves.
	tot := int64(1500)
	proposed, err := restarted.SubmitProposal(ctx, agent, c.ID, records.SubmitProposalInput{
		BaseRevisionID:      afterHuman.RevisionID,
		LeaseID:             prep.LeaseID,
		SourceAttachmentIDs: []string{prep.Evidence[0].AttachmentID},
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Human Corrected Market",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &tot,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: youAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
		},
		Comment: "Extracted after human edit",
	})
	if err != nil {
		t.Fatalf("SubmitProposal after refresh failed: %v", err)
	}
	if !proposed.HasPendingProposal {
		t.Fatalf("expected pending proposal")
	}
	approved, err := restarted.ApproveRevision(ctx, you, c.ID, records.ApproveInput{
		BaseRevisionID: proposed.RevisionID,
	})
	if err != nil {
		t.Fatalf("ApproveRevision failed: %v", err)
	}
	if approved.ApprovalState != domain.StateApproved {
		t.Fatalf("expected approved state, got %s", approved.ApprovalState)
	}

	// Verify refreshed_from_revision_id was audited in ai_task_claimed event.
	hist, err := restarted.GetCaseHistory(ctx, you, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundRefreshed := false
	for _, ev := range hist {
		if ev.Type == "ai_task_claimed" && ev.Payload["refreshed_from_revision_id"] == "still-stale-rev" {
			foundRefreshed = true
		}
	}
	if !foundRefreshed {
		t.Fatalf("expected ai_task_claimed audit event with refreshed_from_revision_id, got %+v", hist)
	}
}

func TestPrepareRecordForAIProcessing_Boundaries(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	youAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "b@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	you := humanActor(youAcc)
	rawTok, _, err := svc.CreateAgentToken(ctx, you, records.CreateAgentTokenInput{
		Name:   "agent",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	// human_only record is hidden/forbidden.
	ho, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private tax letter",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrepareRecordForAIProcessing(ctx, agent, ho[0].ID, records.ClaimAITaskInput{}); err == nil {
		t.Fatal("expected error for human_only record")
	}

	// unreleased human_first record is hidden/forbidden.
	hf, err := svc.CaptureCases(ctx, you, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanFirst,
		CaptureNote:    "Check before AI",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrepareRecordForAIProcessing(ctx, agent, hf[0].ID, records.ClaimAITaskInput{}); err == nil {
		t.Fatal("expected error for unreleased human_first record")
	}

	// Released human_first record with no active task returns revision and next_actions.
	released, err := svc.QueueAI(ctx, you, hf[0].ID, records.RevisionActionInput{BaseRevisionID: hf[0].RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	prep, err := svc.PrepareRecordForAIProcessing(ctx, agent, released.ID, records.ClaimAITaskInput{})
	if err != nil {
		t.Fatalf("PrepareRecordForAIProcessing on released human_first failed: %v", err)
	}
	if !prep.Claimed || prep.LeaseID == "" {
		t.Fatalf("expected claimed task, got %+v", prep)
	}
	// After claiming, read-only check verifies record_id matches.
	if !strings.Contains(strings.Join(prep.NextActions, " "), released.ID) {
		t.Fatalf("expected next_actions to include record_id %s: %v", released.ID, prep.NextActions)
	}
}

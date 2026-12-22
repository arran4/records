package records_test

import (
	"context"
	"testing"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestExactLabelFilterDateSortAndBatchReprocess(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "sort@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)

	// Record A: label ["redo", "groceries"], date 2026-01-10, approved.
	tA := int64(1000)
	capA, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Alpha",
			RecordDate:    "2026-01-10",
			Currency:      "AUD",
			TotalMinor:    &tA,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Labels:        []string{"Redo", "groceries"},
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tA, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	// Record B: label ["redacted", "work"], date 2026-03-01, normal mode (must NOT match exact label "redo" or "red"!).
	capB, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Beta",
			RecordDate:    "2026-03-01",
			Currency:      "AUD",
			TotalMinor:    &tA,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Labels:        []string{"redacted", "work"},
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tA, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	// Record C: label ["redo", "work"], NO record_date (missing date sorts last!), approved later.
	capC, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Gamma",
			Currency:      "AUD",
			TotalMinor:    &tA,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Labels:        []string{"redo", "work"},
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &tA, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Approve A first, then C (leaving B unapproved).
	if _, err := svc.ApproveRevision(ctx, owner, capA[0].ID, records.ApproveInput{BaseRevisionID: capA[0].RevisionID}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := svc.ApproveRevision(ctx, owner, capC[0].ID, records.ApproveInput{
		BaseRevisionID:        capC[0].RevisionID,
		SkipAI:                true,
		OverrideDiscrepancies: true,
		Reason:                "missing date test fixture",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Exact label filtering: "red" must match 0; "redo" matches A & C (not B "redacted").
	subRes, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Labels: []string{"red"}})
	if err != nil || len(subRes.Items) != 0 {
		t.Fatalf("substring label 'red' should match 0, got err=%v len=%d", err, len(subRes.Items))
	}
	redoRes, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Labels: []string{" REDO "}})
	if err != nil || len(redoRes.Items) != 2 {
		t.Fatalf("exact label 'redo' should match 2 (A, C), got err=%v len=%d", err, len(redoRes.Items))
	}
	allRes, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Labels: []string{"redo", "work"}, LabelMatch: "all"})
	if err != nil || len(allRes.Items) != 1 || allRes.Items[0].ID != capC[0].ID {
		t.Fatalf("label_match=all should match only C, got err=%v items=%d", err, len(allRes.Items))
	}
	anyRes, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Labels: []string{"groceries", "work"}, LabelMatch: "any"})
	if err != nil || len(anyRes.Items) != 3 {
		t.Fatalf("label_match=any should match all 3, got err=%v len=%d", err, len(anyRes.Items))
	}

	// 2. Sorting by record_date (missing date C MUST be last in BOTH asc and desc!).
	rdDesc, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "record_date", SortDir: "desc"})
	if err != nil || len(rdDesc.Items) != 3 || rdDesc.Items[0].ID != capB[0].ID || rdDesc.Items[1].ID != capA[0].ID || rdDesc.Items[2].ID != capC[0].ID {
		t.Fatalf("unexpected record_date desc order: %+v err=%v", []string{rdDesc.Items[0].ID, rdDesc.Items[1].ID, rdDesc.Items[2].ID}, err)
	}
	rdAsc, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "record_date", SortDir: "asc"})
	if err != nil || len(rdAsc.Items) != 3 || rdAsc.Items[0].ID != capA[0].ID || rdAsc.Items[1].ID != capB[0].ID || rdAsc.Items[2].ID != capC[0].ID {
		t.Fatalf("unexpected record_date asc order: %+v err=%v", []string{rdAsc.Items[0].ID, rdAsc.Items[1].ID, rdAsc.Items[2].ID}, err)
	}

	// Cursor pagination under record_date asc stays deterministic.
	pg1, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "record_date", SortDir: "asc", Limit: 1})
	if err != nil || len(pg1.Items) != 1 || pg1.Items[0].ID != capA[0].ID || pg1.NextCursor == nil {
		t.Fatalf("page 1 failed: err=%v items=%d cur=%v", err, len(pg1.Items), pg1.NextCursor)
	}
	pg2, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "record_date", SortDir: "asc", Limit: 2, Cursor: *pg1.NextCursor})
	if err != nil || len(pg2.Items) != 2 || pg2.Items[0].ID != capB[0].ID || pg2.Items[1].ID != capC[0].ID {
		t.Fatalf("page 2 failed: err=%v items=%d", err, len(pg2.Items))
	}

	// 3. Sorting by approved_at (unapproved B MUST be last and have empty ApprovedAt!).
	apDesc, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "approved_at", SortDir: "desc"})
	if err != nil || len(apDesc.Items) != 3 || apDesc.Items[0].ID != capC[0].ID || apDesc.Items[1].ID != capA[0].ID || apDesc.Items[2].ID != capB[0].ID {
		t.Fatalf("unexpected approved_at desc order: err=%v", err)
	}
	if apDesc.Items[0].ApprovedAt == "" || apDesc.Items[2].ApprovedAt != "" {
		t.Fatalf("expected ApprovedAt populated on C and empty on unapproved B: C=%q B=%q", apDesc.Items[0].ApprovedAt, apDesc.Items[2].ApprovedAt)
	}

	// 4. Sorting by created_at (upload date).
	crAsc, err := svc.ListCases(ctx, owner, records.ListCasesFilter{SortBy: "created_at", SortDir: "asc"})
	if err != nil || len(crAsc.Items) != 3 || crAsc.Items[0].ID != capA[0].ID || crAsc.Items[2].ID != capC[0].ID {
		t.Fatalf("unexpected created_at asc order: err=%v", err)
	}

	// 5. Safe bounded batch reprocessing: dry_run preview first, then real run, then idempotent retry!
	dry, err := svc.BatchReprocessRecords(ctx, owner, records.BatchReprocessInput{
		Labels:       []string{"redo"},
		Instructions: "Check GST column carefully",
		DryRun:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Matches A (human_only -> excluded!) and C (normal -> would_queue!).
	if dry.MatchedCount != 2 || dry.EligibleCount != 1 || dry.ExcludedCount != 1 || dry.QueuedCount != 0 {
		t.Fatalf("unexpected dry run counts: %+v", dry)
	}
	if cAfterDry, _ := svc.GetCase(ctx, owner, capC[0].ID); cAfterDry.PendingAITask != nil {
		t.Fatalf("dry_run must not queue tasks")
	}

	realRun, err := svc.BatchReprocessRecords(ctx, owner, records.BatchReprocessInput{
		Labels:       []string{"redo"},
		Instructions: "Check GST column carefully",
	})
	if err != nil {
		t.Fatal(err)
	}
	if realRun.QueuedCount != 1 || realRun.ExcludedCount != 1 {
		t.Fatalf("unexpected real batch run counts: %+v", realRun)
	}
	cQueued, _ := svc.GetCase(ctx, owner, capC[0].ID)
	if cQueued.PendingAITask == nil || cQueued.PendingAITask.Reason != "Check GST column carefully" || cQueued.PendingAITask.Kind != "enhance" {
		t.Fatalf("expected queued enhance task with run-specific instructions, got %+v", cQueued.PendingAITask)
	}
	// Labels and approved state must stay unchanged!
	if cQueued.ApprovalState != domain.StateApprovedWithDiscrepancy || len(cQueued.Facts.Labels) != 2 {
		t.Fatalf("batch reprocess unexpectedly modified approved state or labels: state=%s labels=%v", cQueued.ApprovalState, cQueued.Facts.Labels)
	}
	// Second run deduplicates active task.
	retryRun, err := svc.BatchReprocessRecords(ctx, owner, records.BatchReprocessInput{
		Labels: []string{"redo"},
	})
	if err != nil || retryRun.AlreadyQueuedCount != 1 || retryRun.QueuedCount != 0 {
		t.Fatalf("expected deduplicated already_queued=1, got err=%v res=%+v", err, retryRun)
	}
	// Run-specific instructions must NOT be persisted into permanent global rules!
	if rules, rErr := svc.GetContext(ctx, owner, "", ""); rErr != nil || len(rules.Rules) != 0 {
		t.Fatalf("batch instructions leaked into global rules: err=%v rules=%+v", rErr, rules.Rules)
	}
}

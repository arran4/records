package records_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/search"
)

func TestLabelsAndMetadataSystemLifecycleAndSearch(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "labels@example.test",
		DisplayName: "Owner",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAcc, err := svc.CreateUser(ctx, nil, records.BootstrapInput{
		Email:       "labels-other@example.test",
		DisplayName: "Other",
		Password:    "StrongPass-1234!",
	}, false)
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
	other := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          otherAcc.ID,
		DisplayName:        otherAcc.DisplayName,
		Email:              otherAcc.Email,
		SelfContactID:      otherAcc.SelfContactID,
		AllowUncategorized: true,
	}

	// 1. User labels with reserved sys: prefix MUST be rejected by validation.
	badVal := records.ValidateAndNormalizeFacts(&domain.RecordFacts{
		DocumentKind: domain.KindReceipt,
		Labels:       []string{"fuel", "sys:approved"},
	}, domain.Scope{Kind: domain.ScopeUncategorized})
	if len(badVal.BlockingErrors) == 0 {
		t.Fatalf("expected blocking validation error for user label sys:approved")
	}

	// 2. Capture a fuel receipt with user labels (set) and key/value metadata.
	tot := int64(8250)
	capRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:         "Fuel fill",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "BP",
			RecordDate:    "2026-12-23",
			Itemisation:   "summary_only",
			Currency:      "AUD",
			TotalMinor:    &tot,
			PaymentStatus: domain.PaymentPaid,
			Labels:        []string{"car-expense", "fuel"},
			Attributes: map[string]domain.AttributeValue{
				"card.last4":       {Value: "4242", Provenance: "explicit"},
				"vehicle.odometer": {Value: "105432 km", Provenance: "explicit"},
				"fuel.litres":      {Value: "45.8", Provenance: "explicit"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := capRes[0]

	// Canonical system labels derived from lifecycle/queue state.
	if !slices.Contains(rec.SystemLabels, "sys:ai-evaluation") && !slices.Contains(rec.SystemLabels, "sys:human-review") {
		t.Fatalf("expected canonical system label on captured record, got %+v", rec.SystemLabels)
	}

	// Search compiles sys:* labels to canonical columns and rejects unknown sys:*.
	if c, err := search.ParseAndCompile("#sys:ai-evaluation"); err != nil || c.SQL != "c.in_ai_processing = 1" {
		t.Fatalf("unexpected compile for #sys:ai-evaluation: sql=%q err=%v", c.SQL, err)
	}
	if _, err := search.ParseAndCompile("#sys:does-not-exist"); err == nil {
		t.Fatalf("expected ParseError for unknown sys: label")
	}

	// Filtering respects both user labels/metadata AND private isolation.
	found, err := svc.ListCases(ctx, owner, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "#fuel AND meta(card.last4=4242)",
	})
	if err != nil || len(found.Items) != 1 || found.Items[0].ID != rec.ID {
		t.Fatalf("expected owner to find fuel receipt via label+meta filter, got err=%v count=%d", err, len(found.Items))
	}
	hidden, err := svc.ListCases(ctx, other, records.ListCasesFilter{
		View:       "all",
		FilterExpr: "#fuel",
	})
	if err != nil || len(hidden.Items) != 0 {
		t.Fatalf("other user must not see owner's private #fuel record, got err=%v count=%d", err, len(hidden.Items))
	}

	// 3. System label transitions go strictly through canonical workflow transitions.
	if _, err := svc.TransitionSystemLabel(ctx, owner, rec.ID, "sys:approved", true, rec.RevisionID); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("direct sys:approved toggle must fail validation, got %v", err)
	}
	if _, err := svc.TransitionSystemLabel(ctx, owner, rec.ID, "sys:trashed", true, rec.RevisionID); err != nil {
		t.Fatalf("sys:trashed add should dismiss record: %v", err)
	}
	trashed, err := svc.ListCases(ctx, owner, records.ListCasesFilter{View: "all", DismissedOnly: true, FilterExpr: "#sys:trashed"})
	if err != nil || len(trashed.Items) != 1 || !slices.Contains(trashed.Items[0].SystemLabels, "sys:trashed") {
		t.Fatalf("expected #sys:trashed to match dismissed record, got err=%v items=%+v", err, trashed.Items)
	}
	if _, err := svc.TransitionSystemLabel(ctx, owner, rec.ID, "sys:trashed", false, rec.RevisionID); err != nil {
		t.Fatalf("sys:trashed remove should restore record: %v", err)
	}

	// human_only record cannot be queued via sys:ai-evaluation.
	hoRes, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private medical",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TransitionSystemLabel(ctx, owner, hoRes[0].ID, "sys:ai-evaluation", true, hoRes[0].RevisionID); err == nil {
		t.Fatalf("expected queueing human_only record via sys:ai-evaluation to fail")
	}
}

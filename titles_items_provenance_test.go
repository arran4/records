package records_test

import (
	"context"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func TestTitlesNormalizedItemsAndProvenance(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "qol@example.test",
		DisplayName: "Owner",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := humanActor(ownerAcc)
	rawTok, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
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

	// Capture two distinct receipts from the same merchant with distinct titles & observed/normalized items.
	webCtx := records.WithProvenance(ctx, domain.Provenance{Channel: "web"})
	t1 := int64(2490)
	c1Res, err := svc.CaptureCases(webCtx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:              "Friday weekly groceries",
			DocumentKind:       domain.KindReceipt,
			VendorName:         "Example Warehouse",
			VendorLocationName: "Ringwood",
			RecordDate:         "2026-12-18",
			Currency:           "AUD",
			TotalMinor:         &t1,
			Itemisation:        "complete",
			PaymentStatus:      domain.PaymentPaid,
			Funding:            []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &t1, Provenance: "explicit"}},
			Lines: []domain.LineItem{{
				ID:                  "line-1",
				ObservedDescription: "KS ORG OLV OIL 2L",
				NormalizedName:      "Organic olive oil 2L",
				Quantity:            "1",
				LineTotalMinor:      &t1,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec1 := &c1Res[0]

	t2 := int64(1490)
	c2Res, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:              "Replacement kitchen light bulbs",
			DocumentKind:       domain.KindReceipt,
			VendorName:         "Example Warehouse",
			VendorLocationName: "Box Hill",
			RecordDate:         "2026-12-19",
			Currency:           "AUD",
			TotalMinor:         &t2,
			Itemisation:        "complete",
			PaymentStatus:      domain.PaymentPaid,
			Funding:            []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &t2, Provenance: "explicit"}},
			Lines: []domain.LineItem{{
				Description:    "LED B22 4pk",
				Quantity:       "1",
				LineTotalMinor: &t2,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec2 := &c2Res[0]

	// Legacy description-only line keeps working and new observed/normalized fields populate Description.
	if rec1.Facts.Lines[0].Description != "Organic olive oil 2L" {
		t.Fatalf("expected compatibility description from normalized name, got %q", rec1.Facts.Lines[0].Description)
	}
	if rec2.Facts.Lines[0].Description != "LED B22 4pk" {
		t.Fatalf("expected legacy description preserved, got %q", rec2.Facts.Lines[0].Description)
	}

	// Search by title, merchant, observed receipt text, and normalized name!
	byTitle, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Query: "light bulbs"})
	if err != nil || len(byTitle.Items) != 1 || byTitle.Items[0].ID != rec2.ID {
		t.Fatalf("title search failed: err=%v items=%d", err, len(byTitle.Items))
	}
	byObs, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Query: "KS ORG OLV OIL"})
	if err != nil || len(byObs.Items) != 1 || byObs.Items[0].ID != rec1.ID {
		t.Fatalf("observed_description search failed: err=%v items=%d", err, len(byObs.Items))
	}
	byNorm, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Query: "olive oil"})
	if err != nil || len(byNorm.Items) != 1 || byNorm.Items[0].ID != rec1.ID {
		t.Fatalf("normalized_name search failed: err=%v items=%d", err, len(byNorm.Items))
	}
	byMerchant, err := svc.ListCases(ctx, owner, records.ListCasesFilter{Query: "Example Warehouse"})
	if err != nil || len(byMerchant.Items) != 2 {
		t.Fatalf("merchant search failed: err=%v items=%d", err, len(byMerchant.Items))
	}

	// Verify server-observed capture provenance on rec1 (web) vs legacy unknown on rec2.
	if rec1.CaptureProvenance == nil || rec1.CaptureProvenance.Channel != "web" {
		t.Fatalf("expected web capture provenance, got %+v", rec1.CaptureProvenance)
	}
	if rec2.CaptureProvenance == nil || rec2.CaptureProvenance.Channel != "unknown" {
		t.Fatalf("expected unknown provenance fallback for legacy/no-context capture, got %+v", rec2.CaptureProvenance)
	}

	// AI redo omitting title, observed_description, and normalized_name MUST preserve human values,
	// and record server-observed processing provenance + clearly marked self-reported model!
	mcpCtx := records.WithProvenance(ctx, domain.Provenance{Channel: "mcp_http", ClientName: "test-mcp-client"})
	proposed, err := svc.SubmitProposal(mcpCtx, agent, rec1.ID, records.SubmitProposalInput{
		BaseRevisionID: rec1.RevisionID,
		Model:          "declared-model-v9",
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Example Warehouse",
			RecordDate:    "2026-12-18",
			Currency:      "AUD",
			TotalMinor:    &t1,
			Itemisation:   "complete",
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: ownerAcc.ID}, AmountMinor: &t1, Provenance: "explicit"}},
			Lines: []domain.LineItem{{
				ID:             "line-1",
				Description:    "Organic olive oil 2L",
				Quantity:       "1",
				LineTotalMinor: &t1,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if proposed.Facts.Title != "Friday weekly groceries" {
		t.Fatalf("AI redo wiped human title: got %q", proposed.Facts.Title)
	}
	if proposed.Facts.Lines[0].ObservedDescription != "KS ORG OLV OIL 2L" || proposed.Facts.Lines[0].NormalizedName != "Organic olive oil 2L" {
		t.Fatalf("AI redo wiped observed/normalized line names: %+v", proposed.Facts.Lines[0])
	}
	if proposed.LastProcessingProvenance == nil || proposed.LastProcessingProvenance.Channel != "mcp_http" || proposed.LastProcessingProvenance.ClientName != "test-mcp-client" || proposed.LastProcessingProvenance.SelfReportedModel != "declared-model-v9" {
		t.Fatalf("unexpected processing provenance: %+v", proposed.LastProcessingProvenance)
	}
	if proposed.CaptureProvenance == nil || proposed.CaptureProvenance.Channel != "web" {
		t.Fatalf("processing provenance overwrote capture provenance: %+v", proposed.CaptureProvenance)
	}
}

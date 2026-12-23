package records_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/web"
)

func TestPreserveSSRFactsAndCurrencyIsolation(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "preserve@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	gName := "Dinner Group"
	grp, err := svc.CreateGroup(ctx, ownerActor, records.CreateGroupInput{Name: &gName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}

	burger, pizza, delivery, total := int64(1200), int64(1400), int64(400), int64(3000)
	tax, disc := int64(273), int64(100)
	unitPrice := int64(1200)
	ownerRef := domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}
	bobRef := domain.PartyRef{Kind: domain.PartyContact, ID: "tmp_bob"}

	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Facts: &domain.RecordFacts{
			Title:         "Takeaway dinner",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Burger Palace",
			RecordDate:    "2026-04-20",
			Currency:      "AUD",
			TotalMinor:    &total,
			TaxMinor:      &tax,
			DiscountMinor: &disc,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Attributes: map[string]domain.AttributeValue{
				"service.address": {Value: "10 Test St", Provenance: "explicit"},
				"utility.nmi":     {Value: "NMI123456", Provenance: "explicit"},
			},
			ProposedContacts: []domain.ProposedContact{
				{TempID: "tmp_bob", DisplayName: "Bob"},
			},
			Funding: []domain.Contribution{
				{Payer: ownerRef, AmountMinor: &total, Provenance: "explicit"},
			},
			Lines: []domain.LineItem{
				{
					ID:                  "ln-burger",
					Description:         "Burger",
					ObservedDescription: "CHK BURGER",
					SKU:                 "SKU-B1",
					Unit:                "ea",
					UnitPriceMinor:      &unitPrice,
					TaxMinor:            &tax,
					DiscountMinor:       &disc,
					Quantity:            "1",
					LineTotalMinor:      &burger,
					Attributes:          map[string]any{"dietary": "gf"},
					Allocations: []domain.Allocation{
						{Participant: ownerRef, Method: "shares", Value: "1"},
					},
				},
				{
					ID:             "ln-pizza",
					Description:    "Pizza",
					Quantity:       "1",
					LineTotalMinor: &pizza,
					Allocations: []domain.Allocation{
						{Participant: bobRef, Method: "shares", Value: "1"},
					},
				},
				{
					ID:             "ln-delivery",
					Description:    "Delivery",
					Quantity:       "1",
					LineTotalMinor: &delivery,
					Allocations: []domain.Allocation{
						{Participant: ownerRef, Method: "percent", Value: "50"},
						{Participant: bobRef, Method: "percent", Value: "50"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := caps[0]

	// Render SSR detail and verify per-item split summary is shown truthfully.
	rawSess, sess, _, err := svc.Login(ctx, "preserve@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	webHandler := web.NewAppHandler(svc, web.Config{})
	getReq := httptest.NewRequest(http.MethodGet, "/records/"+url.PathEscape(rec.ID), nil)
	getReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	getRW := httptest.NewRecorder()
	webHandler.ServeHTTP(getRW, getReq)
	if getRW.Code != http.StatusOK || !strings.Contains(getRW.Body.String(), "Per-item split:") {
		t.Fatalf("expected Per-item split summary on SSR detail, got %d", getRW.Code)
	}

	// Submit SSR draft edit updating ONLY title and labels (not submitting SKU/unit/tax/allocations).
	form := url.Values{
		"csrf_token":       {sess.CSRFToken},
		"base_revision_id": {rec.RevisionID},
		"submit_action":    {"save"},
		"title":            {"Burger and pizza takeaway"},
		"document_kind":    {"receipt"},
		"vendor_name":      {"Burger Palace"},
		"record_date":      {"2026-04-20"},
		"currency":         {"AUD"},
		"total":            {"30.00"},
		"payment_status":   {"paid"},
		"labels":           {"dinner, friday"},
		"split_enabled":    {"true"},
		"payer_party":      {"member:" + owner.ID},
		"payer_amount":     {"30.00"},
		"payer_prov":       {"explicit"},
		"line_id":          {"ln-burger", "ln-pizza", "ln-delivery"},
		"line_kind":        {"", "", ""},
		"line_desc":        {"Burger", "Pizza", "Delivery"},
		"line_normalized":  {"", "", ""},
		"line_observed":    {"CHK BURGER", "", ""},
		"line_qty":         {"1", "1", "1"},
		"line_total":       {"12.00", "14.00", "4.00"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "/records/"+url.PathEscape(rec.ID)+"/draft", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	postRW := httptest.NewRecorder()
	webHandler.ServeHTTP(postRW, postReq)
	if postRW.Code != http.StatusSeeOther && postRW.Code != http.StatusOK {
		t.Fatalf("SSR draft save failed: %d %s", postRW.Code, postRW.Body.String())
	}

	after, err := svc.GetCase(ctx, ownerActor, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Facts.Title != "Burger and pizza takeaway" {
		t.Fatalf("title not updated: %q", after.Facts.Title)
	}
	if after.Facts.Attributes["utility.nmi"].Value != "NMI123456" {
		t.Fatalf("record attribute utility.nmi lost: %+v", after.Facts.Attributes)
	}
	if after.Facts.TaxMinor == nil || *after.Facts.TaxMinor != tax || after.Facts.DiscountMinor == nil || *after.Facts.DiscountMinor != disc {
		t.Fatalf("tax/discount lost: tax=%v disc=%v", after.Facts.TaxMinor, after.Facts.DiscountMinor)
	}
	bLine := after.Facts.Lines[0]
	if bLine.SKU != "SKU-B1" || bLine.Unit != "ea" || bLine.UnitPriceMinor == nil || *bLine.UnitPriceMinor != unitPrice {
		t.Fatalf("line metadata lost: %+v", bLine)
	}
	if bLine.Attributes["dietary"] != "gf" {
		t.Fatalf("line attribute lost: %+v", bLine.Attributes)
	}
	if len(bLine.Allocations) != 1 || bLine.Allocations[0].Participant.ID != owner.ID {
		t.Fatalf("burger per-line allocation lost: %+v", bLine.Allocations)
	}
	if len(after.Facts.Lines[2].Allocations) != 2 {
		t.Fatalf("delivery 50/50 per-line allocation lost: %+v", after.Facts.Lines[2].Allocations)
	}

	// Approve via service and add a USD record in the same group; verify strict currency isolation.
	if _, err := svc.ApproveRevision(ctx, ownerActor, after.ID, records.ApproveInput{BaseRevisionID: after.RevisionID, SkipAI: true}); err != nil {
		t.Fatalf("approve AUD receipt: %v", err)
	}
	usdTotal := int64(2000)
	usdCaps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: grp.ID},
		Facts: &domain.RecordFacts{
			Title:         "USD Subscription",
			DocumentKind:  domain.KindInvoice,
			VendorName:    "CloudCo",
			RecordDate:    "2026-04-21",
			Currency:      "USD",
			TotalMinor:    &usdTotal,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: ownerRef, AmountMinor: &usdTotal, Provenance: "explicit"}},
			Allocations:   []domain.Allocation{{Participant: ownerRef, Method: "shares", Value: "1"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, ownerActor, usdCaps[0].ID, records.ApproveInput{BaseRevisionID: usdCaps[0].RevisionID, SkipAI: true}); err != nil {
		t.Fatalf("approve USD invoice: %v", err)
	}
	ledger, err := svc.GetGroupLedger(ctx, ownerActor, grp.ID)
	if err != nil {
		t.Fatal(err)
	}
	seenCur := map[string]bool{}
	for _, b := range ledger.Balances {
		seenCur[b.Currency] = true
	}
	if !seenCur["AUD"] || !seenCur["USD"] {
		t.Fatalf("expected separate AUD and USD balance buckets, got %+v", ledger.Balances)
	}
}

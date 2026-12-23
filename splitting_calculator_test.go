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

func TestSplittingCalculatorFeePoliciesAndInlineContact(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)

	owner, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "split@example.test",
		DisplayName: "Owner",
		Password:    "secret1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := humanActor(owner)
	bob, err := svc.CreateContact(ctx, ownerActor, records.CreateContactInput{DisplayName: "Bob"})
	if err != nil {
		t.Fatal(err)
	}

	ownerRef := domain.PartyRef{Kind: domain.PartyMember, ID: owner.ID}
	bobRef := domain.PartyRef{Kind: domain.PartyContact, ID: bob.ID}
	ownerKey := "member:" + owner.ID
	bobKey := "contact:" + bob.ID

	burger, pizza, delivery, total := int64(1200), int64(1400), int64(400), int64(3000)

	makeFacts := func(policy string) domain.RecordFacts {
		return domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Takeaway",
			RecordDate:    "2026-04-22",
			Currency:      "AUD",
			TotalMinor:    &total,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			FeePolicy:     policy,
			Funding:       []domain.Contribution{{Payer: ownerRef, AmountMinor: &total, Provenance: "explicit"}},
			Lines: []domain.LineItem{
				{ID: "b", Kind: "item", Description: "Burger", Quantity: "1", LineTotalMinor: &burger, Allocations: []domain.Allocation{{Participant: ownerRef, Method: "shares", Value: "1"}}},
				{ID: "p", Kind: "item", Description: "Pizza", Quantity: "1", LineTotalMinor: &pizza, Allocations: []domain.Allocation{{Participant: bobRef, Method: "shares", Value: "1"}}},
				{ID: "d", Kind: "delivery", Description: "Delivery fee", Quantity: "1", LineTotalMinor: &delivery},
			},
		}
	}

	tests := []struct {
		policy    string
		wantOwner int64
		wantBob   int64
	}{
		{"payer_pays_all", 1600, 1400},
		{"equal", 1400, 1600},
		{"proportional_value", 1385, 1615}, // 400 * 12/26 = 184.615 -> 185, 400 * 14/26 = 215.384 -> 215
		{"proportional_quantity", 1400, 1600},
	}
	for _, tc := range tests {
		out := records.CalculateAllocationPreview(records.AllocationPreviewInput{
			Facts: makeFacts(tc.policy),
			Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		})
		if out.AllocationByParty[ownerKey] != tc.wantOwner || out.AllocationByParty[bobKey] != tc.wantBob {
			t.Fatalf("policy %s: got owner=%d bob=%d, want owner=%d bob=%d (errors=%v)",
				tc.policy, out.AllocationByParty[ownerKey], out.AllocationByParty[bobKey], tc.wantOwner, tc.wantBob, out.Validation.BlockingErrors)
		}
		if out.NetByParty[bobKey] != -tc.wantBob {
			t.Fatalf("policy %s: bob net=%d, want %d", tc.policy, out.NetByParty[bobKey], -tc.wantBob)
		}
	}

	// Capture private split receipt with proportional_value fee policy and approve it.
	caps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: func() *domain.RecordFacts { f := makeFacts("proportional_value"); return &f }(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, ownerActor, caps[0].ID, records.ApproveInput{BaseRevisionID: caps[0].RevisionID, SkipAI: true}); err != nil {
		t.Fatal(err)
	}

	// AccountBalances includes authorized private obligations in AUD.
	bal, err := svc.GetAccountBalances(ctx, ownerActor)
	if err != nil {
		t.Fatal(err)
	}
	var gotBobNet int64
	foundBob := false
	for _, pb := range bal.PrivateBalances {
		if pb.Currency == "AUD" && pb.Party.ID == bob.ID {
			gotBobNet = pb.NetMinor
			foundBob = true
		}
	}
	if !foundBob || gotBobNet != -1615 {
		t.Fatalf("expected private AUD balance bob=-1615, got found=%v net=%d balances=%+v", foundBob, gotBobNet, bal.PrivateBalances)
	}

	// SSR inline contact creation adds a brand-new contact directly into the draft without leaving the record.
	rawSess, sess, _, err := svc.Login(ctx, "split@example.test", "secret1234")
	if err != nil {
		t.Fatal(err)
	}
	webHandler := web.NewAppHandler(svc, web.Config{})
	form := url.Values{
		"csrf_token":           {sess.CSRFToken},
		"base_revision_id":     {caps[0].RevisionID},
		"submit_action":        {"create_inline_contact"},
		"inline_contact_name":  {"Charlie Inline"},
		"inline_contact_email": {"charlie@example.test"},
		"document_kind":        {"receipt"},
		"currency":             {"AUD"},
		"split_mode":           {"overall"},
	}
	req := httptest.NewRequest(http.MethodPost, "/records/"+url.PathEscape(caps[0].ID)+"/draft", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	rw := httptest.NewRecorder()
	webHandler.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "Charlie Inline") {
		t.Fatalf("SSR inline contact creation failed: %d", rw.Code)
	}

	// --- Remaining #99/#100 acceptance tests ---
	// A. Two fees with independent per-line policies: delivery=$4 (equal: 200/200) + service=$2 (proportional_value on 12:14 -> 92/108).
	svcFee, twoFeeTotal := int64(200), int64(3200)
	twoFeeOut := records.CalculateAllocationPreview(records.AllocationPreviewInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Takeaway",
			RecordDate:    "2026-04-23",
			Currency:      "AUD",
			TotalMinor:    &twoFeeTotal,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: ownerRef, AmountMinor: &twoFeeTotal, Provenance: "explicit"}},
			Lines: []domain.LineItem{
				{ID: "b", Kind: "item", Description: "Burger", Quantity: "1", LineTotalMinor: &burger, Allocations: []domain.Allocation{{Participant: ownerRef, Method: "shares", Value: "1"}}},
				{ID: "p", Kind: "item", Description: "Pizza", Quantity: "1", LineTotalMinor: &pizza, Allocations: []domain.Allocation{{Participant: bobRef, Method: "shares", Value: "1"}}},
				{ID: "d", Kind: "delivery", Description: "Delivery", Quantity: "1", LineTotalMinor: &delivery, FeePolicy: "equal"},
				{ID: "s", Kind: "fee", Description: "Service fee", Quantity: "1", LineTotalMinor: &svcFee, FeePolicy: "proportional_value"},
			},
		},
	})
	if twoFeeOut.AllocationByParty[ownerKey] != 1492 || twoFeeOut.AllocationByParty[bobKey] != 1708 {
		t.Fatalf("two-fee independent policies mismatch: owner=%d bob=%d (want 1492/1708) errs=%v",
			twoFeeOut.AllocationByParty[ownerKey], twoFeeOut.AllocationByParty[bobKey], twoFeeOut.Validation.BlockingErrors)
	}

	// B. Fractional quantity allocation (1.5 vs 0.5 of $20 = $15 / $5).
	qtyTot := int64(2000)
	qtyOut := records.CalculateAllocationPreview(records.AllocationPreviewInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Currency:      "AUD",
			TotalMinor:    &qtyTot,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Allocations: []domain.Allocation{
				{Participant: ownerRef, Method: "quantity", Value: "1.5"},
				{Participant: bobRef, Method: "quantity", Value: "0.5"},
			},
		},
	})
	if qtyOut.AllocationByParty[ownerKey] != 1500 || qtyOut.AllocationByParty[bobKey] != 500 {
		t.Fatalf("fractional quantity allocation mismatch: owner=%d bob=%d (want 1500/500) errs=%v",
			qtyOut.AllocationByParty[ownerKey], qtyOut.AllocationByParty[bobKey], qtyOut.Validation.BlockingErrors)
	}

	// C. Inherited default participants + per-line override (default Owner+Bob equal; Burger overridden to Owner only; Pizza inherits Owner+Bob).
	inhTot := int64(2600)
	inhOut := records.CalculateAllocationPreview(records.AllocationPreviewInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			Currency:      "AUD",
			TotalMinor:    &inhTot,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			Allocations: []domain.Allocation{
				{Participant: ownerRef, Method: "shares", Value: "1"},
				{Participant: bobRef, Method: "shares", Value: "1"},
			},
			Lines: []domain.LineItem{
				{ID: "b", Kind: "item", Description: "Burger", Quantity: "1", LineTotalMinor: &burger, Allocations: []domain.Allocation{{Participant: ownerRef, Method: "shares", Value: "1"}}},
				{ID: "p", Kind: "item", Description: "Pizza", Quantity: "1", LineTotalMinor: &pizza},
			},
		},
	})
	if inhOut.AllocationByParty[ownerKey] != 1900 || inhOut.AllocationByParty[bobKey] != 700 {
		t.Fatalf("inherited default + override mismatch: owner=%d bob=%d (want 1900/700) errs=%v",
			inhOut.AllocationByParty[ownerKey], inhOut.AllocationByParty[bobKey], inhOut.Validation.BlockingErrors)
	}

	// D. SSR multi-select add_split_parties from No split auto-seeds payer + selected contact, and allocations survive mode switch.
	unsplitTotal := int64(2000)
	unsplitCaps, err := svc.CaptureCases(ctx, ownerActor, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Cafe",
			RecordDate:    "2026-04-24",
			Currency:      "AUD",
			TotalMinor:    &unsplitTotal,
			PaymentStatus: domain.PaymentPaid,
			Funding:       []domain.Contribution{{Payer: ownerRef, AmountMinor: &unsplitTotal, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msForm := url.Values{
		"csrf_token":        {sess.CSRFToken},
		"base_revision_id":  {unsplitCaps[0].RevisionID},
		"submit_action":     {"add_split_parties"},
		"split_mode":        {"none"},
		"document_kind":     {"receipt"},
		"currency":          {"AUD"},
		"total":             {"20.00"},
		"payment_status":    {"paid"},
		"payer_party":       {ownerKey},
		"payer_amount":      {"20.00"},
		"payer_prov":        {"explicit"},
		"add_split_parties": {bobKey},
	}
	msReq := httptest.NewRequest(http.MethodPost, "/records/"+url.PathEscape(unsplitCaps[0].ID)+"/draft", strings.NewReader(msForm.Encode()))
	msReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	msReq.AddCookie(&http.Cookie{Name: "records_session", Value: rawSess})
	msRW := httptest.NewRecorder()
	webHandler.ServeHTTP(msRW, msReq)
	if msRW.Code != http.StatusOK || !strings.Contains(msRW.Body.String(), "Owner (You)") || !strings.Contains(msRW.Body.String(), "Bob") {
		t.Fatalf("expected auto-seeded payer + Bob on multi-select enable, got %d", msRW.Code)
	}
}

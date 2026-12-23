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
}

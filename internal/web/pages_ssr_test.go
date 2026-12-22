package web_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func getCSRF(t *testing.T, hc *http.Client, pageURL string) (string, string) {
	t.Helper()
	resp, err := hc.Get(pageURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", pageURL, resp.StatusCode)
	}
	body := string(raw)
	return html.UnescapeString(extractHidden(t, body, "csrf_token")), body
}

func TestSSRRemainingPagesAndSecurity(t *testing.T) {
	ctx := context.Background()
	svc, ts := newSSRTestServer(t)

	aliceAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		DisplayName: "Alice",
		Email:       "alice@example.test",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	alice := &domain.Actor{AccountID: aliceAcc.ID, DisplayName: "Alice", Email: "alice@example.test", Kind: domain.ActorHuman, IsAdmin: true}

	jarA, _ := cookiejar.New(nil)
	hcA := noRedirectHTTPClient(jarA)
	loginSSR(t, hcA, ts.URL, "alice@example.test", "password123")

	// 1. Contacts create & render.
	csrf, _ := getCSRF(t, hcA, ts.URL+"/contacts")
	if resp, err := hcA.PostForm(ts.URL+"/contacts", url.Values{
		"csrf_token":   {csrf},
		"display_name": {"Jamie"},
		"email":        {"jamie@example.test"},
	}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /contacts failed: err=%v status=%v", err, resp.StatusCode)
	}
	_, contactsHTML := getCSRF(t, hcA, ts.URL+"/contacts")
	if !strings.Contains(contactsHTML, "Jamie") {
		t.Fatalf("expected Jamie in /contacts")
	}

	// 2. Merchants create & branch location.
	mResp, err := hcA.PostForm(ts.URL+"/merchants", url.Values{
		"csrf_token":     {csrf},
		"canonical_name": {"Woolworths"},
		"aliases":        {"Woolies"},
	})
	if err != nil || mResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /merchants failed: %v", err)
	}
	mLoc := mResp.Header.Get("Location")
	vid := strings.Split(strings.TrimPrefix(mLoc, "/merchants/"), "?")[0]
	if resp, err := hcA.PostForm(ts.URL+"/merchants/"+vid+"/locations", url.Values{
		"csrf_token":   {csrf},
		"display_name": {"Croydon"},
		"locality":     {"Melbourne"},
	}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST location failed: %v", err)
	}
	_, mHTML := getCSRF(t, hcA, ts.URL+"/merchants/"+vid)
	if !strings.Contains(mHTML, "Woolworths") || !strings.Contains(mHTML, "Croydon") {
		t.Fatalf("expected Woolworths/Croydon in merchant detail")
	}

	// 3. Rules & notes.
	if resp, err := hcA.PostForm(ts.URL+"/rules/notes", url.Values{"csrf_token": {csrf}, "title": {"Tip"}, "body": {"Keep receipts"}}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST note failed: %v", err)
	}
	if resp, err := hcA.PostForm(ts.URL+"/rules/standing", url.Values{"csrf_token": {csrf}, "title": {"No auto-split"}, "body": {"Ask first"}}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST rule failed: %v", err)
	}
	_, rulesHTML := getCSRF(t, hcA, ts.URL+"/rules")
	if !strings.Contains(rulesHTML, "Keep receipts") || !strings.Contains(rulesHTML, "No auto-split") {
		t.Fatalf("expected saved note & rule in /rules")
	}

	// 4. Settings: create user (Bob) and group.
	if resp, err := hcA.PostForm(ts.URL+"/settings/users", url.Values{
		"csrf_token":   {csrf},
		"display_name": {"Bob"},
		"email":        {"bob@example.test"},
		"password":     {"password123"},
	}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /settings/users failed: %v", err)
	}
	gResp, err := hcA.PostForm(ts.URL+"/settings/groups", url.Values{
		"csrf_token":       {csrf},
		"name":             {"Household"},
		"default_currency": {"AUD"},
	})
	if err != nil || gResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /settings/groups failed: %v", err)
	}
	gid := strings.Split(strings.TrimPrefix(gResp.Header.Get("Location"), "/groups/"), "?")[0]

	// Add Jamie contact to Household group.
	contacts, _ := svc.ListContacts(ctx, alice)
	var jamieID string
	for _, ct := range contacts {
		if ct.DisplayName == "Jamie" {
			jamieID = ct.ID
		}
	}
	if resp, err := hcA.PostForm(ts.URL+"/groups/"+gid+"/members", url.Values{"csrf_token": {csrf}, "contact_id": {jamieID}}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST group member failed: %v", err)
	}
	_, grpHTML := getCSRF(t, hcA, ts.URL+"/groups/"+gid)
	if !strings.Contains(grpHTML, "Household") || !strings.Contains(grpHTML, "Jamie") {
		t.Fatalf("expected Household and Jamie in /groups/{id}")
	}

	// Bob is NOT a member of Household -> 403/404.
	jarB, _ := cookiejar.New(nil)
	hcB := noRedirectHTTPClient(jarB)
	loginSSR(t, hcB, ts.URL, "bob@example.test", "password123")
	bGrpResp, err := hcB.Get(ts.URL + "/groups/" + gid)
	if err != nil {
		t.Fatal(err)
	}
	_ = bGrpResp.Body.Close()
	if bGrpResp.StatusCode != http.StatusForbidden && bGrpResp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-member GET /groups/{id} = %d, want 403/404", bGrpResp.StatusCode)
	}

	// 5. Ledger + exact minor-unit repayment.
	total := int64(4000)
	splitRes, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: gid},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Fresh Mart",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &total,
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
			SplitEnabled:  true,
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: aliceAcc.ID}, AmountMinor: &total, Provenance: "explicit"}},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: aliceAcc.ID}, Method: "shares", Value: "1"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: jamieID}, Method: "shares", Value: "1"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, alice, splitRes[0].ID, records.ApproveInput{BaseRevisionID: splitRes[0].RevisionID, SkipAI: true}); err != nil {
		t.Fatal(err)
	}
	repResp, err := hcA.PostForm(ts.URL+"/groups/"+gid+"/repayments", url.Values{
		"csrf_token": {csrf},
		"from":       {"contact:" + jamieID},
		"to":         {"member:" + aliceAcc.ID},
		"currency":   {"AUD"},
		"amount":     {"20.00"},
		"note":       {"Settled in cash"},
	})
	if err != nil || repResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST repayment failed: %v", err)
	}
	_, ledHTML := getCSRF(t, hcA, ts.URL+"/groups/"+gid+"/ledger")
	if !strings.Contains(ledHTML, "Settled in cash") || !strings.Contains(ledHTML, "AUD 20.00") {
		t.Fatalf("expected repayment in /groups/{id}/ledger")
	}

	// 6. Inventory manual asset creation.
	if resp, err := hcA.PostForm(ts.URL+"/inventory", url.Values{
		"csrf_token": {csrf},
		"name":       {"Coffee Grinder"},
		"scope":      {"uncategorized:"},
		"owner":      {"member:" + aliceAcc.ID},
		"model":      {"Niche Zero"},
	}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /inventory failed: %v", err)
	}
	_, invHTML := getCSRF(t, hcA, ts.URL+"/inventory?q=Grinder")
	if !strings.Contains(invHTML, "Coffee Grinder") || !strings.Contains(invHTML, "Niche Zero") {
		t.Fatalf("expected Coffee Grinder in /inventory")
	}

	// 7. Connections: simplified data-access option, one-time token secret in private no-store response, revoke, OAuth client.
	_, connHTML := getCSRF(t, hcA, ts.URL+"/connections")
	if !strings.Contains(connHTML, "Access all my groups, contacts and merchants") {
		t.Fatalf("expected simplified data-access option in /connections")
	}
	tokResp, err := hcA.PostForm(ts.URL+"/connections/tokens", url.Values{
		"csrf_token":         {csrf},
		"name":               {"SSR Agent"},
		"permission_stories": {"process_inbox"},
		"data_access":        {"all"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tokRaw, _ := io.ReadAll(tokResp.Body)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tokResp.Header.Get("Cache-Control") != "private, no-store" || !strings.Contains(string(tokRaw), "rec_tok_") {
		t.Fatalf("token create failed: status=%d cc=%q", tokResp.StatusCode, tokResp.Header.Get("Cache-Control"))
	}
	toks, _ := svc.ListAgentTokens(ctx, alice)
	if len(toks) != 1 || toks[0].GroupAccessMode != domain.GroupAccessAll || !toks[0].AllowUncategorized {
		t.Fatalf("unexpected token boundary: %+v", toks)
	}
	if resp, err := hcA.PostForm(ts.URL+"/connections/tokens/"+toks[0].ID+"/revoke", url.Values{"csrf_token": {csrf}}); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("token revoke failed: %v", err)
	}

	// 8. Fragment parity + CSRF rejection.
	fReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/inventory", nil)
	fReq.Header.Set("X-Records-Fragment", "main")
	fResp, err := hcA.Do(fReq)
	if err != nil {
		t.Fatal(err)
	}
	fRaw, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if fResp.StatusCode != http.StatusOK || fResp.Header.Get("X-Records-Fragment") != "main" || strings.Contains(strings.ToLower(string(fRaw)), "<!doctype html>") || !strings.Contains(string(fRaw), "Coffee Grinder") {
		t.Fatalf("fragment /inventory failed: status=%d hdr=%q", fResp.StatusCode, fResp.Header.Get("X-Records-Fragment"))
	}
	badCSRF, _ := hcA.PostForm(ts.URL+"/contacts", url.Values{"csrf_token": {"bad"}, "display_name": {"No"}})
	_ = badCSRF.Body.Close()
	if badCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on bad CSRF, got %d", badCSRF.StatusCode)
	}
}

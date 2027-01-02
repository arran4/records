package web_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func loginSSR(t *testing.T, hc *http.Client, base, email, password string) {
	t.Helper()
	resp, err := hc.Get(base + "/login")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	csrf := html.UnescapeString(extractHidden(t, string(raw), "csrf_token"))
	pResp, err := hc.PostForm(base+"/login", url.Values{
		"csrf_token": {csrf},
		"email":      {email},
		"password":   {password},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login failed: %d", pResp.StatusCode)
	}
}

func TestSSRRecordsCaptureReviewSplitsAndAttachments(t *testing.T) {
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
	bobAcc, err := svc.CreateUser(ctx, alice, records.BootstrapInput{
		DisplayName: "Bob",
		Email:       "bob@example.test",
		Password:    "password123",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	gName := "Dinner Crew"
	grp, err := svc.CreateGroup(ctx, alice, records.CreateGroupInput{
		Name:    &gName,
		Members: []records.GroupMemberInput{{PartyKind: domain.PartyMember, PartyID: bobAcc.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}

	jarA, _ := cookiejar.New(nil)
	hcA := noRedirectHTTPClient(jarA)
	loginSSR(t, hcA, ts.URL, "alice@example.test", "password123")

	// 1. GET /records/new -> multipart POST /records/new with exact bytes.
	newResp, err := hcA.Get(ts.URL + "/records/new")
	if err != nil {
		t.Fatal(err)
	}
	newRaw, _ := io.ReadAll(newResp.Body)
	_ = newResp.Body.Close()
	csrf := html.UnescapeString(extractHidden(t, string(newRaw), "csrf_token"))

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-receipt-evidence-bytes-12345")
	pngSum := sha256.Sum256(pngBytes)
	pngSHA := hex.EncodeToString(pngSum[:])

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", csrf)
	_ = mw.WriteField("scope", "uncategorized:")
	_ = mw.WriteField("processing_mode", "normal")
	_ = mw.WriteField("capture_note", "Private Bistro")
	fw, _ := mw.CreateFormFile("files", "receipt.png")
	_, _ = fw.Write(pngBytes)
	_ = mw.Close()

	capReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/records/new", &buf)
	capReq.Header.Set("Content-Type", mw.FormDataContentType())
	capResp, err := hcA.Do(capReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = capResp.Body.Close()
	loc := capResp.Header.Get("Location")
	if capResp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/records/") {
		t.Fatalf("POST /records/new = %d loc=%q", capResp.StatusCode, loc)
	}
	rid := strings.Split(strings.TrimPrefix(loc, "/records/"), "?")[0]

	c, err := svc.GetCase(ctx, alice, rid)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Attachments) != 1 || c.Attachments[0].SHA256 != pngSHA {
		t.Fatalf("expected verbatim SHA-256 %s, got %+v", pngSHA, c.Attachments)
	}

	// 2. Legacy deep link redirects cleanly to /records/{id}?attach=1.
	dlResp, err := hcA.Get(ts.URL + "/?case=" + rid + "&action=attach")
	if err != nil {
		t.Fatal(err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusSeeOther || dlResp.Header.Get("Location") != "/records/"+rid+"?attach=1" {
		t.Fatalf("legacy deep link = %d loc=%q", dlResp.StatusCode, dlResp.Header.Get("Location"))
	}

	// 3. Attach second file without duplicating record.
	var attBuf bytes.Buffer
	amw := multipart.NewWriter(&attBuf)
	_ = amw.WriteField("csrf_token", csrf)
	_ = amw.WriteField("base_revision_id", c.RevisionID)
	afw, _ := amw.CreateFormFile("file", "page2.txt")
	_, _ = afw.Write([]byte("second page text"))
	_ = amw.Close()
	attReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/records/"+rid+"/attachments", &attBuf)
	attReq.Header.Set("Content-Type", amw.FormDataContentType())
	attResp, err := hcA.Do(attReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = attResp.Body.Close()
	if attResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST attachments = %d", attResp.StatusCode)
	}
	c, _ = svc.GetCase(ctx, alice, rid)
	if len(c.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %d", len(c.Attachments))
	}

	// 4. Native no-JS POST /records/{id}/draft: group shorthand expands members on private record WITHOUT moving scope.
	gsResp, err := hcA.PostForm(ts.URL+"/records/"+rid+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {c.RevisionID},
		"document_kind":    {"receipt"},
		"itemisation":      {"summary_only"},
		"vendor_name":      {"Private Bistro"},
		"record_date":      {"2026-12-22"},
		"currency":         {"AUD"},
		"total":            {"60.00"},
		"payment_status":   {"paid"},
		"add_split_group":  {grp.ID},
		"submit_action":    {"add_split_group"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gsRaw, _ := io.ReadAll(gsResp.Body)
	_ = gsResp.Body.Close()
	if gsResp.StatusCode != http.StatusOK || !strings.Contains(string(gsRaw), "Bob") || !strings.Contains(string(gsRaw), "without changing filing scope") {
		t.Fatalf("expected group shorthand expansion on private record, status=%d", gsResp.StatusCode)
	}

	// Save draft with funding + expanded split participants, exact minor units.
	saveResp, err := hcA.PostForm(ts.URL+"/records/"+rid+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {c.RevisionID},
		"document_kind":    {"receipt"},
		"itemisation":      {"summary_only"},
		"vendor_name":      {"Private Bistro"},
		"record_date":      {"2026-12-22"},
		"currency":         {"AUD"},
		"total":            {"60.00"},
		"payment_status":   {"paid"},
		"payer_party":      {"member:" + aliceAcc.ID},
		"payer_amount":     {"60.00"},
		"payer_prov":       {"explicit"},
		"split_enabled":    {"true"},
		"alloc_party":      {"member:" + aliceAcc.ID, "member:" + bobAcc.ID},
		"alloc_method":     {"shares", "shares"},
		"alloc_value":      {"1", "1"},
		"submit_action":    {"save"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = saveResp.Body.Close()
	if saveResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save draft = %d", saveResp.StatusCode)
	}

	c, _ = svc.GetCase(ctx, alice, rid)
	if c.Scope.Kind != domain.ScopeUncategorized || !c.Facts.SplitEnabled || len(c.Facts.Allocations) != 2 || *c.Facts.TotalMinor != 6000 {
		t.Fatalf("unexpected persisted private split: scope=%s split=%v allocs=%+v total=%v", c.Scope.Kind, c.Facts.SplitEnabled, c.Facts.Allocations, c.Facts.TotalMinor)
	}

	// Bob must still be denied access to Alice's private split record.
	jarB, _ := cookiejar.New(nil)
	hcB := noRedirectHTTPClient(jarB)
	loginSSR(t, hcB, ts.URL, "bob@example.test", "password123")
	bobResp, err := hcB.Get(ts.URL + "/records/" + rid)
	if err != nil {
		t.Fatal(err)
	}
	_ = bobResp.Body.Close()
	if bobResp.StatusCode != http.StatusForbidden && bobResp.StatusCode != http.StatusNotFound {
		t.Fatalf("Bob access to private split record = %d, want 403/404", bobResp.StatusCode)
	}

	// 5. Stale base_revision_id returns 409 conflict banner.
	staleResp, err := hcA.PostForm(ts.URL+"/records/"+rid+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {"stale-rev-id"},
		"vendor_name":      {"Conflict Test"},
		"submit_action":    {"save"},
	})
	if err != nil {
		t.Fatal(err)
	}
	staleRaw, _ := io.ReadAll(staleResp.Body)
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusConflict || !strings.Contains(string(staleRaw), "Revision conflict") {
		t.Fatalf("stale draft = %d, want 409 with Revision conflict", staleResp.StatusCode)
	}

	// 6. Approve & skip AI persists approved state.
	appResp, err := hcA.PostForm(ts.URL+"/records/"+rid+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {c.RevisionID},
		"document_kind":    {"receipt"},
		"itemisation":      {"summary_only"},
		"vendor_name":      {"Private Bistro"},
		"record_date":      {"2026-12-22"},
		"currency":         {"AUD"},
		"total":            {"60.00"},
		"payment_status":   {"paid"},
		"payer_party":      {"member:" + aliceAcc.ID},
		"payer_amount":     {"60.00"},
		"payer_prov":       {"explicit"},
		"split_enabled":    {"true"},
		"alloc_party":      {"member:" + aliceAcc.ID, "member:" + bobAcc.ID},
		"alloc_method":     {"shares", "shares"},
		"alloc_value":      {"1", "1"},
		"submit_action":    {"approve_skip_ai"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = appResp.Body.Close()
	c, _ = svc.GetCase(ctx, alice, rid)
	if c.ApprovalState != domain.StateApproved {
		t.Fatalf("expected approved state, got %s", c.ApprovalState)
	}

	// 7. Comment, mode, scope, archive, CSRF check, and fragment parity.
	cmResp, _ := hcA.PostForm(ts.URL+"/records/"+rid+"/comments", url.Values{"csrf_token": {csrf}, "comment": {"SSR note"}})
	_ = cmResp.Body.Close()
	if cmResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("comment post = %d", cmResp.StatusCode)
	}
	badCSRF, _ := hcA.PostForm(ts.URL+"/records/"+rid+"/comments", url.Values{"csrf_token": {"bad"}, "comment": {"no"}})
	_ = badCSRF.Body.Close()
	if badCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("bad csrf = %d, want 403", badCSRF.StatusCode)
	}
	fReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/records/"+rid, nil)
	fReq.Header.Set("X-Records-Fragment", "main")
	fResp, err := hcA.Do(fReq)
	if err != nil {
		t.Fatal(err)
	}
	fRaw, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if fResp.StatusCode != http.StatusOK || fResp.Header.Get("X-Records-Fragment") != "main" || strings.Contains(strings.ToLower(string(fRaw)), "<!doctype html>") || !strings.Contains(string(fRaw), "SSR note") {
		t.Fatalf("fragment /records/{id} failed: status=%d hdr=%q", fResp.StatusCode, fResp.Header.Get("X-Records-Fragment"))
	}

	modeResp, _ := hcA.PostForm(ts.URL+"/records/"+rid+"/processing-mode", url.Values{"csrf_token": {csrf}, "processing_mode": {"human_only"}})
	_ = modeResp.Body.Close()
	scopeResp, _ := hcA.PostForm(ts.URL+"/records/"+rid+"/scope", url.Values{"csrf_token": {csrf}, "base_revision_id": {c.RevisionID}, "scope": {"group:" + grp.ID}})
	_ = scopeResp.Body.Close()
	c, _ = svc.GetCase(ctx, alice, rid)
	if c.ProcessingMode != domain.ModeHumanOnly || c.Scope.Kind != domain.ScopeGroup || c.Scope.GroupID != grp.ID {
		t.Fatalf("unexpected mode/scope after POST: mode=%s scope=%+v", c.ProcessingMode, c.Scope)
	}
	archResp, _ := hcA.PostForm(ts.URL+"/records/"+rid+"/archive", url.Values{"csrf_token": {csrf}, "base_revision_id": {c.RevisionID}, "action": {"archive"}})
	_ = archResp.Body.Close()
	c, _ = svc.GetCase(ctx, alice, rid)
	if c.ApprovalState != domain.StateArchived {
		t.Fatalf("expected archived state, got %s", c.ApprovalState)
	}
}

func TestCopyAIPromptControl_DetailAndQueueViews(t *testing.T) {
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
	alice := &domain.Actor{Kind: domain.ActorHuman, AccountID: aliceAcc.ID, DisplayName: aliceAcc.DisplayName, Email: aliceAcc.Email, IsAdmin: true}

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	getBody := func(targetURL string) string {
		t.Helper()
		resp, err := hc.Get(targetURL)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", targetURL, resp.StatusCode)
		}
		return string(raw)
	}

	queuedCap, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Coffee receipt",
	})
	if err != nil {
		t.Fatal(err)
	}
	qid := queuedCap[0].ID

	hoCap, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Private memo",
	})
	if err != nil {
		t.Fatal(err)
	}
	hid := hoCap[0].ID

	// Record detail shows Copy AI processing prompt + fallback details for eligible record.
	detailBody := getBody(ts.URL + "/records/" + qid)
	if !strings.Contains(detailBody, "Copy AI processing prompt") || !strings.Contains(detailBody, "records_prepare_record_processing") || !strings.Contains(detailBody, qid) {
		t.Fatalf("expected Copy AI prompt control on eligible record detail")
	}

	// human_only record must NOT show Copy AI prompt.
	hoBody := getBody(ts.URL + "/records/" + hid)
	if strings.Contains(hoBody, "Copy AI processing prompt") {
		t.Fatalf("human_only record must not render Copy AI prompt control")
	}

	// AI processing queue view includes compact Copy AI prompt button for queued row.
	queueBody := getBody(ts.URL + "/inbox?queue=ai_processing")
	if !strings.Contains(queueBody, "Copy AI prompt") || !strings.Contains(queueBody, qid) {
		t.Fatalf("expected Copy AI prompt button on ai_processing queue row")
	}
}

func TestTitlesItemNamesAndProvenanceSSR(t *testing.T) {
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
	alice := &domain.Actor{Kind: domain.ActorHuman, AccountID: aliceAcc.ID, DisplayName: aliceAcc.DisplayName, Email: aliceAcc.Email, IsAdmin: true}
	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	tot := int64(1850)
	capRes, err := svc.CaptureCases(records.WithProvenance(ctx, domain.Provenance{Channel: "web"}), alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:              "Wednesday lunch",
			DocumentKind:       domain.KindReceipt,
			VendorName:         "Subway",
			VendorLocationName: "Central",
			RecordDate:         "2026-12-16",
			Currency:           "AUD",
			TotalMinor:         &tot,
			Itemisation:        "complete",
			PaymentStatus:      domain.PaymentPaid,
			Funding:            []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: aliceAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
			Lines: []domain.LineItem{{
				ObservedDescription: "FTL ITL BMT",
				NormalizedName:      "Footlong Italian BMT",
				Quantity:            "1",
				LineTotalMinor:      &tot,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := capRes[0].ID

	getPage := func(u string) string {
		t.Helper()
		resp, err := hc.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", u, resp.StatusCode)
		}
		return string(b)
	}

	inboxBody := getPage(ts.URL + "/inbox")
	for _, want := range []string{"Merchant / Location", "Wednesday lunch", "Subway — Central"} {
		if !strings.Contains(inboxBody, want) {
			t.Fatalf("inbox missing %q", want)
		}
	}

	detailBody := getPage(ts.URL + "/records/" + rid)
	for _, want := range []string{"Wednesday lunch", "name=\"title\"", "FTL ITL BMT", "Footlong Italian BMT", "Provenance:", "Captured via <b>web</b>"} {
		if !strings.Contains(detailBody, want) {
			t.Fatalf("record detail missing %q", want)
		}
	}
}

func TestWorkflowLifecycleAIQueueAndInfoRequests(t *testing.T) {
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
	alice := &domain.Actor{Kind: domain.ActorHuman, AccountID: aliceAcc.ID, DisplayName: aliceAcc.DisplayName, Email: aliceAcc.Email, IsAdmin: true}
	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	capRes, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Bakery receipt",
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := capRes[0].ID

	getPage := func(u string) string {
		t.Helper()
		resp, err := hc.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", u, resp.StatusCode)
		}
		return string(b)
	}

	inboxBody := getPage(ts.URL + "/inbox")
	if !strings.Contains(inboxBody, "AI Queue") || !strings.Contains(inboxBody, "AI queued") {
		t.Fatalf("expected AI Queue tab label and AI queued lifecycle badge on /inbox")
	}

	detailBody := getPage(ts.URL + "/records/" + rid)
	if !strings.Contains(detailBody, "AI: <b>Eligible</b>") || !strings.Contains(detailBody, "AI queued") {
		t.Fatalf("expected AI eligibility and lifecycle stage on record detail")
	}
	csrf := html.UnescapeString(extractHidden(t, detailBody, "csrf_token"))

	addResp, err := hc.PostForm(ts.URL+"/records/"+rid+"/information-requests", url.Values{
		"csrf_token": {csrf},
		"question":   {"Need itemized tax breakdown"},
		"blocking":   {"true"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = addResp.Body.Close()
	if addResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST info request = %d, want 303", addResp.StatusCode)
	}

	afterAdd, err := svc.GetCase(ctx, alice, rid)
	if err != nil || len(afterAdd.InformationRequests) != 1 || afterAdd.PendingAITask == nil {
		t.Fatalf("expected 1 info request and preserved queued AI task, got err=%v reqs=%d task=%+v", err, len(afterAdd.InformationRequests), afterAdd.PendingAITask)
	}
	reqID := afterAdd.InformationRequests[0].ID

	detailWithQ := getPage(ts.URL + "/records/" + rid)
	if !strings.Contains(detailWithQ, "Need itemized tax breakdown") || !strings.Contains(detailWithQ, "Blocking") {
		t.Fatalf("expected open blocking question rendered on record detail")
	}

	resResp, err := hc.PostForm(ts.URL+"/records/"+rid+"/information-requests/"+reqID, url.Values{
		"csrf_token":      {csrf},
		"action":          {"resolve"},
		"resolution_note": {"Tax is $1.20"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resResp.Body.Close()
	afterRes, _ := svc.GetCase(ctx, alice, rid)
	if afterRes.OpenInfoRequestCount != 0 {
		t.Fatalf("expected resolved info request, got open=%d", afterRes.OpenInfoRequestCount)
	}
}

func TestRefreshSortAndLabelsSSR(t *testing.T) {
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
	alice := &domain.Actor{Kind: domain.ActorHuman, AccountID: aliceAcc.ID, DisplayName: aliceAcc.DisplayName, Email: aliceAcc.Email, IsAdmin: true}
	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	tot := int64(500)
	cRes, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Labelled Cafe",
			RecordDate:    "2026-12-01",
			Currency:      "AUD",
			TotalMinor:    &tot,
			Itemisation:   "summary_only",
			PaymentStatus: domain.PaymentPaid,
			Labels:        []string{"redo", "coffee"},
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: aliceAcc.ID}, AmountMinor: &tot, Provenance: "explicit"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, alice, cRes[0].ID, records.ApproveInput{BaseRevisionID: cRes[0].RevisionID}); err != nil {
		t.Fatal(err)
	}

	getPage := func(u string) string {
		t.Helper()
		resp, err := hc.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", u, resp.StatusCode)
		}
		return string(b)
	}

	recBody := getPage(ts.URL + "/records?labels=redo&label_match=all&sort_by=approved_at&sort_dir=asc")
	for _, want := range []string{"Refresh", "Labelled Cafe", "value=\"redo\"", "Approved ", "name=\"sort_by\""} {
		if !strings.Contains(recBody, want) {
			t.Fatalf("/records missing %q", want)
		}
	}
	inboxBody := getPage(ts.URL + "/inbox?sort_by=created_at&sort_dir=desc")
	for _, want := range []string{"Refresh", "Sort: Upload date", "name=\"sort_dir\""} {
		if !strings.Contains(inboxBody, want) {
			t.Fatalf("/inbox missing %q", want)
		}
	}
	detailBody := getPage(ts.URL + "/records/" + cRes[0].ID)
	if !strings.Contains(detailBody, ">Refresh</a>") {
		t.Fatalf("/records/{id} missing GET Refresh control")
	}
}

func TestEvidenceRetakesAndDerivedRotateSSR(t *testing.T) {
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
	alice := &domain.Actor{Kind: domain.ActorHuman, AccountID: aliceAcc.ID, DisplayName: aliceAcc.DisplayName, Email: aliceAcc.Email, IsAdmin: true}
	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	capRes, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Retake test",
		Files: []records.CaptureFileInput{{
			Filename:     "blurry.jpg",
			DeclaredMime: "image/jpeg",
			Reader:       bytes.NewReader(minimalTestJPEG(t)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := capRes[0].ID
	attID := capRes[0].Attachments[0].ID

	resp, err := hc.Get(ts.URL + "/records/" + rid)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(raw)
	for _, want := range []string{"Retake / Add improved photo", "Attach additional page / file", "Rotate 90° preview", "supersedes_attachment_id"} {
		if !strings.Contains(body, want) {
			t.Fatalf("record detail missing %q", want)
		}
	}

	csrf := html.UnescapeString(extractHidden(t, body, "csrf_token"))
	rotResp, err := hc.PostForm(ts.URL+"/records/"+rid+"/attachments/"+attID+"/rotate", url.Values{
		"csrf_token": {csrf},
		"rotate_deg": {"90"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = rotResp.Body.Close()
	if rotResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("rotate POST = %d, want 303", rotResp.StatusCode)
	}
	after, err := svc.GetCase(ctx, alice, rid)
	if err != nil || len(after.Attachments) != 2 {
		t.Fatalf("expected 2 attachments (original + rotated preview), got err=%v count=%d", err, len(after.Attachments))
	}
}

func minimalTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 20, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 20; x++ {
			img.SetRGBA(x, y, color.RGBA{220, 220, 220, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnifiedParticipantPickerAndReversibleSplitModes(t *testing.T) {
	ctx := context.Background()
	svc, apiSrv := newSSRTestHandler(t)

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "lunch@example.test",
		DisplayName: "You",
		Password:    "StrongPass-1234!",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            true,
	}
	alex, err := svc.CreateContact(ctx, human, records.CreateContactInput{DisplayName: "Alex"})
	if err != nil {
		t.Fatal(err)
	}
	grpName := "Lunch Crew"
	grp, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{
		Name: &grpName,
		Members: []records.GroupMemberInput{
			{PartyKind: domain.PartyMember, PartyID: acc.ID},
			{PartyKind: domain.PartyContact, PartyID: alex.ID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	total := int64(3000)
	bAmt, pAmt, dAmt := int64(1200), int64(1400), int64(400)
	created, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:         "$30 Shared Lunch",
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Corner Bistro",
			Currency:      "AUD",
			TotalMinor:    &total,
			PaymentStatus: domain.PaymentPaid,
			SplitEnabled:  true,
			SplitMode:     "overall",
			Funding:       []domain.Contribution{{Payer: domain.PartyRef{Kind: domain.PartyMember, ID: acc.ID}, AmountMinor: &total, Provenance: "explicit"}},
			Lines: []domain.LineItem{
				{ID: "l_burger", Description: "Burger", Quantity: "1", LineTotalMinor: &bAmt},
				{ID: "l_pizza", Description: "Pizza", Quantity: "1", LineTotalMinor: &pAmt},
				{ID: "l_delivery", Kind: "delivery", Description: "Delivery", Quantity: "1", LineTotalMinor: &dAmt},
			},
			Allocations: []domain.Allocation{
				{Participant: domain.PartyRef{Kind: domain.PartyMember, ID: acc.ID}, Method: "amount", Value: "1000"},
				{Participant: domain.PartyRef{Kind: domain.PartyContact, ID: alex.ID}, Method: "amount", Value: "2000"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := created[0].ID

	// In-process login.
	lgRec := httptest.NewRecorder()
	apiSrv.ServeHTTP(lgRec, httptest.NewRequest(http.MethodGet, "/login", nil))
	var loginCSRFCookie, loginCSRF string
	for _, ck := range lgRec.Result().Cookies() {
		if ck.Name == "records_web_csrf" {
			loginCSRFCookie = ck.Name + "=" + ck.Value
			loginCSRF = ck.Value
		}
	}
	lpReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{
		"email":      {"lunch@example.test"},
		"password":   {"StrongPass-1234!"},
		"csrf_token": {loginCSRF},
	}.Encode()))
	lpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	lpReq.Header.Set("Cookie", loginCSRFCookie)
	lpRec := httptest.NewRecorder()
	apiSrv.ServeHTTP(lpRec, lpReq)
	var sessionCookie string
	for _, ck := range lpRec.Result().Cookies() {
		if ck.Name == "records_session" {
			sessionCookie = ck.Name + "=" + ck.Value
		}
	}

	postDraft := func(vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/records/"+rid+"/draft", strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Cookie", sessionCookie)
		req.Header.Set("X-Records-Fragment", "main")
		rec := httptest.NewRecorder()
		apiSrv.ServeHTTP(rec, req)
		return rec
	}

	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/records/"+rid, nil)
	getReq.Header.Set("Cookie", sessionCookie)
	apiSrv.ServeHTTP(getRec, getReq)
	body := getRec.Body.String()
	csrf := html.UnescapeString(extractHidden(t, body, "csrf_token"))
	rev := html.UnescapeString(extractHidden(t, body, "base_revision_id"))

	// 1. Empty add_split_selection returns 400 with actionable fragment error.
	emptyRec := postDraft(url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rev},
		"split_mode":       {"overall"},
		"submit_action":    {"add_split_selection"},
	})
	if emptyRec.Code != http.StatusBadRequest || emptyRec.Header().Get("X-Records-Fragment") != "main" {
		t.Fatalf("empty add_split_selection = %d frag=%q", emptyRec.Code, emptyRec.Header().Get("X-Records-Fragment"))
	}
	if !strings.Contains(emptyRec.Body.String(), "Select at least one person, contact, or group, or stage a new contact to add.") {
		t.Fatalf("expected inline validation error")
	}

	// 2. Unified selection adds contact + group shorthand with deduplication and preserves private scope.
	selVals := url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rev},
		"split_mode":       {"overall"},
		"submit_action":    {"add_split_selection"},
		"add_split_groups": {grp.ID},
	}
	selVals.Add("add_split_parties", "contact:"+alex.ID)
	selRec := postDraft(selVals)
	if selRec.Code != http.StatusOK {
		t.Fatalf("add_split_selection = %d body=%s", selRec.Code, selRec.Body.String())
	}
	if after, gErr := svc.GetCase(ctx, human, rid); gErr != nil || after.Scope.Kind != domain.ScopeUncategorized {
		t.Fatalf("group shorthand must not move private record: err=%v scope=%+v", gErr, after.Scope)
	}

	// 3. Inline contact creation adds Sam with optional phone/email.
	ctRec := postDraft(url.Values{
		"csrf_token":           {csrf},
		"base_revision_id":     {rev},
		"split_mode":           {"overall"},
		"inline_contact_name":  {"Sam"},
		"inline_contact_email": {"sam@example.test"},
		"inline_contact_phone": {"0400000000"},
		"submit_action":        {"create_inline_contact"},
	})
	if ctRec.Code != http.StatusOK || !strings.Contains(ctRec.Body.String(), "Added contact Sam") {
		t.Fatalf("create_inline_contact = %d", ctRec.Code)
	}

	// 4. Switch Overall (fixed amounts) -> Per item: saves dormant JSON & warns without duplicating fixed amounts.
	swVals := url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rev},
		"prev_split_mode":  {"overall"},
		"split_mode":       {"per_item"},
		"submit_action":    {"switch_split_mode"},
		"alloc_party":      {"member:" + acc.ID, "contact:" + alex.ID},
		"alloc_method":     {"amount", "amount"},
		"alloc_value":      {"1000", "2000"},
		"payer_party":      {"member:" + acc.ID},
		"payer_amount":     {"30.00"},
		"payer_prov":       {"explicit"},
		"currency":         {"AUD"},
		"total":            {"30.00"},
		"payment_status":   {"paid"},
	}
	swRec := postDraft(swVals)
	if swRec.Code != http.StatusOK {
		t.Fatalf("switch to per_item = %d", swRec.Code)
	}
	swBody := swRec.Body.String()
	if !strings.Contains(swBody, "Fixed Overall amounts were saved and converted to equal inherited shares") {
		t.Fatalf("expected fixed-amount conversion warning")
	}
	dormant := html.UnescapeString(extractHidden(t, swBody, "dormant_overall_allocs"))
	if !strings.Contains(dormant, "1000") || !strings.Contains(dormant, "2000") {
		t.Fatalf("expected dormant overall fixed amounts preserved, got %q", dormant)
	}

	// 5. Switch back Per item -> Overall: restores fixed amounts 1000 and 2000!
	backRec := postDraft(url.Values{
		"csrf_token":             {csrf},
		"base_revision_id":       {rev},
		"prev_split_mode":        {"per_item"},
		"split_mode":             {"overall"},
		"dormant_overall_allocs": {dormant},
		"submit_action":          {"switch_split_mode"},
		"payer_party":            {"member:" + acc.ID},
		"payer_amount":           {"30.00"},
		"payer_prov":             {"explicit"},
		"currency":               {"AUD"},
		"total":                  {"30.00"},
		"payment_status":         {"paid"},
	})
	if backRec.Code != http.StatusOK || !strings.Contains(backRec.Body.String(), `value="1000"`) || !strings.Contains(backRec.Body.String(), `value="2000"`) {
		t.Fatalf("switching back to overall failed to restore fixed amounts: code=%d", backRec.Code)
	}

	// 6. Unsaved weighted Overall allocations survive switching to Per item and back via hidden inputs.
	piRec := postDraft(url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rev},
		"prev_split_mode":  {"overall"},
		"split_mode":       {"per_item"},
		"submit_action":    {"switch_split_mode"},
		"alloc_party":      {"member:" + acc.ID, "contact:" + alex.ID},
		"alloc_method":     {"shares", "shares"},
		"alloc_value":      {"1", "2"},
		"payer_party":      {"member:" + acc.ID},
		"payer_amount":     {"30.00"},
		"payer_prov":       {"explicit"},
		"currency":         {"AUD"},
		"total":            {"30.00"},
		"payment_status":   {"paid"},
	})
	if piRec.Code != http.StatusOK || !strings.Contains(piRec.Body.String(), `type="hidden" name="alloc_party"`) {
		t.Fatalf("expected hidden dormant alloc_party inputs in per_item mode: code=%d", piRec.Code)
	}
	if !strings.Contains(piRec.Body.String(), `type="hidden" name="alloc_value" value="2"`) {
		t.Fatalf("expected unsaved share weight 2 preserved in hidden input")
	}
	// Switching to per_item and back using hidden inputs preserves unsaved WholeAllocations & line overrides.
	rtRec := postDraft(url.Values{
		"csrf_token":                 {csrf},
		"base_revision_id":           {rev},
		"prev_split_mode":            {"per_item"},
		"split_mode":                 {"overall"},
		"submit_action":              {"switch_split_mode"},
		"line_id":                    {"l_burger", "l_pizza", "l_delivery"},
		"line_desc":                  {"Burger", "Pizza", "Delivery"},
		"line_qty":                   {"1", "1", "1"},
		"line_total":                 {"12.00", "14.00", "4.00"},
		"line_fee_policy_l_delivery": {"equal"},
		"line_alloc_party_l_burger":  {"member:" + acc.ID},
		"line_alloc_method_l_burger": {"shares"},
		"line_alloc_value_l_burger":  {"1"},
		"alloc_party":                {"member:" + acc.ID, "contact:" + alex.ID},
		"alloc_method":               {"shares", "shares"},
		"alloc_value":                {"1", "2"},
		"payer_party":                {"member:" + acc.ID},
		"payer_amount":               {"30.00"},
		"payer_prov":                 {"explicit"},
		"currency":                   {"AUD"},
		"total":                      {"30.00"},
		"payment_status":             {"paid"},
	})
	rtBody := rtRec.Body.String()
	if rtRec.Code != http.StatusOK || !strings.Contains(rtBody, "Whole-expense allocation") {
		t.Fatalf("expected Overall editor restored with Whole-expense allocation: code=%d", rtRec.Code)
	}
	if !strings.Contains(rtBody, `name="line_fee_policy_l_delivery" value="equal"`) || !strings.Contains(rtBody, `name="line_alloc_party_l_burger"`) {
		t.Fatalf("expected dormant line fee policy & allocations preserved in hidden inputs in overall mode")
	}
}

func TestMultiFileCaptureGroupingAndSingleInboxCTASSR(t *testing.T) {
	ctx := context.Background()
	svc, ts := newSSRTestServer(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		DisplayName: "Owner",
		Email:       "group-capture@example.test",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{Kind: domain.ActorHuman, AccountID: ownerAcc.ID, DisplayName: ownerAcc.DisplayName, Email: ownerAcc.Email, IsAdmin: true}

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "group-capture@example.test", "password123")

	// /inbox has a single primary "+ Capture receipt" CTA (no duplicate header "+ Capture").
	csrf, inboxHTML := getCSRF(t, hc, ts.URL+"/inbox")
	headerPart := strings.Split(strings.Split(inboxHTML, `<header class="top">`)[1], `</header>`)[0]
	if strings.Contains(headerPart, `>+ Capture<`) {
		t.Fatalf("expected duplicate header '+ Capture' suppressed on /inbox")
	}
	if !strings.Contains(inboxHTML, "+ Capture receipt") {
		t.Fatalf("expected primary '+ Capture receipt' CTA on /inbox")
	}

	postMultipart := func(groupsJSON string) (*http.Response, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("csrf_token", csrf)
		_ = mw.WriteField("scope", "uncategorized:")
		_ = mw.WriteField("processing_mode", "normal")
		_ = mw.WriteField("file_groups_json", groupsJSON)
		for _, spec := range []struct{ name, body string }{
			{"p1.txt", "receipt-one-page-one"},
			{"p2.txt", "receipt-two-single"},
			{"p3.txt", "receipt-one-page-two"},
		} {
			fw, err := mw.CreateFormFile("files", spec.name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte(spec.body))
		}
		_ = mw.Close()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/records/new", &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	// Invalid grouping creates 0 records and returns 400.
	badResp, badBody := postMultipart(`[[0,0],[1]]`)
	if badResp.StatusCode != http.StatusBadRequest || !strings.Contains(badBody, "Duplicate file index") {
		t.Fatalf("expected 400 for duplicate file index, got %d", badResp.StatusCode)
	}

	// 3 files grouped into 2 cards: [[0,2],[1]].
	okResp, _ := postMultipart(`[[0,2],[1]]`)
	if okResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect after grouped capture, got %d", okResp.StatusCode)
	}
	res, err := svc.ListCases(ctx, owner, records.ListCasesFilter{View: "all", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected exactly 2 records from [[0,2],[1]], got %d", len(res.Items))
	}
	attCounts := map[int]bool{}
	for _, item := range res.Items {
		attCounts[len(item.Attachments)] = true
	}
	if !attCounts[2] || !attCounts[1] {
		t.Fatalf("expected one 2-file record and one 1-file record, got counts %v", attCounts)
	}
}

func TestIntegratedMultiContactPickerSSR(t *testing.T) {
	ctx := context.Background()
	svc, ts := newSSRTestServer(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		DisplayName: "Owner",
		Email:       "picker-owner@example.test",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{Kind: domain.ActorHuman, AccountID: ownerAcc.ID, DisplayName: ownerAcc.DisplayName, Email: ownerAcc.Email, IsAdmin: true}
	existingCt, err := svc.CreateContact(ctx, owner, records.CreateContactInput{DisplayName: "Jordan"})
	if err != nil {
		t.Fatal(err)
	}
	// Linked alias for owner must deduplicate with member:<ownerAcc.ID>.
	selfAlias, err := svc.CreateContact(ctx, owner, records.CreateContactInput{
		DisplayName:     "Owner Alias",
		LinkedAccountID: ownerAcc.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	gName := "Lunch Crew"
	grp, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{
		Name:            &gName,
		DefaultCurrency: "AUD",
		Members: []records.GroupMemberInput{
			{PartyKind: domain.PartyContact, PartyID: existingCt.ID},
			{PartyKind: domain.PartyContact, PartyID: selfAlias.ID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	tot := int64(3000)
	caps, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:         "Private lunch",
			DocumentKind:  domain.KindReceipt,
			Currency:      "AUD",
			TotalMinor:    &tot,
			PaymentStatus: domain.PaymentPaid,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := caps[0]

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "picker-owner@example.test", "password123")
	csrf, detailHTML := getCSRF(t, hc, ts.URL+"/records/"+rec.ID)

	// Virtual create row & staged container present; no always-visible inline create form outside <noscript>.
	if !strings.Contains(detailHTML, "data-picker-create-row") || !strings.Contains(detailHTML, "data-picker-staged") {
		t.Fatalf("expected virtual create result and staged container in participant picker")
	}
	if strings.Contains(strings.Split(detailHTML, "<noscript>")[0], `name="inline_contact_name"`) {
		t.Fatalf("expected separate create form moved into <noscript> fallback")
	}

	// Single add_split_selection creates TWO name-only contacts alongside existing contact + group,
	// deduplicating linked self-contact/account and keeping private scope unchanged.
	resp, err := hc.PostForm(ts.URL+"/records/"+rec.ID+"/draft", url.Values{
		"csrf_token":           {csrf},
		"base_revision_id":     {rec.RevisionID},
		"submit_action":        {"add_split_selection"},
		"add_split_parties":    {"contact:" + existingCt.ID, "contact:" + selfAlias.ID},
		"add_split_groups":     {grp.ID},
		"staged_contact_name":  {"Sam", "Taylor"},
		"staged_contact_email": {"", ""},
		"staged_contact_phone": {"", ""},
		"staged_contact_notes": {"", ""},
		"currency":             {"AUD"},
		"total":                {"30.00"},
		"payment_status":       {"paid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(bodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST add_split_selection = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Created 2 contact(s)") {
		t.Fatalf("expected notice confirming 2 created contacts, got body snippet")
	}

	cts, err := svc.ListContacts(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, ct := range cts {
		names[ct.DisplayName] = true
	}
	if !names["Sam"] || !names["Taylor"] {
		t.Fatalf("expected Sam and Taylor created in Contacts, got %v", names)
	}

	// Record remains private (uncategorized).
	after, err := svc.GetCase(ctx, owner, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Scope.Kind != domain.ScopeUncategorized {
		t.Fatalf("expected private uncategorized scope unchanged, got %s", after.Scope.Kind)
	}
	// Linked selfAlias must NOT appear as a separate duplicate participant option.
	if strings.Contains(body, "Owner Alias (Contact)") {
		t.Fatalf("linked self alias must be deduplicated in picker options")
	}
}

func TestModalGuidedSplitAndAddPayerPresetsSSR(t *testing.T) {
	ctx := context.Background()
	svc, ts := newSSRTestServer(t)

	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		DisplayName: "Owner",
		Email:       "payer-modal@example.test",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{Kind: domain.ActorHuman, AccountID: ownerAcc.ID, DisplayName: ownerAcc.DisplayName, Email: ownerAcc.Email, IsAdmin: true}
	tot := int64(3000)
	caps, err := svc.CaptureCases(ctx, owner, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		Facts: &domain.RecordFacts{
			Title:         "Shared dinner",
			DocumentKind:  domain.KindReceipt,
			Currency:      "AUD",
			TotalMinor:    &tot,
			PaymentStatus: domain.PaymentPaid,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := caps[0]

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "payer-modal@example.test", "password123")
	csrf, htmlBody := getCSRF(t, hc, ts.URL+"/records/"+rec.ID)

	for _, want := range []string{
		`aria-label="Guided split setup"`,
		`data-payer-modal`,
		`Remaining (AUD 30.00)`,
		`50% of total (AUD 15.00)`,
		`10% of total (AUD 3.00)`,
		`data-payer-preset-amount="50.00"`,
	} {
		if !strings.Contains(htmlBody, want) {
			t.Fatalf("record detail missing %q", want)
		}
	}

	// Add first payer with exact amount 15.00 via modal submit.
	resp, err := hc.PostForm(ts.URL+"/records/"+rec.ID+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rec.RevisionID},
		"submit_action":    {"add_payer"},
		"add_payer_party":  {"member:" + ownerAcc.ID},
		"add_payer_amount": {"15.00"},
		"currency":         {"AUD"},
		"total":            {"30.00"},
		"payment_status":   {"paid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b1), `Remaining (AUD 15.00)`) {
		t.Fatalf("expected remaining preset AUD 15.00 after adding AUD 15.00 payer: status=%d", resp.StatusCode)
	}

	// Reject negative payer amount with inline FundingError (400).
	badResp, err := hc.PostForm(ts.URL+"/records/"+rec.ID+"/draft", url.Values{
		"csrf_token":       {csrf},
		"base_revision_id": {rec.RevisionID},
		"submit_action":    {"add_payer"},
		"add_payer_party":  {"unknown:"},
		"add_payer_amount": {"-5.00"},
		"currency":         {"AUD"},
		"total":            {"30.00"},
		"payment_status":   {"paid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b2), "Enter a valid non-negative payment amount.") {
		t.Fatalf("expected 400 with inline funding error for negative amount, got %d", badResp.StatusCode)
	}
}

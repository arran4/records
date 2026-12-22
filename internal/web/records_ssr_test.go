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

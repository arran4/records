package web_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/scenario"
	"github.com/arran4/records/internal/web"
)

func TestRenderIndexAndStaticRoutes(t *testing.T) {
	var buf bytes.Buffer
	if err := web.RenderIndex(&buf, "Records Test <UI>"); err != nil {
		t.Fatalf("RenderIndex: %v", err)
	}
	html := buf.String()
	if !strings.Contains(html, "Records Test &lt;UI&gt;") {
		t.Fatalf("expected html-escaped title in output: %s", html)
	}
	cssRe := regexp.MustCompile(`<link rel="stylesheet" href="(/assets/styles\.[0-9a-f]{64}\.css)">`)
	appRe := regexp.MustCompile(`<script type="module" src="(/assets/app\.[0-9a-f]{64}\.js)"></script>`)
	cssMatch := cssRe.FindStringSubmatch(html)
	appMatch := appRe.FindStringSubmatch(html)
	if len(cssMatch) != 2 {
		t.Fatalf("expected fingerprinted stylesheet link in output: %s", html)
	}
	if len(appMatch) != 2 {
		t.Fatalf("expected fingerprinted module script tag in output: %s", html)
	}

	for _, marker := range []string{`<template id="ai-connections-start">`, "Connect with browser sign-in", "Create a scoped API key"} {
		if !strings.Contains(html, marker) {
			t.Errorf("missing rendered AI Connections component marker %q", marker)
		}
	}

	h := web.NewHandler()
	// Root HTML must revalidate (no-cache + ETag -> 304 on If-None-Match).
	rootRec := httptest.NewRecorder()
	h.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rootRec.Code != http.StatusOK || rootRec.Header().Get("Cache-Control") != "no-cache" || rootRec.Header().Get("ETag") == "" {
		t.Fatalf("GET / unexpected response: code=%d cc=%q etag=%q", rootRec.Code, rootRec.Header().Get("Cache-Control"), rootRec.Header().Get("ETag"))
	}
	root304 := httptest.NewRecorder()
	rootReval := httptest.NewRequest(http.MethodGet, "/", nil)
	rootReval.Header.Set("If-None-Match", rootRec.Header().Get("ETag"))
	h.ServeHTTP(root304, rootReval)
	if root304.Code != http.StatusNotModified {
		t.Fatalf("GET / If-None-Match = %d, want 304", root304.Code)
	}

	// Fingerprinted CSS and app.js must serve immutable cache headers and ETags.
	checkImmutable := func(urlPath string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urlPath, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", urlPath, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("GET %s Cache-Control = %q", urlPath, got)
		}
		etag := rec.Header().Get("ETag")
		sum := sha256.Sum256(rec.Body.Bytes())
		digest := hex.EncodeToString(sum[:])
		if !strings.Contains(urlPath, "."+digest+".") {
			t.Fatalf("GET %s hashes to %s, not the advertised fingerprint", urlPath, digest)
		}
		if want := `"` + digest + `"`; etag != want {
			t.Fatalf("GET %s ETag = %q, want %q", urlPath, etag, want)
		}
		rec304 := httptest.NewRecorder()
		req304 := httptest.NewRequest(http.MethodGet, urlPath, nil)
		req304.Header.Set("If-None-Match", etag)
		h.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("GET %s If-None-Match = %d, want 304", urlPath, rec304.Code)
		}
		return rec.Body.String()
	}

	checkImmutable(cssMatch[1])
	appJS := checkImmutable(appMatch[1])
	// app.js must import fingerprinted api.js and helpers.js URLs with no unhashed relative imports left.
	for _, mod := range []string{"api", "helpers"} {
		re := regexp.MustCompile(`'/assets/` + mod + `\.[0-9a-f]{64}\.js'`)
		m := re.FindString(appJS)
		if m == "" {
			t.Fatalf("app.js missing fingerprinted import for %s.js", mod)
		}
		checkImmutable(strings.Trim(m, "'"))
	}
	if strings.Contains(appJS, `'./api.js'`) || strings.Contains(appJS, `'./helpers.js'`) {
		t.Fatal("app.js still contains unhashed relative ES module import")
	}

	// Unknown fingerprinted hashes, unhashed direct asset paths, and test files must return 404.
	for _, missing := range []string{
		"/api/v1/cases",
		"/mcp",
		"/openapi.yaml",
		"/healthz",
		"/assets/app.0000000000000000000000000000000000000000000000000000000000000000.js",
		"/helpers.test.mjs",
		"/app.js",
		"/styles.css",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, missing, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", missing, rec.Code)
		}
	}
}

func TestWebHandlerAndDogfoodIntegration(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatalf("LoadDefaultDogfood: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply dogfood: %v", err)
	}
	defer loaded.Cleanup()

	srv := httptest.NewServer(api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		WebHandler:     web.NewHandler(),
	}))
	defer srv.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	// Verify UI shell is served on /.
	rootResp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rootResp.StatusCode)
	}

	// Login via human auth endpoint used by the UI and read seeded cases.
	loginResp, err := client.Post(
		srv.URL+"/api/v1/auth/login",
		"application/json",
		strings.NewReader(`{"email":"you@dogfood.local","password":"dogfood-pass-123"}`),
	)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginResp.StatusCode)
	}

	casesResp, err := client.Get(srv.URL + "/api/v1/cases?view=all")
	if err != nil {
		t.Fatalf("list cases: %v", err)
	}
	defer func() { _ = casesResp.Body.Close() }()
	if casesResp.StatusCode != http.StatusOK {
		t.Fatalf("cases status = %d, want 200", casesResp.StatusCode)
	}
	var payload struct {
		Items []struct {
			ID          string `json:"id"`
			Attachments []struct {
				ID string `json:"id"`
			} `json:"attachments"`
		} `json:"items"`
	}
	if err := json.NewDecoder(casesResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode cases: %v", err)
	}
	if len(payload.Items) == 0 {
		t.Fatal("expected populated dogfood cases")
	}

	// Verify attachment download on the first case with an attachment.
	for _, it := range payload.Items {
		if len(it.Attachments) == 0 {
			continue
		}
		attResp, err := client.Get(srv.URL + "/api/v1/cases/" + it.ID + "/attachments/" + it.Attachments[0].ID + "/content")
		if err != nil {
			t.Fatalf("get attachment: %v", err)
		}
		_ = attResp.Body.Close()
		if attResp.StatusCode != http.StatusOK {
			t.Fatalf("attachment GET status = %d, want 200", attResp.StatusCode)
		}
		break
	}
}

func TestJavaScriptHelpers(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node executable not available; skipping node --test")
	}
	cmd := exec.Command("node", "--test", "static/helpers.test.mjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test failed: %v\n%s", err, out)
	}
}

func TestReviewInterfaceRendersItemisationWarnings(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node executable not available; skipping review UI warning verification")
	}
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatalf("LoadDefaultDogfood: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply dogfood: %v", err)
	}
	defer loaded.Cleanup()

	_, _, acc, err := loaded.Service.Login(ctx, "you@dogfood.local", "dogfood-pass-123")
	if err != nil {
		t.Fatalf("service login: %v", err)
	}
	human := &domain.Actor{
		Kind:               domain.ActorHuman,
		AccountID:          acc.ID,
		DisplayName:        acc.DisplayName,
		Email:              acc.Email,
		SelfContactID:      acc.SelfContactID,
		AllowUncategorized: true,
		IsAdmin:            acc.IsAdmin,
	}
	totalMissing := int64(4200)
	missingCreated, err := loaded.Service.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "Receipt without lines",
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Example Corner Shop",
			RecordDate:   "2026-03-20",
			Currency:     "AUD",
			TotalMinor:   &totalMissing,
		},
	})
	if err != nil {
		t.Fatalf("capture missing_line_items case: %v", err)
	}
	lineTotal := int64(2000)
	partialCreated, err := loaded.Service.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "Partially legible receipt",
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Example Bakery",
			RecordDate:   "2026-03-21",
			Currency:     "AUD",
			TotalMinor:   &totalMissing,
			Itemisation:  "partial",
			Lines:        []domain.LineItem{{Description: "Sourdough", LineTotalMinor: &lineTotal}},
		},
	})
	if err != nil {
		t.Fatalf("capture partial_itemisation case: %v", err)
	}

	srv := httptest.NewServer(api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		WebHandler:     web.NewHandler(),
	}))
	defer srv.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	loginResp, err := client.Post(
		srv.URL+"/api/v1/auth/login",
		"application/json",
		strings.NewReader(`{"email":"you@dogfood.local","password":"dogfood-pass-123"}`),
	)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginResp.StatusCode)
	}

	renderFromAPI := func(caseID string) string {
		t.Helper()
		resp, err := client.Get(srv.URL + "/api/v1/cases/" + caseID)
		if err != nil {
			t.Fatalf("GET case: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET case status = %d, want 200", resp.StatusCode)
		}
		var body bytes.Buffer
		if _, err := body.ReadFrom(resp.Body); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("node", "--input-type=module", "-e", `
import fs from 'node:fs';
import { renderValidationCard } from './static/helpers.js';
const c = JSON.parse(fs.readFileSync(0, 'utf8'));
process.stdout.write(renderValidationCard(c));
`)
		cmd.Stdin = bytes.NewReader(body.Bytes())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("renderValidationCard via node failed: %v\n%s", err, out)
		}
		return string(out)
	}

	missingHTML := renderFromAPI(missingCreated[0].ID)
	if strings.Contains(missingHTML, "Validation clean") {
		t.Fatalf("missing_line_items rendered as Validation clean: %s", missingHTML)
	}
	for _, want := range []string{"Advisory completeness warnings (does not block approval):", "missing_line_items"} {
		if !strings.Contains(missingHTML, want) {
			t.Errorf("missing_line_items HTML missing %q: %s", want, missingHTML)
		}
	}
	if strings.Contains(missingHTML, "callout danger") || strings.Contains(missingHTML, "callout warn") {
		t.Errorf("missing_line_items warning must not render as blocking error or discrepancy: %s", missingHTML)
	}

	partialHTML := renderFromAPI(partialCreated[0].ID)
	if strings.Contains(partialHTML, "Validation clean") {
		t.Fatalf("partial_itemisation rendered as Validation clean: %s", partialHTML)
	}
	for _, want := range []string{"Advisory completeness warnings (does not block approval):", "partial_itemisation", "Discrepancies:", "line_total_mismatch"} {
		if !strings.Contains(partialHTML, want) {
			t.Errorf("partial_itemisation HTML missing %q: %s", want, partialHTML)
		}
	}
}

func TestAttachOriginalFallbackPreservesFactsAndDeepLink(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node executable not available; skipping attach fallback UI check")
	}
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Cleanup()

	_, _, acc, err := loaded.Service.Login(ctx, "you@dogfood.local", "dogfood-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
		Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: acc.IsAdmin,
	}
	total := int64(1258)
	created, err := loaded.Service.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:       domain.Scope{Kind: domain.ScopeUncategorized},
		CaptureNote: "Facts captured before photo upload",
		Facts: &domain.RecordFacts{
			DocumentKind: domain.KindReceipt,
			VendorName:   "Example Grocer Fallback",
			RecordDate:   "2026-03-14",
			Currency:     "AUD",
			TotalMinor:   &total,
			Itemisation:  "complete",
			Lines:        []domain.LineItem{{Description: "Milk 2L", LineTotalMinor: &total}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	caseID := created[0].ID

	srv := httptest.NewServer(api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		WebHandler:     web.NewHandler(),
	}))
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Deep link serves the authenticated web shell (no tokens in URL).
	dlResp, err := client.Get(srv.URL + "/?case=" + caseID + "&action=attach")
	if err != nil {
		t.Fatal(err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET deep link status = %d, want 200", dlResp.StatusCode)
	}

	loginResp, err := client.Post(srv.URL+"/api/v1/auth/login", "application/json", strings.NewReader(`{"email":"you@dogfood.local","password":"dogfood-pass-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginPayload struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginPayload)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginResp.StatusCode)
	}

	renderBanner := func(caseJSON []byte) string {
		t.Helper()
		cmd := exec.Command("node", "--input-type=module", "-e", `
import fs from 'node:fs';
import { renderAttachEvidenceBanner } from './static/helpers.js';
const c = JSON.parse(fs.readFileSync(0, 'utf8'));
process.stdout.write(renderAttachEvidenceBanner(c, true));
`)
		cmd.Stdin = bytes.NewReader(caseJSON)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("renderAttachEvidenceBanner via node failed: %v\n%s", err, out)
		}
		return string(out)
	}

	getCaseJSON := func() []byte {
		t.Helper()
		resp, err := client.Get(srv.URL + "/api/v1/cases/" + caseID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET case status = %d", resp.StatusCode)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.Bytes()
	}

	beforeHTML := renderBanner(getCaseJSON())
	if !strings.Contains(beforeHTML, "Original receipt not attached yet") || !strings.Contains(beforeHTML, "attachOriginalBannerInput") {
		t.Fatalf("unexpected pre-attach banner: %s", beforeHTML)
	}

	// Upload original PNG directly to existing case via multipart endpoint used by the UI.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	wantSum := sha256.Sum256(pngBytes)
	var formBuf bytes.Buffer
	mw := multipart.NewWriter(&formBuf)
	_ = mw.WriteField("role", "original")
	_ = mw.WriteField("base_revision_id", created[0].RevisionID)
	fw, err := mw.CreateFormFile("file", "receipt.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(pngBytes)
	_ = mw.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/cases/"+caseID+"/attachments", &formBuf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-CSRF-Token", loginPayload.CSRFToken)
	upResp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("attach upload status = %d, want 201", upResp.StatusCode)
	}

	afterHTML := renderBanner(getCaseJSON())
	if !strings.Contains(afterHTML, "Original evidence attached (1 original file)") {
		t.Fatalf("unexpected post-attach banner: %s", afterHTML)
	}

	persisted, err := loaded.Service.GetCase(ctx, human, caseID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.ApprovalState != domain.StatePendingReview || persisted.Facts.VendorName != "Example Grocer Fallback" || len(persisted.Facts.Lines) != 1 {
		t.Fatalf("facts or review state changed on attach: %+v", persisted)
	}
	if len(persisted.Attachments) != 1 || persisted.Attachments[0].SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("attachment hash mismatch: %+v", persisted.Attachments)
	}
	list, _ := loaded.Service.ListCases(ctx, human, records.ListCasesFilter{View: "all", Query: "Example Grocer Fallback"})
	if len(list.Items) != 1 {
		t.Fatalf("expected 1 case (no duplicate), got %d", len(list.Items))
	}
}

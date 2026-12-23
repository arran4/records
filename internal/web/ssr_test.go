package web_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/internal/web"
)

func extractHidden(t *testing.T, body, name string) string {
	t.Helper()
	re := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`)
	m := re.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("hidden input %q not found in HTML", name)
	}
	return m[1]
}

func newSSRTestHandler(t *testing.T) (*records.Records, http.Handler) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		t.Fatal(err)
	}
	wh := web.NewAppHandler(svc, web.Config{CookieSecure: false, MaxUploadBytes: 10 << 20})
	srv := api.NewServer(svc, api.ServerConfig{WebHandler: wh})
	return svc, srv
}

func newSSRTestServer(t *testing.T) (*records.Records, *httptest.Server) {
	t.Helper()
	svc, srv := newSSRTestHandler(t)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return svc, ts
}

func noRedirectHTTPClient(jar http.CookieJar) *http.Client {
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func TestSSRAuthInboxRecordsFragmentsAndPrivacy(t *testing.T) {
	ctx := context.Background()
	svc, ts := newSSRTestServer(t)

	jarA, _ := cookiejar.New(nil)
	hcA := noRedirectHTTPClient(jarA)

	// 1. Fresh DB: GET / redirects to /bootstrap.
	resp, err := hcA.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/bootstrap" {
		t.Fatalf("GET / on fresh DB = %d loc=%q, want 303 /bootstrap", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 2. GET /bootstrap yields form with CSRF; missing CSRF returns 403; valid POST creates admin and redirects to /inbox.
	bResp, err := hcA.Get(ts.URL + "/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	bRaw, _ := io.ReadAll(bResp.Body)
	_ = bResp.Body.Close()
	bCSRF := extractHidden(t, string(bRaw), "csrf_token")

	badResp, err := hcA.PostForm(ts.URL+"/bootstrap", url.Values{
		"csrf_token":   {"wrong"},
		"display_name": {"Alice"},
		"email":        {"alice@example.test"},
		"password":     {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /bootstrap bad CSRF = %d, want 403", badResp.StatusCode)
	}

	okBoot, err := hcA.PostForm(ts.URL+"/bootstrap", url.Values{
		"csrf_token":   {bCSRF},
		"display_name": {"Alice"},
		"email":        {"alice@example.test"},
		"password":     {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = okBoot.Body.Close()
	if okBoot.StatusCode != http.StatusSeeOther || okBoot.Header.Get("Location") != "/inbox" {
		t.Fatalf("POST /bootstrap = %d loc=%q, want 303 /inbox", okBoot.StatusCode, okBoot.Header.Get("Location"))
	}

	// 3. Seed persisted records (Alice private draft, Alice approved filed receipt, Bob private receipt).
	_, _, aliceAcc, err := svc.Login(ctx, "alice@example.test", "password123")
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
	bob := &domain.Actor{AccountID: bobAcc.ID, DisplayName: "Bob", Email: "bob@example.test", Kind: domain.ActorHuman}

	totalA := int64(4250)
	_, err = svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Alice Private Market",
			RecordDate:    "2026-12-20",
			Currency:      "AUD",
			TotalMinor:    &totalA,
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	filedRes, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Alice Filed Bakery",
			RecordDate:    "2026-12-21",
			Currency:      "AUD",
			TotalMinor:    &totalA,
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, alice, filedRes[0].ID, records.ApproveInput{
		BaseRevisionID: filedRes[0].RevisionID,
		SkipAI:         true,
	}); err != nil {
		t.Fatal(err)
	}

	totalB := int64(9900)
	_, err = svc.CaptureCases(ctx, bob, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Bob Secret Shop",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &totalB,
			PaymentStatus: domain.PaymentPaid,
			Itemisation:   "summary_only",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. GET /inbox full page renders Alice's pending receipt, hides Bob's, sets private no-store + Vary, and serves valid fingerprinted fragments.js.
	inResp, err := hcA.Get(ts.URL + "/inbox")
	if err != nil {
		t.Fatal(err)
	}
	inRaw, _ := io.ReadAll(inResp.Body)
	_ = inResp.Body.Close()
	inHTML := string(inRaw)
	if inResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /inbox = %d", inResp.StatusCode)
	}
	if got := inResp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("GET /inbox Cache-Control = %q, want private, no-store", got)
	}
	vary := strings.Join(inResp.Header.Values("Vary"), ", ")
	if !strings.Contains(vary, "Cookie") || !strings.Contains(vary, "X-Records-Fragment") {
		t.Fatalf("GET /inbox Vary = %q, want Cookie and X-Records-Fragment", vary)
	}
	if !strings.Contains(inHTML, "Alice Private Market") || !strings.Contains(inHTML, "AUD 42.50") {
		t.Fatalf("GET /inbox missing Alice pending receipt")
	}
	if strings.Contains(inHTML, "Bob Secret Shop") {
		t.Fatalf("GET /inbox leaked Bob private receipt to Alice")
	}

	fragJSRe := regexp.MustCompile(`<script type="module" src="(/assets/fragments\.[0-9a-f]{64}\.js)"></script>`)
	fm := fragJSRe.FindStringSubmatch(inHTML)
	if len(fm) != 2 {
		t.Fatalf("expected fingerprinted fragments.js tag in /inbox HTML")
	}
	jsResp, err := http.Get(ts.URL + fm[1])
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, _ := io.ReadAll(jsResp.Body)
	_ = jsResp.Body.Close()
	sum := sha256.Sum256(jsBytes)
	digest := hex.EncodeToString(sum[:])
	if jsResp.StatusCode != http.StatusOK || !strings.Contains(fm[1], "."+digest+".") || jsResp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("fragments.js asset check failed: status=%d url=%s digest=%s cc=%q", jsResp.StatusCode, fm[1], digest, jsResp.Header.Get("Cache-Control"))
	}

	// Test scripts must never be served.
	if mjsResp, err := http.Get(ts.URL + "/assets/fragments.test.mjs"); err == nil {
		_ = mjsResp.Body.Close()
		if mjsResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /assets/fragments.test.mjs = %d, want 404", mjsResp.StatusCode)
		}
	}

	// 5. Fragment request for /records with filter returns fragment HTML ONLY (no doctype).
	fReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/records?q=Bakery", nil)
	fReq.Header.Set("X-Records-Fragment", "main")
	fResp, err := hcA.Do(fReq)
	if err != nil {
		t.Fatal(err)
	}
	fRaw, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	fHTML := string(fRaw)
	if fResp.StatusCode != http.StatusOK || fResp.Header.Get("X-Records-Fragment") != "main" {
		t.Fatalf("fragment /records failed: status=%d hdr=%q", fResp.StatusCode, fResp.Header.Get("X-Records-Fragment"))
	}
	if strings.Contains(strings.ToLower(fHTML), "<!doctype html>") {
		t.Fatalf("fragment response must not include full document doctype")
	}
	if !strings.Contains(fHTML, "Alice Filed Bakery") || strings.Contains(fHTML, "Bob Secret Shop") {
		t.Fatalf("unexpected fragment /records content: %s", fHTML)
	}

	// 6. /uncategorized shows private records only.
	uResp, err := hcA.Get(ts.URL + "/uncategorized?tab=records")
	if err != nil {
		t.Fatal(err)
	}
	uRaw, _ := io.ReadAll(uResp.Body)
	_ = uResp.Body.Close()
	if !strings.Contains(string(uRaw), "Alice Filed Bakery") || strings.Contains(string(uRaw), "Bob Secret Shop") {
		t.Fatalf("unexpected /uncategorized content")
	}

	// 7. Unknown path returns real 404 (not SPA 200 HTML).
	nfResp, err := hcA.Get(ts.URL + "/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	_ = nfResp.Body.Close()
	if nfResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /does-not-exist = %d, want 404", nfResp.StatusCode)
	}

	// 8. Logout clears session; invalid login returns 401; valid login preserves /?case=...&action=attach deep link.
	logoutCSRF := extractHidden(t, inHTML, "csrf_token")
	loResp, err := hcA.PostForm(ts.URL+"/logout", url.Values{"csrf_token": {logoutCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	_ = loResp.Body.Close()
	if loResp.StatusCode != http.StatusSeeOther || loResp.Header.Get("Location") != "/login" {
		t.Fatalf("POST /logout = %d loc=%q", loResp.StatusCode, loResp.Header.Get("Location"))
	}

	dlTarget := "/?case=" + filedRes[0].ID + "&action=attach"
	unauthDL, err := hcA.Get(ts.URL + dlTarget)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthDL.Body.Close()
	if unauthDL.StatusCode != http.StatusSeeOther || !strings.HasPrefix(unauthDL.Header.Get("Location"), "/login?next=") {
		t.Fatalf("unauth deep link = %d loc=%q", unauthDL.StatusCode, unauthDL.Header.Get("Location"))
	}

	loginPageResp, err := hcA.Get(ts.URL + unauthDL.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	lpRaw, _ := io.ReadAll(loginPageResp.Body)
	_ = loginPageResp.Body.Close()
	lCSRF := html.UnescapeString(extractHidden(t, string(lpRaw), "csrf_token"))
	lNext := html.UnescapeString(extractHidden(t, string(lpRaw), "next"))

	badLogin, err := hcA.PostForm(ts.URL+"/login", url.Values{
		"csrf_token": {lCSRF},
		"next":       {lNext},
		"email":      {"alice@example.test"},
		"password":   {"wrong-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = badLogin.Body.Close()
	if badLogin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid login = %d, want 401", badLogin.StatusCode)
	}

	goodLogin, err := hcA.PostForm(ts.URL+"/login", url.Values{
		"csrf_token": {lCSRF},
		"next":       {lNext},
		"email":      {"alice@example.test"},
		"password":   {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = goodLogin.Body.Close()
	if goodLogin.StatusCode != http.StatusSeeOther || goodLogin.Header.Get("Location") != dlTarget {
		t.Fatalf("login redirect = %d loc=%q, want 303 %q", goodLogin.StatusCode, goodLogin.Header.Get("Location"), dlTarget)
	}
}

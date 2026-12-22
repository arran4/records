package web_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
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

func TestStaticAssetFingerprintsAndNotFound(t *testing.T) {
	_, ts := newSSRTestServer(t)

	// GET /login renders fingerprinted styles.css with immutable cache/ETag/304 contract.
	resp, err := http.Get(ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", resp.StatusCode)
	}
	cssRe := regexp.MustCompile(`<link rel="stylesheet" href="(/assets/styles\.[0-9a-f]{64}\.css)">`)
	cssMatch := cssRe.FindStringSubmatch(string(raw))
	if len(cssMatch) != 2 {
		t.Fatalf("expected fingerprinted stylesheet link in /login HTML: %s", string(raw))
	}

	cssURL := cssMatch[1]
	rec, err := http.Get(ts.URL + cssURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(rec.Body)
	_ = rec.Body.Close()
	if rec.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", cssURL, rec.StatusCode)
	}
	if got := rec.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("GET %s Cache-Control = %q", cssURL, got)
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	if !strings.Contains(cssURL, "."+digest+".") || rec.Header.Get("ETag") != `"`+digest+`"` {
		t.Fatalf("GET %s digest mismatch: digest=%s etag=%q", cssURL, digest, rec.Header.Get("ETag"))
	}
	req304, _ := http.NewRequest(http.MethodGet, ts.URL+cssURL, nil)
	req304.Header.Set("If-None-Match", `"`+digest+`"`)
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("GET %s If-None-Match = %d, want 304", cssURL, resp304.StatusCode)
	}

	// Raw/obsolete/test paths must return 404 (never fall back to SPA HTML).
	for _, p := range []string{
		"/app",
		"/app.js",
		"/helpers.js",
		"/api.js",
		"/assets/fragments.test.mjs",
		"/assets/styles.css",
		"/assets/styles.0000000000000000000000000000000000000000000000000000000000000000.css",
	} {
		r, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, r.StatusCode)
		}
	}
}

func TestWebScenarioIntegration(t *testing.T) {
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

	apiSrv := api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		WebHandler:     web.NewAppHandler(loaded.Service, web.Config{MaxUploadBytes: 50 << 20}),
	})
	ts := httptest.NewServer(apiSrv)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	u := loaded.Spec.Users[0]
	loginSSR(t, hc, ts.URL, u.Email, u.Password)

	// Inbox renders fingerprinted fragments.js and styles.css with exact immutable digests.
	_, inboxHTML := getCSRF(t, hc, ts.URL+"/inbox")
	for _, pat := range []string{
		`/assets/styles\.[0-9a-f]{64}\.css`,
		`/assets/fragments\.[0-9a-f]{64}\.js`,
	} {
		m := regexp.MustCompile(pat).FindString(inboxHTML)
		if m == "" {
			t.Fatalf("expected asset matching %s in /inbox HTML", pat)
		}
		aResp, err := http.Get(ts.URL + m)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(aResp.Body)
		_ = aResp.Body.Close()
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		if aResp.StatusCode != http.StatusOK || !strings.Contains(m, "."+digest+".") || aResp.Header.Get("ETag") != `"`+digest+`"` {
			t.Fatalf("asset %s integrity mismatch: status=%d digest=%s etag=%q", m, aResp.StatusCode, digest, aResp.Header.Get("ETag"))
		}
	}

	// Verify fragment JS unit tests pass.
	if nodePath, err := exec.LookPath("node"); err == nil {
		cmd := exec.Command(nodePath, "--test", "static/fragments.test.mjs")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node --test static/fragments.test.mjs failed: %v\n%s", err, out)
		}
	}
}

func TestSSRValidationWarningsAndAttachDeepLink(t *testing.T) {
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

	total := int64(1850)
	created, err := svc.CaptureCases(ctx, alice, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeUncategorized},
		Facts: &domain.RecordFacts{
			DocumentKind:  domain.KindReceipt,
			VendorName:    "Warn Cafe",
			RecordDate:    "2026-12-22",
			Currency:      "AUD",
			TotalMinor:    &total,
			PaymentStatus: domain.PaymentPaid,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := created[0].ID

	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	loginSSR(t, hc, ts.URL, "alice@example.test", "password123")

	// Legacy deep link redirects to /records/{id}?attach=1 with attach banner visible.
	dl, err := hc.Get(ts.URL + "/?case=" + rid + "&action=attach")
	if err != nil {
		t.Fatal(err)
	}
	_ = dl.Body.Close()
	if dl.StatusCode != http.StatusSeeOther || dl.Header.Get("Location") != "/records/"+rid+"?attach=1" {
		t.Fatalf("unexpected deep link redirect: %d %q", dl.StatusCode, dl.Header.Get("Location"))
	}
	csrf, detailHTML := getCSRF(t, hc, ts.URL+dl.Header.Get("Location"))
	if !strings.Contains(detailHTML, "Advisory completeness warnings") || !strings.Contains(detailHTML, "missing_line_items") {
		t.Fatalf("expected advisory completeness warning in SSR record detail")
	}
	if strings.Contains(detailHTML, "Validation clean.") {
		t.Fatalf("must not display Validation clean when advisory warnings exist")
	}
	if !strings.Contains(detailHTML, "Original receipt missing.") {
		t.Fatalf("expected missing original receipt banner")
	}

	// Upload original bytes via native multipart form; SHA-256 preserved verbatim.
	orig := []byte("verbatim-original-receipt-bytes")
	origSum := sha256.Sum256(orig)
	origSHA := hex.EncodeToString(origSum[:])
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", csrf)
	_ = mw.WriteField("base_revision_id", created[0].RevisionID)
	fw, _ := mw.CreateFormFile("file", "receipt.txt")
	_, _ = fw.Write(orig)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/records/"+rid+"/attachments", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	aResp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = aResp.Body.Close()
	if aResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST attachments = %d", aResp.StatusCode)
	}
	updated, err := svc.GetCase(ctx, alice, rid)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Attachments) != 1 || updated.Attachments[0].SHA256 != origSHA {
		t.Fatalf("expected SHA-256 %s, got %+v", origSHA, updated.Attachments)
	}
}

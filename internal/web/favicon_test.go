package web_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records"
)

func TestFaviconFingerprintAndPublicRoutes(t *testing.T) {
	svc, ts := newSSRTestServer(t)
	jar, _ := cookiejar.New(nil)
	hc := noRedirectHTTPClient(jar)
	link := regexp.MustCompile(`<link rel="icon" type="image/svg\+xml" href="(/assets/favicon\.([0-9a-f]{64})\.svg)">`)
	readPage := func(path string) []byte {
		t.Helper()
		resp, err := hc.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status=%d, err=%v", path, resp.StatusCode, err)
		}
		return body
	}
	icon := link.FindSubmatch(readPage("/bootstrap"))
	if len(icon) != 3 {
		t.Fatal("bootstrap has no fingerprinted favicon")
	}
	iconURL, digest := string(icon[1]), string(icon[2])
	if _, err := svc.Bootstrap(context.Background(), records.BootstrapInput{
		DisplayName: "Owner", Email: "owner@example.test", Password: "synthetic-password",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readPage("/login")), iconURL) {
		t.Fatal("login favicon differs from bootstrap")
	}
	for _, alias := range []string{"/favicon.ico", "/favicon.svg"} {
		resp, err := http.Get(ts.URL + alias)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		sum := sha256.Sum256(body)
		if err != nil || resp.StatusCode != http.StatusOK || resp.Request.URL.Path != iconURL ||
			hex.EncodeToString(sum[:]) != digest || resp.Header.Get("ETag") != `"`+digest+`"` ||
			resp.Header.Get("Content-Type") != "image/svg+xml" ||
			resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Fatalf("GET %s: status=%d, URL=%s, headers=%v, err=%v", alias, resp.StatusCode, resp.Request.URL.Path, resp.Header, err)
		}
		resp, err = hc.Get(ts.URL + alias)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Cache-Control") != "no-cache" {
			t.Fatalf("mutable alias cached: %d %v", resp.StatusCode, resp.Header)
		}
	}
	req, err := http.NewRequest(http.MethodGet, ts.URL+iconURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", `"`+digest+`"`)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("favicon conditional GET = %d", resp.StatusCode)
	}

	loginSSR(t, hc, ts.URL, "owner@example.test", "synthetic-password")
	if !strings.Contains(string(readPage("/inbox")), iconURL) {
		t.Fatal("authenticated layout lacks matching favicon")
	}
}

package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/arran4/records/internal/api"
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
		if etag == "" {
			t.Fatalf("GET %s missing ETag", urlPath)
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

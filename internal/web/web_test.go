package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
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
	if !strings.Contains(html, `<script type="module" src="/app.js"></script>`) {
		t.Fatalf("expected module script tag in output: %s", html)
	}

	for _, marker := range []string{`<template id="ai-connections-start">`, "Connect with browser sign-in", "Create a scoped API key"} {
		if !strings.Contains(html, marker) {
			t.Errorf("missing rendered AI Connections component marker %q", marker)
		}
	}

	h := web.NewHandler()
	for _, asset := range []string{"/", "/helpers.js", "/app.js", "/api.js", "/styles.css"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, asset, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", asset, rec.Code)
		}
	}
	for _, reserved := range []string{"/api/v1/cases", "/mcp", "/openapi.yaml", "/healthz", "/helpers.test.mjs"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, reserved, nil)
		h.ServeHTTP(rec, req)
		if reserved == "/helpers.test.mjs" {
			// Falls back to SPA shell rather than serving test script.
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<div id="root"></div>`) {
				t.Fatalf("GET %s expected SPA shell fallback, got %d", reserved, rec.Code)
			}
			continue
		}
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404 from bare web handler", reserved, rec.Code)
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

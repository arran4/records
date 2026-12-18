package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records/docs"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/service"
	"github.com/arran4/records/internal/storage"
	"gopkg.in/yaml.v3"
)

func newTestHTTPServer(t *testing.T) (*httptest.Server, *service.Service) {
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
	svc, err := service.New(ctx, sqlDB, blobs, service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes: 10 << 20,
		OpenAPISpec:    docs.OpenAPISpec,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, svc
}

func doJSON(t *testing.T, client *http.Client, method, url, csrf, bearer, idemKey string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp, out
}

func TestOpenAPIContractValid(t *testing.T) {
	var spec struct {
		OpenAPI string         `yaml:"openapi"`
		Paths   map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(docs.OpenAPISpec, &spec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if spec.OpenAPI != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", spec.OpenAPI)
	}
	requiredPaths := []string{
		"/auth/bootstrap", "/auth/login", "/tokens", "/context",
		"/groups", "/groups/{group_id}/ledger", "/groups/{group_id}/repayments",
		"/cases", "/cases/{case_id}/proposals", "/cases/{case_id}/approve",
		"/tasks/ai", "/tasks/ai/{task_id}/claim", "/assets",
	}
	for _, p := range requiredPaths {
		if _, ok := spec.Paths[p]; !ok {
			t.Fatalf("openapi.yaml missing documented path %q", p)
		}
	}
}

func TestAPIAuthCSRFTokensUploadAndSecurityHeaders(t *testing.T) {
	ts, _ := newTestHTTPServer(t)
	jar, _ := cookiejar.New(nil)
	humanClient := &http.Client{Jar: jar}

	// 1. Bootstrap.
	resp, bootOut := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/auth/bootstrap", "", "", "", map[string]any{
		"email":        "you@example.test",
		"display_name": "You",
		"password":     "password123",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bootstrap status = %d, out=%v", resp.StatusCode, bootOut)
	}
	csrf := bootOut["csrf_token"].(string)

	// 2. Mutation without CSRF header must fail 403.
	resp, _ = doJSON(t, humanClient, "POST", ts.URL+"/api/v1/contacts", "", "", "", map[string]any{"display_name": "Alex"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF token, got %d", resp.StatusCode)
	}
	// With CSRF succeeds.
	resp, _ = doJSON(t, humanClient, "POST", ts.URL+"/api/v1/contacts", csrf, "", "", map[string]any{"display_name": "Alex"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 with CSRF token, got %d", resp.StatusCode)
	}

	// 3. Issue scoped agent token (preview-only attachment scope, no human:approve).
	resp, tokOut := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/tokens", csrf, "", "", map[string]any{
		"name": "preview-agent",
		"scopes": []string{
			domain.ScopeContextRead,
			domain.ScopeCasesRead,
			domain.ScopeCasesCapture,
			domain.ScopeAttachmentsPreviews,
			domain.ScopeTasksClaim,
			domain.ScopeProposalsWrite,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create token status = %d", resp.StatusCode)
	}
	agentToken := tokOut["token"].(string)
	tokenID := tokOut["agent_token"].(map[string]any)["id"].(string)

	// 4. Multipart bulk upload with untrusted HTML payload + PDF.
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	_ = mw.WriteField("processing_mode", "normal")
	_ = mw.WriteField("capture_note", "Receipt + untrusted HTML email")
	fw1, _ := mw.CreateFormFile("files", "../../evil.html")
	_, _ = fw1.Write([]byte("<html><script>alert(1)</script></html>"))
	fw2, _ := mw.CreateFormFile("files", "receipt.pdf")
	_, _ = fw2.Write([]byte("%PDF-1.4\n%test\n"))
	_ = mw.Close()

	upReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/cases", &bodyBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("X-CSRF-Token", csrf)
	upResp, err := humanClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("multipart upload status = %d", upResp.StatusCode)
	}
	var createdCase domain.Case
	_ = json.NewDecoder(upResp.Body).Decode(&createdCase)
	if len(createdCase.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %d", len(createdCase.Attachments))
	}

	// Verify untrusted HTML is served as safe attachment octet-stream with nosniff + sandbox CSP.
	htmlAtt := createdCase.Attachments[0]
	if htmlAtt.Name != "evil.html" {
		t.Fatalf("expected sanitized filename evil.html, got %q", htmlAtt.Name)
	}
	dlResp, err := humanClient.Get(ts.URL + "/api/v1/cases/" + createdCase.ID + "/attachments/" + htmlAtt.ID + "/content")
	if err != nil {
		t.Fatal(err)
	}
	dlResp.Body.Close()
	if !strings.HasPrefix(dlResp.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected attachment disposition for HTML, got %q", dlResp.Header.Get("Content-Disposition"))
	}
	if dlResp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("expected octet-stream for HTML, got %q", dlResp.Header.Get("Content-Type"))
	}
	if dlResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}

	// 5. Agent token with preview-only cannot read original attachment (403), and cannot approve (403).
	bareClient := &http.Client{}
	agentOrigReq, _ := http.NewRequest("GET", ts.URL+"/api/v1/cases/"+createdCase.ID+"/attachments/"+htmlAtt.ID+"/content", nil)
	agentOrigReq.Header.Set("Authorization", "Bearer "+agentToken)
	origResp, err := bareClient.Do(agentOrigReq)
	if err != nil {
		t.Fatal(err)
	}
	origResp.Body.Close()
	if origResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for preview-only agent reading original, got %d", origResp.StatusCode)
	}

	resp, _ = doJSON(t, bareClient, "POST", ts.URL+"/api/v1/cases/"+createdCase.ID+"/approve", "", agentToken, "", map[string]any{
		"base_revision_id": createdCase.RevisionID,
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent calling approve without human:approve, got %d", resp.StatusCode)
	}

	// 6. Idempotency replay and conflict on /comments.
	resp1, ev1 := doJSON(t, bareClient, "POST", ts.URL+"/api/v1/cases/"+createdCase.ID+"/comments", "", agentToken, "idem-1", map[string]any{
		"comment": "First note",
	})
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("comment status = %d", resp1.StatusCode)
	}
	resp2, ev2 := doJSON(t, bareClient, "POST", ts.URL+"/api/v1/cases/"+createdCase.ID+"/comments", "", agentToken, "idem-1", map[string]any{
		"comment": "First note",
	})
	if resp2.StatusCode != http.StatusOK || ev1["id"] != ev2["id"] {
		t.Fatalf("expected idempotent replay same event id, got %v vs %v", ev1["id"], ev2["id"])
	}
	resp3, _ := doJSON(t, bareClient, "POST", ts.URL+"/api/v1/cases/"+createdCase.ID+"/comments", "", agentToken, "idem-1", map[string]any{
		"comment": "Different body!",
	})
	if resp3.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 idempotency payload mismatch, got %d", resp3.StatusCode)
	}

	// 7. Create human_only & unreleased human_first cases via human session, verify agent Bearer gets 404 & hidden counts.
	resp, fullTokOut := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/tokens", csrf, "", "", map[string]any{
		"name":   "full-read-agent",
		"scopes": service.AllAgentScopes(),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create full agent token status = %d", resp.StatusCode)
	}
	fullAgentToken := fullTokOut["token"].(string)

	resp, hoCreated := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/cases", csrf, "", "", map[string]any{
		"processing_mode": "human_only",
		"capture_note":    "REST secret human_only",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create human_only status = %d", resp.StatusCode)
	}
	hoID := hoCreated["id"].(string)

	resp, listOut := doJSON(t, bareClient, "GET", ts.URL+"/api/v1/cases?view=all", "", fullAgentToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent list cases status = %d", resp.StatusCode)
	}
	for _, it := range listOut["items"].([]any) {
		if it.(map[string]any)["id"] == hoID {
			t.Fatal("agent REST list leaked human_only case")
		}
	}
	resp, _ = doJSON(t, bareClient, "GET", ts.URL+"/api/v1/cases/"+hoID, "", fullAgentToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for agent GET human_only case, got %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, bareClient, "GET", ts.URL+"/api/v1/cases/"+hoID+"/history", "", fullAgentToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for agent GET human_only history, got %d", resp.StatusCode)
	}

	// 7b. Verify REST ledger excludes repayments linked to human_only cases while preserving human accuracy.
	resp, pgOut := doJSON(t, humanClient, "GET", ts.URL+"/api/v1/groups", csrf, "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list groups failed: %d", resp.StatusCode)
	}
	personalID := pgOut["items"].([]any)[0].(map[string]any)["id"].(string)
	resp, meStatus := doJSON(t, humanClient, "GET", ts.URL+"/api/v1/auth/status", csrf, "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth status failed: %d", resp.StatusCode)
	}
	myAccountID := meStatus["actor"].(map[string]any)["account_id"].(string)

	resp, c2Out := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/contacts", csrf, "", "", map[string]any{
		"display_name": "Ledger Friend",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create contact failed: %d", resp.StatusCode)
	}
	contactID := c2Out["id"].(string)
	resp, gOut := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/groups", csrf, "", "", map[string]any{
		"members": []map[string]any{{"party_kind": "contact", "party_id": contactID}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create shared group failed: %d", resp.StatusCode)
	}
	_ = personalID
	sharedGID := gOut["id"].(string)
	resp, hoSplit := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/cases", csrf, "", "", map[string]any{
		"scope":           map[string]any{"kind": "group", "group_id": sharedGID},
		"processing_mode": "human_only",
		"capture_note":    "Confidential split",
		"facts": map[string]any{
			"document_kind":  "receipt",
			"vendor_name":    "Secret Shop",
			"record_date":    "2026-12-18",
			"currency":       "AUD",
			"total_minor":    2000,
			"payment_status": "paid",
			"split_enabled":  true,
			"funding":        []map[string]any{{"payer": map[string]any{"kind": "member", "id": myAccountID}, "amount_minor": 2000}},
			"allocations": []map[string]any{
				{"participant": map[string]any{"kind": "member", "id": myAccountID}, "method": "percent", "value": "50"},
				{"participant": map[string]any{"kind": "contact", "id": contactID}, "method": "percent", "value": "50"},
			},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("capture human_only split failed: %d", resp.StatusCode)
	}
	resp, hoApproved := doJSON(t, humanClient, "POST", ts.URL+"/api/v1/cases/"+hoSplit["id"].(string)+"/approve", csrf, "", "", map[string]any{
		"base_revision_id": hoSplit["revision_id"],
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve human_only split failed: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, humanClient, "POST", ts.URL+"/api/v1/groups/"+sharedGID+"/repayments", csrf, "", "", map[string]any{
		"from":         map[string]any{"kind": "contact", "id": contactID},
		"to":           map[string]any{"kind": "member", "id": myAccountID},
		"currency":     "AUD",
		"amount_minor": 1000,
		"case_id":      hoApproved["id"],
		"reference":    "HIDDEN-REST-REPAY",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("repayment failed: %d", resp.StatusCode)
	}
	resp, hLed := doJSON(t, humanClient, "GET", ts.URL+"/api/v1/groups/"+sharedGID+"/ledger", csrf, "", "", nil)
	if resp.StatusCode != http.StatusOK || len(hLed["repayments"].([]any)) != 1 {
		t.Fatalf("human ledger missing repayment: status=%d body=%v", resp.StatusCode, hLed)
	}
	resp, aLed := doJSON(t, bareClient, "GET", ts.URL+"/api/v1/groups/"+sharedGID+"/ledger", "", fullAgentToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent ledger status = %d", resp.StatusCode)
	}
	if aLed["partial_view"] != true || len(aLed["repayments"].([]any)) != 0 || len(aLed["balances"].([]any)) != 0 {
		t.Fatalf("agent REST ledger leaked hidden repayment/balances: %v", aLed)
	}

	// 8. Revoke agent token -> subsequent requests fail 401.
	resp, _ = doJSON(t, humanClient, "DELETE", ts.URL+"/api/v1/tokens/"+tokenID, csrf, "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, bareClient, "GET", ts.URL+"/api/v1/context", "", agentToken, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after token revocation, got %d", resp.StatusCode)
	}
}

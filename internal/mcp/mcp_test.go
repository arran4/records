package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/scenario"
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(clone)
}

func setupMCPFixture(t *testing.T) (*records.Records, *domain.Actor, string, *httptest.Server) {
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
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email:       "owner@example.test",
		DisplayName: "Owner",
		Password:    "password123",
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
	rawTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name: "mcp-e2e",
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(svc, api.ServerConfig{
		MCPHandler: mcpserver.NewHTTPHandler(svc),
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	return svc, human, rawTok, ts
}

func callToolJSON(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool %s protocol error: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool %s tool error: %+v", name, res.Content)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	var out map[string]any
	if err := json.Unmarshal([]byte(txt), &out); err != nil {
		t.Fatalf("unmarshal %s output (%s): %v", name, txt, err)
	}
	return out
}

func TestMCPStreamableHTTPFullLoop(t *testing.T) {
	svc, human, rawTok, ts := setupMCPFixture(t)
	ctx := context.Background()

	// Unauthenticated /mcp must return 401.
	unauthResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /mcp, got %d", unauthResp.StatusCode)
	}

	// Create a human_only case to verify MCP client never sees or proposes on it.
	hoCases, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		ProcessingMode: domain.ModeHumanOnly,
		CaptureNote:    "Confidential human-only document",
	})
	if err != nil {
		t.Fatal(err)
	}
	hoCase := hoCases[0]

	// Connect real MCP client over StreamableClientTransport with Bearer auth.
	client := mcp.NewClient(&mcp.Implementation{Name: "test-mcp-client", Version: "0.1.0"}, nil)
	httpClient := &http.Client{
		Transport: &bearerTransport{token: rawTok, base: http.DefaultTransport},
	}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             ts.URL + "/mcp",
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP StreamableClientTransport: %v", err)
	}
	defer session.Close()

	// 1. List tools and context.
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(toolsRes.Tools) < 10 {
		t.Fatalf("expected at least 10 MCP tools, got %d", len(toolsRes.Tools))
	}
	ctxOut := callToolJSON(t, session, "records_get_context", map[string]any{})
	if len(ctxOut["groups"].([]any)) == 0 {
		t.Fatal("expected seeded Personal group in context")
	}
	personalID := ctxOut["groups"].([]any)[0].(map[string]any)["id"].(string)

	// 2. Capture case via MCP with text receipt + PDF attachment.
	capOut := callToolJSON(t, session, "records_capture_case", map[string]any{
		"processing_mode": "normal",
		"capture_note":    "MCP captured Bunnings drill",
		"files": []any{
			map[string]any{"filename": "receipt.txt", "mime_type": "text/plain", "text": "BUNNINGS RINGWOOD\nCordless Drill 249.00 AUD"},
			map[string]any{"filename": "warranty.pdf", "mime_type": "application/pdf", "text": "%PDF-1.4\n%Warranty"},
		},
	})
	cObj := capOut["cases"].([]any)[0].(map[string]any)
	caseID := cObj["id"].(string)

	// 3. List AI tasks -> must see only the normal case (NOT human_only).
	tasksOut := callToolJSON(t, session, "records_list_ai_tasks", map[string]any{})
	items := tasksOut["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 AI task, got %d", len(items))
	}
	taskID := items[0].(map[string]any)["task"].(map[string]any)["id"].(string)

	// 4. Claim AI task.
	claimed := callToolJSON(t, session, "records_claim_ai_task", map[string]any{"task_id": taskID})
	leaseID := claimed["task"].(map[string]any)["lease_id"].(string)
	revID := claimed["case"].(map[string]any)["revision_id"].(string)
	attID := claimed["case"].(map[string]any)["attachments"].([]any)[0].(map[string]any)["id"].(string)

	// 5. Read attachment via MCP.
	attOut := callToolJSON(t, session, "records_read_attachment", map[string]any{
		"case_id":       caseID,
		"attachment_id": attID,
	})
	if !strings.Contains(attOut["text"].(string), "BUNNINGS") {
		t.Fatalf("unexpected attachment text: %v", attOut)
	}

	// 6. Submit proposal with asset suggestion.
	propOut := callToolJSON(t, session, "records_submit_proposal", map[string]any{
		"case_id":          caseID,
		"base_revision_id": revID,
		"lease_id":         leaseID,
		"suggested_scope":  map[string]any{"kind": "group", "group_id": personalID},
		"model":            "mcp-test-model",
		"facts": map[string]any{
			"document_kind":        "receipt",
			"vendor_name":          "Bunnings",
			"vendor_location_name": "Ringwood",
			"record_date":          "2026-12-13",
			"currency":             "AUD",
			"total_minor":          24900,
			"payment_status":       "paid",
			"lines": []any{
				map[string]any{"id": "drill-1", "description": "Cordless drill", "line_total_minor": 24900},
			},
			"asset_proposals": []any{
				map[string]any{
					"line_id":        "drill-1",
					"promote":        true,
					"name":           "Cordless drill",
					"owner":          map[string]any{"kind": "unknown"},
					"warranty_until": "2031-12-13",
				},
			},
		},
		"comment": "Proposed Bunnings drill + warranty asset.",
	})
	propRev := propOut["revision_id"].(string)

	// 7. Human moves scope to Personal and approves -> asset promoted!
	moved, err := svc.MoveCaseScope(ctx, human, caseID, records.MoveCaseScopeInput{
		BaseRevisionID: propRev,
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: personalID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, human, moved.ID, records.ApproveInput{BaseRevisionID: moved.RevisionID}); err != nil {
		t.Fatal(err)
	}

	// 8. MCP records_list_assets returns the promoted asset.
	assetsOut := callToolJSON(t, session, "records_list_assets", map[string]any{})
	if len(assetsOut["items"].([]any)) != 1 {
		t.Fatalf("expected 1 asset via MCP, got %v", assetsOut)
	}

	// 9. Verify human_only case cannot be searched, read, or proposed via MCP.
	searchOut := callToolJSON(t, session, "records_search_cases", map[string]any{"view": "all"})
	for _, item := range searchOut["items"].([]any) {
		if item.(map[string]any)["id"] == hoCase.ID {
			t.Fatal("MCP records_search_cases leaked human_only case")
		}
	}
	for _, check := range []struct {
		tool string
		args map[string]any
	}{
		{"records_get_case", map[string]any{"case_id": hoCase.ID}},
		{"records_get_context", map[string]any{"case_id": hoCase.ID}},
		{"records_submit_proposal", map[string]any{
			"case_id":          hoCase.ID,
			"base_revision_id": hoCase.RevisionID,
			"facts":            map[string]any{"document_kind": "document"},
		}},
	} {
		hoRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: check.tool, Arguments: check.args})
		if err != nil {
			t.Fatal(err)
		}
		if !hoRes.IsError {
			t.Fatalf("expected tool error when MCP agent calls %s on human_only case", check.tool)
		}
	}
}

func TestMCPStdioInMemoryTransport(t *testing.T) {
	svc, _, rawTok, _ := setupMCPFixture(t)
	ctx := context.Background()
	actor, err := svc.AuthenticateBearerToken(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}

	srv := mcpserver.NewServer(svc)
	cTransport, sTransport := mcp.NewInMemoryTransports()

	serverCtx, cancel := context.WithCancel(api.WithActor(ctx, actor))
	defer cancel()
	go func() {
		_ = srv.Run(serverCtx, sTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-sim-client", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, cTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	out := callToolJSON(t, session, "records_get_context", map[string]any{})
	if len(out["groups"].([]any)) == 0 {
		t.Fatal("expected groups over stdio/in-memory MCP transport")
	}
}

func TestMCPRestRestrictedPagination(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadArchive(filepath.Join("..", "..", "testdata", "scenarios", "05_restricted_pagination_and_ledger.txtar"))
	if err != nil {
		t.Fatalf("LoadArchive: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	defer loaded.Cleanup()

	rawTok := loaded.Tokens["restricted_agent"].RawToken
	srv := httptest.NewServer(api.NewServer(loaded.Service, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		MCPHandler:     mcpserver.NewHTTPHandler(loaded.Service),
	}))
	defer srv.Close()

	hc := &http.Client{}
	cursor := ""
	restIDs := map[string]bool{}
	for page := 1; page <= 5; page++ {
		u := srv.URL + "/api/v1/cases?view=all&limit=2"
		if cursor != "" {
			u += "&cursor=" + cursor
		}
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("Authorization", "Bearer "+rawTok)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Items      []domain.Case `json:"items"`
			NextCursor *string       `json:"next_cursor"`
			Counts     struct {
				AllActive int `json:"all_active"`
			} `json:"counts"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			_ = resp.Body.Close()
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if body.Counts.AllActive != 4 {
			t.Fatalf("REST page %d Counts.AllActive = %d, want 4", page, body.Counts.AllActive)
		}
		for _, it := range body.Items {
			restIDs[it.ID] = true
		}
		if body.NextCursor == nil {
			break
		}
		cursor = *body.NextCursor
	}
	if len(restIDs) != 4 {
		t.Fatalf("REST pagination collected %d unique cases, want 4", len(restIDs))
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "page-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerTransport{token: rawTok, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP: %v", err)
	}
	defer func() { _ = session.Close() }()

	mcpIDs := map[string]bool{}
	mcpCursor := ""
	for page := 1; page <= 5; page++ {
		args := map[string]any{"view": "all", "limit": 2}
		if mcpCursor != "" {
			args["cursor"] = mcpCursor
		}
		out := callToolJSON(t, session, "records_search_cases", args)
		items := out["items"].([]any)
		for _, it := range items {
			id := it.(map[string]any)["id"].(string)
			if !restIDs[id] {
				t.Fatalf("MCP leaked unexpected case %s", id)
			}
			mcpIDs[id] = true
		}
		nc, hasNC := out["next_cursor"].(string)
		if !hasNC || nc == "" {
			break
		}
		mcpCursor = nc
	}
	if len(mcpIDs) != 4 {
		t.Fatalf("MCP pagination collected %d cases, want 4", len(mcpIDs))
	}
}

func TestMCPSkillResourceAndLargeAttachmentFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "records.db")
	blobsDir := filepath.Join(tmp, "blobs")

	sqlDB, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := storage.New(blobsDir, 50<<20)
	if err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{})
	if err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()

	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{Email: "owner@phone.test", DisplayName: "Owner", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
		Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: true,
	}
	rawTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:   "gemini-worker",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prevOnlyTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:   "preview-worker",
		Scopes: []string{domain.ScopeCasesRead, domain.ScopeAttachmentsPreviews},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Capture a realistic >5 MiB phone photograph (6 MiB JPEG header + binary + trailing bytes) + small derived preview.
	largeOrig := make([]byte, 6*1024*1024)
	copy(largeOrig, []byte("\xff\xd8\xff\xe0PHONE-JPEG-HEADER"))
	copy(largeOrig[len(largeOrig)-12:], []byte("TRAILING  \r\n"))

	captured, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Phone upload from store",
		Files: []records.CaptureFileInput{
			{Filename: "phone_receipt.jpg", DeclaredMime: "image/jpeg", Reader: bytes.NewReader(largeOrig)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := captured[0]
	origAtt := c.Attachments[0]
	prevAtt, err := svc.AttachFile(ctx, human, records.AttachFileInput{
		CaseID:        c.ID,
		Role:          storage.RolePreview,
		DerivedFromID: origAtt.ID,
		Filename:      "phone_receipt_preview.jpg",
		DeclaredMime:  "image/jpeg",
		Reader:        bytes.NewReader([]byte("\xff\xd8\xffSMALL-PREVIEW")),
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.NewServer(svc, api.ServerConfig{
		MaxUploadBytes: 50 << 20,
		MCPHandler:     mcpserver.NewHTTPHandler(svc),
	}))
	defer srv.Close()

	// Unauthenticated & bad Bearer token must fail 401 on /mcp.
	for _, hdr := range []string{"", "Bearer invalid-token-value"} {
		req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`))
		req.Header.Set("Content-Type", "application/json")
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q expected 401 on /mcp, got %d", hdr, resp.StatusCode)
		}
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "gemini-compatible-mcp", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerTransport{token: rawTok, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP: %v", err)
	}
	defer func() { _ = session.Close() }()

	// Verify canonical skill resource and tool discovery.
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil || len(toolsRes.Tools) < 11 {
		t.Fatalf("ListTools failed or incomplete: len=%d err=%v", len(toolsRes.Tools), err)
	}
	canonicalSkill, err := os.ReadFile(filepath.Join("..", "..", "skills", "records", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	resRead, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "records://skill/SKILL.md"})
	if err != nil || len(resRead.Contents) == 0 || resRead.Contents[0].Text != string(canonicalSkill) {
		t.Fatalf("MCP resource records://skill/SKILL.md mismatch: err=%v", err)
	}

	// Claim queued phone receipt task.
	tasksOut := callToolJSON(t, session, "records_list_ai_tasks", map[string]any{"view": "all"})
	items := tasksOut["items"].([]any)
	taskID := items[0].(map[string]any)["task"].(map[string]any)["id"].(string)
	claimed := callToolJSON(t, session, "records_claim_ai_task", map[string]any{"task_id": taskID})
	leaseID := claimed["task"].(map[string]any)["lease_id"].(string)
	baseRev := claimed["case"].(map[string]any)["revision_id"].(string)

	// MCP records_read_attachment >5 MiB original MUST return actionable REST + preview fallback error.
	overRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_read_attachment",
		Arguments: map[string]any{"case_id": c.ID, "attachment_id": origAtt.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !overRes.IsError {
		t.Fatal("expected error reading >5 MiB attachment via MCP inline tool")
	}
	errTxt := overRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(errTxt, "/api/v1/cases/"+c.ID+"/attachments/"+origAtt.ID+"/content") || !strings.Contains(errTxt, prevAtt.ID) {
		t.Fatalf("expected actionable REST fallback + preview hint, got %q", errTxt)
	}

	// Derived preview (<5 MiB) succeeds via MCP (explicit mode=base64 for raw stub bytes), AND authenticated REST downloads exact 6 MiB original!
	prevOut := callToolJSON(t, session, "records_read_attachment", map[string]any{"case_id": c.ID, "attachment_id": prevAtt.ID, "mode": "base64"})
	if prevOut["encoding"] != "base64" {
		t.Fatalf("unexpected preview encoding: %v", prevOut)
	}
	restReq, _ := http.NewRequest("GET", srv.URL+"/api/v1/cases/"+c.ID+"/attachments/"+origAtt.ID+"/content", nil)
	restReq.Header.Set("Authorization", "Bearer "+rawTok)
	restResp, err := (&http.Client{}).Do(restReq)
	if err != nil {
		t.Fatal(err)
	}
	gotLarge, _ := io.ReadAll(restResp.Body)
	_ = restResp.Body.Close()
	if restResp.StatusCode != http.StatusOK || !bytes.Equal(gotLarge, largeOrig) {
		t.Fatalf("REST >5 MiB fallback mismatch: status=%d len=%d want=%d", restResp.StatusCode, len(gotLarge), len(largeOrig))
	}

	// Preview-only token cannot read the >5 MiB original via REST fallback either (403).
	prevReq, _ := http.NewRequest("GET", srv.URL+"/api/v1/cases/"+c.ID+"/attachments/"+origAtt.ID+"/content", nil)
	prevReq.Header.Set("Authorization", "Bearer "+prevOnlyTok)
	pResp, _ := (&http.Client{}).Do(prevReq)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for preview-only REST download of original, got %d", pResp.StatusCode)
	}

	// Agent submits proposal, human approves, and restart preserves the 6 MiB original verbatim.
	propOut := callToolJSON(t, session, "records_submit_proposal", map[string]any{
		"case_id":          c.ID,
		"base_revision_id": baseRev,
		"lease_id":         leaseID,
		"facts": map[string]any{
			"document_kind":  "receipt",
			"vendor_name":    "Phone Store",
			"record_date":    "2026-12-18",
			"currency":       "AUD",
			"total_minor":    4250,
			"payment_status": "paid",
		},
		"source_attachment_ids": []string{origAtt.ID},
		"model":                 "gemini-compatible-test",
	})
	if _, err := svc.ApproveRevision(ctx, human, c.ID, records.ApproveInput{BaseRevisionID: propOut["revision_id"].(string)}); err != nil {
		t.Fatal(err)
	}
	_ = sqlDB.Close()

	sqlDB2, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB2.Close() }()
	blobs2, _ := storage.New(blobsDir, 50<<20)
	svc2, _ := records.New(ctx, sqlDB2, blobs2, records.Config{})
	reloaded, err := svc2.GetCase(ctx, human, c.ID)
	if err != nil || reloaded.ApprovalState != domain.StateApproved || len(reloaded.Attachments) != 2 {
		t.Fatalf("unexpected reloaded phone receipt case after restart: %+v (err=%v)", reloaded, err)
	}
	_, f2, err := svc2.OpenAttachment(ctx, human, c.ID, origAtt.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBytes, _ := io.ReadAll(f2)
	_ = f2.Close()
	if !bytes.Equal(reloadedBytes, largeOrig) {
		t.Fatalf("reloaded 6 MiB attachment bytes mismatch after restart")
	}
}

func TestMCPMerchantPermissionStory(t *testing.T) {
	svc, human, defaultToken, ts := setupMCPFixture(t)
	ctx := t.Context()
	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatalf("fixture groups: %v", err)
	}
	groupID := groups[0].ID
	denyPrivate := false
	merchantToken, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name: "Merchant manager", PermissionStories: []string{"manage_merchants"}, GroupAccessMode: "selected",
		AllowedGroupIDs: []string{groupID}, AllowUncategorized: &denyPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "merchant-test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: &bearerTransport{token: token, base: http.DefaultTransport}}, DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	standard := connect(defaultToken)
	res, err := standard.CallTool(ctx, &mcp.CallToolParams{Name: "records_create_vendor", Arguments: map[string]any{"canonical_name": "Denied", "group_id": groupID}})
	if err == nil && !res.IsError {
		t.Fatal("standard scope permitted independent merchant creation")
	}
	merchant := connect(merchantToken)
	created := callToolJSON(t, merchant, "records_create_vendor", map[string]any{"canonical_name": "Merchant fixture", "group_id": groupID})
	location := callToolJSON(t, merchant, "records_create_vendor_location", map[string]any{"vendor_id": created["id"], "display_name": "Branch fixture"})
	if location["vendor_id"] != created["id"] {
		t.Fatal("branch did not use created merchant")
	}
	res, err = merchant.CallTool(ctx, &mcp.CallToolParams{Name: "records_create_vendor", Arguments: map[string]any{"canonical_name": "Private denied"}})
	if err == nil && !res.IsError {
		t.Fatal("group-only merchant manager created private merchant")
	}
}

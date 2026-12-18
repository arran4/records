package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/service"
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

func setupMCPFixture(t *testing.T) (*service.Service, *domain.Actor, string, *httptest.Server) {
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
	acc, err := svc.Bootstrap(ctx, service.BootstrapInput{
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
	rawTok, _, err := svc.CreateAgentToken(ctx, human, service.CreateAgentTokenInput{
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
	hoCases, err := svc.CaptureCases(ctx, human, service.CaptureCaseInput{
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
	moved, err := svc.MoveCaseScope(ctx, human, caseID, service.MoveCaseScopeInput{
		BaseRevisionID: propRev,
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: personalID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveRevision(ctx, human, moved.ID, service.ApproveInput{BaseRevisionID: moved.RevisionID}); err != nil {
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

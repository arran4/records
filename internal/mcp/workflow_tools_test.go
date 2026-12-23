package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/db"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type workflowInProcRT struct {
	handler http.Handler
	token   string
}

func (rt *workflowInProcRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if rt.token != "" {
		clone.Header.Set("Authorization", "Bearer "+rt.token)
	}
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, clone)
	return rec.Result(), nil
}

func TestMCPPrepareNextRecordClaimsRestoredTrashTaskWithFreshLease(t *testing.T) {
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
		Email:       "trash-mcp@example.test",
		DisplayName: "Owner",
		Password:    "StrongPass-1234!",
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
	tok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:   "queue-bot",
		Scopes: records.AllAgentScopes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(svc, api.ServerConfig{MCPHandler: mcpserver.NewHTTPHandler(svc)})
	client := mcp.NewClient(&mcp.Implementation{Name: "trash-restore-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "http://in-process.test/mcp",
		HTTPClient:           &http.Client{Transport: &workflowInProcRT{handler: srv, token: tok}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	created, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope:          domain.Scope{Kind: domain.ScopeUncategorized},
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Receipt to dismiss and restore",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := created[0]

	// 1. Agent claims record via MCP iterator -> captures initial lease ID.
	claim1 := callNextMCP(t, session)
	if claim1.QueueEmpty || claim1.Record == nil || claim1.Record.RecordID != rec.ID {
		t.Fatalf("expected initial claim of %s, got %+v", rec.ID, claim1)
	}
	staleLeaseID := claim1.Record.LeaseID

	// 2. Owner dismisses record -> MCP iterator reports empty queue.
	if _, err := svc.DismissRecord(ctx, human, rec.ID, records.DismissRecordInput{Reason: "accidental", BaseRevisionID: rec.RevisionID}); err != nil {
		t.Fatal(err)
	}
	emptyRes := callNextMCP(t, session)
	if !emptyRes.QueueEmpty {
		t.Fatalf("expected empty queue while record is in Trash, got %+v", emptyRes)
	}

	// 3. Owner restores record (and repeats idempotently) -> MCP iterator claims with a fresh lease ID.
	if _, err := svc.RestoreRecord(ctx, human, rec.ID, records.RestoreRecordInput{BaseRevisionID: rec.RevisionID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RestoreRecord(ctx, human, rec.ID, records.RestoreRecordInput{}); err != nil {
		t.Fatal(err)
	}
	claim2 := callNextMCP(t, session)
	if claim2.QueueEmpty || claim2.Record == nil || claim2.Record.RecordID != rec.ID {
		t.Fatalf("expected MCP iterator to claim restored record %s, got %+v", rec.ID, claim2)
	}
	if claim2.Record.LeaseID == "" || claim2.Record.LeaseID == staleLeaseID {
		t.Fatalf("expected fresh lease ID distinct from %q, got %q", staleLeaseID, claim2.Record.LeaseID)
	}

	// 4. Stale lease proposal fails via MCP; fresh lease succeeds.
	staleRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "records_submit_proposal",
		Arguments: map[string]any{
			"record_id":        rec.ID,
			"base_revision_id": rec.RevisionID,
			"lease_id":         staleLeaseID,
			"facts":            map[string]any{"document_kind": "receipt", "currency": "AUD"},
		},
	})
	if err == nil && !staleRes.IsError {
		t.Fatalf("expected stale lease proposal to fail via MCP")
	}
	freshRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "records_submit_proposal",
		Arguments: map[string]any{
			"record_id":        rec.ID,
			"base_revision_id": claim2.Record.RevisionID,
			"lease_id":         claim2.Record.LeaseID,
			"facts":            map[string]any{"document_kind": "receipt", "currency": "AUD", "vendor_name": "Restored Cafe"},
		},
	})
	if err != nil || freshRes.IsError {
		t.Fatalf("expected fresh lease proposal to succeed: err=%v res=%+v", err, freshRes)
	}
}

func callNextMCP(t *testing.T, s *mcp.ClientSession) records.PrepareNextRecordResult {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "records_prepare_next_record_processing",
		Arguments: map[string]any{"view": "all"},
	})
	if err != nil || res.IsError {
		t.Fatalf("records_prepare_next_record_processing failed: err=%v res=%+v", err, res)
	}
	var out records.PrepareNextRecordResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatalf("unmarshal next result: %v", err)
	}
	return out
}

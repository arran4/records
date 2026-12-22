package mcpserver_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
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
	"github.com/arran4/records/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// receiptImage loads a synthetic receipt photograph (see testdata/receipts/generate.py).
func receiptImage(t *testing.T, name string) (b64, sum string, raw []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "receipts", name))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(h[:]), raw
}

func connectMCP(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "receipt-workflow-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: &bearerTransport{token: token, base: http.DefaultTransport}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callExpectError(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error()
	}
	if !res.IsError {
		t.Fatalf("%s unexpectedly succeeded", name)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func grocerFacts() map[string]any {
	return map[string]any{
		"document_kind": "receipt", "vendor_name": "Example Grocer", "record_date": "2026-03-14",
		"currency": "AUD", "total_minor": 1258, "discount_minor": 100, "payment_status": "paid",
		"labels": []any{"groceries"}, "itemisation": "complete",
		"lines": []any{
			map[string]any{"description": "Milk 2L", "quantity": "1", "line_total_minor": 320},
			map[string]any{"description": "Bread loaf", "quantity": "1", "line_total_minor": 450},
			map[string]any{"description": "Bananas", "quantity": "1.2", "unit": "kg", "unit_price_minor": 490, "line_total_minor": 588},
		},
	}
}

// TestReceiptCaptureWorkflows drives the user-facing "send receipt photos to my assistant"
// workflows through a real MCP client against the HTTP server and verifies persisted results.
func TestReceiptCaptureWorkflows(t *testing.T) {
	svc, human, token, ts := setupMCPFixture(t)
	ctx := t.Context()
	s := connectMCP(t, ts.URL, token)

	// The baseline instructions and tool schema explain the workflow without an installed skill.
	init := s.InitializeResult()
	for _, want := range []string{"Workflow A", "records_capture_case", "itemisation", "idempotency_key", "do NOT claim the original was stored", "records_capture_record", "records_prepare_evidence_upload", "records://skill/SKILL.md"} {
		if !strings.Contains(init.Instructions, want) {
			t.Errorf("server instructions missing %q", want)
		}
	}
	tools, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name == "records_capture_case" && !strings.Contains(tl.Description, "purchased lines") {
			t.Errorf("capture tool description does not explain itemisation: %s", tl.Description)
		}
	}

	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatal(err)
	}
	groupID := groups[0].ID

	t.Run("capture_and_itemise_private_receipt_is_idempotent", func(t *testing.T) {
		b64, sum, raw := receiptImage(t, "grocer.png")
		args := map[string]any{
			"idempotency_key": "grocer-1", "capture_note": "Weekly shop",
			"files": []any{map[string]any{"filename": "grocer.png", "mime_type": "image/png", "content_base64": b64}},
			"facts": grocerFacts(), "model": "test-model",
		}
		first := callToolJSON(t, s, "records_capture_case", args)
		again := callToolJSON(t, s, "records_capture_case", args)
		c1 := first["cases"].([]any)[0].(map[string]any)
		c2 := again["cases"].([]any)[0].(map[string]any)
		if c1["id"] != c2["id"] || again["replayed"] != true || first["replayed"] != nil {
			t.Fatalf("retry was not an idempotent replay: %v / %v", first["replayed"], again["replayed"])
		}
		if msg := callExpectError(t, s, "records_capture_case", map[string]any{
			"idempotency_key": "grocer-1", "facts": map[string]any{"document_kind": "receipt"},
		}); !strings.Contains(msg, "Idempotency-Key") {
			t.Fatalf("reused key with different payload: %s", msg)
		}

		// Verify from persisted storage as the human reviewer.
		list, err := svc.ListCases(ctx, human, records.ListCasesFilter{View: "all", Query: "Example Grocer"})
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("expected exactly one grocer case after retry, got %d (%v)", len(list.Items), err)
		}
		c, err := svc.GetCase(ctx, human, c1["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if c.ApprovalState != domain.StatePendingReview || !c.HasPendingProposal {
			t.Fatalf("state = %s pending=%v", c.ApprovalState, c.HasPendingProposal)
		}
		if c.Scope.Kind != domain.ScopeUncategorized || c.Facts.SplitEnabled || len(c.Facts.Allocations) != 0 || len(c.Facts.Funding) != 0 {
			t.Fatalf("itemised private receipt gained scope/split/debt: %+v", c.Facts)
		}
		if len(c.Facts.Lines) != 3 || c.Facts.Lines[2].LineTotalMinor == nil || *c.Facts.Lines[2].LineTotalMinor != 588 || c.Facts.Lines[0].ID == "" {
			t.Fatalf("lines not persisted: %+v", c.Facts.Lines)
		}
		if len(c.Validation.Discrepancies) != 0 || len(c.Validation.Warnings) != 0 {
			t.Fatalf("tax-inclusive itemised receipt should validate cleanly: %+v", c.Validation)
		}
		if len(c.Attachments) != 1 || c.Attachments[0].SHA256 != sum || c.Attachments[0].Role != "original" {
			t.Fatalf("evidence: %+v", c.Attachments)
		}
		_, f, err := svc.OpenAttachment(ctx, human, c.ID, c.Attachments[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(f)
		_ = f.Close()
		if string(got) != string(raw) {
			t.Fatal("stored original bytes differ from the uploaded photograph")
		}
	})

	t.Run("group_receipt_itemised_without_split_and_no_ledger_debt", func(t *testing.T) {
		b64, _, _ := receiptImage(t, "hardware.png")
		out := callToolJSON(t, s, "records_capture_case", map[string]any{
			"scope_kind": "group", "group_id": groupID, "idempotency_key": "hw-1",
			"files": []any{map[string]any{"filename": "hardware.png", "mime_type": "image/png", "content_base64": b64}},
			"facts": map[string]any{
				"document_kind": "receipt", "vendor_name": "Example Hardware", "record_date": "2026-03-15",
				"currency": "AUD", "total_minor": 3795, "tax_minor": 345, "itemisation": "complete",
				"lines": []any{
					map[string]any{"description": "Screws 100pk", "quantity": "2", "unit_price_minor": 650, "line_total_minor": 1300},
					map[string]any{"description": "Drill bit set", "quantity": "1", "unit_price_minor": 2495, "line_total_minor": 2495},
				},
			},
		})
		c, _ := svc.GetCase(ctx, human, out["cases"].([]any)[0].(map[string]any)["id"].(string))
		if c.Scope.GroupID != groupID || c.Facts.SplitEnabled || len(c.Facts.Allocations) != 0 {
			t.Fatalf("group receipt unexpectedly split: %+v", c.Facts)
		}
		ledger, err := svc.GetGroupLedger(ctx, human, groupID)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range ledger.Balances {
			if b.NetMinor != 0 {
				t.Fatalf("unapproved unsplit receipt created ledger debt: %+v", ledger)
			}
		}
	})

	t.Run("overlapping_scans_of_one_receipt_keep_all_evidence", func(t *testing.T) {
		b1, s1, _ := receiptImage(t, "cafe_scan1.png")
		b2, s2, _ := receiptImage(t, "cafe_scan2.png")
		// Overlapping rows are deduplicated in facts (two genuine identical flat whites remain), never in evidence.
		out := callToolJSON(t, s, "records_capture_case", map[string]any{
			"idempotency_key": "cafe-1",
			"files": []any{
				map[string]any{"filename": "cafe_scan1.png", "mime_type": "image/png", "content_base64": b1},
				map[string]any{"filename": "cafe_scan2.png", "mime_type": "image/png", "content_base64": b2},
			},
			"facts": map[string]any{
				"document_kind": "receipt", "vendor_name": "Example Cafe", "record_date": "2026-03-16",
				"currency": "AUD", "total_minor": 3350, "itemisation": "complete",
				"lines": []any{
					map[string]any{"description": "Flat white", "line_total_minor": 450},
					map[string]any{"description": "Flat white", "line_total_minor": 450},
					map[string]any{"description": "Toastie", "line_total_minor": 900},
					map[string]any{"description": "Orange juice", "line_total_minor": 550},
					map[string]any{"description": "Carrot cake", "line_total_minor": 600},
					map[string]any{"description": "Pot of tea", "line_total_minor": 400},
				},
			},
		})
		cases := out["cases"].([]any)
		if len(cases) != 1 {
			t.Fatalf("one receipt spanning two images became %d cases", len(cases))
		}
		c, _ := svc.GetCase(ctx, human, cases[0].(map[string]any)["id"].(string))
		if len(c.Attachments) != 2 || c.Attachments[0].SHA256 != s1 || c.Attachments[1].SHA256 != s2 {
			t.Fatalf("both scans must be retained: %+v", c.Attachments)
		}
		if c.Validation.LineSumMinor == nil || *c.Validation.LineSumMinor != 3350 || len(c.Validation.Discrepancies) != 0 {
			t.Fatalf("overlap double counted or mismatched: %+v", c.Validation)
		}
	})

	t.Run("separate_receipts_one_call_each_and_facts_not_copied", func(t *testing.T) {
		b1, _, _ := receiptImage(t, "grocer.png")
		b2, _, _ := receiptImage(t, "hardware.png")
		msg := callExpectError(t, s, "records_capture_case", map[string]any{
			"separate_cases": true, "facts": grocerFacts(),
			"files": []any{
				map[string]any{"filename": "a.png", "content_base64": b1},
				map[string]any{"filename": "b.png", "content_base64": b2},
			},
		})
		if !strings.Contains(msg, "own call") {
			t.Fatalf("misapplied facts were not rejected actionably: %s", msg)
		}
		// Evidence-only batch is still fine: one queued case per file, no fabricated facts.
		out := callToolJSON(t, s, "records_capture_case", map[string]any{
			"separate_cases": true,
			"files": []any{
				map[string]any{"filename": "a.png", "content_base64": b1},
				map[string]any{"filename": "b.png", "content_base64": b2},
			},
		})
		for _, c := range out["cases"].([]any) {
			m := c.(map[string]any)
			f := m["facts"].(map[string]any)
			if m["approval_state"] != "draft" || f["document_kind"] != "document" || f["vendor_name"] != nil || f["lines"] != nil {
				t.Fatalf("evidence-only capture fabricated facts or wrong state: %v", m)
			}
		}
		tasks := callToolJSON(t, s, "records_list_ai_tasks", map[string]any{})
		if len(tasks["items"].([]any)) < 2 {
			t.Fatalf("evidence-only cases were not queued for processing: %v", tasks)
		}
	})

	t.Run("completeness_feedback", func(t *testing.T) {
		warn := func(facts map[string]any) []string {
			out := callToolJSON(t, s, "records_capture_case", map[string]any{"facts": facts})
			v := out["cases"].([]any)[0].(map[string]any)["validation"].(map[string]any)
			var codes []string
			ws, _ := v["warnings"].([]any)
			for _, w := range ws {
				codes = append(codes, w.(map[string]any)["code"].(string))
			}
			return codes
		}
		base := func(extra map[string]any) map[string]any {
			m := map[string]any{"document_kind": "invoice", "vendor_name": "Example Utilities", "record_date": "2026-03-01", "total_minor": 9900}
			for k, v := range extra {
				m[k] = v
			}
			return m
		}
		if got := warn(base(nil)); len(got) != 1 || got[0] != "missing_line_items" {
			t.Fatalf("omitted lines not flagged: %v", got)
		}
		if got := warn(base(map[string]any{"itemisation": "summary_only"})); len(got) != 0 {
			t.Fatalf("summary-only document flagged: %v", got)
		}
		if got := warn(base(map[string]any{"itemisation": "unreadable"})); len(got) != 0 {
			t.Fatalf("unreadable document flagged: %v", got)
		}
		if got := warn(base(map[string]any{"itemisation": "partial", "lines": []any{map[string]any{"description": "Supply charge", "line_total_minor": 5000}}})); len(got) != 1 || got[0] != "partial_itemisation" {
			t.Fatalf("partial itemisation: %v", got)
		}
		if msg := callExpectError(t, s, "records_capture_case", map[string]any{"facts": base(map[string]any{"itemisation": "complete"})}); !strings.Contains(msg, "no lines") {
			t.Fatalf("complete claim without lines accepted: %s", msg)
		}
	})

	t.Run("correct_existing_record_preserving_lines_and_conflicts", func(t *testing.T) {
		b64, _, _ := receiptImage(t, "grocer.png")
		out := callToolJSON(t, s, "records_capture_case", map[string]any{
			"files": []any{map[string]any{"filename": "g2.png", "content_base64": b64}},
			"facts": grocerFacts(),
		})
		caseObj := out["cases"].([]any)[0].(map[string]any)
		caseID, rev := caseObj["id"].(string), caseObj["revision_id"].(string)
		before, _ := svc.GetCase(ctx, human, caseID)
		lineID := before.Facts.Lines[0].ID

		// Human edits after the agent's capture; a proposal on the old revision must conflict.
		if _, err := svc.SaveDraft(ctx, human, caseID, records.RevisionActionInput{BaseRevisionID: rev, Facts: &before.Facts}); err != nil {
			t.Fatal(err)
		}
		if msg := callExpectError(t, s, "records_submit_proposal", map[string]any{
			"case_id": caseID, "base_revision_id": rev, "facts": grocerFacts(),
		}); !strings.Contains(strings.ToLower(msg), "revision") {
			t.Fatalf("stale revision not reported: %s", msg)
		}
		cur, _ := svc.GetCase(ctx, human, caseID)
		facts := cur.Facts
		facts.Labels = append(facts.Labels, "household")
		props := callToolJSON(t, s, "records_submit_proposal", map[string]any{
			"case_id": caseID, "base_revision_id": cur.RevisionID, "facts": facts,
		})
		if props["approval_state"] != "pending_review" {
			t.Fatalf("correction state: %v", props["approval_state"])
		}
		after, _ := svc.GetCase(ctx, human, caseID)
		if after.Facts.Lines[0].ID != lineID || len(after.Attachments) != 1 {
			t.Fatalf("line identity or evidence lost on correction: %+v", after)
		}
	})

	t.Run("permissions_scope_and_approval_boundary", func(t *testing.T) {
		deny := false
		scoped, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
			Name: "group only", GroupAccessMode: "selected", AllowedGroupIDs: []string{groupID}, AllowUncategorized: &deny,
		})
		if err != nil {
			t.Fatal(err)
		}
		sc := connectMCP(t, ts.URL, scoped)
		if msg := callExpectError(t, sc, "records_capture_case", map[string]any{"facts": grocerFacts()}); msg == "" {
			t.Fatal("private capture by group-only token was allowed")
		}
		callToolJSON(t, sc, "records_capture_case", map[string]any{"scope_kind": "group", "group_id": groupID, "facts": grocerFacts()})

		// Agents cannot approve; a human can, with the exact revision.
		agent, err := svc.AuthenticateBearerToken(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		list, _ := svc.ListCases(ctx, human, records.ListCasesFilter{View: "all", Query: "Example Hardware"})
		c := list.Items[0]
		if _, err := svc.ApproveRevision(ctx, agent, c.ID, records.ApproveInput{BaseRevisionID: c.RevisionID}); err == nil {
			t.Fatal("agent approved a proposal")
		}
		approved, err := svc.ApproveRevision(ctx, human, c.ID, records.ApproveInput{BaseRevisionID: c.RevisionID})
		if err != nil || approved.ApprovalState != domain.StateApproved {
			t.Fatalf("human approval: %v %+v", err, approved)
		}
	})
}

// TestReceiptCaptureFromLocalPath covers clients (like Agy) that can read a photo from disk but
// cannot reliably re-type tens of kilobytes of base64: the local stdio server stores the file
// verbatim by path, while the hosted HTTP server refuses to read server paths.
func TestReceiptCaptureFromLocalPath(t *testing.T) {
	svc, human, token, ts := setupMCPFixture(t)
	ctx := t.Context()
	path, err := filepath.Abs(filepath.Join("..", "..", "testdata", "receipts", "grocer.png"))
	if err != nil {
		t.Fatal(err)
	}
	_, sum, raw := receiptImage(t, "grocer.png")
	args := map[string]any{
		"idempotency_key": "path-1",
		"files":           []any{map[string]any{"path": path, "mime_type": "image/png"}},
		"facts":           grocerFacts(),
	}

	// Hosted HTTP: server paths are never readable and nothing is created.
	if msg := callExpectError(t, connectMCP(t, ts.URL, token), "records_capture_case", args); !strings.Contains(msg, "local stdio") {
		t.Fatalf("HTTP server accepted or mis-reported path input: %s", msg)
	}
	if list, _ := svc.ListCases(ctx, human, records.ListCasesFilter{View: "all"}); len(list.Items) != 0 {
		t.Fatalf("rejected capture created %d cases", len(list.Items))
	}

	actor, err := svc.AuthenticateBearerToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cT, sT := mcp.NewInMemoryTransports()
	sctx, cancel := context.WithCancel(api.WithActor(ctx, actor))
	defer cancel()
	go func() { _ = mcpserver.NewLocalServer(svc).Run(sctx, sT) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "local", Version: "1"}, nil).Connect(ctx, cT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if msg := callExpectError(t, session, "records_capture_case", map[string]any{"files": []any{map[string]any{"path": "relative.png"}}}); !strings.Contains(msg, "absolute") {
		t.Fatalf("relative path: %s", msg)
	}
	if msg := callExpectError(t, session, "records_capture_case", map[string]any{"files": []any{map[string]any{"path": filepath.Dir(path)}}}); !strings.Contains(msg, "regular file") {
		t.Fatalf("directory path: %s", msg)
	}
	out := callToolJSON(t, session, "records_capture_case", args)
	again := callToolJSON(t, session, "records_capture_case", args)
	if again["replayed"] != true {
		t.Fatal("path-based retry was not idempotent")
	}
	c, err := svc.GetCase(ctx, human, out["cases"].([]any)[0].(map[string]any)["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Attachments) != 1 || c.Attachments[0].SHA256 != sum || c.Attachments[0].Name != "grocer.png" {
		t.Fatalf("evidence: %+v", c.Attachments)
	}
	_, f, err := svc.OpenAttachment(ctx, human, c.ID, c.Attachments[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if string(got) != string(raw) {
		t.Fatal("path capture altered original bytes")
	}

	// Conflicting content sources are rejected on both capture and upload.
	for _, tc := range []struct {
		name string
		file map[string]any
	}{
		{"path_and_text", map[string]any{"path": path, "text": "inline"}},
		{"base64_and_text", map[string]any{"filename": "x.txt", "content_base64": "aGVsbG8=", "text": "hello"}},
		{"path_and_base64", map[string]any{"path": path, "content_base64": "aGVsbG8="}},
	} {
		t.Run("conflict_"+tc.name, func(t *testing.T) {
			if msg := callExpectError(t, session, "records_capture_case", map[string]any{"files": []any{tc.file}}); !strings.Contains(msg, "only one") {
				t.Fatalf("capture %s: %s", tc.name, msg)
			}
			up := map[string]any{"case_id": c.ID}
			for k, v := range tc.file {
				up[k] = v
			}
			if msg := callExpectError(t, session, "records_upload_attachment", up); !strings.Contains(msg, "only one") {
				t.Fatalf("upload %s: %s", tc.name, msg)
			}
		})
	}

	// Missing local file must fail even with idempotency_key (never hashes empty bytes).
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.png")
	if msg := callExpectError(t, session, "records_capture_case", map[string]any{
		"idempotency_key": "missing-file-key",
		"files":           []any{map[string]any{"path": missingPath}},
	}); !strings.Contains(msg, "cannot open path") {
		t.Fatalf("missing path with idempotency key: %s", msg)
	}

	// Changing bytes at the same path while reusing idempotency_key must conflict.
	mutPath := filepath.Join(t.TempDir(), "receipt.txt")
	if err := os.WriteFile(mutPath, []byte("receipt v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	mutArgs := map[string]any{
		"idempotency_key": "mut-path-1",
		"files":           []any{map[string]any{"path": mutPath, "mime_type": "text/plain"}},
	}
	callToolJSON(t, session, "records_capture_case", mutArgs)
	if err := os.WriteFile(mutPath, []byte("receipt v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if msg := callExpectError(t, session, "records_capture_case", mutArgs); !strings.Contains(msg, "Idempotency-Key") {
		t.Fatalf("modified path content with reused key did not conflict: %s", msg)
	}

	// Enforce configured MaxUploadBytes on local path capture before reading/storing.
	t.Run("enforces_max_upload_bytes", func(t *testing.T) {
		tmp := t.TempDir()
		smallDB, err := db.Open(ctx, filepath.Join(tmp, "small.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = smallDB.Close() })
		smallBlobs, err := storage.New(filepath.Join(tmp, "blobs"), 1024)
		if err != nil {
			t.Fatal(err)
		}
		smallSvc, err := records.New(ctx, smallDB, smallBlobs, records.Config{})
		if err != nil {
			t.Fatal(err)
		}
		acc, err := smallSvc.Bootstrap(ctx, records.BootstrapInput{
			Email: "small@example.test", DisplayName: "Small", Password: "password123",
		})
		if err != nil {
			t.Fatal(err)
		}
		smallHuman := &domain.Actor{
			Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
			Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: true,
		}
		rawTok, _, err := smallSvc.CreateAgentToken(ctx, smallHuman, records.CreateAgentTokenInput{Name: "local-small"})
		if err != nil {
			t.Fatal(err)
		}
		smallActor, err := smallSvc.AuthenticateBearerToken(ctx, rawTok)
		if err != nil {
			t.Fatal(err)
		}
		scT, ssT := mcp.NewInMemoryTransports()
		ssCtx, ssCancel := context.WithCancel(api.WithActor(ctx, smallActor))
		defer ssCancel()
		go func() { _ = mcpserver.NewLocalServer(smallSvc).Run(ssCtx, ssT) }()
		ss, err := mcp.NewClient(&mcp.Implementation{Name: "local-small", Version: "1"}, nil).Connect(ctx, scT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()

		bigPath := filepath.Join(tmp, "big.bin")
		if err := os.WriteFile(bigPath, bytes.Repeat([]byte("A"), 2048), 0o600); err != nil {
			t.Fatal(err)
		}
		if msg := callExpectError(t, ss, "records_capture_case", map[string]any{
			"idempotency_key": "too-big-1",
			"files":           []any{map[string]any{"path": bigPath}},
		}); !strings.Contains(msg, "maximum upload size") {
			t.Fatalf("oversized local file: %s", msg)
		}
		if list, _ := smallSvc.ListCases(ctx, smallHuman, records.ListCasesFilter{View: "all"}); len(list.Items) != 0 {
			t.Fatalf("oversized local capture created %d cases", len(list.Items))
		}
	})
}

func TestCaptureIdempotencyPermissions(t *testing.T) {
	svc, human, _, ts := setupMCPFixture(t)
	ctx := t.Context()

	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatal(err)
	}
	groupA := groups[0].ID
	gBName := "Other Group"
	groupBObj, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &gBName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	groupB := groupBObj.ID

	b64, sum, _ := receiptImage(t, "grocer.png")

	// 1. Capture-only token (upload_receipts, no cases:read) can capture and replay its own request,
	//    gets conflict on reused key with different payload, and still cannot read cases.
	captureOnlyTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name: "capture-only", PermissionStories: []string{"upload_receipts"},
	})
	if err != nil {
		t.Fatal(err)
	}
	capClient := connectMCP(t, ts.URL, captureOnlyTok)
	capArgs := map[string]any{
		"idempotency_key": "cap-only-1",
		"capture_note":    "Capture-only upload",
		"files":           []any{map[string]any{"filename": "grocer.png", "mime_type": "image/png", "content_base64": b64}},
		"facts":           grocerFacts(),
	}
	first := callToolJSON(t, capClient, "records_capture_case", capArgs)
	replay := callToolJSON(t, capClient, "records_capture_case", capArgs)
	c1 := first["cases"].([]any)[0].(map[string]any)
	c2 := replay["cases"].([]any)[0].(map[string]any)
	if replay["replayed"] != true || c1["id"] != c2["id"] {
		t.Fatalf("capture-only replay failed: first=%v replay=%v", c1["id"], replay)
	}
	att := c2["attachments"].([]any)[0].(map[string]any)
	if att["sha256"] != sum {
		t.Fatalf("replayed attachment sha256=%v, want %s", att["sha256"], sum)
	}
	if msg := callExpectError(t, capClient, "records_capture_case", map[string]any{
		"idempotency_key": "cap-only-1",
		"capture_note":    "Different payload",
	}); !strings.Contains(msg, "Idempotency-Key") {
		t.Fatalf("capture-only key conflict: %s", msg)
	}
	if msg := callExpectError(t, capClient, "records_get_case", map[string]any{"case_id": c1["id"]}); msg == "" {
		t.Fatal("capture-only token must not read case via records_get_case")
	}
	if msg := callExpectError(t, capClient, "records_search_cases", map[string]any{}); msg == "" {
		t.Fatal("capture-only token must not search cases via records_search_cases")
	}

	// 2. Read-only token (find_records, no cases:capture) cannot capture or replay even with same key+payload.
	readOnlyTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name: "read-only", PermissionStories: []string{"find_records"},
	})
	if err != nil {
		t.Fatal(err)
	}
	roClient := connectMCP(t, ts.URL, readOnlyTok)
	if msg := callExpectError(t, roClient, "records_capture_case", capArgs); !strings.Contains(strings.ToLower(msg), "cases:capture") && !strings.Contains(strings.ToLower(msg), "forbidden") {
		t.Fatalf("read-only token unexpectedly allowed capture/replay: %s", msg)
	}

	// 3. Restricted group token can capture/replay inside groupA, but cannot capture or replay
	//    uncategorized or groupB even when reusing an existing idempotency key from the same account.
	groupBArgs := map[string]any{
		"scope_kind":      "group",
		"group_id":        groupB,
		"idempotency_key": "group-b-1",
		"capture_note":    "Group B capture",
		"facts":           grocerFacts(),
	}
	callToolJSON(t, capClient, "records_capture_case", groupBArgs)

	denyPrivate := false
	restrictedTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name:               "groupA-only",
		PermissionStories:  []string{"upload_receipts"},
		GroupAccessMode:    "selected",
		AllowedGroupIDs:    []string{groupA},
		AllowUncategorized: &denyPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	rClient := connectMCP(t, ts.URL, restrictedTok)
	gAArgs := map[string]any{
		"scope_kind":      "group",
		"group_id":        groupA,
		"idempotency_key": "group-a-1",
		"capture_note":    "Group A capture",
		"facts":           grocerFacts(),
	}
	gAFirst := callToolJSON(t, rClient, "records_capture_case", gAArgs)
	gAReplay := callToolJSON(t, rClient, "records_capture_case", gAArgs)
	if gAReplay["replayed"] != true || gAFirst["cases"].([]any)[0].(map[string]any)["id"] != gAReplay["cases"].([]any)[0].(map[string]any)["id"] {
		t.Fatalf("restricted groupA replay failed: %v / %v", gAFirst, gAReplay)
	}
	// Attempting to replay the account's existing uncategorized or groupB keys must be denied.
	if msg := callExpectError(t, rClient, "records_capture_case", capArgs); msg == "" {
		t.Fatal("restricted token replayed uncategorized capture")
	}
	if msg := callExpectError(t, rClient, "records_capture_case", groupBArgs); msg == "" {
		t.Fatal("restricted token replayed groupB capture")
	}
}

// TestInboxFallbackThenAgentProcesses is the fallback when a client cannot transmit image bytes:
// the human captures the photo (web inbox path), then the agent processes the queue and itemises it.
func TestInboxFallbackThenAgentProcesses(t *testing.T) {
	svc, human, token, ts := setupMCPFixture(t)
	ctx := t.Context()
	_, sum, raw := receiptImage(t, "hardware.png")
	created, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		CaptureNote: "Hardware run",
		Files:       []records.CaptureFileInput{{Filename: "hardware.png", DeclaredMime: "image/png", Reader: bytes.NewReader(raw)}},
	})
	if err != nil || len(created) != 1 {
		t.Fatal(err)
	}
	s := connectMCP(t, ts.URL, token)
	tasks := callToolJSON(t, s, "records_list_ai_tasks", map[string]any{})["items"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("expected one queued task, got %d", len(tasks))
	}
	claim := callToolJSON(t, s, "records_claim_ai_task", map[string]any{"task_id": tasks[0].(map[string]any)["task"].(map[string]any)["id"]})
	cs := claim["case"].(map[string]any)
	att := cs["attachments"].([]any)[0].(map[string]any)
	readRes, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "records_read_attachment", Arguments: map[string]any{"case_id": cs["id"], "attachment_id": att["id"]}})
	if err != nil || readRes.IsError {
		t.Fatalf("records_read_attachment failed: %v %+v", err, readRes)
	}
	if readRes.StructuredContent != nil {
		t.Fatalf("expected nil StructuredContent to avoid 2x payload duplication, got %T", readRes.StructuredContent)
	}
	if len(readRes.Content) != 2 {
		t.Fatalf("expected text metadata + native ImageContent, got %d blocks", len(readRes.Content))
	}
	imgContent, ok := readRes.Content[1].(*mcp.ImageContent)
	if !ok || !bytes.Equal(imgContent.Data, raw) {
		t.Fatal("agent did not receive the original image bytes via native ImageContent")
	}
	callToolJSON(t, s, "records_submit_proposal", map[string]any{
		"case_id": cs["id"], "base_revision_id": cs["revision_id"], "lease_id": claim["task"].(map[string]any)["lease_id"],
		"source_attachment_ids": []any{att["id"]},
		"facts": map[string]any{
			"document_kind": "receipt", "vendor_name": "Example Hardware", "record_date": "2026-03-15", "currency": "AUD",
			"total_minor": 3795, "itemisation": "complete",
			"lines": []any{
				map[string]any{"description": "Screws 100pk", "quantity": "2", "line_total_minor": 1300},
				map[string]any{"description": "Drill bit set", "quantity": "1", "line_total_minor": 2495},
			},
		},
	})
	c, err := svc.GetCase(ctx, human, created[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.ApprovalState != domain.StatePendingReview || len(c.Facts.Lines) != 2 || len(c.Attachments) != 1 || c.Attachments[0].SHA256 != sum {
		t.Fatalf("inbox fallback result: state=%s lines=%d att=%+v", c.ApprovalState, len(c.Facts.Lines), c.Attachments)
	}
}

// TestHostedFileTransferAndAttachFallback covers issue #57:
//   - Tiny valid PNG, realistic receipt PNG, and minimal PDF uploaded with exact SHA-256 verification.
//   - expect_evidence=true without files returns evidence_status=missing and an authenticated attach_url (no tokens).
//   - Flat records_upload_attachment attaches the original to the existing case without duplicating it,
//     preserving extracted facts and review state, and retrying idempotently.
//   - Invalid base64, oversized payload, and cross-group/capture-only authorization boundaries.
func TestHostedFileTransferAndAttachFallback(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 128<<10)
	if err != nil {
		t.Fatal(err)
	}
	const publicURL = "https://records.example.test"
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{PublicURL: publicURL})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email: "owner@example.test", DisplayName: "Owner", Password: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
		Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: true,
	}
	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatal(err)
	}
	groupA := groups[0].ID
	gBName := "Restricted Group"
	gB, err := svc.CreateGroup(ctx, human, records.CreateGroupInput{Name: &gBName, DefaultCurrency: "AUD"})
	if err != nil {
		t.Fatal(err)
	}
	groupB := gB.ID

	token, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "hosted-probe"})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(svc, api.ServerConfig{PublicURL: publicURL, MCPHandler: mcpserver.NewHTTPHandler(svc)})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	s := connectMCP(t, ts.URL, token)

	// Minimal valid 1x1 PNG.
	tinyPNG, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	tinySum := sha256Hex(tinyPNG)
	receiptB64, receiptSum, receiptRaw := receiptImage(t, "grocer.png")
	pdfRaw := []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	pdfSum := sha256Hex(pdfRaw)

	// 1. Direct upload of tiny PNG, realistic receipt PNG, and minimal PDF preserves exact bytes.
	for _, tc := range []struct {
		name string
		mime string
		raw  []byte
		sum  string
	}{
		{"tiny.png", "image/png", tinyPNG, tinySum},
		{"grocer.png", "image/png", receiptRaw, receiptSum},
		{"receipt.pdf", "application/pdf", pdfRaw, pdfSum},
	} {
		t.Run("exact_capture_"+tc.name, func(t *testing.T) {
			out := callToolJSON(t, s, "records_capture_case", map[string]any{
				"expect_evidence": true,
				"files": []any{map[string]any{
					"filename": tc.name, "mime_type": tc.mime, "content_base64": base64.StdEncoding.EncodeToString(tc.raw),
				}},
				"facts": grocerFacts(),
			})
			if out["evidence_status"] != "retained" {
				t.Fatalf("evidence_status=%v, want retained", out["evidence_status"])
			}
			cObj := out["cases"].([]any)[0].(map[string]any)
			caseID := cObj["id"].(string)
			wantCaseURL := publicURL + "/?case=" + caseID
			if out["case_url"] != wantCaseURL || strings.Contains(out["attach_url"].(string), token) {
				t.Fatalf("unexpected URLs: case_url=%v attach_url=%v", out["case_url"], out["attach_url"])
			}
			persisted, err := svc.GetCase(ctx, human, caseID)
			if err != nil || len(persisted.Attachments) != 1 {
				t.Fatalf("persisted case: %v %+v", err, persisted)
			}
			att := persisted.Attachments[0]
			if att.SHA256 != tc.sum || att.SizeBytes != int64(len(tc.raw)) {
				t.Fatalf("stored hash/size mismatch: got %s (%d), want %s (%d)", att.SHA256, att.SizeBytes, tc.sum, len(tc.raw))
			}
		})
	}

	// 2. Facts-only capture with expect_evidence=true reports missing evidence + attach_url;
	//    flat records_upload_attachment attaches original to the SAME case without duplicating it.
	missingOut := callToolJSON(t, s, "records_capture_case", map[string]any{
		"scope_kind": "group", "group_id": groupA,
		"expect_evidence": true,
		"capture_note":    "Gemini could not forward bytes",
		"facts":           grocerFacts(),
	})
	if missingOut["evidence_status"] != "missing" {
		t.Fatalf("evidence_status=%v, want missing", missingOut["evidence_status"])
	}
	missingCase := missingOut["cases"].([]any)[0].(map[string]any)
	missingID := missingCase["id"].(string)
	wantAttachURL := publicURL + "/?case=" + missingID + "&action=attach"
	if missingOut["attach_url"] != wantAttachURL {
		t.Fatalf("attach_url=%v, want %s", missingOut["attach_url"], wantAttachURL)
	}
	outcomes := missingOut["outcomes"].([]any)
	if len(outcomes) != 1 || outcomes[0].(map[string]any)["original_attachment_count"].(float64) != 0 {
		t.Fatalf("unexpected outcomes: %v", outcomes)
	}

	beforeAttach, err := svc.GetCase(ctx, human, missingID)
	if err != nil {
		t.Fatal(err)
	}
	line0ID := beforeAttach.Facts.Lines[0].ID

	// Attach original via flat schema (idempotent retry returns same attachment ID).
	upArgs := map[string]any{
		"case_id":         missingID,
		"filename":        "grocer.png",
		"mime_type":       "image/png",
		"content_base64":  receiptB64,
		"idempotency_key": "attach-grocer-1",
	}
	att1 := callToolJSON(t, s, "records_upload_attachment", upArgs)
	att2 := callToolJSON(t, s, "records_upload_attachment", upArgs)
	if att1["id"] != att2["id"] || att1["sha256"] != receiptSum {
		t.Fatalf("flat attachment upload/retry mismatch: %v / %v", att1, att2)
	}
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id":         missingID,
		"filename":        "grocer.png",
		"mime_type":       "image/png",
		"content_base64":  base64.StdEncoding.EncodeToString(tinyPNG),
		"idempotency_key": "attach-grocer-1",
	}); !strings.Contains(msg, "Idempotency-Key") {
		t.Fatalf("reused upload key with different bytes did not conflict: %s", msg)
	}

	afterAttach, err := svc.GetCase(ctx, human, missingID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterAttach.Attachments) != 1 || afterAttach.Attachments[0].SHA256 != receiptSum {
		t.Fatalf("expected 1 original attachment with exact hash, got %+v", afterAttach.Attachments)
	}
	if afterAttach.ApprovalState != domain.StatePendingReview || afterAttach.Facts.VendorName != "Example Grocer" || len(afterAttach.Facts.Lines) != 3 || afterAttach.Facts.Lines[0].ID != line0ID {
		t.Fatalf("attaching original altered extracted facts or review state: %+v", afterAttach)
	}
	allGroupA, _ := svc.ListCases(ctx, human, records.ListCasesFilter{View: "group", GroupID: groupA})
	if len(allGroupA.Items) != 1 {
		t.Fatalf("expected exactly 1 case in groupA (no duplicate), got %d", len(allGroupA.Items))
	}

	// 3. Invalid base64 and oversized upload are rejected without adding attachments.
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": missingID, "filename": "bad.png", "content_base64": "!!!not-base64!!!",
	}); !strings.Contains(msg, "base64") {
		t.Fatalf("invalid base64: %s", msg)
	}
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": missingID, "filename": "huge.bin", "content_base64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("Z"), 130<<10)),
	}); !strings.Contains(msg, "maximum upload size") {
		t.Fatalf("oversized upload: %s", msg)
	}

	// 4. Restricted capture-only token can attach & retry in groupA, denied on groupB.
	gBCases, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		Scope: domain.Scope{Kind: domain.ScopeGroup, GroupID: groupB}, CaptureNote: "Restricted case",
	})
	if err != nil {
		t.Fatal(err)
	}
	denyPrivate := false
	capOnlyTok, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{
		Name: "cap-only-attach", PermissionStories: []string{"upload_receipts"},
		GroupAccessMode: "selected", AllowedGroupIDs: []string{groupA}, AllowUncategorized: &denyPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	capClient := connectMCP(t, ts.URL, capOnlyTok)
	capUp := map[string]any{
		"case_id": missingID, "filename": "tiny.png", "mime_type": "image/png",
		"content_base64": base64.StdEncoding.EncodeToString(tinyPNG), "idempotency_key": "cap-attach-1",
	}
	ca1 := callToolJSON(t, capClient, "records_upload_attachment", capUp)
	ca2 := callToolJSON(t, capClient, "records_upload_attachment", capUp)
	if ca1["id"] != ca2["id"] || ca1["sha256"] != tinySum {
		t.Fatalf("capture-only attach retry mismatch: %v / %v", ca1, ca2)
	}
	if msg := callExpectError(t, capClient, "records_upload_attachment", map[string]any{
		"case_id": gBCases[0].ID, "filename": "tiny.png", "content_base64": base64.StdEncoding.EncodeToString(tinyPNG),
	}); msg == "" {
		t.Fatal("restricted token attached file to unauthorized groupB case")
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestEmptyPayloadsAndIngestDiagnostics(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{PublicURL: "https://records.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		Email: "owner@example.test", DisplayName: "Owner", Password: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := &domain.Actor{
		Kind: domain.ActorHuman, AccountID: acc.ID, DisplayName: acc.DisplayName,
		Email: acc.Email, SelfContactID: acc.SelfContactID, AllowUncategorized: true, IsAdmin: true,
	}
	token, _, err := svc.CreateAgentToken(ctx, human, records.CreateAgentTokenInput{Name: "diag-test"})
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	srv := api.NewServer(svc, api.ServerConfig{PublicURL: "https://records.example.test", MCPHandler: mcpserver.NewHTTPHandler(svc)})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	s := connectMCP(t, ts.URL, token)

	const secretName = "canary-secret-receipt-999.png"
	const secretText = "CANARY_PAYLOAD_TEXT_DO_NOT_LOG"

	// 1. Nested filename-only entry in records_capture_case is rejected without creating a case.
	if msg := callExpectError(t, s, "records_capture_case", map[string]any{
		"expect_evidence": true,
		"files":           []any{map[string]any{"filename": secretName, "mime_type": "image/png"}},
		"facts":           grocerFacts(),
	}); !strings.Contains(msg, "empty") && !strings.Contains(msg, "required") {
		t.Fatalf("filename-only capture error: %s", msg)
	}
	if list, _ := svc.ListCases(ctx, human, records.ListCasesFilter{View: "all"}); len(list.Items) != 0 {
		t.Fatalf("filename-only capture created %d cases", len(list.Items))
	}

	// 2. Legitimate non-empty UTF-8 text document still succeeds.
	textOut := callToolJSON(t, s, "records_capture_case", map[string]any{
		"files": []any{map[string]any{"filename": "receipt.txt", "mime_type": "text/plain", "text": secretText}},
	})
	caseID := textOut["cases"].([]any)[0].(map[string]any)["id"].(string)

	// 3. Flat records_upload_attachment rejects filename-only, newline-only base64 (decodes to 0 bytes), and whitespace base64.
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "filename": secretName, "mime_type": "image/png",
	}); !strings.Contains(msg, "required") {
		t.Fatalf("flat filename-only upload: %s", msg)
	}
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "filename": secretName, "mime_type": "image/png", "content_base64": "\n\n",
	}); !strings.Contains(msg, "empty") {
		t.Fatalf("flat empty-decoded base64 upload: %s", msg)
	}
	if msg := callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "filename": secretName, "mime_type": "image/png", "content_base64": "   ",
	}); !strings.Contains(msg, "base64") {
		t.Fatalf("flat whitespace base64 upload: %s", msg)
	}

	// 4. Reject invalid base64 and oversized payloads (all emit rejected diagnostics).
	callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "filename": secretName, "content_base64": "!!!bad!!!",
	})
	callExpectError(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "filename": secretName, "content_base64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 2048)),
	})

	// 5. Preview upload logs attachment_role=preview and evidence_status=preview_only (not retained).
	tinyPNG, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	callToolJSON(t, s, "records_upload_attachment", map[string]any{
		"case_id": caseID, "role": "preview", "filename": "preview.png",
		"mime_type": "image/png", "content_base64": base64.StdEncoding.EncodeToString(tinyPNG),
	})

	// 6. Local stdio rejects 0-byte regular file on both capture and upload.
	zeroPath := filepath.Join(tmp, "empty.png")
	if err := os.WriteFile(zeroPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	actor, err := svc.AuthenticateBearerToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cT, sT := mcp.NewInMemoryTransports()
	sctx, cancel := context.WithCancel(api.WithActor(ctx, actor))
	defer cancel()
	go func() { _ = mcpserver.NewLocalServer(svc).Run(sctx, sT) }()
	ls, err := mcp.NewClient(&mcp.Implementation{Name: "zero-test", Version: "1"}, nil).Connect(ctx, cT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Close()
	if msg := callExpectError(t, ls, "records_capture_case", map[string]any{
		"files": []any{map[string]any{"path": zeroPath}},
	}); !strings.Contains(msg, "empty") {
		t.Fatalf("0-byte local capture: %s", msg)
	}
	if msg := callExpectError(t, ls, "records_upload_attachment", map[string]any{
		"case_id": caseID, "path": zeroPath,
	}); !strings.Contains(msg, "empty") {
		t.Fatalf("0-byte local upload: %s", msg)
	}

	// Verify case only has the legitimate text attachment + preview (zero empty attachments).
	persisted, err := svc.GetCase(ctx, human, caseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted.Attachments) != 2 {
		t.Fatalf("expected 2 attachments (text original + preview), got %d: %+v", len(persisted.Attachments), persisted.Attachments)
	}
	for _, a := range persisted.Attachments {
		if a.SizeBytes <= 0 {
			t.Fatalf("found zero-byte attachment: %+v", a)
		}
	}

	// Verify bounded, secret-free diagnostic events.
	logs := logBuf.String()
	if strings.Contains(logs, secretName) || strings.Contains(logs, secretText) {
		t.Fatalf("diagnostic logs leaked filename or payload text:\n%s", logs)
	}
	for _, want := range []string{
		`"reason":"empty_payload"`,
		`"reason":"invalid_base64"`,
		`"reason":"file_too_large"`,
		`"result":"rejected"`,
		`"attachment_role":"preview"`,
		`"evidence_status":"preview_only"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("diagnostics missing %s\nlogs:\n%s", want, logs)
		}
	}
}

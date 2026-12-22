package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func callJSONMap(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s failed: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s returned error: %+v", name, res.Content)
	}
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok {
			var out map[string]any
			if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatalf("%s returned no JSON content", name)
	return nil
}

func TestRecordOrientedWorkflowToolsAndValidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sqlDB, err := db.Open(ctx, filepath.Join(tmp, "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	blobs, err := storage.New(filepath.Join(tmp, "blobs"), 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := records.New(ctx, sqlDB, blobs, records.Config{
		PublicURL: "https://records.example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerAcc, err := svc.Bootstrap(ctx, records.BootstrapInput{
		DisplayName: "You",
		Email:       "you@example.test",
		Password:    "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := &domain.Actor{AccountID: ownerAcc.ID, DisplayName: "You", Email: ownerAcc.Email, Kind: domain.ActorHuman, IsAdmin: true}
	gName := "Household"
	grp, err := svc.CreateGroup(ctx, owner, records.CreateGroupInput{Name: &gName})
	if err != nil {
		t.Fatal(err)
	}
	allowUncat := true
	rawTok, _, err := svc.CreateAgentToken(ctx, owner, records.CreateAgentTokenInput{
		Name:               "record-workflow-agent",
		Scopes:             []string{domain.ScopeContextRead, domain.ScopeCasesRead, domain.ScopeCasesCapture, domain.ScopeProposalsWrite},
		GroupAccessMode:    domain.GroupAccessAll,
		AllowUncategorized: &allowUncat,
	})
	if err != nil {
		t.Fatal(err)
	}

	apiSrv := api.NewServer(svc, api.ServerConfig{
		PublicURL:  "https://records.example.test",
		MCPHandler: mcpserver.NewHTTPHandler(svc),
	})
	ts := httptest.NewServer(apiSrv)
	defer ts.Close()

	session := connectMCP(t, ts.URL, rawTok)
	imgB64, imgSum, imgRaw := receiptImage(t, "grocer.png")

	// 1. Capture validation: empty capture rejected.
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{}); !strings.Contains(msg, "empty_capture") && !strings.Contains(msg, "at least one") {
		t.Fatalf("expected empty capture rejection, got: %s", msg)
	}

	// 2. Ambiguous / conflicting / missing group scope rejected.
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{
		"group_id":     grp.ID,
		"capture_note": "missing scope_kind",
	}); !strings.Contains(msg, "scope_kind") {
		t.Fatalf("expected ambiguous_scope error, got: %s", msg)
	}
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{
		"scope_kind":   "uncategorized",
		"group_id":     grp.ID,
		"capture_note": "conflicting scope",
	}); !strings.Contains(msg, "uncategorized") {
		t.Fatalf("expected conflicting_scope error, got: %s", msg)
	}
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{
		"scope_kind":   "group",
		"capture_note": "missing group_id",
	}); !strings.Contains(msg, "group_id") {
		t.Fatalf("expected missing_group_id error, got: %s", msg)
	}

	// 3. Negative regular item line & negative discount_minor rejected.
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{
		"facts": map[string]any{
			"document_kind": "receipt",
			"currency":      "AUD",
			"total_minor":   900,
			"lines": []map[string]any{
				{"description": "Bad negative item", "line_total_minor": -100},
			},
		},
	}); !strings.Contains(msg, "negative total") {
		t.Fatalf("expected negative item line error, got: %s", msg)
	}
	if msg := callExpectError(t, session, "records_capture_record", map[string]any{
		"facts": map[string]any{
			"document_kind":  "receipt",
			"currency":       "AUD",
			"total_minor":    900,
			"discount_minor": -50,
		},
	}); !strings.Contains(msg, "discount_minor") {
		t.Fatalf("expected negative discount_minor error, got: %s", msg)
	}

	// 4. Primary records_capture_record with explicit group scope, discount adjustment line, questions, comment, and evidence.
	capOut := callJSONMap(t, session, "records_capture_record", map[string]any{
		"scope_kind":      "group",
		"group_id":        grp.ID,
		"expect_evidence": true,
		"files": []map[string]any{
			{"filename": "grocer.png", "mime_type": "image/png", "content_base64": imgB64},
		},
		"facts": map[string]any{
			"document_kind":  "receipt",
			"vendor_name":    "Example Grocer",
			"record_date":    "2026-12-22",
			"currency":       "AUD",
			"total_minor":    900,
			"payment_status": "paid",
			"itemisation":    "complete",
			"lines": []map[string]any{
				{"description": "Coffee", "line_total_minor": 1000},
				{"kind": "discount", "description": "Member loyalty discount", "line_total_minor": -100},
			},
		},
		"questions": []string{"Is this grocery run shared?"},
		"comment":   "Captured with loyalty discount line",
	})
	outcomes, ok := capOut["outcomes"].([]any)
	if !ok || len(outcomes) != 1 {
		t.Fatalf("expected 1 outcome, got %+v", capOut)
	}
	o0 := outcomes[0].(map[string]any)
	recID, _ := o0["record_id"].(string)
	if recID == "" || o0["case_id"] != recID {
		t.Fatalf("expected matching record_id/case_id, got %+v", o0)
	}
	if !strings.Contains(capOut["record_url"].(string), recID) || capOut["evidence_status"] != "retained" {
		t.Fatalf("unexpected record_url/evidence_status: %+v", capOut)
	}
	nextSteps, _ := capOut["next_steps"].([]any)
	if len(nextSteps) == 0 {
		t.Fatalf("expected structured next_steps, got %+v", capOut)
	}

	// Verify record via records_get_record (record_id) and compatibility alias records_get_case (case_id).
	gotRec := callJSONMap(t, session, "records_get_record", map[string]any{"record_id": recID})
	recObj := gotRec["record"].(map[string]any)
	if recObj["id"] != recID {
		t.Fatalf("unexpected record id: %+v", recObj)
	}
	valObj := recObj["validation"].(map[string]any)
	if valObj["valid"] != true {
		t.Fatalf("expected discount line to reconcile cleanly, got validation=%+v", valObj)
	}
	atts := recObj["attachments"].([]any)
	if atts[0].(map[string]any)["sha256"] != imgSum {
		t.Fatalf("unexpected attachment sha256: %+v", atts)
	}
	qs := recObj["questions"].([]any)
	if len(qs) != 1 || qs[0] != "Is this grocery run shared?" {
		t.Fatalf("expected persisted questions on initial capture, got %+v", recObj["questions"])
	}
	hist := gotRec["history"].([]any)
	if hist[0].(map[string]any)["comment"] != "Captured with loyalty discount line" {
		t.Fatalf("expected persisted comment on captured event, got %+v", hist)
	}

	// Conflicting record_id vs case_id must fail cleanly.
	if msg := callExpectError(t, session, "records_get_record", map[string]any{
		"record_id": recID,
		"case_id":   "different-id",
	}); !strings.Contains(msg, "conflicting_record_id") && !strings.Contains(msg, "must match") {
		t.Fatalf("expected conflicting_record_id error, got: %s", msg)
	}

	// Compatibility aliases still work.
	gotCase := callJSONMap(t, session, "records_get_case", map[string]any{"case_id": recID})
	if gotCase["case"].(map[string]any)["id"] != recID {
		t.Fatalf("expected alias records_get_case to return same record")
	}
	searchRec := callJSONMap(t, session, "records_search_records", map[string]any{"query": "Example Grocer"})
	if len(searchRec["items"].([]any)) != 1 {
		t.Fatalf("expected 1 item from records_search_records, got %+v", searchRec)
	}
	searchCase := callJSONMap(t, session, "records_search_cases", map[string]any{"query": "Example Grocer"})
	if len(searchCase["items"].([]any)) != 1 {
		t.Fatalf("expected 1 item from records_search_cases, got %+v", searchCase)
	}

	// 5. Intentional note-only and facts-only captures still succeed (with missing evidence next_step when expect_evidence=true).
	noteOnly := callJSONMap(t, session, "records_capture_record", map[string]any{
		"capture_note":    "Left receipt in coat pocket",
		"expect_evidence": true,
	})
	if noteOnly["evidence_status"] != "missing" || !strings.Contains(strings.Join(toStrings(noteOnly["next_steps"]), " "), "attach_url") {
		t.Fatalf("expected missing evidence guidance on note-only capture, got %+v", noteOnly)
	}
	factsOnly := callJSONMap(t, session, "records_capture_record", map[string]any{
		"facts": map[string]any{
			"document_kind": "receipt",
			"vendor_name":   "Corner News",
			"currency":      "AUD",
			"total_minor":   450,
		},
	})
	if len(factsOnly["outcomes"].([]any)) != 1 {
		t.Fatalf("expected facts-only capture to succeed, got %+v", factsOnly)
	}

	// 6. Staged evidence-only capture is not empty. Both aliases must share
	// the attachment handling and idempotency contract introduced by PR #60.
	for _, toolName := range []string{"records_capture_record", "records_capture_case"} {
		t.Run(toolName+"_staged_evidence", func(t *testing.T) {
			prepared := callJSONMap(t, session, "records_prepare_evidence_upload", map[string]any{
				"filename":        "grocer.png",
				"mime_type":       "image/png",
				"expected_sha256": imgSum,
			})
			artifactID := prepared["artifact_id"].(string)
			url := rewriteToTestServer(t, prepared["upload_url"].(string), ts.URL)
			resp, body := doMultipartUpload(t, url, "grocer.png", imgRaw, "")
			if resp.StatusCode != http.StatusOK || body["sha256"] != imgSum {
				t.Fatalf("staged upload failed: %d %v", resp.StatusCode, body)
			}
			args := map[string]any{
				"artifact_ids":    []string{artifactID},
				"expect_evidence": true,
				"idempotency_key": "staged-" + toolName,
			}
			got := callJSONMap(t, session, toolName, args)
			outcomes := got["outcomes"].([]any)
			if len(outcomes) != 1 || got["evidence_status"] != "retained" {
				t.Fatalf("expected one retained staged artifact: %+v", got)
			}
			createdID := outcomes[0].(map[string]any)["record_id"].(string)
			read := callJSONMap(t, session, "records_get_record", map[string]any{"record_id": createdID})
			attachments := read["record"].(map[string]any)["attachments"].([]any)
			if len(attachments) != 1 || attachments[0].(map[string]any)["sha256"] != imgSum {
				t.Fatalf("expected exact staged evidence: %+v", attachments)
			}
			// Retry through the other alias without creating another record.
			otherName := "records_capture_case"
			if toolName == otherName {
				otherName = "records_capture_record"
			}
			replayed := callJSONMap(t, session, otherName, args)
			if replayed["replayed"] != true || replayed["outcomes"].([]any)[0].(map[string]any)["record_id"] != createdID {
				t.Fatalf("expected shared capture idempotency: %+v", replayed)
			}
		})
	}
	if !strings.Contains(strings.Join(toStrings(noteOnly["upload_options"]), " "), "records_prepare_evidence_upload") ||
		!strings.Contains(strings.Join(toStrings(noteOnly["next_steps"]), " "), "records_prepare_evidence_upload") {
		t.Fatalf("expected both upload options and next steps to advertise staged uploads: %+v", noteOnly)
	}
}

func toStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

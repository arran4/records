package mcpserver_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTargetedRecordProcessingWorkflow(t *testing.T) {
	svc, human, token, ts := setupMCPFixture(t)
	ctx := t.Context()
	s := connectMCP(t, ts.URL, token)

	_, wantSHA, raw := receiptImage(t, "grocer.png")
	captured, err := svc.CaptureCases(ctx, human, records.CaptureCaseInput{
		ProcessingMode: domain.ModeNormal,
		CaptureNote:    "Manual upload for targeted AI processing",
		Files: []records.CaptureFileInput{{
			Filename:     "grocer.png",
			DeclaredMime: "image/png",
			Source:       "web",
			Reader:       bytes.NewReader(raw),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &captured[0]

	// Human moves scope before AI claims — queued task must stay claimable.
	groups, err := svc.ListGroups(ctx, human)
	if err != nil || len(groups) == 0 {
		t.Fatalf("expected seeded group: %v", err)
	}
	c, err = svc.MoveCaseScope(ctx, human, c.ID, records.MoveCaseScopeInput{
		BaseRevisionID: c.RevisionID,
		Scope:          domain.Scope{Kind: domain.ScopeGroup, GroupID: groups[0].ID},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent prepares and claims directly by record_id without calling list/search first.
	prep := callToolJSON(t, s, "records_prepare_record_processing", map[string]any{
		"record_id": c.ID,
	})
	if prep["claimed"] != true || prep["record_id"] != c.ID {
		t.Fatalf("expected claimed targeted prepare result, got %+v", prep)
	}
	leaseID, _ := prep["lease_id"].(string)
	revID, _ := prep["revision_id"].(string)
	if leaseID == "" || revID != c.RevisionID {
		t.Fatalf("unexpected lease=%q rev=%q (want %q)", leaseID, revID, c.RevisionID)
	}
	evList, _ := prep["evidence"].([]any)
	if len(evList) != 1 {
		t.Fatalf("expected 1 evidence item, got %v", evList)
	}
	attID := evList[0].(map[string]any)["attachment_id"].(string)

	// Read evidence over MCP via native ImageContent (no 2x base64 duplication) and verify exact SHA-256.
	readRes, err := s.CallTool(ctx, &mcp.CallToolParams{
		Name: "records_read_attachment",
		Arguments: map[string]any{
			"record_id":     c.ID,
			"attachment_id": attID,
		},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("records_read_attachment failed: err=%v res=%+v", err, readRes)
	}
	if readRes.StructuredContent != nil || len(readRes.Content) != 2 {
		t.Fatalf("expected text metadata + native ImageContent with nil StructuredContent, got structured=%T blocks=%d", readRes.StructuredContent, len(readRes.Content))
	}
	imgContent, ok := readRes.Content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("expected *mcp.ImageContent, got %T", readRes.Content[1])
	}
	sum := sha256.Sum256(imgContent.Data)
	if hex.EncodeToString(sum[:]) != wantSHA {
		t.Fatalf("attachment SHA mismatch: got %s want %s", hex.EncodeToString(sum[:]), wantSHA)
	}

	// Submit proposal with lease_id & base_revision_id.
	prop := callToolJSON(t, s, "records_submit_proposal", map[string]any{
		"record_id":             c.ID,
		"base_revision_id":      revID,
		"lease_id":              leaseID,
		"source_attachment_ids": []any{attID},
		"facts":                 grocerFacts(),
		"model":                 "test-mcp-agent",
		"comment":               "Extracted via targeted record processing",
	})
	if prop["approval_state"] != "pending_review" || prop["has_pending_proposal"] != true {
		t.Fatalf("expected pending_review proposal, got state=%v pend=%v", prop["approval_state"], prop["has_pending_proposal"])
	}
	propRev := prop["revision_id"].(string)

	// Human approves the proposal.
	approved, err := svc.ApproveRevision(ctx, human, c.ID, records.ApproveInput{
		BaseRevisionID: propRev,
	})
	if err != nil {
		t.Fatalf("ApproveRevision failed: %v", err)
	}
	if approved.ApprovalState != domain.StateApproved {
		t.Fatalf("expected approved, got %s", approved.ApprovalState)
	}
}

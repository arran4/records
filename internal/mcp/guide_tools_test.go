package mcpserver_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	mcpserver "github.com/arran4/records/internal/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPGuideTools(t *testing.T) {
	svc, ownerActor, token, _ := setupMCPFixture(t)
	ctx := t.Context()

	doc, err := svc.SaveScopeGuide(ctx, ownerActor, records.SaveGuideInput{
		ContextKind: "queue",
		Body:        "# Inbox\nInitial rule.",
	})
	if err != nil {
		t.Fatal(err)
	}

	agentActor, err := svc.AuthenticateBearerToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if !agentActor.HasScope(domain.ScopeContextRead) || !agentActor.HasScope(domain.ScopeProposalsWrite) {
		t.Fatalf("expected fixture token to have context:read and proposals:write, got %v", agentActor.Scopes)
	}

	cT, sT := mcp.NewInMemoryTransports()
	sCtx, cancel := context.WithCancel(api.WithActor(ctx, agentActor))
	defer cancel()
	go func() { _ = mcpserver.NewServer(svc).Run(sCtx, sT) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	cSess, err := client.Connect(ctx, cT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cSess.Close()

	// 1. records_get_guide returns the living document + templates.
	getRes, err := cSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "records_get_guide",
		Arguments: map[string]any{"context_kind": "queue"},
	})
	if err != nil || getRes.IsError {
		t.Fatalf("records_get_guide failed: err=%v res=%+v", err, getRes)
	}
	var got struct {
		Guide     records.GuideDocument   `json:"guide"`
		Templates []records.GuideTemplate `json:"templates"`
	}
	raw, _ := json.Marshal(getRes.StructuredContent)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal get_guide: %v", err)
	}
	if got.Guide.NoteID != doc.NoteID || !strings.Contains(got.Guide.Body, "Initial rule.") || len(got.Templates) == 0 {
		t.Fatalf("unexpected get_guide payload: %+v", got)
	}

	// 2. records_propose_guide_edit submits a pending PR-style proposal.
	propRes, err := cSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "records_propose_guide_edit",
		Arguments: map[string]any{
			"note_id":       doc.NoteID,
			"base_version":  doc.CurrentVersion,
			"proposal_kind": "append",
			"proposed_body": "- Always label fuel receipts #fuel.",
			"rationale":     "User asked during chat",
		},
	})
	if err != nil || propRes.IsError {
		t.Fatalf("records_propose_guide_edit failed: err=%v res=%+v", err, propRes)
	}
	var prop records.GuideProposal
	pRaw, _ := json.Marshal(propRes.StructuredContent)
	if err := json.Unmarshal(pRaw, &prop); err != nil {
		t.Fatalf("unmarshal propose_guide_edit: %v", err)
	}
	if prop.Status != "pending" || !strings.Contains(prop.Diff, "+ - Always label fuel receipts #fuel.") {
		t.Fatalf("unexpected proposal: %+v", prop)
	}

	// Guide itself remains unchanged until human accepts.
	still, err := svc.GetScopeGuide(ctx, ownerActor, "queue", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(still.Body, "#fuel") || len(still.Proposals) != 1 {
		t.Fatalf("expected guide unchanged with 1 pending proposal, got body=%q proposals=%d", still.Body, len(still.Proposals))
	}
}

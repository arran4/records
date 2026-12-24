package mcpserver

import (
	"context"

	"github.com/arran4/records"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type GetGuideInput struct {
	ContextKind string `json:"context_kind,omitempty" jsonschema:"Scope of the processing guide: queue (default), record, group, vendor, or account"`
	TargetID    string `json:"target_id,omitempty" jsonschema:"Target record, group, or vendor ID when context_kind requires one"`
}

type ProposeGuideEditToolInput struct {
	NoteID       string `json:"note_id,omitempty" jsonschema:"Existing guide note_id (optional when context_kind is supplied)"`
	ContextKind  string `json:"context_kind,omitempty" jsonschema:"Scope when note_id is omitted: queue, record, group, vendor, or account"`
	TargetID     string `json:"target_id,omitempty" jsonschema:"Target record, group, or vendor ID when context_kind requires one"`
	BaseVersion  int64  `json:"base_version,omitempty" jsonschema:"Expected current version of the guide (must match to prevent stale overwrites)"`
	ProposalKind string `json:"proposal_kind" jsonschema:"Edit mode: append or replace"`
	ProposedBody string `json:"proposed_body" jsonschema:"Markdown content to append or propose as replacement"`
	Rationale    string `json:"rationale,omitempty" jsonschema:"Why this guide change is proposed"`
}

func registerGuideTools(srv *mcp.Server, svc *records.Records) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_guide",
		Description: "Fetch the single living untitled processing guide for a scope (queue, record, group, vendor, or account), including its version history, pending edit proposals, and starter templates. Distinct from immutable built-in protocol instructions.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetGuideInput) (*mcp.CallToolResult, map[string]any, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		doc, err := svc.GetScopeGuide(ctx, actor, in.ContextKind, in.TargetID)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, map[string]any{
			"guide":     doc,
			"templates": records.GuideStarterTemplates(),
		}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_propose_guide_edit",
		Description: "Propose an append or replacement edit to a user's living processing guide for human review (like a pull request). Requires proposals:write; never silently overwrites standing guidance. Fails with guide_version_conflict if base_version is stale.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ProposeGuideEditToolInput) (*mcp.CallToolResult, *records.GuideProposal, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		prop, err := svc.ProposeGuideEdit(ctx, actor, in.NoteID, records.ProposeGuideEditInput{
			ContextKind:  in.ContextKind,
			TargetID:     in.TargetID,
			BaseVersion:  in.BaseVersion,
			ProposalKind: in.ProposalKind,
			ProposedBody: in.ProposedBody,
			Rationale:    in.Rationale,
		})
		return nil, prop, formatErr(err)
	})
}

package mcpserver

import (
	"context"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type GetLedgerInput struct {
	GroupID string `json:"group_id" jsonschema:"Authorized group UUID"`
}

// registerCalculatorTools registers read-only ledger, balance, and split calculator tools (#52).
func registerCalculatorTools(srv *mcp.Server, svc *records.Records) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_calculate_split",
		Description: "Side-effect-free allocation, fee policy, and funding calculator using exact integer minor units and Hamilton rounding. Shares identical math with SSR/REST save and approval without writing any record.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in records.AllocationPreviewInput) (*mcp.CallToolResult, *records.AllocationPreviewOutput, error) {
		out := records.CalculateAllocationPreview(in)
		return nil, &out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_ledger",
		Description: "Read-only query of an authorized group's recorded ledger balances, strictly isolated by currency, including partial_view flag for restricted credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetLedgerInput) (*mcp.CallToolResult, *domain.Ledger, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		l, err := svc.GetGroupLedger(ctx, actor, in.GroupID)
		return nil, l, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_balances",
		Description: "Read-only summary of authorized group and private split obligations, strictly bucketed by currency (never converted or aggregated across currencies).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, *records.AccountBalancesOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		out, err := svc.GetAccountBalances(ctx, actor)
		return nil, out, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_list_contacts",
		Description: "List contacts owned by the authenticated user (people/organisations usable on private or shared splits without invitations or group membership).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		items, err := svc.ListContacts(ctx, actor)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if items == nil {
			items = []domain.Contact{}
		}
		return nil, map[string]any{"items": items}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_create_contact",
		Description: "Create a standalone contact (display_name required; email/notes optional). Contacts are distinct from accounts/groups and creating one never invites or shares any record.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in records.CreateContactInput) (*mcp.CallToolResult, *domain.Contact, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		ct, err := svc.CreateContact(ctx, actor, in)
		return nil, ct, formatErr(err)
	})
}

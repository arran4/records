package mcpserver

import (
	"context"

	"github.com/arran4/records"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type DeferTaskInput struct {
	TaskID  string `json:"task_id" jsonschema:"AI task UUID to defer back to queued state"`
	LeaseID string `json:"lease_id,omitempty" jsonschema:"Active lease UUID held for this task"`
	Reason  string `json:"reason,omitempty" jsonschema:"Brief explanation for deferring the task"`
}

type DeferTaskOutput struct {
	Deferred bool   `json:"deferred"`
	TaskID   string `json:"task_id"`
}

// registerWorkflowTools registers bounded queue-iterator and task-defer tools (#103, #93).
func registerWorkflowTools(srv *mcp.Server, svc *records.Records) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_prepare_next_record_processing",
		Description: "Atomically claim and return the oldest eligible authorized AI queue record (context, canonical record_url, revision_id, lease_id, evidence summary, next_actions). Returns queue_empty=true (not an error) when no eligible tasks remain.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in records.PrepareNextRecordInput) (*mcp.CallToolResult, *records.PrepareNextRecordResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.PrepareNextRecordForAIProcessing(ctx, actor, in)
		return nil, res, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_defer_ai_task",
		Description: "Release an active AI task lease back to queued state with an audited reason so it can be retried safely later.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in DeferTaskInput) (*mcp.CallToolResult, *DeferTaskOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if err := svc.DeferAITask(ctx, actor, in.TaskID, records.DeferAITaskInput{
			LeaseID: in.LeaseID,
			Reason:  in.Reason,
		}); err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &DeferTaskOutput{Deferred: true, TaskID: in.TaskID}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_dismiss_record",
		Description: "Move a record out of active inbox queues into recoverable Trash (requires human or explicit cases:dismiss permission). Never deletes attachments, revisions, or ledger entries. Idempotent.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		RecordID       string `json:"record_id" jsonschema:"Record UUID to dismiss to Trash"`
		Reason         string `json:"reason,omitempty" jsonschema:"Optional dismissal reason"`
		BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional revision ID for audit context"`
	}) (*mcp.CallToolResult, *domainCaseWrapper, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rec, err := svc.DismissRecord(ctx, actor, in.RecordID, records.DismissRecordInput{
			Reason:         in.Reason,
			BaseRevisionID: in.BaseRevisionID,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &domainCaseWrapper{RecordID: rec.ID, IsDismissed: rec.IsDismissed, DismissedAt: rec.DismissedAt}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_restore_record",
		Description: "Restore a dismissed record from Trash back to the active workspace (requires human or explicit cases:dismiss permission). Safe and idempotent; never releases human_only records to AI.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		RecordID       string `json:"record_id" jsonschema:"Record UUID to restore from Trash"`
		BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional revision ID for audit context"`
	}) (*mcp.CallToolResult, *domainCaseWrapper, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rec, err := svc.RestoreRecord(ctx, actor, in.RecordID, records.RestoreRecordInput{
			BaseRevisionID: in.BaseRevisionID,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &domainCaseWrapper{RecordID: rec.ID, IsDismissed: rec.IsDismissed, DismissedAt: rec.DismissedAt}, nil
	})
}

type domainCaseWrapper struct {
	RecordID    string `json:"record_id"`
	IsDismissed bool   `json:"is_dismissed"`
	DismissedAt string `json:"dismissed_at,omitempty"`
}

package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/api"
	"github.com/arran4/records/internal/domain"
	"github.com/arran4/records/internal/storage"
	"github.com/arran4/records/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const skillResourceURI = "records://skill/SKILL.md"

// NewServer creates an MCP server exposing deliberate, scoped Records tools
// backed by the shared application service layer.
func NewServer(svc *records.Records) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "records",
		Title:   "Records",
		Version: svc.AppVersion(),
	}, &mcp.ServerOptions{
		Instructions: "Records external-agent MCP server. Workflow: call records_get_context, discover tasks via records_list_ai_tasks, acquire a lease with records_claim_ai_task, inspect attachments (use derived preview or authenticated REST GET /api/v1/cases/{case_id}/attachments/{attachment_id}/content for >5 MiB files), submit proposals with records_submit_proposal using base_revision_id + lease_id, and never fabricate missing data or expect automatic human approval. Full guidance: " + skillResourceURI,
		KeepAlive:    30 * time.Second,
	})

	srv.AddReceivingMiddleware(mcpLoggingMiddleware)
	registerResources(srv)
	registerTools(srv, svc)
	return srv
}

func mcpLoggingMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		start := time.Now()
		res, err := next(ctx, method, req)
		attrs := []any{
			"stage", "mcp.request",
			"method", method,
			"duration_ms", time.Since(start).Milliseconds(),
		}
		if rid := api.RequestIDFromContext(ctx); rid != "" {
			attrs = append(attrs, "request_id", rid)
		}
		if actor := api.ActorFromContext(ctx); actor != nil {
			attrs = append(attrs, "actor_kind", string(actor.Kind))
		}
		if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq.Params != nil {
			attrs = append(attrs, "tool", callReq.Params.Name)
		}
		if err != nil {
			attrs = append(attrs, "result", "error")
			slog.WarnContext(ctx, "records.event", attrs...)
		} else {
			attrs = append(attrs, "result", "ok")
			level := slog.LevelInfo
			if method == "notifications/initialized" || strings.HasPrefix(method, "notifications/") {
				level = slog.LevelDebug
			}
			slog.Log(ctx, level, "records.event", attrs...)
		}
		return res, err
	}
}

func registerResources(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{
		URI:         skillResourceURI,
		Name:        "records-skill",
		Title:       "Records Agent Skill",
		Description: "Canonical agent instructions and MCP workflow for Records",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      skillResourceURI,
					MIMEType: "text/markdown",
					Text:     string(skills.RecordsSkillMD),
				},
			},
		}, nil
	})
}

// NewHTTPHandler returns a Streamable HTTP MCP handler wrapped with explicit
// cross-origin protection. The caller must wrap it in authentication middleware
// that populates api.WithActor(ctx, actor).
func NewHTTPHandler(svc *records.Records) http.Handler {
	srv := NewServer(svc)
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return srv
	}, nil)
	return http.NewCrossOriginProtection().Handler(h)
}

func requireActor(ctx context.Context) (*domain.Actor, error) {
	actor := api.ActorFromContext(ctx)
	if actor == nil {
		return nil, domain.UnauthorizedError("authentication required")
	}
	return actor, nil
}

func formatErr(err error) error {
	if err == nil {
		return nil
	}
	return err
}

// --- Tool input/output structs ---

type GetContextInput struct {
	GroupID string `json:"group_id,omitempty" jsonschema:"Optional group UUID to filter notes/rules/vendors"`
	CaseID  string `json:"case_id,omitempty" jsonschema:"Optional case UUID whose group context should be loaded"`
}

type SearchCasesInput struct {
	View          string `json:"view,omitempty" jsonschema:"Scope view: all, uncategorized, or group"`
	GroupID       string `json:"group_id,omitempty" jsonschema:"Group UUID when view=group"`
	Queue         string `json:"queue,omitempty" jsonschema:"Queue filter: all, all_active, human_triage, human_review, ai_processing, needs_information, history"`
	ApprovalState string `json:"approval_state,omitempty" jsonschema:"Filter by approval_state"`
	Query         string `json:"query,omitempty" jsonschema:"Search text across merchant, branch, reference, labels, and capture note"`
	Cursor        string `json:"cursor,omitempty" jsonschema:"Pagination cursor from previous response"`
	Limit         int    `json:"limit,omitempty" jsonschema:"Maximum items to return (1-100)"`
}

type CaptureFilePayload struct {
	Filename      string `json:"filename" jsonschema:"Original filename"`
	MimeType      string `json:"mime_type,omitempty" jsonschema:"Optional declared MIME type"`
	Role          string `json:"role,omitempty" jsonschema:"original or preview (default original)"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"Base64-encoded file bytes"`
	Text          string `json:"text,omitempty" jsonschema:"UTF-8 text content when not using content_base64"`
}

type CaptureCaseInput struct {
	ScopeKind      string               `json:"scope_kind,omitempty" jsonschema:"uncategorized (default) or group"`
	GroupID        string               `json:"group_id,omitempty" jsonschema:"Target group UUID when scope_kind=group"`
	ProcessingMode string               `json:"processing_mode,omitempty" jsonschema:"normal (default), human_first, or human_only"`
	CaptureNote    string               `json:"capture_note,omitempty" jsonschema:"Context note for the captured case(s)"`
	SeparateCases  bool                 `json:"separate_cases,omitempty" jsonschema:"When true, create one case per file"`
	Files          []CaptureFilePayload `json:"files,omitempty" jsonschema:"Optional attached files"`
	Facts          *domain.RecordFacts  `json:"facts,omitempty" jsonschema:"Optional initial extraction facts (leaves case in pending_review)"`
	Model          string               `json:"model,omitempty" jsonschema:"Optional extracting model identifier"`
}

type CaptureCaseOutput struct {
	Cases []domain.Case `json:"cases"`
}

type UploadAttachmentInput struct {
	CaseID         string `json:"case_id" jsonschema:"Target case UUID"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional optimistic base revision UUID"`
	Role           string `json:"role,omitempty" jsonschema:"original or preview (default original)"`
	DerivedFromID  string `json:"derived_from_id,omitempty" jsonschema:"Original attachment UUID when role=preview"`
	Filename       string `json:"filename" jsonschema:"Display filename"`
	MimeType       string `json:"mime_type,omitempty" jsonschema:"Optional MIME type"`
	ContentBase64  string `json:"content_base64,omitempty" jsonschema:"Base64-encoded file bytes"`
	Text           string `json:"text,omitempty" jsonschema:"UTF-8 text content when not using content_base64"`
}

type ListAITasksInput struct {
	View    string `json:"view,omitempty" jsonschema:"all (default), uncategorized, or group"`
	GroupID string `json:"group_id,omitempty" jsonschema:"Group UUID when view=group"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum tasks to return"`
}

type ListAITasksOutput struct {
	Items []records.AITaskView `json:"items"`
}

type ClaimAITaskInput struct {
	TaskID         string `json:"task_id" jsonschema:"AI task UUID to claim"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional expected base_revision_id"`
}

type GetCaseInput struct {
	CaseID string `json:"case_id" jsonschema:"Case UUID"`
}

type GetCaseOutput struct {
	Case      domain.Case           `json:"case"`
	History   []domain.CaseEvent    `json:"history"`
	Revisions []domain.CaseRevision `json:"revisions"`
}

type ReadAttachmentInput struct {
	CaseID       string `json:"case_id" jsonschema:"Case UUID"`
	AttachmentID string `json:"attachment_id" jsonschema:"Attachment UUID"`
}

type ReadAttachmentOutput struct {
	Attachment    domain.Attachment `json:"attachment"`
	Encoding      string            `json:"encoding"`
	ContentBase64 string            `json:"content_base64,omitempty"`
	Text          string            `json:"text,omitempty"`
}

type SubmitProposalInput struct {
	CaseID                string             `json:"case_id" jsonschema:"Target case UUID"`
	BaseRevisionID        string             `json:"base_revision_id" jsonschema:"Required optimistic current revision UUID"`
	LeaseID               string             `json:"lease_id,omitempty" jsonschema:"Optional lease UUID from records_claim_ai_task"`
	SuggestedScope        *domain.Scope      `json:"suggested_scope,omitempty" jsonschema:"Suggested filing scope (does not auto-move private records)"`
	CreateMissingMerchant bool               `json:"create_missing_merchant,omitempty" jsonschema:"Explicitly create a missing merchant or branch named in the proposal within the current case scope"`
	Facts                 domain.RecordFacts `json:"facts" jsonschema:"Structured extraction, line items, funding, allocations, and asset proposals"`
	Model                 string             `json:"model,omitempty" jsonschema:"Model identifier"`
	SourceAttachmentIDs   []string           `json:"source_attachment_ids,omitempty" jsonschema:"Attachment UUIDs inspected"`
	RawExtraction         map[string]any     `json:"raw_extraction,omitempty" jsonschema:"Raw provenance metadata"`
	Questions             []string           `json:"questions,omitempty" jsonschema:"Unresolved questions for human reviewer"`
	Comment               string             `json:"comment,omitempty" jsonschema:"Reviewer-facing explanation"`
}

type AddCommentInput struct {
	CaseID  string `json:"case_id" jsonschema:"Target case UUID"`
	Comment string `json:"comment" jsonschema:"Comment text"`
}

type ListAssetsInput struct {
	View           string `json:"view,omitempty" jsonschema:"all, uncategorized, or group"`
	GroupID        string `json:"group_id,omitempty" jsonschema:"Group UUID when view=group"`
	Query          string `json:"query,omitempty" jsonschema:"Search query"`
	WarrantyActive bool   `json:"warranty_active,omitempty" jsonschema:"Filter to active warranties"`
}

type ListAssetsOutput struct {
	Items []domain.Asset `json:"items"`
}

func decodeFilePayload(b64, txt string) ([]byte, error) {
	if b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	return []byte(txt), nil
}

func registerTools(srv *mcp.Server, svc *records.Records) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_context",
		Description: "Fetch authorized groups, contacts, vendors, branches, context notes, and standing rules.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetContextInput) (*mcp.CallToolResult, *domain.ContextPayload, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.GetContext(ctx, actor, in.GroupID, in.CaseID)
		return nil, res, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_search_cases",
		Description: "Search accessible cases by view, group, queue, state, or query.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SearchCasesInput) (*mcp.CallToolResult, *domain.CaseListResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.ListCases(ctx, actor, records.ListCasesFilter{
			View:          in.View,
			GroupID:       in.GroupID,
			Queue:         in.Queue,
			ApprovalState: in.ApprovalState,
			Query:         in.Query,
			Cursor:        in.Cursor,
			Limit:         in.Limit,
		})
		return nil, res, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_capture_case",
		Description: "Create one or more cases with attachments, capture note, processing mode, and optional initial extraction facts.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CaptureCaseInput) (*mcp.CallToolResult, *CaptureCaseOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		scope := domain.Scope{Kind: domain.ScopeKind(in.ScopeKind), GroupID: in.GroupID}
		if scope.Kind == "" {
			scope.Kind = domain.ScopeUncategorized
		}
		var files []records.CaptureFileInput
		for _, f := range in.Files {
			data, dErr := decodeFilePayload(f.ContentBase64, f.Text)
			if dErr != nil {
				return nil, nil, fmt.Errorf("invalid base64 for %q: %w", f.Filename, dErr)
			}
			role := storage.Role(f.Role)
			if role == "" {
				role = storage.RoleOriginal
			}
			files = append(files, records.CaptureFileInput{
				Filename:     f.Filename,
				DeclaredMime: f.MimeType,
				Reader:       bytes.NewReader(data),
				Role:         role,
				Source:       "mcp",
			})
		}
		created, err := svc.CaptureCases(ctx, actor, records.CaptureCaseInput{
			Scope:          scope,
			ProcessingMode: domain.ProcessingMode(in.ProcessingMode),
			CaptureNote:    in.CaptureNote,
			SeparateCases:  in.SeparateCases,
			Files:          files,
			Facts:          in.Facts,
			Model:          in.Model,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &CaptureCaseOutput{Cases: created}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_upload_attachment",
		Description: "Upload an immutable original or derived preview attachment onto an existing accessible case.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UploadAttachmentInput) (*mcp.CallToolResult, *domain.Attachment, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		data, err := decodeFilePayload(in.ContentBase64, in.Text)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid base64 payload: %w", err)
		}
		att, err := svc.AttachFile(ctx, actor, records.AttachFileInput{
			CaseID:         in.CaseID,
			BaseRevisionID: in.BaseRevisionID,
			Role:           storage.Role(in.Role),
			DerivedFromID:  in.DerivedFromID,
			Filename:       in.Filename,
			DeclaredMime:   in.MimeType,
			Source:         "mcp",
			Reader:         bytes.NewReader(data),
		})
		return nil, att, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_list_ai_tasks",
		Description: "List bounded AI triage/redo/enhancement tasks eligible for processing (excludes human_only and unreleased human_first).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListAITasksInput) (*mcp.CallToolResult, *ListAITasksOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		items, err := svc.ListAITasks(ctx, actor, records.ListAITasksFilter{
			View:    in.View,
			GroupID: in.GroupID,
			Limit:   in.Limit,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if items == nil {
			items = []records.AITaskView{}
		}
		return nil, &ListAITasksOutput{Items: items}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_claim_ai_task",
		Description: "Claim an eligible AI task with lease and optimistic revision guard, returning case, history, and context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ClaimAITaskInput) (*mcp.CallToolResult, *records.ClaimedTaskResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.ClaimAITask(ctx, actor, in.TaskID, records.ClaimAITaskInput{BaseRevisionID: in.BaseRevisionID})
		return nil, res, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_case",
		Description: "Get current case details, attachments, draft/approved facts, timeline history, and revisions.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetCaseInput) (*mcp.CallToolResult, *GetCaseOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		c, err := svc.GetCase(ctx, actor, in.CaseID)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		hist, err := svc.GetCaseHistory(ctx, actor, in.CaseID)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		revs, err := svc.ListCaseRevisions(ctx, actor, in.CaseID)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &GetCaseOutput{Case: *c, History: hist, Revisions: revs}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_read_attachment",
		Description: "Fetch an authorized attachment's content (utf8 text for text/email/json, base64 for binary up to 5 MiB).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ReadAttachmentInput) (*mcp.CallToolResult, *ReadAttachmentOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		att, f, err := svc.OpenAttachment(ctx, actor, in.CaseID, in.AttachmentID)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		defer f.Close()

		const maxMCPRead = 5 << 20
		b, err := io.ReadAll(io.LimitReader(f, maxMCPRead+1))
		if err != nil {
			return nil, nil, err
		}
		if len(b) > maxMCPRead {
			previewHint := ""
			if c, cErr := svc.GetCase(ctx, actor, in.CaseID); cErr == nil {
				for _, a := range c.Attachments {
					if a.Role == string(storage.RolePreview) && (a.DerivedFromID == "" || a.DerivedFromID == att.ID) && a.SizeBytes <= maxMCPRead {
						previewHint = fmt.Sprintf("; smaller preview attachment available: %s", a.ID)
						break
					}
				}
			}
			return nil, nil, fmt.Errorf("attachment %s (%d bytes) exceeds 5 MiB MCP inline read limit; fetch verbatim bytes with your Bearer token via GET /api/v1/cases/%s/attachments/%s/content%s", att.ID, att.SizeBytes, in.CaseID, att.ID, previewHint)
		}
		out := &ReadAttachmentOutput{Attachment: *att}
		if strings.HasPrefix(att.MimeType, "text/") || att.MimeType == "application/json" || att.MimeType == "message/rfc822" {
			out.Encoding = "utf8"
			out.Text = string(b)
		} else {
			out.Encoding = "base64"
			out.ContentBase64 = base64.StdEncoding.EncodeToString(b)
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_submit_proposal",
		Description: "Submit a versioned extraction/classification/allocation/asset proposal with base_revision_id guard.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SubmitProposalInput) (*mcp.CallToolResult, *domain.Case, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		c, err := svc.SubmitProposal(ctx, actor, in.CaseID, records.SubmitProposalInput{
			BaseRevisionID:        in.BaseRevisionID,
			LeaseID:               in.LeaseID,
			SuggestedScope:        in.SuggestedScope,
			CreateMissingMerchant: in.CreateMissingMerchant,
			Facts:                 in.Facts,
			Model:                 in.Model,
			SourceAttachmentIDs:   in.SourceAttachmentIDs,
			RawExtraction:         in.RawExtraction,
			Questions:             in.Questions,
			Comment:               in.Comment,
		})
		return nil, c, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_add_comment",
		Description: "Append a comment to a case's append-only timeline.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AddCommentInput) (*mcp.CallToolResult, *domain.CaseEvent, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		ev, err := svc.AddComment(ctx, actor, in.CaseID, in.Comment)
		return nil, ev, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "records_create_vendor", Description: "Create a canonical merchant in an authorized scope. Requires vendors:write.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in records.CreateVendorInput) (*mcp.CallToolResult, *domain.Vendor, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		vendor, err := svc.CreateVendor(ctx, actor, in)
		return nil, vendor, formatErr(err)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "records_create_vendor_location", Description: "Create a branch of an authorized merchant. Requires vendors:write.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		VendorID string `json:"vendor_id"`
		records.CreateVendorLocationInput
	}) (*mcp.CallToolResult, *domain.VendorLocation, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		location, err := svc.CreateVendorLocation(ctx, actor, in.VendorID, in.CreateVendorLocationInput)
		return nil, location, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_list_assets",
		Description: "List accessible inventory and warranty assets.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListAssetsInput) (*mcp.CallToolResult, *ListAssetsOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		items, err := svc.ListAssets(ctx, actor, records.ListAssetsFilter{
			View:           in.View,
			GroupID:        in.GroupID,
			Query:          in.Query,
			WarrantyActive: in.WarrantyActive,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		return nil, &ListAssetsOutput{Items: items}, nil
	})
}

// Unused json import guard if refactored later.
var _ = json.Marshal

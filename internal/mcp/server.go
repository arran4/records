package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

// serverInstructions is the baseline workflow guide; no separately installed skill is required.
const serverInstructions = `Records stores receipt/invoice evidence and proposed facts for human review. You can never approve; every proposal stays pending_review. Never invent merchants, dates, prices, tax or payment details; put doubts in questions.

Workflow A - user gives you receipt photos/documents and asks to add them:
1. records_get_context (once) to reuse merchant ids/branches, groups and rules. Do not set a group or split unless the user, a note or a rule says so; group membership alone is not split intent. Splitting is independent of filing scope: a private record can be split with individual contacts (or proposed_contacts created only on human approval), and group-filed records remain unsplit unless explicitly requested.
2. For each distinct receipt call records_capture_case once with files (original bytes: use path on a local server, else content_base64; never re-type or alter them) AND facts read from the image: document_kind, vendor, record_date, currency, total_minor, tax/discount, and ALL legible purchased lines (description, quantity, unit_price_minor, line_total_minor) in integer minor units, with itemisation=complete|partial|summary_only|unreadable. Line totals cannot be negative: record discounts in discount_minor (receipt or line). Use a fresh idempotency_key per receipt and reuse it to retry. Several images of one receipt go in one call; separate receipts need separate calls (facts are not copied across cases).
3. Check each result: cases[].attachments[].sha256, approval_state=pending_review and validation.discrepancies; fix gaps with records_submit_proposal using the case's revision_id.
If you cannot read the image bytes or cannot send them inline, do NOT claim the original was stored or fabricate bytes:
- Either call records_prepare_evidence_upload to get a short-lived presigned upload_url (direct binary PUT or multipart POST) — pass record_id to attach automatically to an existing record, or omit it and pass the returned artifact_id in records_capture_case artifact_ids.
- Or pass expect_evidence=true on records_capture_case (no fabricated bytes) and give the user the returned attach_url to upload the original directly to that record (do not create a duplicate record). You can also attach exact original bytes to an existing record with records_upload_attachment.

Workflow B - process queued work: records_list_ai_tasks, records_claim_ai_task (lease), records_read_attachment (use the preview or REST for >5 MiB), then records_submit_proposal with base_revision_id and lease_id.

Workflow C - correct/enrich or verify: records_search_cases, records_get_case, then records_submit_proposal with the current revision_id (keep line ids and human edits; on revision_conflict re-read). Full guidance: ` + skillResourceURI

// NewServer creates an MCP server exposing deliberate, scoped Records tools
// backed by the shared application service layer.
func NewServer(svc *records.Records) *mcp.Server { return newServer(svc, false) }

// NewLocalServer is NewServer for the local stdio transport, where the agent
// shares the user's machine: tools may also read original files by absolute
// path so the model never has to re-type image bytes. Never use it for HTTP.
func NewLocalServer(svc *records.Records) *mcp.Server { return newServer(svc, true) }

func newServer(svc *records.Records, localFiles bool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "records",
		Title:   "Records",
		Version: svc.AppVersion(),
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
		KeepAlive:    30 * time.Second,
	})

	srv.AddReceivingMiddleware(mcpLoggingMiddleware)
	registerResources(srv)
	registerTools(srv, svc, localFiles)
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

// NewHTTPHandler returns a stateless Streamable HTTP MCP handler wrapped with
// explicit cross-origin protection. Records /mcp exposes only tools and a
// static resource (no server-initiated requests or standalone SSE push), so
// stateless mode avoids in-memory session IDs that return 404 after reconnects
// or server restarts. The caller must wrap it in authentication middleware
// that populates api.WithActor(ctx, actor).
func NewHTTPHandler(svc *records.Records) http.Handler {
	srv := NewServer(svc)
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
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
	Filename      string `json:"filename,omitempty" jsonschema:"Original filename (required unless path is given)"`
	MimeType      string `json:"mime_type,omitempty" jsonschema:"MIME type of the file (for example image/jpeg, image/png, application/pdf)"`
	Role          string `json:"role,omitempty" jsonschema:"original or preview (default original)"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"Exact raw file bytes encoded as standard base64 (never OCR-reconstruct, redraw, or fabricate bytes)"`
	Text          string `json:"text,omitempty" jsonschema:"UTF-8 text content when not using content_base64"`
	Path          string `json:"path,omitempty" jsonschema:"Absolute local file path (local stdio server only); preferred for photos so bytes are stored verbatim without being re-typed"`
}

type CaptureCaseInput struct {
	ScopeKind      string               `json:"scope_kind,omitempty" jsonschema:"uncategorized (default) or group"`
	GroupID        string               `json:"group_id,omitempty" jsonschema:"Target group UUID when scope_kind=group"`
	ProcessingMode string               `json:"processing_mode,omitempty" jsonschema:"normal (default), human_first, or human_only"`
	CaptureNote    string               `json:"capture_note,omitempty" jsonschema:"Context note for the captured case(s)"`
	SeparateCases  bool                 `json:"separate_cases,omitempty" jsonschema:"When true, create one case per file"`
	Files          []CaptureFilePayload `json:"files,omitempty" jsonschema:"Optional attached files"`
	ArtifactIDs    []string             `json:"artifact_ids,omitempty" jsonschema:"Optional artifact_id values already uploaded via records_prepare_evidence_upload (direct PUT or multipart POST) to attach to the new record"`
	Facts          *domain.RecordFacts  `json:"facts,omitempty" jsonschema:"Optional initial extraction facts (leaves case in pending_review)"`
	Model          string               `json:"model,omitempty" jsonschema:"Optional extracting model identifier"`
	ExpectEvidence bool                 `json:"expect_evidence,omitempty" jsonschema:"Set true when the user provided a receipt photo or document that should be stored as original evidence. If no files are attached, the response marks evidence_status=missing and returns attach_url and upload_options."`
	IdempotencyKey string               `json:"idempotency_key,omitempty" jsonschema:"Client-generated unique key per receipt for sequential retry replay (not atomic across concurrent calls); replayed output reflects the original capture snapshot, not later attachments"`
}

type CaptureCaseOutcome struct {
	CaseID                  string `json:"case_id"`
	RecordID                string `json:"record_id,omitempty"`
	EvidenceStatus          string `json:"evidence_status"`
	OriginalAttachmentCount int    `json:"original_attachment_count"`
	CaseURL                 string `json:"case_url,omitempty"`
	RecordURL               string `json:"record_url,omitempty"`
	AttachURL               string `json:"attach_url,omitempty"`
}

type CaptureCaseOutput struct {
	Cases          []domain.Case        `json:"cases"`
	Replayed       bool                 `json:"replayed,omitempty"`
	EvidenceStatus string               `json:"evidence_status"`
	CaseURL        string               `json:"case_url,omitempty"`
	RecordURL      string               `json:"record_url,omitempty"`
	AttachURL      string               `json:"attach_url,omitempty"`
	UploadOptions  []string             `json:"upload_options,omitempty"`
	Outcomes       []CaptureCaseOutcome `json:"outcomes,omitempty"`
}

type PrepareEvidenceUploadInput struct {
	RecordID       string `json:"record_id,omitempty" jsonschema:"Optional existing record UUID (alias: case_id). When set, uploading to upload_url attaches directly to that record with no second MCP call."`
	CaseID         string `json:"case_id,omitempty" jsonschema:"Compatibility alias for record_id"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional optimistic base revision UUID when attaching to an existing record"`
	ScopeKind      string `json:"scope_kind,omitempty" jsonschema:"uncategorized (default) or group when staging before record creation"`
	GroupID        string `json:"group_id,omitempty" jsonschema:"Target group UUID when scope_kind=group"`
	Filename       string `json:"filename" jsonschema:"Original filename (for example receipt.jpg)"`
	MimeType       string `json:"mime_type,omitempty" jsonschema:"Declared MIME type (for example image/jpeg, image/png, application/pdf)"`
	Role           string `json:"role,omitempty" jsonschema:"original (default) or preview; never label a compressed derivative as original"`
	DerivedFromID  string `json:"derived_from_id,omitempty" jsonschema:"Original attachment UUID when role=preview"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty" jsonschema:"Optional 64-character hex SHA-256 checksum verified on upload"`
}

type UploadAttachmentInput struct {
	CaseID         string `json:"case_id" jsonschema:"Target case UUID"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional optimistic base revision UUID"`
	Role           string `json:"role,omitempty" jsonschema:"original or preview (default original)"`
	DerivedFromID  string `json:"derived_from_id,omitempty" jsonschema:"Original attachment UUID when role=preview"`
	Filename       string `json:"filename,omitempty" jsonschema:"Display filename (required unless path is given)"`
	MimeType       string `json:"mime_type,omitempty" jsonschema:"MIME type of the file (for example image/jpeg, image/png, application/pdf)"`
	ContentBase64  string `json:"content_base64,omitempty" jsonschema:"Exact raw file bytes encoded as standard base64 (never OCR-reconstruct, redraw, or fabricate bytes)"`
	Text           string `json:"text,omitempty" jsonschema:"UTF-8 text content when not using content_base64"`
	Path           string `json:"path,omitempty" jsonschema:"Absolute local file path (local stdio server only)"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"Client-generated unique key for sequential retry replay (not atomic across concurrent calls); resending the same key and payload returns the existing attachment instead of creating a duplicate"`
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

func validateFileSource(b64, txt, path string) error {
	count := 0
	if b64 != "" {
		count++
	}
	if txt != "" {
		count++
	}
	if path != "" {
		count++
	}
	if count == 0 {
		return domain.ValidationError("empty_file_payload", "file payload is required: provide content_base64, text, or path (local stdio only)", nil)
	}
	if count > 1 {
		return domain.ValidationError("conflicting_file_source", "provide only one of content_base64, text, or path", nil)
	}
	return nil
}

// openLocalRegularFile opens an absolute regular file without blocking on FIFOs
// and enforces non-empty and maxBytes before reading. Only the local stdio server
// enables it; hosted servers must never read server paths.
func openLocalRegularFile(enabled bool, path string, maxBytes int64) (*os.File, error) {
	if !enabled {
		return nil, domain.ValidationError("path_unsupported", "path is only available on the local stdio MCP server; send content_base64, or ask the user to upload the file in the Records web inbox", nil)
	}
	if !filepath.IsAbs(path) {
		return nil, domain.ValidationError("invalid_path", "path must be absolute", nil)
	}
	f, err := openReadOnlyNoBlock(path)
	if err != nil {
		return nil, domain.ValidationError("invalid_path", "cannot open path: "+err.Error(), nil)
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, domain.ValidationError("invalid_path", "path must be a regular file", nil)
	}
	if st.Size() == 0 {
		_ = f.Close()
		return nil, domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
	}
	if maxBytes > 0 && st.Size() > maxBytes {
		_ = f.Close()
		return nil, domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", maxBytes), nil)
	}
	return f, nil
}

func readBoundedFile(r io.Reader, maxBytes int64) ([]byte, error) {
	var data []byte
	var err error
	if maxBytes <= 0 {
		data, err = io.ReadAll(r)
	} else {
		data, err = io.ReadAll(io.LimitReader(r, maxBytes+1))
	}
	if err != nil {
		return nil, domain.ValidationError("invalid_path", "cannot read file: "+err.Error(), nil)
	}
	if len(data) == 0 {
		return nil, domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", maxBytes), nil)
	}
	return data, nil
}

func classifyFileSource(b64, txt, path string) string {
	switch {
	case path != "":
		return "path"
	case b64 != "":
		return "base64"
	case txt != "":
		return "text"
	default:
		return "none"
	}
}

func mergeKind(cur, next string) string {
	if cur == "" {
		return next
	}
	if cur == next {
		return cur
	}
	return "mixed"
}

func ingestRejectionReason(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	var apiErr *domain.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "empty_file_payload":
			return "empty_payload"
		case "conflicting_file_source":
			return "conflicting_source"
		case "file_too_large":
			return "file_too_large"
		case "path_unsupported":
			return "path_unsupported"
		case "invalid_path":
			return "invalid_path"
		case "filename_required":
			return "filename_required"
		}
	}
	return fallback
}

func buildCaptureOutput(cases []domain.Case, expectEvidence bool, publicURL string, replayed bool) *CaptureCaseOutput {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	outcomes := make([]CaptureCaseOutcome, 0, len(cases))
	allRetained := len(cases) > 0
	for _, c := range cases {
		origCount := 0
		for _, a := range c.Attachments {
			if a.Role == string(storage.RoleOriginal) && a.SizeBytes > 0 {
				origCount++
			}
		}
		status := "retained"
		if origCount == 0 {
			allRetained = false
			if expectEvidence {
				status = "missing"
			} else {
				status = "no_files_attached"
			}
		}
		var caseURL, attachURL string
		if base != "" {
			caseURL = base + "/?case=" + url.QueryEscape(c.ID)
			attachURL = caseURL + "&action=attach"
		}
		outcomes = append(outcomes, CaptureCaseOutcome{
			CaseID:                  c.ID,
			RecordID:                c.ID,
			EvidenceStatus:          status,
			OriginalAttachmentCount: origCount,
			CaseURL:                 caseURL,
			RecordURL:               caseURL,
			AttachURL:               attachURL,
		})
	}
	aggStatus := "no_files_attached"
	if len(outcomes) > 0 {
		if allRetained {
			aggStatus = "retained"
		} else if expectEvidence {
			aggStatus = "missing"
		}
	}
	out := &CaptureCaseOutput{
		Cases:          cases,
		Replayed:       replayed,
		EvidenceStatus: aggStatus,
		Outcomes:       outcomes,
	}
	if len(outcomes) == 1 {
		out.CaseURL = outcomes[0].CaseURL
		out.RecordURL = outcomes[0].RecordURL
		out.AttachURL = outcomes[0].AttachURL
	}
	if aggStatus == "missing" {
		out.UploadOptions = []string{"records_prepare_evidence_upload", "records_upload_attachment", "attach_url"}
	}
	return out
}

// logEvidenceIngest records bounded, secret-free evidence transfer diagnostics.
// Never log raw bytes, filenames, receipt facts, or credentials.
func logEvidenceIngest(ctx context.Context, tool, result, reason string, fileCount int, sourceKind, attachmentRole string, expectEvidence bool, evidenceStatus string, storedBytes int64) {
	if sourceKind == "" {
		sourceKind = "none"
	}
	if attachmentRole == "" {
		attachmentRole = "none"
	}
	attrs := []any{
		"stage", "mcp.evidence_ingest",
		"tool", tool,
		"result", result,
		"file_count", fileCount,
		"source_kind", sourceKind,
		"attachment_role", attachmentRole,
		"expect_evidence", expectEvidence,
		"evidence_status", evidenceStatus,
		"stored_bytes", storedBytes,
	}
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	slog.InfoContext(ctx, "records.event", attrs...)
}

func registerTools(srv *mcp.Server, svc *records.Records, localFiles bool) {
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
		Description: "Store original receipt/document files as evidence and, in the same call, record extracted facts (merchant, date, totals, all legible purchased lines) as a pending_review proposal. Splitting is independent of filing scope: never set split_enabled=true without explicit split intent; private records can be split with contacts or facts.proposed_contacts (created only on human approval). One call per distinct receipt; several images of one receipt go together. Attach files with content_base64, or with an absolute path when the server is local (stdio) so photo bytes are never re-typed. Without facts the case is only queued for processing. Facts are never copied across cases, so facts with separate_cases and several files is rejected. Pass idempotency_key to make retries safe.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CaptureCaseInput) (*mcp.CallToolResult, *CaptureCaseOutput, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		scope := domain.Scope{Kind: domain.ScopeKind(in.ScopeKind), GroupID: in.GroupID}
		if scope.Kind == "" {
			scope.Kind = domain.ScopeUncategorized
		}
		// Authorize capture scope before any file access or idempotency replay.
		if err := svc.AuthorizeCapture(ctx, actor, scope); err != nil {
			return nil, nil, formatErr(err)
		}
		if in.Facts != nil && in.SeparateCases && (len(in.Files)+len(in.ArtifactIDs)) > 1 {
			return nil, nil, domain.ValidationError("facts_need_one_case", "facts describe a single receipt: capture each receipt with its own call instead of separate_cases", nil)
		}

		idemKey := strings.TrimSpace(in.IdempotencyKey)
		maxBytes := svc.MaxUploadBytes()
		var hashFiles []CaptureFilePayload
		if idemKey != "" {
			hashFiles = make([]CaptureFilePayload, len(in.Files))
		}
		var openFiles []*os.File
		defer func() {
			for _, lf := range openFiles {
				_ = lf.Close()
			}
		}()

		files := make([]records.CaptureFileInput, 0, len(in.Files))
		sourceKind := ""
		attachmentRole := ""
		for i, f := range in.Files {
			sk := classifyFileSource(f.ContentBase64, f.Text, f.Path)
			sourceKind = mergeKind(sourceKind, sk)
			role := storage.Role(f.Role)
			if role == "" {
				role = storage.RoleOriginal
			}
			attachmentRole = mergeKind(attachmentRole, string(role))
			if err := validateFileSource(f.ContentBase64, f.Text, f.Path); err != nil {
				logEvidenceIngest(ctx, "records_capture_case", "rejected", ingestRejectionReason(err, "invalid_source"), len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
				return nil, nil, formatErr(err)
			}
			var rd io.Reader
			name := f.Filename
			var digest string
			if f.Path != "" {
				lf, lErr := openLocalRegularFile(localFiles, f.Path, maxBytes)
				if lErr != nil {
					logEvidenceIngest(ctx, "records_capture_case", "rejected", ingestRejectionReason(lErr, "invalid_path"), len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, formatErr(lErr)
				}
				if name == "" {
					name = filepath.Base(f.Path)
				}
				if idemKey != "" {
					data, rErr := readBoundedFile(lf, maxBytes)
					_ = lf.Close()
					if rErr != nil {
						logEvidenceIngest(ctx, "records_capture_case", "rejected", ingestRejectionReason(rErr, "invalid_path"), len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
						return nil, nil, formatErr(rErr)
					}
					sum := sha256.Sum256(data)
					digest = hex.EncodeToString(sum[:])
					rd = bytes.NewReader(data)
				} else {
					openFiles = append(openFiles, lf)
					rd = lf
				}
			} else {
				if name == "" {
					err := domain.ValidationError("filename_required", "filename is required unless path is given", nil)
					logEvidenceIngest(ctx, "records_capture_case", "rejected", "filename_required", len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, formatErr(err)
				}
				data, dErr := decodeFilePayload(f.ContentBase64, f.Text)
				if dErr != nil {
					logEvidenceIngest(ctx, "records_capture_case", "rejected", "invalid_base64", len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, fmt.Errorf("invalid base64 for %q: %w", f.Filename, dErr)
				}
				if len(data) == 0 {
					err := domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
					logEvidenceIngest(ctx, "records_capture_case", "rejected", "empty_payload", len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, formatErr(err)
				}
				if maxBytes > 0 && int64(len(data)) > maxBytes {
					err := domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", maxBytes), nil)
					logEvidenceIngest(ctx, "records_capture_case", "rejected", "file_too_large", len(in.Files), sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, formatErr(err)
				}
				if idemKey != "" {
					sum := sha256.Sum256(data)
					digest = hex.EncodeToString(sum[:])
				}
				rd = bytes.NewReader(data)
			}
			if idemKey != "" {
				hashFiles[i] = CaptureFilePayload{Filename: name, MimeType: f.MimeType, Role: string(role), Text: digest}
			}
			files = append(files, records.CaptureFileInput{
				Filename:     name,
				DeclaredMime: f.MimeType,
				Reader:       rd,
				Role:         role,
				Source:       "mcp",
			})
		}

		const idemOp = "mcp.captureCase"
		var reqHash string
		if idemKey != "" {
			hashIn := in
			hashIn.ScopeKind = string(scope.Kind)
			hashIn.IdempotencyKey = idemKey
			hashIn.Files = hashFiles
			reqHash = records.HashIdempotencyPayload(hashIn)
			hit, _, prior, err := svc.CheckIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash)
			if err != nil {
				return nil, nil, formatErr(err)
			}
			if hit {
				// Replay stored capture snapshot directly so capture-only credentials
				// do not require cases:read to retry their own capture.
				var replayed []domain.Case
				if err := json.Unmarshal([]byte(prior), &replayed); err != nil {
					return nil, nil, err
				}
				out := buildCaptureOutput(replayed, in.ExpectEvidence, svc.PublicURL(), true)
				return nil, out, nil
			}
		}

		if len(in.ArtifactIDs) > 0 {
			sourceKind = mergeKind(sourceKind, "upload_url")
		}
		fileCount := len(in.Files) + len(in.ArtifactIDs)
		created, err := svc.CaptureCases(ctx, actor, records.CaptureCaseInput{
			Scope:          scope,
			ProcessingMode: domain.ProcessingMode(in.ProcessingMode),
			CaptureNote:    in.CaptureNote,
			SeparateCases:  in.SeparateCases,
			Files:          files,
			ArtifactIDs:    in.ArtifactIDs,
			Facts:          in.Facts,
			Model:          in.Model,
		})
		if err != nil {
			logEvidenceIngest(ctx, "records_capture_case", "rejected", ingestRejectionReason(err, "capture_error"), fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
			return nil, nil, formatErr(err)
		}
		if idemKey != "" {
			if err := svc.SaveIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash, 200, created); err != nil {
				slog.WarnContext(ctx, "records.event", "stage", "mcp.idempotency_save", "result", "error", "error", err.Error())
			}
		}
		var storedBytes int64
		for _, c := range created {
			for _, a := range c.Attachments {
				storedBytes += a.SizeBytes
				attachmentRole = mergeKind(attachmentRole, a.Role)
			}
		}
		out := buildCaptureOutput(created, in.ExpectEvidence, svc.PublicURL(), false)
		logEvidenceIngest(ctx, "records_capture_case", "ok", "", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, out.EvidenceStatus, storedBytes)
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_prepare_evidence_upload",
		Description: "Create a short-lived presigned upload_url (direct binary PUT or multipart POST) and stable artifact_id using Records' own storage. Omit record_id to stage files before calling records_capture_case with artifact_ids; set record_id to attach directly to an existing record with no second MCP call.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PrepareEvidenceUploadInput) (*mcp.CallToolResult, *domain.EvidenceUpload, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		recordID := strings.TrimSpace(in.RecordID)
		if recordID == "" {
			recordID = strings.TrimSpace(in.CaseID)
		}
		scope := domain.Scope{Kind: domain.ScopeKind(in.ScopeKind), GroupID: in.GroupID}
		if scope.Kind == "" {
			scope.Kind = domain.ScopeUncategorized
		}
		up, err := svc.PrepareEvidenceUpload(ctx, actor, records.PrepareEvidenceUploadInput{
			RecordID:       recordID,
			BaseRevisionID: in.BaseRevisionID,
			Scope:          scope,
			Role:           storage.Role(in.Role),
			DerivedFromID:  in.DerivedFromID,
			Filename:       in.Filename,
			DeclaredMime:   in.MimeType,
			ExpectedSHA256: in.ExpectedSHA256,
		})
		return nil, up, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_upload_attachment",
		Description: "Attach a single exact original or derived preview file to an existing accessible case without creating a duplicate case. Uses flat top-level fields (case_id, filename, mime_type, content_base64 or local stdio path). Pass idempotency_key to make sequential retries safe.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UploadAttachmentInput) (*mcp.CallToolResult, *domain.Attachment, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		// Authorize target case before any file access or idempotency lookup.
		if err := svc.AuthorizeCaseAttach(ctx, actor, in.CaseID); err != nil {
			return nil, nil, formatErr(err)
		}
		sourceKind := classifyFileSource(in.ContentBase64, in.Text, in.Path)
		role := storage.Role(in.Role)
		if role == "" {
			role = storage.RoleOriginal
		}
		expectOrig := role == storage.RoleOriginal
		if err := validateFileSource(in.ContentBase64, in.Text, in.Path); err != nil {
			logEvidenceIngest(ctx, "records_upload_attachment", "rejected", ingestRejectionReason(err, "invalid_source"), 1, sourceKind, string(role), expectOrig, "rejected", 0)
			return nil, nil, formatErr(err)
		}
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		maxBytes := svc.MaxUploadBytes()
		var rd io.Reader
		var digest string
		name := in.Filename
		if in.Path != "" {
			lf, lErr := openLocalRegularFile(localFiles, in.Path, maxBytes)
			if lErr != nil {
				logEvidenceIngest(ctx, "records_upload_attachment", "rejected", ingestRejectionReason(lErr, "invalid_path"), 1, sourceKind, string(role), expectOrig, "rejected", 0)
				return nil, nil, formatErr(lErr)
			}
			if name == "" {
				name = filepath.Base(in.Path)
			}
			if idemKey != "" {
				data, rErr := readBoundedFile(lf, maxBytes)
				_ = lf.Close()
				if rErr != nil {
					logEvidenceIngest(ctx, "records_upload_attachment", "rejected", ingestRejectionReason(rErr, "invalid_path"), 1, sourceKind, string(role), expectOrig, "rejected", 0)
					return nil, nil, formatErr(rErr)
				}
				sum := sha256.Sum256(data)
				digest = hex.EncodeToString(sum[:])
				rd = bytes.NewReader(data)
			} else {
				defer lf.Close()
				rd = lf
			}
		} else {
			if name == "" {
				err := domain.ValidationError("filename_required", "filename is required unless path is given", nil)
				logEvidenceIngest(ctx, "records_upload_attachment", "rejected", "filename_required", 1, sourceKind, string(role), expectOrig, "rejected", 0)
				return nil, nil, formatErr(err)
			}
			data, dErr := decodeFilePayload(in.ContentBase64, in.Text)
			if dErr != nil {
				logEvidenceIngest(ctx, "records_upload_attachment", "rejected", "invalid_base64", 1, sourceKind, string(role), expectOrig, "rejected", 0)
				return nil, nil, fmt.Errorf("invalid base64 payload: %w", dErr)
			}
			if len(data) == 0 {
				err := domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
				logEvidenceIngest(ctx, "records_upload_attachment", "rejected", "empty_payload", 1, sourceKind, string(role), expectOrig, "rejected", 0)
				return nil, nil, formatErr(err)
			}
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				err := domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", maxBytes), nil)
				logEvidenceIngest(ctx, "records_upload_attachment", "rejected", "file_too_large", 1, sourceKind, string(role), expectOrig, "rejected", 0)
				return nil, nil, formatErr(err)
			}
			if idemKey != "" {
				sum := sha256.Sum256(data)
				digest = hex.EncodeToString(sum[:])
			}
			rd = bytes.NewReader(data)
		}

		idemOp := "mcp.uploadAttachment:" + in.CaseID
		var reqHash string
		if idemKey != "" {
			hashIn := UploadAttachmentInput{
				CaseID:         in.CaseID,
				BaseRevisionID: in.BaseRevisionID,
				Role:           string(role),
				DerivedFromID:  in.DerivedFromID,
				Filename:       name,
				MimeType:       in.MimeType,
				Text:           digest,
				IdempotencyKey: idemKey,
			}
			reqHash = records.HashIdempotencyPayload(hashIn)
			hit, _, prior, err := svc.CheckIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash)
			if err != nil {
				return nil, nil, formatErr(err)
			}
			if hit {
				var replayed domain.Attachment
				if err := json.Unmarshal([]byte(prior), &replayed); err != nil {
					return nil, nil, err
				}
				return nil, &replayed, nil
			}
		}

		att, err := svc.AttachFile(ctx, actor, records.AttachFileInput{
			CaseID:         in.CaseID,
			BaseRevisionID: in.BaseRevisionID,
			Role:           role,
			DerivedFromID:  in.DerivedFromID,
			Filename:       name,
			DeclaredMime:   in.MimeType,
			Source:         "mcp",
			Reader:         rd,
		})
		if err != nil {
			logEvidenceIngest(ctx, "records_upload_attachment", "rejected", ingestRejectionReason(err, "attach_error"), 1, sourceKind, string(role), expectOrig, "rejected", 0)
			return nil, nil, formatErr(err)
		}
		if idemKey != "" {
			if err := svc.SaveIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash, 200, att); err != nil {
				slog.WarnContext(ctx, "records.event", "stage", "mcp.idempotency_save", "result", "error", "error", err.Error())
			}
		}
		evStatus := "retained"
		if role == storage.RolePreview {
			evStatus = "preview_only"
		}
		logEvidenceIngest(ctx, "records_upload_attachment", "ok", "", 1, sourceKind, string(role), expectOrig, evStatus, att.SizeBytes)
		return nil, att, nil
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
		Description: "Submit extracted or corrected facts (including all legible lines and itemisation completeness) as a pending_review proposal against the case's current revision_id. Splitting is independent of filing scope: leave split_enabled=false unless explicitly requested, and use facts.proposed_contacts for new contacts (created only on human approval). A lease is only needed for claimed queue tasks. It never approves; humans approve separately.",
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

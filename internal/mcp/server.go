package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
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
//
//go:embed server_instructions.md
var serverInstructions string

// NewServer creates an MCP server exposing deliberate, scoped Records tools
// backed by the shared application service layer.
func NewServer(svc *records.Records) *mcp.Server { return newServer(svc, false) }

// NewLocalServer is NewServer for the local stdio transport, where the agent
// shares the user's machine: tools may also read original files by absolute
// path so the model never has to re-type image bytes. Never use it for HTTP.
func NewLocalServer(svc *records.Records) *mcp.Server { return newServer(svc, true) }

func newServer(svc *records.Records, localFiles bool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:        "records",
		Title:       "Records",
		Description: "Self-hosted receipt, invoice, document, warranty, and shared-expense archive with exact minor-unit accounting, immutable evidence/revision history, and human-approved AI proposals.",
		Version:     svc.AppVersion(),
	}, &mcp.ServerOptions{
		Instructions: strings.TrimSuffix(serverInstructions, "\n"),
		KeepAlive:    30 * time.Second,
	})

	srv.AddReceivingMiddleware(mcpProvenanceMiddleware(localFiles))
	srv.AddReceivingMiddleware(mcpLoggingMiddleware)
	registerResources(srv)
	registerTools(srv, svc, localFiles)
	registerCalculatorTools(srv, svc)
	registerWorkflowTools(srv, svc)
	return srv
}

func mcpProvenanceMiddleware(localFiles bool) mcp.Middleware {
	channel := "mcp_http"
	if localFiles {
		channel = "mcp_stdio"
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			clientName := ""
			if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
				if ip := ss.InitializeParams(); ip != nil && ip.ClientInfo != nil {
					clientName = ip.ClientInfo.Name
				}
			}
			ctx = records.WithProvenance(ctx, domain.Provenance{
				Channel:    channel,
				ClientName: clientName,
			})
			return next(ctx, method, req)
		}
	}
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
	GroupID  string `json:"group_id,omitempty" jsonschema:"Optional group UUID to filter notes/rules/vendors"`
	RecordID string `json:"record_id,omitempty" jsonschema:"Optional record UUID whose group context should be loaded"`
	CaseID   string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
}

type SearchCasesInput struct {
	View          string   `json:"view,omitempty" jsonschema:"Scope view: all, uncategorized, or group"`
	GroupID       string   `json:"group_id,omitempty" jsonschema:"Group UUID when view=group"`
	Queue         string   `json:"queue,omitempty" jsonschema:"Queue filter: all, all_active, human_triage, human_review, ai_processing, needs_information, history"`
	ApprovalState string   `json:"approval_state,omitempty" jsonschema:"Filter by approval_state"`
	Labels        []string `json:"labels,omitempty" jsonschema:"Exact structured label filters (case-insensitive trimmed match)"`
	LabelMatch    string   `json:"label_match,omitempty" jsonschema:"any (default) or all when multiple labels are provided"`
	SortBy        string   `json:"sort_by,omitempty" jsonschema:"Sort field: updated_at (default), record_date, created_at (upload date), or approved_at"`
	SortDir       string   `json:"sort_dir,omitempty" jsonschema:"Sort direction: desc (default) or asc"`
	Query         string   `json:"query,omitempty" jsonschema:"Search text across merchant, branch, reference, labels, and capture note"`
	Filter        string   `json:"filter,omitempty" jsonschema:"Structured filter expression, e.g. #groceries AND amount_min(20) NOT(has(split)), OR(vendor(Aldi), merchant:Coles), has(evidence|warranty|split|questions), scope(uncategorized|group:<id>), date_from/to, uploaded_from/to, approved_from/to"`
	Cursor        string   `json:"cursor,omitempty" jsonschema:"Pagination cursor from previous response"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Maximum items to return (1-100)"`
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
	ScopeKind      string               `json:"scope_kind,omitempty" jsonschema:"uncategorized (default when group_id is omitted) or group (required when group_id is supplied)"`
	GroupID        string               `json:"group_id,omitempty" jsonschema:"Target group UUID; requires scope_kind=group"`
	ProcessingMode string               `json:"processing_mode,omitempty" jsonschema:"normal (default), human_first, or human_only"`
	CaptureNote    string               `json:"capture_note,omitempty" jsonschema:"Context note for the captured record(s)"`
	SeparateCases  bool                 `json:"separate_cases,omitempty" jsonschema:"When true, create one record per file"`
	Files          []CaptureFilePayload `json:"files,omitempty" jsonschema:"Optional attached files"`
	ArtifactIDs    []string             `json:"artifact_ids,omitempty" jsonschema:"Optional artifact_id values already uploaded via records_prepare_evidence_upload (direct PUT or multipart POST) to attach to the new record"`
	Facts          *domain.RecordFacts  `json:"facts,omitempty" jsonschema:"Optional initial extraction facts (leaves record in pending_review); for negative discount/adjustment lines set kind=discount or adjustment"`
	Model          string               `json:"model,omitempty" jsonschema:"Optional extracting model identifier"`
	Questions      []string             `json:"questions,omitempty" jsonschema:"Optional unresolved questions for the human reviewer"`
	Comment        string               `json:"comment,omitempty" jsonschema:"Optional reviewer-facing annotation stored on the initial capture event"`
	ExpectEvidence bool                 `json:"expect_evidence,omitempty" jsonschema:"Set true when the user provided a receipt photo or document that should be stored as original evidence. If no files are attached, the response marks evidence_status=missing and returns attach_url and upload_options."`
	IdempotencyKey string               `json:"idempotency_key,omitempty" jsonschema:"Client-generated unique key per receipt for sequential retry replay (not atomic across concurrent calls); replayed output reflects the original capture snapshot, not later attachments"`
}

type CaptureCaseOutcome struct {
	RecordID                string `json:"record_id"`
	CaseID                  string `json:"case_id"`
	EvidenceStatus          string `json:"evidence_status"`
	OriginalAttachmentCount int    `json:"original_attachment_count"`
	RecordURL               string `json:"record_url,omitempty"`
	CaseURL                 string `json:"case_url,omitempty"`
	AttachURL               string `json:"attach_url,omitempty"`
}

type CaptureCaseOutput struct {
	Cases               []domain.Case               `json:"cases"`
	Replayed            bool                        `json:"replayed,omitempty"`
	EvidenceStatus      string                      `json:"evidence_status"`
	RecordURL           string                      `json:"record_url,omitempty"`
	CaseURL             string                      `json:"case_url,omitempty"`
	AttachURL           string                      `json:"attach_url,omitempty"`
	UploadOptions       []string                    `json:"upload_options,omitempty"`
	Outcomes            []CaptureCaseOutcome        `json:"outcomes,omitempty"`
	PotentialDuplicates []domain.PotentialDuplicate `json:"potential_duplicates,omitempty"`
	NextSteps           []string                    `json:"next_steps,omitempty"`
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
	RecordID               string `json:"record_id,omitempty" jsonschema:"Target record UUID"`
	CaseID                 string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	BaseRevisionID         string `json:"base_revision_id,omitempty" jsonschema:"Optional optimistic base revision UUID"`
	Role                   string `json:"role,omitempty" jsonschema:"original or preview (default original)"`
	DerivedFromID          string `json:"derived_from_id,omitempty" jsonschema:"Original attachment UUID when role=preview"`
	SupersedesAttachmentID string `json:"supersedes_attachment_id,omitempty" jsonschema:"Existing original attachment UUID when uploading an improved photo retake"`
	Filename               string `json:"filename,omitempty" jsonschema:"Display filename (required unless path is given)"`
	MimeType               string `json:"mime_type,omitempty" jsonschema:"MIME type of the file (for example image/jpeg, image/png, application/pdf)"`
	ContentBase64          string `json:"content_base64,omitempty" jsonschema:"Exact raw file bytes encoded as standard base64 (never OCR-reconstruct, redraw, or fabricate bytes)"`
	Text                   string `json:"text,omitempty" jsonschema:"UTF-8 text content when not using content_base64"`
	Path                   string `json:"path,omitempty" jsonschema:"Absolute local file path (local stdio server only)"`
	IdempotencyKey         string `json:"idempotency_key,omitempty" jsonschema:"Client-generated unique key for sequential retry replay (not atomic across concurrent calls); resending the same key and payload returns the existing attachment instead of creating a duplicate"`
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
	TaskID         string `json:"task_id,omitempty" jsonschema:"AI task UUID to claim (optional when record_id is provided)"`
	RecordID       string `json:"record_id,omitempty" jsonschema:"Target record UUID whose active queued AI task should be claimed"`
	CaseID         string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional expected base_revision_id"`
}

type PrepareRecordProcessingInput struct {
	RecordID       string `json:"record_id,omitempty" jsonschema:"Target record UUID to load and prepare for AI processing"`
	CaseID         string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	BaseRevisionID string `json:"base_revision_id,omitempty" jsonschema:"Optional expected current revision UUID"`
}

type GetCaseInput struct {
	RecordID string `json:"record_id,omitempty" jsonschema:"Record UUID"`
	CaseID   string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
}

type GetCaseOutput struct {
	Case      domain.Case           `json:"case"`
	RecordURL string                `json:"record_url,omitempty"`
	CaseURL   string                `json:"case_url,omitempty"`
	History   []domain.CaseEvent    `json:"history"`
	Revisions []domain.CaseRevision `json:"revisions"`
}

type GetRecordOutput struct {
	Record    domain.Case           `json:"record"`
	RecordURL string                `json:"record_url,omitempty"`
	CaseURL   string                `json:"case_url,omitempty"`
	History   []domain.CaseEvent    `json:"history"`
	Revisions []domain.CaseRevision `json:"revisions"`
}

type ReadAttachmentInput struct {
	RecordID     string `json:"record_id,omitempty" jsonschema:"Record UUID"`
	CaseID       string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	AttachmentID string `json:"attachment_id" jsonschema:"Attachment UUID"`
	Mode         string `json:"mode,omitempty" jsonschema:"Optional read mode: auto (default), preview, download_url, or base64"`
}

type PrepareEvidenceDownloadInput struct {
	RecordID     string `json:"record_id,omitempty" jsonschema:"Record UUID"`
	CaseID       string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	AttachmentID string `json:"attachment_id" jsonschema:"Attachment UUID"`
}

type ReadAttachmentOutput struct {
	Attachment        domain.Attachment `json:"attachment"`
	Encoding          string            `json:"encoding,omitempty"`
	ContentBase64     string            `json:"content_base64,omitempty"`
	Text              string            `json:"text,omitempty"`
	IsPreview         bool              `json:"is_preview,omitempty"`
	PreviewMimeType   string            `json:"preview_mime_type,omitempty"`
	PreviewSizeBytes  int               `json:"preview_size_bytes,omitempty"`
	PreviewWidth      int               `json:"preview_width,omitempty"`
	PreviewHeight     int               `json:"preview_height,omitempty"`
	DownloadURL       string            `json:"download_url,omitempty"`
	DownloadExpiresAt string            `json:"download_expires_at,omitempty"`
}

type SubmitProposalInput struct {
	RecordID              string             `json:"record_id,omitempty" jsonschema:"Target record UUID"`
	CaseID                string             `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	BaseRevisionID        string             `json:"base_revision_id" jsonschema:"Required optimistic current revision UUID"`
	LeaseID               string             `json:"lease_id,omitempty" jsonschema:"Optional lease UUID from records_claim_ai_task or records_prepare_record_processing"`
	TaskID                string             `json:"task_id,omitempty" jsonschema:"Optional AI task UUID (accepted gracefully alongside lease_id)"`
	SuggestedScope        *domain.Scope      `json:"suggested_scope,omitempty" jsonschema:"Suggested filing scope (does not auto-move private records)"`
	CreateMissingMerchant bool               `json:"create_missing_merchant,omitempty" jsonschema:"Explicitly create a missing merchant or branch named in the proposal within the current record scope"`
	Facts                 domain.RecordFacts `json:"facts" jsonschema:"Structured extraction, line items, funding, allocations, and asset proposals"`
	Model                 string             `json:"model,omitempty" jsonschema:"Model identifier"`
	SourceAttachmentIDs   []string           `json:"source_attachment_ids,omitempty" jsonschema:"Attachment UUIDs inspected"`
	SourceNoteVersions    []string           `json:"source_note_versions,omitempty" jsonschema:"Optional contextual note version references applied (e.g. ['note_id@v2'])"`
	RawExtraction         map[string]any     `json:"raw_extraction,omitempty" jsonschema:"Raw provenance metadata"`
	Questions             []string           `json:"questions,omitempty" jsonschema:"Unresolved questions for human reviewer"`
	Comment               string             `json:"comment,omitempty" jsonschema:"Reviewer-facing explanation"`
}

type RequestInformationInput struct {
	RecordID string `json:"record_id,omitempty" jsonschema:"Target record UUID"`
	CaseID   string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	Question string `json:"question" jsonschema:"Missing information question or clarification needed"`
	Blocking bool   `json:"blocking,omitempty" jsonschema:"True when this question blocks confident extraction or approval"`
}

type ResolveInformationInput struct {
	RecordID       string `json:"record_id,omitempty" jsonschema:"Target record UUID"`
	CaseID         string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	RequestID      string `json:"request_id" jsonschema:"Information request UUID"`
	Resolve        bool   `json:"resolve" jsonschema:"True to mark resolved; false to reopen"`
	ResolutionNote string `json:"resolution_note,omitempty" jsonschema:"Optional resolution answer or note"`
}

type AddCommentInput struct {
	RecordID string `json:"record_id,omitempty" jsonschema:"Target record UUID"`
	CaseID   string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
	Comment  string `json:"comment" jsonschema:"Comment text"`
}

type ListNotesInput struct {
	GroupID     string `json:"group_id,omitempty" jsonschema:"Optional group UUID filter"`
	ContextKind string `json:"context_kind,omitempty" jsonschema:"Optional context scope filter: account, group, vendor, record, or queue"`
	TargetID    string `json:"target_id,omitempty" jsonschema:"Optional target UUID (record_id, vendor_id, or group_id)"`
}

type GetNoteInput struct {
	NoteID string `json:"note_id" jsonschema:"Contextual note UUID"`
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

func resolveRecordID(recordID, caseID string, required bool) (string, error) {
	rid := strings.TrimSpace(recordID)
	cid := strings.TrimSpace(caseID)
	if rid != "" && cid != "" && rid != cid {
		return "", domain.ValidationError("conflicting_record_id", "record_id and case_id must match when both are provided", nil)
	}
	id := rid
	if id == "" {
		id = cid
	}
	if required && id == "" {
		return "", domain.ValidationError("missing_record_id", "record_id is required", nil)
	}
	return id, nil
}

func buildCaptureOutput(cases []domain.Case, expectEvidence bool, publicURL string, replayed bool) *CaptureCaseOutput {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	outcomes := make([]CaptureCaseOutcome, 0, len(cases))
	allRetained := len(cases) > 0
	var nextSteps []string
	hasDiscrepancies := false
	hasMissing := false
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
				hasMissing = true
			} else {
				status = "no_files_attached"
			}
		}
		if len(c.Validation.Discrepancies) > 0 {
			hasDiscrepancies = true
		}
		var caseURL, attachURL string
		if base != "" {
			caseURL = base + "/records/" + url.PathEscape(c.ID)
			attachURL = caseURL + "?attach=1"
		}
		outcomes = append(outcomes, CaptureCaseOutcome{
			RecordID:                c.ID,
			CaseID:                  c.ID,
			EvidenceStatus:          status,
			OriginalAttachmentCount: origCount,
			RecordURL:               caseURL,
			CaseURL:                 caseURL,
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
	if hasMissing {
		nextSteps = append(nextSteps, "Original evidence was not stored; attach it to the existing record via records_prepare_evidence_upload (direct PUT or multipart POST), records_upload_attachment, or share attach_url with the user.")
	}
	if hasDiscrepancies {
		nextSteps = append(nextSteps, "Review validation.discrepancies and update facts via records_submit_proposal using the record's current revision_id.")
	}
	if len(outcomes) > 0 {
		nextSteps = append(nextSteps, "All captured proposals remain pending_review until approved by a human in Records.")
	}
	out := &CaptureCaseOutput{
		Cases:          cases,
		Replayed:       replayed,
		EvidenceStatus: aggStatus,
		Outcomes:       outcomes,
		NextSteps:      nextSteps,
	}
	if len(outcomes) == 1 {
		out.RecordURL = outcomes[0].RecordURL
		out.CaseURL = outcomes[0].CaseURL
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
		Description: "Fetch authorized groups, contacts, vendors, branches, applicable versioned contextual notes (record > vendor > group > queue > account), and standing rules.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetContextInput) (*mcp.CallToolResult, *domain.ContextPayload, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, false)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.GetContext(ctx, actor, in.GroupID, rid)
		return nil, res, formatErr(err)
	})

	searchHandler := func(ctx context.Context, _ *mcp.CallToolRequest, in SearchCasesInput) (*mcp.CallToolResult, *domain.CaseListResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.ListCases(ctx, actor, records.ListCasesFilter{
			View:          in.View,
			GroupID:       in.GroupID,
			Queue:         in.Queue,
			ApprovalState: in.ApprovalState,
			Labels:        in.Labels,
			LabelMatch:    in.LabelMatch,
			SortBy:        in.SortBy,
			SortDir:       in.SortDir,
			Query:         in.Query,
			FilterExpr:    in.Filter,
			Cursor:        in.Cursor,
			Limit:         in.Limit,
		})
		return nil, res, formatErr(err)
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_search_records",
		Description: "Search accessible records by view, group, queue, state, exact labels (any/all), structured filter expression (e.g. #groceries AND amount_min(20), meta(utility.nmi=NMI123), attr(service.address), has(evidence|warranty|split|questions)), date sort (record_date/created_at/approved_at), or query.",
	}, searchHandler)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_search_cases",
		Description: "Search accessible records (alias of records_search_records for compatibility).",
	}, searchHandler)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_batch_reprocess_records",
		Description: "Safely queue a bounded batch (max 50) of authorized records for AI reprocessing with run-specific instructions stored only on each task (never permanent global rules). Supports dry_run=true preview/count, deduplicates active tasks, excludes archived/human_only/unreleased human_first, and never modifies labels or approved facts.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in records.BatchReprocessInput) (*mcp.CallToolResult, *records.BatchReprocessResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.BatchReprocessRecords(ctx, actor, in)
		return nil, res, formatErr(err)
	})

	captureHandler := func(toolName string) func(context.Context, *mcp.CallToolRequest, CaptureCaseInput) (*mcp.CallToolResult, *CaptureCaseOutput, error) {
		return func(ctx context.Context, _ *mcp.CallToolRequest, in CaptureCaseInput) (*mcp.CallToolResult, *CaptureCaseOutput, error) {
			actor, err := requireActor(ctx)
			if err != nil {
				return nil, nil, formatErr(err)
			}
			in.GroupID = strings.TrimSpace(in.GroupID)
			in.ScopeKind = strings.TrimSpace(in.ScopeKind)
			if in.GroupID != "" && in.ScopeKind == "" {
				return nil, nil, formatErr(domain.ValidationError("ambiguous_scope", "group_id was supplied without scope_kind='group'; specify scope_kind='group' or omit group_id for a private uncategorized record", nil))
			}
			if in.ScopeKind == string(domain.ScopeUncategorized) && in.GroupID != "" {
				return nil, nil, formatErr(domain.ValidationError("conflicting_scope", "cannot specify group_id when scope_kind is 'uncategorized'", nil))
			}
			if in.ScopeKind == string(domain.ScopeGroup) && in.GroupID == "" {
				return nil, nil, formatErr(domain.ValidationError("missing_group_id", "group_id is required when scope_kind is 'group'", nil))
			}
			if len(in.Files) == 0 && len(in.ArtifactIDs) == 0 && in.Facts == nil && strings.TrimSpace(in.CaptureNote) == "" {
				return nil, nil, formatErr(domain.ValidationError("empty_capture", "capture requires at least one of files, artifact_ids, facts, or capture_note; do not create empty records", nil))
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
			if len(in.ArtifactIDs) > 0 {
				sourceKind = "upload_url"
			}
			fileCount := len(in.Files) + len(in.ArtifactIDs)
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
					logEvidenceIngest(ctx, toolName, "rejected", ingestRejectionReason(err, "invalid_source"), fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
					return nil, nil, formatErr(err)
				}
				var rd io.Reader
				name := f.Filename
				var digest string
				if f.Path != "" {
					lf, lErr := openLocalRegularFile(localFiles, f.Path, maxBytes)
					if lErr != nil {
						logEvidenceIngest(ctx, toolName, "rejected", ingestRejectionReason(lErr, "invalid_path"), fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
						return nil, nil, formatErr(lErr)
					}
					if name == "" {
						name = filepath.Base(f.Path)
					}
					if idemKey != "" {
						data, rErr := readBoundedFile(lf, maxBytes)
						_ = lf.Close()
						if rErr != nil {
							logEvidenceIngest(ctx, toolName, "rejected", ingestRejectionReason(rErr, "invalid_path"), fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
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
						logEvidenceIngest(ctx, toolName, "rejected", "filename_required", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
						return nil, nil, formatErr(err)
					}
					data, dErr := decodeFilePayload(f.ContentBase64, f.Text)
					if dErr != nil {
						logEvidenceIngest(ctx, toolName, "rejected", "invalid_base64", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
						return nil, nil, fmt.Errorf("invalid base64 for %q: %w", f.Filename, dErr)
					}
					if len(data) == 0 {
						err := domain.ValidationError("empty_file_payload", "file payload cannot be empty (0 bytes)", nil)
						logEvidenceIngest(ctx, toolName, "rejected", "empty_payload", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
						return nil, nil, formatErr(err)
					}
					if maxBytes > 0 && int64(len(data)) > maxBytes {
						err := domain.ValidationError("file_too_large", fmt.Sprintf("file exceeds maximum upload size of %d bytes", maxBytes), nil)
						logEvidenceIngest(ctx, toolName, "rejected", "file_too_large", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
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
				hit, _, prior, err := svc.ClaimIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash)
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

			created, err := svc.CaptureCases(ctx, actor, records.CaptureCaseInput{
				Scope:          scope,
				ProcessingMode: domain.ProcessingMode(in.ProcessingMode),
				CaptureNote:    in.CaptureNote,
				SeparateCases:  in.SeparateCases,
				Files:          files,
				ArtifactIDs:    in.ArtifactIDs,
				Facts:          in.Facts,
				Model:          in.Model,
				Questions:      in.Questions,
				Comment:        in.Comment,
			})
			if err != nil {
				if idemKey != "" {
					svc.AbortIdempotency(ctx, actor.AccountID, idemOp, idemKey)
				}
				logEvidenceIngest(ctx, toolName, "rejected", ingestRejectionReason(err, "capture_error"), fileCount, sourceKind, attachmentRole, in.ExpectEvidence, "rejected", 0)
				return nil, nil, formatErr(err)
			}
			if idemKey != "" {
				if err := svc.CompleteIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash, 200, created); err != nil {
					slog.WarnContext(ctx, "records.event", "stage", "mcp.idempotency_save", "result", "error", "error", err.Error())
					return nil, nil, formatErr(err)
				}
			}
			var storedBytes int64
			var shas []string
			for _, c := range created {
				for _, a := range c.Attachments {
					storedBytes += a.SizeBytes
					shas = append(shas, a.SHA256)
					attachmentRole = mergeKind(attachmentRole, a.Role)
				}
			}
			out := buildCaptureOutput(created, in.ExpectEvidence, svc.PublicURL(), false)
			if len(created) > 0 {
				if dupes, dErr := svc.FindPotentialDuplicates(ctx, actor, created[0].ID, &created[0].Facts, shas); dErr == nil && len(dupes) > 0 {
					out.PotentialDuplicates = dupes
				}
			}
			logEvidenceIngest(ctx, toolName, "ok", "", fileCount, sourceKind, attachmentRole, in.ExpectEvidence, out.EvidenceStatus, storedBytes)
			return nil, out, nil
		}
	}
	const captureDesc = "Store original receipt/document files as evidence and, in the same call, record extracted facts (merchant, date, totals, all legible purchased lines) as a pending_review proposal. One call per distinct receipt; several images of one receipt go together. Supply scope_kind='group' whenever group_id is provided. Empty captures (no files, artifact_ids, facts, or capture_note) are rejected. Supply original bytes through content_base64, local stdio path, or successfully staged artifact_ids from records_prepare_evidence_upload. Facts with separate_cases and multiple files/artifacts are rejected; capture each receipt separately. Splitting is independent of filing scope: leave split_enabled=false unless explicitly requested, and use facts.proposed_contacts for new contacts (created only on human approval). For negative discount/adjustment lines, set kind='discount' or 'adjustment'. Pass idempotency_key for sequential retry replay."
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_capture_record",
		Description: captureDesc,
	}, captureHandler("records_capture_record"))
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_capture_case",
		Description: "Compatibility alias of records_capture_record. " + captureDesc,
	}, captureHandler("records_capture_case"))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_prepare_evidence_upload",
		Description: "Create a short-lived presigned upload_url (direct binary PUT or multipart POST) and stable artifact_id using Records' own storage. Omit record_id to stage files before calling records_capture_record (or its records_capture_case alias) with artifact_ids; set record_id to attach directly to an existing record with no second MCP call.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PrepareEvidenceUploadInput) (*mcp.CallToolResult, *domain.EvidenceUpload, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		recordID, err := resolveRecordID(in.RecordID, in.CaseID, false)
		if err != nil {
			return nil, nil, formatErr(err)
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
		Description: "Attach a single exact original or derived preview file to an existing accessible record without creating a duplicate record. Uses flat top-level fields (record_id or case_id, filename, mime_type, content_base64 or local stdio path). Pass idempotency_key to make sequential retries safe.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UploadAttachmentInput) (*mcp.CallToolResult, *domain.Attachment, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		targetID, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		in.CaseID = targetID
		// Authorize target record before any file access or idempotency lookup.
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
			hit, _, prior, err := svc.ClaimIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash)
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
			CaseID:                 in.CaseID,
			BaseRevisionID:         in.BaseRevisionID,
			Role:                   role,
			DerivedFromID:          in.DerivedFromID,
			SupersedesAttachmentID: in.SupersedesAttachmentID,
			Filename:               name,
			DeclaredMime:           in.MimeType,
			Source:                 "mcp",
			Reader:                 rd,
		})
		if err != nil {
			if idemKey != "" {
				svc.AbortIdempotency(ctx, actor.AccountID, idemOp, idemKey)
			}
			logEvidenceIngest(ctx, "records_upload_attachment", "rejected", ingestRejectionReason(err, "attach_error"), 1, sourceKind, string(role), expectOrig, "rejected", 0)
			return nil, nil, formatErr(err)
		}
		if idemKey != "" {
			if err := svc.CompleteIdempotency(ctx, actor.AccountID, idemOp, idemKey, reqHash, 200, att); err != nil {
				slog.WarnContext(ctx, "records.event", "stage", "mcp.idempotency_save", "result", "error", "error", err.Error())
				return nil, nil, formatErr(err)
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
		Name:        "records_select_preferred_attachment",
		Description: "Mark an existing original attachment as the preferred version in its evidence slot without deleting older originals.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ReadAttachmentInput) (*mcp.CallToolResult, *domain.Attachment, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		att, err := svc.SelectPreferredAttachment(ctx, actor, rid, in.AttachmentID)
		return nil, att, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_create_derived_preview",
		Description: "Create a non-destructive rotated/cropped derived preview (role=preview) from an original JPEG/PNG attachment without modifying original bytes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		RecordID     string `json:"record_id,omitempty" jsonschema:"Record UUID"`
		CaseID       string `json:"case_id,omitempty" jsonschema:"Deprecated alias for record_id"`
		AttachmentID string `json:"attachment_id" jsonschema:"Source original attachment UUID"`
		records.DerivedImageTransformInput
	}) (*mcp.CallToolResult, *domain.Attachment, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		att, err := svc.CreateDerivedImagePreview(ctx, actor, rid, in.AttachmentID, in.DerivedImageTransformInput)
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
		Description: "Claim an eligible AI task by task_id (or record_id/case_id) with lease and optimistic revision guard, returning case, history, and context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ClaimAITaskInput) (*mcp.CallToolResult, *records.ClaimedTaskResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if strings.TrimSpace(in.TaskID) != "" {
			res, err := svc.ClaimAITask(ctx, actor, strings.TrimSpace(in.TaskID), records.ClaimAITaskInput{BaseRevisionID: in.BaseRevisionID})
			return nil, res, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, false)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if rid == "" {
			return nil, nil, formatErr(domain.ValidationError("missing_task_or_record", "provide task_id or record_id", nil))
		}
		res, err := svc.ClaimAITaskByRecordID(ctx, actor, rid, records.ClaimAITaskInput{BaseRevisionID: in.BaseRevisionID})
		return nil, res, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_prepare_record_processing",
		Description: "Prepare a specific record for AI processing using only its record_id (no search/list call required). Atomically claims any eligible queued task when authorized, and returns current revision, task/lease info, evidence metadata, context, history, revisions, and next_actions.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PrepareRecordProcessingInput) (*mcp.CallToolResult, *records.PrepareRecordProcessingResult, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		res, err := svc.PrepareRecordForAIProcessing(ctx, actor, rid, records.ClaimAITaskInput{BaseRevisionID: in.BaseRevisionID})
		return nil, res, formatErr(err)
	})

	getRecordData := func(ctx context.Context, in GetCaseInput) (*domain.Case, []domain.CaseEvent, []domain.CaseRevision, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, nil, formatErr(err)
		}
		c, err := svc.GetCase(ctx, actor, rid)
		if err != nil {
			return nil, nil, nil, formatErr(err)
		}
		hist, err := svc.GetCaseHistory(ctx, actor, rid)
		if err != nil {
			return nil, nil, nil, formatErr(err)
		}
		revs, err := svc.ListCaseRevisions(ctx, actor, rid)
		if err != nil {
			return nil, nil, nil, formatErr(err)
		}
		return c, hist, revs, nil
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_record",
		Description: "Get current record details, attachments, draft/approved facts, timeline history, and revisions.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetCaseInput) (*mcp.CallToolResult, *GetRecordOutput, error) {
		c, hist, revs, err := getRecordData(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, &GetRecordOutput{Record: *c, RecordURL: svc.RecordURL(c.ID), CaseURL: svc.RecordURL(c.ID), History: hist, Revisions: revs}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_case",
		Description: "Get current record details, attachments, facts, history, and revisions (alias of records_get_record for compatibility).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetCaseInput) (*mcp.CallToolResult, *GetCaseOutput, error) {
		c, hist, revs, err := getRecordData(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, &GetCaseOutput{Case: *c, RecordURL: svc.RecordURL(c.ID), CaseURL: svc.RecordURL(c.ID), History: hist, Revisions: revs}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_prepare_evidence_download",
		Description: "Issue a short-lived, read-only signed HTTP download_url for a single authorized attachment without exposing bearer credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PrepareEvidenceDownloadInput) (*mcp.CallToolResult, *domain.EvidenceDownload, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		dl, err := svc.PrepareEvidenceDownload(ctx, actor, rid, in.AttachmentID)
		return nil, dl, formatErr(err)
	})

	// Register records_read_attachment via Server.AddTool (not generic mcp.AddTool)
	// so we return explicit Content blocks with nil StructuredContent — eliminating
	// go-sdk's automatic 2x base64 duplication that caused large image timeouts.
	srv.AddTool(&mcp.Tool{
		Name:        "records_read_attachment",
		Description: "Fetch an authorized attachment without duplicating base64 payloads. Returns compact metadata + short-lived download_url for the verbatim original. For JPEG/PNG images (mode=auto or preview), returns a bounded native MCP ImageContent preview (<=512 KiB, <=1600px) while leaving originals untouched on disk. Text files return utf8 text. Use mode=download_url for link-only or mode=base64 for explicit inline base64 (<=5 MiB).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"record_id": {"type": "string", "description": "Record UUID"},
				"case_id": {"type": "string", "description": "Deprecated alias for record_id"},
				"attachment_id": {"type": "string", "description": "Attachment UUID"},
				"mode": {"type": "string", "enum": ["auto", "preview", "download_url", "base64"], "description": "Optional read mode: auto (default), preview, download_url, or base64"}
			},
			"required": ["attachment_id"]
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		toolErr := func(err error) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			}, nil
		}
		var in ReadAttachmentInput
		if req.Params != nil && len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
				return toolErr(domain.ValidationError("invalid_arguments", "invalid arguments: "+err.Error(), nil))
			}
		}
		actor, err := requireActor(ctx)
		if err != nil {
			return toolErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return toolErr(err)
		}
		in.CaseID = rid
		mode := strings.ToLower(strings.TrimSpace(in.Mode))
		switch mode {
		case "", "auto", "preview", "download_url", "base64":
		default:
			return toolErr(domain.ValidationError("invalid_mode", fmt.Sprintf("invalid mode %q; use auto, preview, download_url, or base64", in.Mode), nil))
		}

		att, f, err := svc.OpenAttachment(ctx, actor, in.CaseID, in.AttachmentID)
		if err != nil {
			return toolErr(err)
		}
		defer f.Close()

		out := ReadAttachmentOutput{Attachment: *att}
		if dl, dlErr := svc.PrepareEvidenceDownload(ctx, actor, in.CaseID, att.ID); dlErr == nil {
			out.DownloadURL = dl.DownloadURL
			out.DownloadExpiresAt = dl.ExpiresAt
		}

		marshalText := func(v ReadAttachmentOutput) *mcp.TextContent {
			jb, _ := json.Marshal(v)
			return &mcp.TextContent{Text: string(jb)}
		}

		if mode == "download_url" {
			return &mcp.CallToolResult{
				Content: []mcp.Content{marshalText(out)},
			}, nil
		}

		isText := strings.HasPrefix(att.MimeType, "text/") || att.MimeType == "application/json" || att.MimeType == "message/rfc822"
		const maxMCPRead = 5 << 20
		if isText {
			b, err := io.ReadAll(io.LimitReader(f, maxMCPRead+1))
			if err != nil {
				return toolErr(err)
			}
			if len(b) > maxMCPRead {
				return toolErr(fmt.Errorf("attachment %s (%d bytes) exceeds 5 MiB MCP inline read limit; download via %s or authenticated GET /api/v1/cases/%s/attachments/%s/content", att.ID, att.SizeBytes, nonEmptyStr(out.DownloadURL, "REST"), in.CaseID, att.ID))
			}
			out.Encoding = "utf8"
			out.Text = string(b)
			return &mcp.CallToolResult{
				Content: []mcp.Content{marshalText(out)},
			}, nil
		}

		findPreviewHint := func() string {
			if c, cErr := svc.GetCase(ctx, actor, in.CaseID); cErr == nil {
				for _, a := range c.Attachments {
					if a.Role == string(storage.RolePreview) && (a.DerivedFromID == "" || a.DerivedFromID == att.ID) && a.SizeBytes <= maxMCPRead {
						return fmt.Sprintf("; smaller preview attachment available: %s", a.ID)
					}
				}
			}
			return ""
		}

		// Native bounded MCP ImageContent for JPEG/PNG in auto or preview mode.
		if isDecodableImageMIME(att.MimeType) && (mode == "" || mode == "auto" || mode == "preview") {
			const maxMCPImageSource = 25 << 20
			raw, err := io.ReadAll(io.LimitReader(f, maxMCPImageSource+1))
			if err != nil {
				return toolErr(err)
			}
			if len(raw) > maxMCPImageSource {
				return toolErr(fmt.Errorf("image %s (%d bytes) exceeds 25 MiB preview decoder limit; download original via %s or authenticated GET /api/v1/cases/%s/attachments/%s/content%s", att.ID, att.SizeBytes, nonEmptyStr(out.DownloadURL, "REST"), in.CaseID, att.ID, findPreviewHint()))
			}
			imgBytes, imgMime, isPrev, w, h, pErr := buildBoundedImagePreview(raw, att.MimeType)
			if pErr != nil {
				return toolErr(fmt.Errorf("could not generate preview for %s (%s): %w; download original via %s or GET /api/v1/cases/%s/attachments/%s/content%s", att.ID, att.MimeType, pErr, nonEmptyStr(out.DownloadURL, "REST"), in.CaseID, att.ID, findPreviewHint()))
			}
			out.Encoding = "image_content"
			out.IsPreview = isPrev
			out.PreviewMimeType = imgMime
			out.PreviewSizeBytes = len(imgBytes)
			out.PreviewWidth = w
			out.PreviewHeight = h
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					marshalText(out),
					&mcp.ImageContent{
						Data:     imgBytes,
						MIMEType: imgMime,
					},
				},
			}, nil
		}

		// Non-image binary or explicit mode=base64: single copy only (no StructuredContent duplication).
		b, err := io.ReadAll(io.LimitReader(f, maxMCPRead+1))
		if err != nil {
			return toolErr(err)
		}
		if len(b) > maxMCPRead {
			dlHint := ""
			if out.DownloadURL != "" {
				dlHint = fmt.Sprintf(" or short-lived download_url %s", out.DownloadURL)
			}
			return toolErr(fmt.Errorf("attachment %s (%d bytes) exceeds 5 MiB MCP inline read limit; fetch verbatim bytes with your Bearer token via GET /api/v1/cases/%s/attachments/%s/content%s%s", att.ID, att.SizeBytes, in.CaseID, att.ID, dlHint, findPreviewHint()))
		}
		out.Encoding = "base64"
		out.ContentBase64 = base64.StdEncoding.EncodeToString(b)
		return &mcp.CallToolResult{
			Content: []mcp.Content{marshalText(out)},
		}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_list_notes",
		Description: "List visible versioned contextual notes filtered by group_id, context_kind (account, group, vendor, record, queue), or target_id.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListNotesInput) (*mcp.CallToolResult, map[string]any, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		notes, err := svc.ListNotesFiltered(ctx, actor, records.ListNotesFilter{
			GroupID:     in.GroupID,
			ContextKind: in.ContextKind,
			TargetID:    in.TargetID,
		})
		if err != nil {
			return nil, nil, formatErr(err)
		}
		if notes == nil {
			notes = []domain.ContextNote{}
		}
		return nil, map[string]any{"items": notes}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_get_note",
		Description: "Get a visible contextual note with its immutable version history by note_id.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetNoteInput) (*mcp.CallToolResult, *domain.ContextNote, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		n, err := svc.GetNote(ctx, actor, in.NoteID)
		return nil, n, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_submit_proposal",
		Description: "Submit extracted or corrected facts (including all legible lines and itemisation completeness) as a pending_review proposal against the record's current revision_id. Splitting is independent of filing scope: leave split_enabled=false unless explicitly requested, and use facts.proposed_contacts for new contacts (created only on human approval). A lease is only needed for claimed queue tasks. It never approves; humans approve separately.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SubmitProposalInput) (*mcp.CallToolResult, *domain.Case, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		c, err := svc.SubmitProposal(ctx, actor, rid, records.SubmitProposalInput{
			BaseRevisionID:        in.BaseRevisionID,
			LeaseID:               in.LeaseID,
			SuggestedScope:        in.SuggestedScope,
			CreateMissingMerchant: in.CreateMissingMerchant,
			Facts:                 in.Facts,
			Model:                 in.Model,
			SourceAttachmentIDs:   in.SourceAttachmentIDs,
			SourceNoteVersions:    in.SourceNoteVersions,
			RawExtraction:         in.RawExtraction,
			Questions:             in.Questions,
			Comment:               in.Comment,
		})
		return nil, c, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_request_information",
		Description: "Add an explicit open missing-information question/request to a record without stranding queued AI work.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RequestInformationInput) (*mcp.CallToolResult, *domain.InformationRequest, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		req, err := svc.CreateInformationRequest(ctx, actor, rid, records.CreateInformationRequestInput{
			Question: in.Question,
			Blocking: in.Blocking,
		})
		return nil, req, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_resolve_information_request",
		Description: "Resolve or reopen an explicit information request on a record.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ResolveInformationInput) (*mcp.CallToolResult, *domain.InformationRequest, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		req, err := svc.ResolveInformationRequest(ctx, actor, rid, in.RequestID, records.ResolveInformationRequestInput{
			Resolve:        in.Resolve,
			ResolutionNote: in.ResolutionNote,
		})
		return nil, req, formatErr(err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "records_add_comment",
		Description: "Append a comment to a record's append-only timeline.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AddCommentInput) (*mcp.CallToolResult, *domain.CaseEvent, error) {
		actor, err := requireActor(ctx)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		rid, err := resolveRecordID(in.RecordID, in.CaseID, true)
		if err != nil {
			return nil, nil, formatErr(err)
		}
		ev, err := svc.AddComment(ctx, actor, rid, in.Comment)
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

	registerGuideTools(srv, svc)
}

func nonEmptyStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// Unused json import guard if refactored later.
var _ = json.Marshal

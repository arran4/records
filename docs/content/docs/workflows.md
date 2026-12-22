---
title: Receipt and expense workflows
weight: 20
---

# Receipt and expense workflows

## Capture
Open Records in your phone or desktop browser. Upload a receipt image or PDF, choose an appropriate group or private record, and choose how it may be processed. You can attach multiple files to a record, keeping the evidence with its extracted details.

## Choose who can process it

| Mode | Agent access |
| --- | --- |
| Normal | A record without extraction can enter the AI queue. |
| Human first | Hidden from agents until explicitly released for processing. |
| Human only | Never exposed to agent tools. |

A connected agent can propose record details; a human reviews the result and decides whether to approve it, correct it or request another pass. A saved draft is not an approval.

## Optional sharing and inventory

A group can represent a household or a business. Choose allocation only when an expense needs to be shared. Expense splitting is independent of filing scope: a private record can be split directly with individual contacts, or you can pick an existing group as shorthand to add its members as participants without moving or disclosing the record to that group. Proposed new contacts referenced in a split are created (or matched without mutating existing contacts) only when a human approves the record. Changing a group's membership later does not modify stored allocations on existing records. Merchant payments, allocations, and later repayments are separate facts. Inventory ownership is independent of payment shares; mark a purchase line as an asset when you want to retain its warranty and evidence.

See [the detailed purchasing, review, allocation and inventory workflow](setup.md#purchasing-review-allocation--inventory-workflow) for concrete controls and expected states. See [agent connections](connections.md) if you want help with processing the queue.

## Sending receipt photos to a connected assistant

Connect an assistant (see [agent connections](connections.md)) and ask it, for example, "add these receipts to Records and itemise them". The server's MCP instructions explain the steps, so no separately installed skill is required. The assistant stores the original images, reads the receipt, and proposes the merchant, date, totals, each purchased line and labels. Everything stays **pending review** until you approve it in the web UI; private receipts stay private and nothing is split unless you or a rule asks for it.

If the assistant cannot read or transmit the image bytes (some chat clients only expose text, or limit tool payload size), it should tell you so rather than claim the original was stored. Upload the photo in the Records web inbox instead and ask the assistant to process the queue.

### Workflow and API contract matrix

| Workflow | Calls (MCP tool / REST) | Gap found and change | Permission | Failure / recovery |
| --- | --- | --- | --- | --- |
| Evidence only | `records_capture_case` (files, no facts) / `POST /cases` | None. Queues one case (or one per file with `separate_cases`) with no fabricated facts. | `cases:capture` and scope access | Retry with the same `idempotency_key`. |
| Capture and itemise now | One `records_capture_case` with files **and** `facts` per receipt | Retry safety was REST-only: MCP now accepts `idempotency_key` and returns the original case(s) with `replayed: true`; a reused key with a different payload is a conflict. Facts with `separate_cases` and several files are rejected (they would be copied onto unrelated receipts). No lease or queue round trip is needed. | As above; lands in `pending_review`; agents cannot approve | Facts are validated before any file is stored; errors name the field and nothing is created. |
| Process inbox | `records_list_ai_tasks` → `records_claim_ai_task` → `records_read_attachment` → `records_submit_proposal` | None. | `cases:read`, `proposals:write`; `human_only` and unreleased `human_first` hidden | Lease expiry or `revision_conflict`: re-read and resubmit. |
| Mixed batch | One capture call per distinct receipt; several images of one receipt in one call | Per-receipt outcomes are the returned cases (`attachments[].sha256`, `approval_state`, `validation`). Overlapping scans keep every original file; only extracted lines are deduplicated. Many-to-many evidence/receipt links remain in #47. | As above | Re-run only the failed receipts; keys make completed ones idempotent. |
| Correct or enrich | `records_get_case` → `records_submit_proposal` with the current `revision_id` | None. Line ids and evidence are preserved because the proposal starts from the current facts. | Same | Stale base revision is rejected with a conflict. |
| Retrieve and verify | `records_search_records`, `records_get_record`, `records_read_attachment` (aliases: `records_search_cases`, `records_get_case`) | Record-oriented tool names and `record_id` inputs added alongside existing `case_id` aliases; capture returns `record_id`, `record_url`, and `next_steps`. | `cases:read` | Over 5 MiB: use the preview or REST content endpoint. |

### Record capture validation rules

- **Explicit filing scope:** If `group_id` is supplied, `scope_kind` must be `"group"`. Supplying `group_id` with omitted or `"uncategorized"` `scope_kind` is rejected rather than silently ignored.
- **No empty captures:** `records_capture_record` / `records_capture_case` requires at least one of `files`, `artifact_ids`, `facts`, or `capture_note`. Intentional facts-only, evidence-only, and note-only captures remain allowed.
- **Proposal annotations & discounts:** Capture accepts optional `questions` and `comment` stored on the initial revision/event. Negative receipt discounts or adjustments use line items with `kind: "discount"` or `"adjustment"` (or non-negative magnitudes in `discount_minor`); regular `item` lines cannot be negative.

### Itemisation completeness

`facts.itemisation` records how complete the extraction is: `complete`, `partial`, `summary_only` (the document has no purchase lines), `unreadable`, or empty (not attempted). A receipt or invoice with no lines, or marked `partial`, gets an advisory entry in `validation.warnings` (`missing_line_items`, `partial_itemisation`) so a reviewer or agent can redo it; warnings never block approval. `complete` without lines is rejected. Line totals may be tax-inclusive (lines minus discount equals the total) or tax-exclusive (lines plus tax minus discount) without double counting tax.

### Classification dimensions today

Supported: document kind, filing scope, record labels, merchant and branch, per-line `attributes`, asset proposals. Not yet supported as first-class fields: income versus expense direction (#38) and per-line categories (use `lines[].attributes`). Many-to-many evidence/receipt links are tracked in #47.

## Hosted MCP file transfer & attach-to-case fallback

Records supports multiple generic original-evidence upload mechanisms backed by the same content-addressed blob store (no external object storage required):

1. **Short-lived presigned HTTPS URLs (direct binary `PUT` or multipart `POST`):** call `records_prepare_evidence_upload` (or `POST /api/v1/uploads`).
   - **Before record creation:** omit `record_id`, upload bytes to `upload_url`, then pass the returned `artifact_id` values in `records_capture_record` (or `records_capture_case`) `artifact_ids` alongside extracted `facts`. Supports multiple staged artifacts.
   - **After record creation:** pass `record_id`, then upload bytes to `upload_url`. The evidence attaches automatically to the existing record with no second MCP call.
   - Signed URLs expire after `UploadTTL` (default 15 minutes), enforce `max_bytes`, reject 0-byte uploads, verify optional `expected_sha256` / `X-Content-SHA256`, allow safe same-bytes retry, and return `409 Conflict` on different-bytes retry.
2. **Conventional multipart HTTP upload:** `POST /api/v1/cases/{case_id}/attachments` (or `POST /api/v1/uploads/{upload_id}`).
3. **Inline base64 MCP upload:** `records_capture_case` (`files[]`) and flat `records_upload_attachment` (`case_id`, `filename`, `mime_type`, `content_base64`, optional `idempotency_key`), comparable to Google Drive MCP's `create_file` (`base64Content` + `contentMimeType`).
4. **Local stdio filesystem upload:** `files[].path` / `path` on `records mcp` only (hosted HTTP MCP rejects server paths).
5. **Authenticated mobile-friendly browser fallback:** when `expect_evidence: true` is passed without files, `records_capture_case` returns `evidence_status: "missing"`, `upload_options`, and a token-free `attach_url` (`https://records.example/?case=<id>&action=attach`). Signing in opens a touch-friendly **Attach original receipt** control on the existing record without creating a duplicate or altering extracted facts.
6. **Native MCP file transfer extension (`io.modelcontextprotocol/files` / `x-mcp-file`):** targets MCP protocol `2026-07-28+`. Neither `github.com/modelcontextprotocol/go-sdk@v1.9.1` nor Gemini Connected Apps (`2025-11-25`) currently negotiates it, so Records does not advertise or require it yet.

- **Original vs derivative:** `role: "preview"` never counts as `evidence_status: "retained"`. Empty (0-byte) payloads are rejected; `retained` confirms non-empty bytes were stored under `role: "original"`, not independent proof of original provenance.
- **Sequential idempotency semantics:** `idempotency_key` supports sequential retry replay only (not atomic across concurrent calls; tracked under #39). Replayed `records_capture_case` output reflects the original capture snapshot rather than later attachments added afterward.
- **Diagnostics:** `mcp.evidence_ingest` logs `tool`, `result` (`ok|rejected`), bounded `reason` (on rejections such as `empty_payload`, `invalid_base64`, `file_too_large`), `file_count`, `source_kind` (`none|base64|text|path|upload_url|mixed`), `attachment_role` (`none|original|preview|mixed`), `expect_evidence`, `evidence_status` (`retained|missing|no_files_attached|preview_only|rejected`), and `stored_bytes` — never payload bytes, filenames, receipt facts, or secrets.

### Client interoperability matrix

| Client | Evidence transfer status | Detail |
| --- | --- | --- |
| Gemini Connected Apps (normal) | **Observed v0.2.1: cannot access original bytes** | Facts-only captures succeeded; one `records_upload_attachment` call arrived with empty payload (`reason=empty_payload`, `stored_bytes=0`). |
| Gemini Developer Mode | **Observed v0.2.1: cannot access original bytes** | Untruncated `records_capture_case` requests (1,250 & 1,453 B) passed `expect_evidence: true` with `files` omitted; returned `evidence_status: "missing"`. Gemini reported original bytes unavailable to MCP tools. Presigned URL test pending. |
| ChatGPT connected MCP apps | **Pending owner live test** | Documented custom connector support varies; chat attachments may be exposed only as opaque refs unless using Apps SDK UI or presigned URLs. |
| Muse | **Pending owner live test** | Connects over remote Streamable HTTP MCP from cloud VM; original photo forwarding to MCP tools not yet live-verified. |
| Agy (local stdio) | **Verified (local control)** | Uploaded 4 synthetic receipt photos via stdio `path` with exact persisted SHA-256 checksums. Refused to hand-retype 40–60 KB base64 over HTTP. |
| Independent Go MCP SDK client | **Verified (local control)** | Exact PNG, JPEG, and PDF transfer via inline base64, presigned `PUT`, and multipart `POST` (pre-creation staged + post-creation auto-attach). |
| Conventional HTTP & browser | **Verified (local + headless Chromium)** | Multipart upload, direct `PUT`, and `/?case=<id>&action=attach` file-picker fallback preserve exact SHA-256 and extracted facts. |

### Owner-run live tests (Gemini, ChatGPT, Muse)

Local SDK, Agy, and manually constructed base64 calls are controls only — they do not prove hosted client file transfer.

1. Deploy the release to a disposable test instance with `RECORDS_PUBLIC_URL` set and `log_level: info`. Prepare a tiny **1×1 PNG**, a realistic **JPEG** (`testdata/receipts/grocer.jpg`), and a small **PDF**, and record their `sha256sum` values. Create one disposable facts-only record (`<record_id>`).
2. **Flat inline test:** ask the client to attach each file to `<record_id>` via `records_upload_attachment` using `content_base64` (do not redraw or fabricate bytes).
3. **Presigned URL test (post-creation auto-attach):** ask the client to call `records_prepare_evidence_upload` with `record_id=<record_id>`, then `PUT` or multipart `POST` the exact original bytes to `upload_url`.
4. **Presigned URL test (pre-creation staging):** ask the client to call `records_prepare_evidence_upload` (no `record_id`), upload the file, then call `records_capture_case` with `artifact_ids` and itemised `facts`.
5. **Combined one-call nested capture:** attach `grocer.jpg` and ask the client to call `records_capture_case` once with `expect_evidence: true`, `files[]`, and itemised `facts`.
6. **Check results:** inspect `mcp.evidence_ingest` logs and persisted `attachments[].sha256` / `size_bytes`. Classify each client as: no upload attempted, upload attempted without bytes, cannot access original attachments, cannot perform direct HTTP uploads, size/schema rejection, exact original bytes transferred, transformed derivative transferred, or browser fallback required.
7. **Browser fallback check:** when `evidence_status: "missing"`, open the returned `attach_url` on a phone or browser, sign in, attach the original via the banner control, and confirm no duplicate record is created and facts stay intact.


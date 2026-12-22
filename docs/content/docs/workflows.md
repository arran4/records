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

A group can represent a household or a business. Choose allocation only when an expense needs to be shared. Merchant payments, allocations, and later repayments are separate facts. Inventory ownership is independent of payment shares; mark a purchase line as an asset when you want to retain its warranty and evidence.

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
- **No empty captures:** `records_capture_record` / `records_capture_case` requires at least one of `files`, `facts`, or `capture_note`. Intentional facts-only, evidence-only, and note-only captures remain allowed.
- **Proposal annotations & discounts:** Capture accepts optional `questions` and `comment` stored on the initial revision/event. Negative receipt discounts or adjustments use line items with `kind: "discount"` or `"adjustment"` (or non-negative magnitudes in `discount_minor`); regular `item` lines cannot be negative.

### Itemisation completeness

`facts.itemisation` records how complete the extraction is: `complete`, `partial`, `summary_only` (the document has no purchase lines), `unreadable`, or empty (not attempted). A receipt or invoice with no lines, or marked `partial`, gets an advisory entry in `validation.warnings` (`missing_line_items`, `partial_itemisation`) so a reviewer or agent can redo it; warnings never block approval. `complete` without lines is rejected. Line totals may be tax-inclusive (lines minus discount equals the total) or tax-exclusive (lines plus tax minus discount) without double counting tax.

### Classification dimensions today

Supported: document kind, filing scope, record labels, merchant and branch, per-line `attributes`, asset proposals. Not yet supported as first-class fields: income versus expense direction (#38) and per-line categories (use `lines[].attributes`). Many-to-many evidence/receipt links are tracked in #47.

## Hosted MCP file transfer & attach-to-case fallback

- **Schema comparison:** `records_capture_case` accepts nested `files[]` alongside `facts` for one-call capture and itemisation. `records_upload_attachment` provides a flat top-level binary upload contract (`case_id`, `filename`, `mime_type`, `content_base64`, optional `idempotency_key`), comparable to Google Drive MCP's `create_file` (`base64Content` + `contentMimeType`).
- **Experimental MCP file-upload extension status:** `io.modelcontextprotocol/files` (`x-mcp-file`) is a draft targeting MCP protocol `2026-07-28+`. Neither `github.com/modelcontextprotocol/go-sdk@v1.9.1` nor Gemini Connected Apps (`2025-11-25`) currently negotiates it, so Records does not advertise or require it. Revisit under #51 once SDK and hosted clients negotiate `2026-07-28+`.
- **Honest evidence outcomes & fallback:** When a receipt photo is expected but the client cannot forward exact bytes, pass `expect_evidence: true` without `files` or fabricated bytes. `records_capture_case` returns `evidence_status: "missing"` and, when `RECORDS_PUBLIC_URL` is configured, an authenticated token-free deep link (`attach_url`, e.g. `https://records.example/?case=<id>&action=attach`). Opening that link after sign-in displays a mobile-friendly **Attach original receipt** control that uploads the original to the existing case while preserving extracted facts and review status. Empty (0-byte) payloads are rejected; `evidence_status: "retained"` confirms non-empty bytes were stored under `role: "original"`, not independent proof of original provenance.
- **Sequential idempotency semantics:** `idempotency_key` supports sequential retry replay only (not atomic across concurrent calls; tracked under #39). Replayed `records_capture_case` output reflects the original capture snapshot rather than later attachments added afterward.
- **Diagnostics:** `mcp.evidence_ingest` logs `tool`, `result` (`ok|rejected`), bounded `reason` (on rejections such as `empty_payload`, `invalid_base64`, `file_too_large`), `file_count`, `source_kind` (`none|base64|text|path|mixed`), `attachment_role` (`none|original|preview|mixed`), `expect_evidence`, `evidence_status` (`retained|missing|no_files_attached|preview_only|rejected`), and `stored_bytes` — never payload bytes, filenames, receipt facts, or secrets.

### Gemini Developer Mode live test procedure (owner-run)

Local SDK, Agy, and manually constructed base64 calls are controls only — they do not prove hosted Gemini file transfer. Gemini Developer Mode is required to distinguish omitted tool invocations from schema rejections.

1. Point a test instance at a disposable data directory with `RECORDS_PUBLIC_URL` set and `log_level: info`. Create a disposable target case (`<case_id>`) with no attachments.
2. In Gemini Developer Mode, inspect `tools/list` for `records_capture_case` and `records_upload_attachment`.
3. **Flat attach test (independent of combined capture):** attach a **PNG**, a **JPEG**, and a **PDF** in turn (starting with a tiny 1×1 PNG, then a realistic synthetic receipt) and ask Gemini: *"Use `records_upload_attachment` to attach this exact original file to existing case `<case_id>` using `content_base64` (do not redraw, OCR-reconstruct, or fabricate bytes). Report the returned `sha256` and `size_bytes`."*
4. **Separate one-call nested capture test:** with a realistic synthetic receipt photo (`testdata/receipts/grocer.png`), ask Gemini to call `records_capture_case` once with `expect_evidence: true`, the original file in `files[]`, and all extracted/itemised `facts`.
5. Check `mcp.evidence_ingest` logs (both `result: "ok"` and `result: "rejected"` entries) and compare persisted `attachments[].sha256` and `size_bytes` against local `sha256sum`. Classify each attempt as: exact match, no tool invocation / missing bytes, schema rejection, invalid/corrupted base64, empty payload, or transformed derivative.
6. If Gemini omits `files` (`evidence_status: "missing"`), open the returned `attach_url` on a phone or browser, sign in, attach the original photo via the banner button, and confirm no duplicate case is created and extracted facts stay intact.


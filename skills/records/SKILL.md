---
name: records
description: >
  Interact with a self-hosted Records instance over authenticated MCP or REST to triage uploaded
  receipts, invoices, and warranties, inspect original or preview attachments (including >5 MiB
  REST fallbacks), apply household/group rules, and submit structured proposals without bypassing
  human approval or privacy boundaries.
---

# Records Agent Skill

Use this skill when connecting an external AI agent to a **Records** server to extract receipts, invoices, emails, and warranty documents, classify expenses, or answer follow-up questions on queued cases.

## Security & Privacy Rules

1. **Authenticate via OAuth 2.1 or scoped Bearer tokens**:
   - **Hosted remote MCP clients** that support the server’s OAuth flow authenticate via **OAuth 2.1 Authorization Code + PKCE (`S256`)** against the server's discovery endpoints (`/.well-known/oauth-protected-resource/mcp` and `/.well-known/oauth-authorization-server`). Access tokens (`rec_oat_...`) are time-bounded, audience-bound to `<RECORDS_PUBLIC_URL>/mcp`, and refreshable via rotating refresh tokens when `offline_access` is consented.
   - Use **AI Connections & MCP** to copy the canonical MCP URL. When the deployment and assistant support DCR, URL-only registration still requires user sign-in and consent. New connections use a single data-access option (**Access all my groups, contacts and merchants**, including the user's own private Uncategorized records within existing visibility rights); existing restricted grants are never silently expanded and require explicit reauthorization. Manual OAuth client credentials are a fallback. Verify discovery using the page’s credential-free diagnostics from the client network.
   - **Local/CLI MCP & REST clients** can continue using manually issued scoped Bearer tokens (`Authorization: Bearer rec_tok_...`) over HTTPS/loopback HTTP, or `RECORDS_AGENT_TOKEN` for stdio `records mcp`.
   - Never paste tokens, client secrets, or refresh tokens into source files, prompts, logs, or unrelated services. If a token or confidential OAuth secret is lost, a human can regenerate it in AI Connections & MCP or through the local administrative CLI. Existing OAuth grants and pending authorization codes are revoked by default, so reconnect using the same App ID. Public PKCE clients have no secret.
2. **Respect human-only and unreleased human-first boundaries**: Records hides `human_only` cases, unreleased `human_first` cases, and any linked repayments or assets from agent reads. Never attempt to circumvent missing (`404`) records.
3. **Never auto-approve or invent missing facts**: Normal AI workflow permissions and OAuth grants never carry `human:approve` or administrative privileges; approval always requires a human session, and external proposals always land in human review (`has_pending_proposal: true`). Use empty fields and clear `questions` when receipt text is illegible or ambiguous, and preserve `provenance: "unknown"` / `"inferred"` instead of fabricating merchants, dates, or totals.
4. **Never auto-enable expense splits**: Leave `split_enabled: false` unless the case's group context, capture note, or standing rules clearly ask for an expense split. Splitting is independent of filing scope: private records can be split directly with contacts (or proposed new contacts via `facts.proposed_contacts`, created only on human approval), and filing into a group never implies a split or includes all group members automatically.

## Receipt photos supplied by the user (capture and itemise now)

When the user hands you receipt photos or documents and asks you to add them, do not wait for the queue. Read each image, then call `records_capture_record` (compatibility alias: `records_capture_case`) once per distinct receipt with the original bytes in `files[].content_base64` (or `files[].path` on a local stdio server) **and** `facts` (a concise descriptive `title` grounded in evidenced contents and transaction date without inventing occasions/people, merchant, date, currency, totals, tax/discount, every legible purchased line in integer minor units with verbatim `observed_description` and readable `normalized_name`, `labels`). Always pass `scope_kind: "group"` when supplying `group_id`; empty captures (no `files`, `artifact_ids`, `facts`, or `capture_note`) are rejected. For negative discount or adjustment lines, set `lines[].kind` to `"discount"` or `"adjustment"` (or record non-negative discounts in `discount_minor`). Pass optional `questions` and `comment` to annotate the initial proposal. If inline transfer is unavailable but you can send HTTP requests, call `records_prepare_evidence_upload` to get a short-lived `upload_url` (`PUT` raw bytes or `POST` multipart `file`) — omit `record_id` and pass `artifact_ids` to `records_capture_record` to stage before creation, or set `record_id` to attach directly to an existing record with no second MCP call. Set `facts.itemisation` to `complete`, `partial`, `summary_only` or `unreadable`. Use a fresh `idempotency_key` per receipt and reuse it to retry. Several images of one receipt go in one call (deduplicate overlapping lines, never evidence). Separate receipts, even from one outing, are separate calls. Check `next_steps`, `attachments[].sha256`, `evidence_status`, `approval_state` and `validation.discrepancies` / `validation.warnings` in the result. If you cannot read or transmit the original bytes, never fabricate them: pass `expect_evidence: true` without `files`, tell the user the original was not stored, and share the returned `attach_url` so they can upload it directly to that existing record without creating a duplicate. Use `records_upload_attachment` (flat top-level fields with `record_id`/`case_id` and `idempotency_key`) to attach exact original bytes to an already-created record.

## Core Processing Workflow

1. **Discover authorized context**: Call `records_get_context` to inspect visible groups (with viewer-relative `display_name`s), contacts, canonical vendors + branches (`locations`), context notes, and enabled standing rules.
2. **Find eligible work**: When the user gives a specific `record_id`, call `records_prepare_record_processing` directly in one step (no search/list required) to load context, evidence metadata, revisions, and claim any queued task atomically. Otherwise call `records_list_ai_tasks` (`view: "all"` or `"group"`) for queued `triage`, `redo`, or `enhance` work, or `records_search_records` / `records_search_cases` to search accessible records (pagination cursors apply after token visibility checks).
3. **Claim a task lease**: When working from `records_list_ai_tasks`, call `records_claim_ai_task` (`task_id` or `record_id`, optional `base_revision_id`) to acquire a time-bounded `lease_id` and read full record details, timeline history, and group context.
4. **Read all case evidence**:
   - Inspect `attachments` on the case (`role: "original"` and `"preview"`).
   - Fetch attachments using `records_read_attachment` (`mode`: `auto` default, `preview`, `download_url`, or `base64`). For JPEG/PNG images it returns a bounded native MCP `ImageContent` preview (≤512 KiB / ≤1600px, leaving the original untouched on disk) plus compact metadata and a short-lived read-only `download_url` for the verbatim original.
   - Use `records_prepare_evidence_download` to mint a short-lived signed HTTPS download URL without exposing bearer tokens, or download the exact original bytes via authenticated REST `GET /api/v1/cases/{case_id}/attachments/{attachment_id}/content` using the same Bearer token (for non-image attachments >5 MiB).
5. **Account for human feedback & previous revisions**: Read `capture_note`, `history` comments (especially redo instructions), prior `revisions`, and active `rules`. Preserve existing human-edited fields unless a newer comment explicitly asks to revise them.
6. **Extract structured facts**:
   - **Document kind & vendor**: Set `document_kind` (`receipt`, `invoice`, `message`, `document`, `other`), reuse canonical `vendor_id` / `vendor_location_id` when matching known merchants/branches, otherwise provide clean `vendor_name` / `vendor_location_name`.
   - **Money in exact minor units**: Record `currency` (ISO-4217 uppercase) and integer minor units (`total_minor`, `tax_minor`, `line_total_minor`), respecting zero/two/three-decimal currencies (e.g., `AUD 24.90` -> `2490`, `JPY 1200` -> `1200`).
   - **Funding vs. Allocations vs. Ownership**: Record who paid the merchant in `funding`, record optional split shares/percentages/fixed amounts in `allocations` or per-line `lines[].allocations` only when splitting applies (independent of filing scope; private records may split with contacts or `proposed_contacts`, which are created only on human approval), and propose tracked inventory items in `asset_proposals` with independent `owner`, `model`, `serial`, and `warranty_until` / `warranty_duration` / `warranty_notes`.
7. **Suggest scope instead of moving private records**: Set `suggested_scope` when proposing where an uncategorized case belongs. Humans approve scope moves separately. For a missing merchant or branch needed by a proposal, include the name in `facts` and set `create_missing_merchant: true` only when creation is necessary in the current case scope. Independent merchant/branch creation via `records_create_vendor` and `records_create_vendor_location` requires the separate `vendors:write` permission.
8. **Submit & recover from conflicts**: Call `records_submit_proposal` with the exact `base_revision_id` and `lease_id`, plus `source_attachment_ids`, `model`, and any `questions`. If the server returns a `revision_conflict` (`409`), re-fetch `records_get_case`, inspect human changes, and resubmit only if still appropriate.

## Supported Attachment Formats & Bounds

- **Formats**: JPEG, PNG, WebP, HEIC/HEIF photos, PDF, plain text / HTML / Markdown, and RFC-822 `.eml` emails (originals stored verbatim).
- **Bounds**: MCP inline reads cap at **5 MiB** (`records_read_attachment`); authenticated REST uploads/downloads default to **50 MiB** (`RECORDS_MAX_UPLOAD_MB`).

## Detailed Reference

See [`references/mcp-workflow.md`](references/mcp-workflow.md) for client configuration templates (Gemini CLI / generic MCP HTTP & stdio), tool payloads, and >5 MiB REST download examples.

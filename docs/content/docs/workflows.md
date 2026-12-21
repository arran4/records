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
| Retrieve and verify | `records_search_cases`, `records_get_case`, `records_read_attachment` | None. | `cases:read` | Over 5 MiB: use the preview or REST content endpoint. |

### Itemisation completeness

`facts.itemisation` records how complete the extraction is: `complete`, `partial`, `summary_only` (the document has no purchase lines), `unreadable`, or empty (not attempted). A receipt or invoice with no lines, or marked `partial`, gets an advisory entry in `validation.warnings` (`missing_line_items`, `partial_itemisation`) so a reviewer or agent can redo it; warnings never block approval. `complete` without lines is rejected. Line totals may be tax-inclusive (lines minus discount equals the total) or tax-exclusive (lines plus tax minus discount) without double counting tax.

### Classification dimensions today

Supported: document kind, filing scope, record labels, merchant and branch, per-line `attributes`, asset proposals. Not yet supported as first-class fields: income versus expense direction (#38) and per-line categories (use `lines[].attributes`). Many-to-many evidence/receipt links are tracked in #47.

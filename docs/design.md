# Records — directional product and architecture design (rev 4)

18 December 2026. **Directional, not a frozen schema or implementation contract.** This revises the earlier receipt-ledger and rev 3 concepts using the owner's latest feedback. The UI reference was accepted as a broad visual direction, not as a literal specification. Engineering decisions below marked suggested/flexible may change; record significant changes and their reasoning in the actual API/user-facing docs or issue discussion. No further design review is needed before starting a working vertical slice.

## Product and scope

Records is a general purchasing-lifecycle record system, not an accounting application centred on two people. It retains documents, purchases, invoices, payments, shared expense allocations, inventory and warranties. Future lifecycle: acquisition → finance → ownership → inventory → storage/collections → maintenance/disposal. Initial personal and two-person group use is the priority; design structures for N members and recursive groups without implementing sophisticated group accounting. Not every record represents an expense; not every expense is split; not every item is an asset.

First functional goal: run in Docker, capture multi-document cases through external agents or web upload, classify/triage, rapidly review/fix/file into groups, support optional item-level allocation and repeat review; then group ledger/repayments and purchase-linked inventory. Warranty is a first-release priority. External AI only now. Accept virtually any document/structured message; email collection by external agent. Defer Flutter, embedded AI/Ollama, automatic inbound email, bank statement import, Splitwise history migration, cross-server sync, storage boxes/locations, sophisticated multi-party settlement and actual payment processing. Keep seams; do not build elaborate stub subsystems. Reconciliation matters: preserve merchant/payment/transaction references and import provenance for future bank transactions. Parallel use with Splitwise, long-term replacement.

## Navigation and groups

A single tree in the sidebar. Example (names and ordering are flexible):
```
Overview
All
  Inbox
  Records
  Inventory
Uncategorized
  Inbox
  Records
  Inventory
Personal
  Inbox
  Records
  Inventory
Household
  Inbox
  Records
  Inventory
  Balances & payments
  Rules & notes
  Dinner
    Inbox
    Records
    Inventory
With Alex
  Inbox
  Records
  Inventory
  Balances & payments
Small business
  Inbox
  Records
  Inventory
  Office
    ...
Management
  Contacts
  Vendors
    Locations (or included on vendor detail)
  Rules & notes
  Settings
```

- All is a virtual aggregate of authorized views, not a group. Uncategorized is private account-owned unassigned material, not a shared group. Personal is a normal one-member group. New unassigned material is personal/private by default until explicitly moved to a group inbox; users can directly capture to Personal or another authorized group. A record need not be assigned to a named group to be approved/filed in private Uncategorized.
- Groups can nest arbitrarily; prevent cycles. One group/container per case initially; folders and labels for finer organization. Named groups can represent a dinner, household, business, collection etc. For unnamed groups, display viewer-relative name `With Alex`, `With Alex and Alana` (for more people sensible list formatting); use explicit name if supplied. Omit unnecessary "unclaimed" or account linkage status in normal navigation. Membership is distinct from a user's contacts and from ownership.
- Every group has an Inbox, Records and Inventory view, with applicable balances/payments and scoped rules/notes. Selecting parent group does not implicitly aggregate children or share their content, balances or authorization. Explicit All aggregates allowed records only. No separate people/sharing screen; contacts list and groups/members management are sufficient.
- Group placement and owner are different facts. A group can record a person's property; placing an item in a group does not transfer title or financial liability. An external payer/owner can be a contact without access to the record. The UI must not infer ownership from location.
- Filters/search by labels/folders, document type, split vs unsplit, vendor/location, date, currency, inventory/warranty, review state. An accessible simple responsive UI is preferred over a large application framework. Visual reference: `reference-ui.html`; the mockup's old single account inbox, one-value allocation column, direct-group display names and post-approval asset-only action are superseded here.

## Workflow: independent queues, not a single linear state

A case is a stable collection of originals, previews, extracted/entered information, discussion and audited revisions. Filing/review status and work queue membership are orthogonal. Do not encode every combination into one status enum.

Capture:
- Multi-select/drop a batch, with per-case or shared capture notes; one case may contain multiple related files (email plus PDF plus photo etc.); distinguish multiple-file case from a batch of separate cases when the user needs it.
- Default private intake, optional destination group and processing mode: normal/AI-enabled, human-first, human-only. Human-first lets a person triage before releasing work to AI; human-only is not available for AI processing until explicit policy change. An agent can submit a new case already classified/extracted, but it still needs appropriate human review.
- AI and human triage could coexist. A case may be in human review and pending AI processing simultaneously; expose independent memberships/filters, task state, reasons, failures, counts, history. A queue is a work list, not proof a case is filed, approved, or shared.
- Suggested inbox facets: all active, human triage/review, AI processing (queued/claimed/retry), needs information, history. Triage may be human or AI. UI labels can evolve. Cases may appear in multiple counts; don't make counts look mutually exclusive.
- External agents can select/claim bounded authorized cases from either their queue or broad eligible search/enhancement work. No AI access to human-only, unreleased human-first, or inaccessible groups. A filed case can receive enhancement proposals without changing committed history or balances; human must review the new revision.

Review:
- Evidence viewer lists multiple originals/previews with metadata and links. Show browser-renderable images directly; for PDF, DOCX, email etc. open original in new tab/download if preview unsupported. Let agents submit derived previews and cache generated thumbnails separately. Preserve raw artifacts.
- Editable vendor/branch, receipt/invoice and payment dates, currency, totals, tax, discounts, invoice/order/transaction reference, payment method/status and other extracted details, labels, group, itemized lines even if unsplit, notes. Fixed common fields + provenance-backed flexible attributes; unknown is not zero. Vendor aliases/location names normalized.
- Fast sequential review (approve & next, skip, needs information, archive/reject, comment + request AI redo). Keyboard-accessible. The needs-info, redo and reject/return actions must preserve pending edits, comment and history atomically. Archive is distinct from rejection of current AI proposal; prior evidence/proposals remain accessible. Skip doesn't delete or approve. Agent redo receives comments, prior extraction, latest edits/revision and reason for retry. Retain every comment and revision; system-generated activity/validation events are rendered in a human-readable timeline along with authored comments (not duplicate editable comments).
- Approve normally validates revision, access and completeness/reconciliation. Explicit authorized human “Approve regardless” may accept an incomplete or discrepant record, recording actual expected/observed amount(s), discrepancy details, optional human explanation/request reason, actor and revision as a visible generated comment/event. Cannot bypass authorization, immutable source integrity, stale revision or invalid data constraints. **Suggested safety interpretation:** allow record filing and valid assets with warnings, but do not post invented/incomplete amounts to authoritative shared balances; mark financial discrepancy unresolved, exclude unresolved split from posted totals until corrected or explicit approved adjustment. Make that distinction clear in UI. The agent cannot silently use override.
- A correction after approval creates a new approved revision and adjusts the ledger exactly once, not destructive history. Handle repeat clicks, stale proposals and concurrent human/agent edits with optimistic revision guards; don't let last writer silently win.

## Core domain seams (suggested names, not prescribed tables)

- Instance and local account: installation and account UUIDs, auth; linked remote accounts later. Contacts account/group scoped by access; local account may be associated with a contact.
- Group UUID, parent link, explicit membership roles/approval policy; separate group container from owner or beneficiary. Personal seeded on setup.
- Case UUID, owner/account and private or group filing scope, attachment IDs and role/source; record type (receipt, invoice, message, document, later bank transaction); current draft/approved revision pointers and event heads. Preserve cross-document linkage, not one record per file by necessity.
- Attachments immutable originals or previews with UUID, sha256, media type, display filename, size, relationship to original, derived provenance. Content hashes deduplicate bytes, not private case visibility.
- Extractions/proposals versioned structured facts, raw payload/provenance, source evidence references, model/agent/time/confidence as available; proposed folder/group/labels, funding, allocation, inventory and ownership. Human edits and approvals refer to exact proposal/revision. Keep a logical separation even if initially stored in a JSON payload plus normalized queryable fields.
- Vendor (canonical brand/merchant), aliases, vendor location/branch, address/locality/country/store number. Woolworths is one vendor; Croydon and Wheeler's Hill branches are filterable separately. Unknown branch OK. Distinguish vendor from payer or contact.
- Record revision: date, currency, transaction total, paid/unpaid/unknown, references, tags/folders, itemized lines, additional typed attributes. Per-item stable IDs, description, quantity/unit, SKU/model, unit/line price, discounts, GST/tax, optional adjustments; don't force totals from missing fields. Currency and date/time provenance.
- Contribution(s): party + known amount of actual original funding; may be member, group or external contact. Paid receipt UX defaults to one full-amount payer (agent can infer from evidence), editable; not a blanket assumption for unpaid invoices or unclear payers. Store intent/provenance so inferred payer isn't represented as proven.
- Allocation: optional per-line or overall, many participant IDs with exact amount/percent/relative weight inputs and resolved minor units. A non-split record is still itemized. Distinguish assigned share from original paid amount and asset ownership.
- Repayments: group-scoped separate transactions between parties; optional linked expense/reference. No actual movement of money; record it. Ledger is a projection, not a rewrite of original funding.
- Asset: created from selected purchase line/quantity or standalone evidence; explicit separate owner (person/contact/group/unknown), placement/group, identity/serial/model, quantity, warranty dates/duration/source, optional lifecycle attributes. Mark line as “Make asset” in proposal or human review; approving promotes exactly once, even unsplit. Existing assets show link/status rather than repeated create action. Agent can propose owner and warranty.
- Notes: editable contextual additions account/group scoped; comments: append-only authored discussion; rules: explicit account/group standing policy (start with simple guidance, richer deterministic matcher when justified). Event history records mutations (capture, classify, move, propose, edit, approve, discrepancy, queue, comment, repayment, asset promotion).
- Use UUIDs for portable entities, events, revisions and dependent references (UUIDv7 is reasonable); int primary keys internal optional. Do not infer remote identities from same names.

## Financial semantics and UI

Initial two-person balances with a structure for N; no cross-group netting or parent balance propagation. Separate currency balances. Money uses integer minor units and correct ISO 4217 exponent or exact scaled decimals at boundaries. Never binary floating arithmetic in domain. Amount/percentage/shares inputs retain exact method and values; resolve per line and sum, deterministic rounding (largest remainder and stable participant IDs is suggested). Validate item totals/discounts/taxes and allocation sums where known. Explicit unresolved/discrepancy record rather than invent numbers. Refunds/credit notes and unpaid invoice policy initially avoid silently creating obligations.

Allocation UI should identify each participant and their numeric responsibility, not an ambiguous lone “value” or “other person” column. A grid may have participant columns with method + value, or rows/expandable matrix if wide. Show line total, allocated total, variance, contributions and balance impact; keep simple default whole amount single payer. Itemized receipt exists without allocation; optional “make asset” per line.

Example: AUD 86.40, You paid 60.00 and Alex paid 26.40; line allocations total You 53.30 and Alex 33.10. Net Alex owes You 6.70. Repayment of 6.70 posts separate transfer, group balance zero, original contribution unchanged. Per-participant net = actual contributions − allocated responsibility, plus signed repayments. For future multiple creditors or external payers retain all facts and routing/earmarks if known; do not invent pro-rata obligations in v1. Record actual payment facts even when routing not supported and surface unresolved state. Configure group approval policies (v1 single authorized approver, keep seam for more); any edits invalidate approvals tied to superseded revision.

## API / MCP

First-class agent interface is essential, not a mechanical mirror of every browser action. Use one authenticated service layer. REST with machine-readable JSON, OpenAPI contract (draft in api-draft.yaml); MCP thin adapter exposing deliberate tools, scoped credentials, bounded pages, no provider lock-in. Verify actual MCP transport/client support at implementation. Stdio for local agents and/or safe authenticated Streamable HTTP for server clients; do not make ChatGPT subscription eligibility a dependency. No arbitrary command execution. A CLI can help local scripts/tests.
- List accessible groups (including parent/member/role info), contacts, vendors/locations, relevant account/group notes/rules; no unrelated private context in task payload.
- Capture case with files, capture note, target/place/mode, optional extraction; upload originals/previews separately as needed. API can create one or many cases; bounded sizes.
- List eligible tasks/cases, claim lease with expiry/actor and draft base revision, return authorized evidence references and context/history. Fetch blobs with authorization, separate preview. Agent may request enhancement on authorized eligible filed cases.
- Submit extraction/proposal with base version, classification suggestions, funding, allocations, asset suggestions, confidence/provenance, unresolved questions. Return validation/variance; resubmission can coexist with human review. Agent cannot silently make-group-public, mutate standing rules or commit financial approvals; explicit group move and human approval separate, optionally scoped human delegated token for explicit approval only.
- Human/UI commands: save, classify, queue AI/redo, needs info, comment, approve (with revision), approve with discrepancies (explicit authorized human), archive/reject current revision, create/payment, list ledger and assets. Comments/history return feedback to next agent. Search and duplicate candidates constrained by access.
- Idempotency key actor/operation-scoped with conflict on different payload, optimistic revision checks (409), no partial writes. Rate and size limits, file path/filename/MIME untrusted, no credential/evidence logging. Treat file text and agent suggestions as untrusted data, not commands. Fail closed if scope missing. Never leak existence via hash dedup or search.

## Portable packages and later federation

Owner's proposed TAR case: originals, previews, append-only changes, portable case UUID. Suggested implementation: SQLite plus immutable blob store as live data; TAR transport/export with manifest, originals/<attachment UUID>/<filename>, previews/<original UUID>/<preview UUID>, events/<event UUID>.json. Cache generated previews outside immutable originals. Document format/version, hashes/MIME/sizes, origin installation/actor references, stable event IDs and parent revision IDs, current revision heads. Preserve event history, append mutation rather than rewrite evidence. Direct live TAR is flexible if justified, but concurrent append/crash recovery/random access are easier with DB + blobs. TAR export/import can wait until a useful release; safe import must verify paths/size/hashes, reject links/traversal and duplicate/conflicting identities.
- Later each independently authenticated local account may explicitly link to an account on another installation (Bob → Bob D, not username matching). UUID case/group/event/attachment IDs, origin/causal references, authenticated partner grants and missing-event/blob delta exchange; idempotent replay and conflicts. Authorization/revocation/ownership/conflict routing unresolved; do not implement sync now. Avoid global user table keyed by username; avoid silent latest-time wins on financial mutations. No end-to-end encryption initially, but proper auth, HTTPS at reverse proxy, backup/restore and private files. No account contents automatically shared across groups or servers.

## Implementation recommendations / flexibility

Must: Go service, SQLite, Goose database migrations, Docker deployment, usable interactive web UI, authenticated external agent MCP and documented OpenAPI/REST, durable original files, separate group scopes and exact records/approval history. No Flutter/internal LLM, payment processing, release/visibility changes now.
Recommended if useful: modernc SQLite CGO-free + WAL, sqlc (generate from Goose schema), gorilla/mux and existing arran4/gorillamuxlogic, go-subcommand, embedded html/template and vanilla CSS/ES modules or lightweight single-page interaction; keep single deployable binary. Flexible: actual schema/table layout, frontend implementation, package names, migration codegen, API path/envelope, ID implementation, OAuth/WebAuthn details, queue routing labels, grouping presentation. Prefer existing conventions and dependencies only when they speed delivery. Authentication local sessions + CSRF, independently revocable scoped agent tokens; do not invent OAuth provider when simpler credentials suffice. Validate external MCP client. Default safe configuration, config explain redact secrets, nonroot runtime, persistent DB/blobs, no secrets in fixtures.
- Test real SQLite and file storage, migrations and authorization; txtar end-to-end scenarios where practical; unit tests for financial rounding and revision idempotency. Basic local build/test/vet and Docker smoke-start now; CI/GoReleaser/OCI release when preparing first public release. No pull-packager now. Do not expose service or data publicly.
- Prefer a cohesive first vertical slice (issues #1–#4) and commits on main while private, one substantial PR or fewest necessary if review preferred. No need to subdivide into many PRs. Issue #5 first-release prep/later work only. Public status/license/release requires owner decision. No private devlog; document functioning API and user workflows.

## Acceptance scenario

Capture multiple files with a note into private Uncategorized; upload to group inbox only with permission; Human-first and Human-only behave as declared. External MCP client claims eligible task, submits vendor/branch, items/funding and group classification. Human edits comments and needs-info or redo; data saved, both queues may show case; AI receives comments/latest revision, resubmits; stale proposal cannot overwrite. File unsplit Personal receipt, mark purchase line for inventory before approval; separate owner from group and prevent duplicate asset. File two-person shared record (86.40 test above), record 6.70 repayment, funding unchanged; validate split totals and deliberate override records discrepancies, unresolved obligations visible and excluded. All vs group Inbox/Records/Inventory correct, unnamed group displays With Alex, child permissions not inherited. Inaccessible account cannot see metadata, blobs, notes, queue items or vendor private aliases. Restart Docker and evidence, state, group balance, asset and event history persist. No external LLM inference is needed for this test: external client can submit fixture JSON.


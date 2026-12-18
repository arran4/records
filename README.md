# Records

Records is a self-hosted, agent-first system for recording purchases, receipts, invoices, shared and personal expenses, repayments, and inventory/warranty assets.

Capture multi-document cases (images, PDFs, emails, text) into private Uncategorized or shared nested groups; let an external AI agent claim eligible tasks over MCP or REST and propose structured extractions; review rapidly in the embedded web UI; optionally allocate shared expenses with deterministic minor-unit arithmetic and record separate repayments; and promote purchase lines into tracked inventory/warranty assets.

---

## Implementation Status

Private pre-release vertical slice implemented and verified (GitHub issues #1–#4):

- **Core server & storage (#1)**: Go server (`cmd/records`), SQLite (WAL mode via `modernc.org/sqlite`), embedded Goose migrations (`internal/db/migrations`), immutable content-addressed blob store (`blobs/originals/` and `blobs/previews/`), local session authentication + CSRF protection, revocable scoped Bearer tokens, private Uncategorized + Personal + arbitrarily nested groups (cycle-checked, non-inheriting, viewer-relative `"With Alex"` / `"With Alex and Alana"` names for unnamed groups), canonical vendors & locations, context notes & standing rules, responsive embedded web UI (`internal/web`).
- **External-agent MCP & REST loop (#2)**: Single shared transactional service layer (`internal/service`) backing REST (`internal/api`, OpenAPI 3.1.0 at `/openapi.yaml` and `docs/openapi.yaml`), Streamable HTTP MCP (`/mcp`), and stdio MCP (`records mcp`). Orthogonal `human_triage`, `human_review`, `ai_processing`, and `needs_information` queues; strict `human_only` and unreleased `human_first` guards; lease-based task claiming, optimistic `base_revision_id` 409 conflict checks, and `Idempotency-Key` replay/mismatch checks.
- **Exact money, allocations, repayments & discrepancy overrides (#3)**: Integer minor-unit storage and `math/big.Rat` deterministic Hamilton rounding (`internal/money`), separate merchant funding vs. responsibility allocations (per-line or whole-expense in `amount`, `percent`, or `shares`), direct-group per-currency ledgers, separate repayment events (never rewriting original funding), and auditable human-only `Approve regardless` overrides that exclude unresolved split discrepancies from authoritative balances until corrected.
- **Inventory & warranty promotion (#4)**: Itemize any purchase (including unsplit receipts), toggle `Make asset` with independent owner (`member`, `contact`, `group`, or `unknown`), serial/model/warranty fields, exact-once promotion on `(case_id, line_id)` across revisions, standalone asset entry, and scoped Inventory views.

### Deferred (Issue #5 / later)

- Flutter client, embedded/internal AI provider calls, automated inbound email listener (SMTP/IMAP), bank statement import/reconciliation, Splitwise history migration, cross-server federation/delta sync, storage box/location tracking, release CI / GoReleaser packaging, and public licensing.

---

## Quick Start (Docker)

### Using Docker Compose

```bash
docker compose up -d --build
```

The server listens on `http://127.0.0.1:8080` and persists SQLite and immutable blobs in the `records_data` volume mounted at `/data`.

### Using `docker run`

```bash
docker build -t records:local .
docker volume create records_data
docker run -d --name records \
  -p 127.0.0.1:8080:8080 \
  -v records_data:/data \
  records:local
```

Open `http://127.0.0.1:8080` in your browser to complete first-run setup (creates the initial admin account, self-contact, and `Personal` group).

---

## Running Locally (Go)

Requirements: Go 1.24+.

```bash
# Start server (persists to ./data by default)
go run ./cmd/records serve --data-dir ./data --listen :8080

# Or build a single self-contained binary
go build -o ./records ./cmd/records
./records serve --data-dir ./data
```

### CLI Subcommands

```bash
./records migrate --data-dir ./data
./records bootstrap --data-dir ./data --email you@example.com --name "You"
./records user create --data-dir ./data --email alex@example.com --name "Alex"
./records token create --data-dir ./data --email you@example.com --name "my-agent"
./records mcp --data-dir ./data --token "$RECORDS_AGENT_TOKEN"
./records config --data-dir ./data   # Prints effective config with secrets redacted
```

### Configuration Environment Variables

| Variable | Default | Purpose |
|---|---|---|
| `RECORDS_LISTEN` | `:8080` | HTTP bind address |
| `RECORDS_DATA_DIR` | `./data` (`/data` in Docker) | Base directory for SQLite DB and blobs |
| `RECORDS_DB_PATH` | `<data-dir>/records.db` | SQLite database file path |
| `RECORDS_BLOBS_DIR` | `<data-dir>/blobs` | Immutable `originals/` and `previews/` directory |
| `RECORDS_MAX_UPLOAD_MB` | `50` | Maximum per-file upload size in MiB |
| `RECORDS_COOKIE_SECURE` | `false` | Set `true` behind HTTPS reverse proxy |
| `RECORDS_LEASE_MINUTES` | `10` | AI task lease duration in minutes |
| `RECORDS_AGENT_TOKEN` | _(unset)_ | Agent Bearer token for `records mcp` stdio mode |

---

## Scoped Agent Credentials & MCP Integration

Create an independently revocable, scope-bound Bearer token in **Settings & MCP tokens** in the web UI, or via CLI:

```bash
./records token create --data-dir ./data --email you@example.com --name "claude-or-codex"
```

Tokens support fine-grained scopes (`context:read`, `cases:read`, `cases:capture`, `attachments:read`, `attachments:preview_only`, `tasks:claim`, `proposals:write`, `assets:read`, optional `human:approve`), optional `allowed_group_ids`, and `allow_uncategorized` toggle. Discrepancy overrides always require an interactive human session.

### Option 1: Streamable HTTP MCP (`/mcp`)

Point any MCP client that supports Streamable HTTP to:

- **URL**: `http://127.0.0.1:8080/mcp`
- **Header**: `Authorization: Bearer <your-agent-token>`

### Option 2: Local Stdio MCP (`records mcp`)

```bash
export RECORDS_AGENT_TOKEN="<your-agent-token>"
./records mcp --data-dir ./data
```

Example MCP client JSON config:

```json
{
  "mcpServers": {
    "records": {
      "command": "/path/to/records",
      "args": ["mcp", "--data-dir", "/path/to/data"],
      "env": {
        "RECORDS_AGENT_TOKEN": "<your-agent-token>"
      }
    }
  }
}
```

### Exposed MCP Tools

- `records_get_context`: Fetch authorized groups, contacts, vendors/locations, context notes, and standing rules.
- `records_search_cases`: Search accessible cases by view, group, queue, state, or query.
- `records_capture_case`: Create single or bulk cases with files, capture notes, processing mode, and optional initial facts.
- `records_upload_attachment`: Attach an original or derived preview file to an existing case.
- `records_list_ai_tasks`: List bounded eligible AI tasks (excludes `human_only` and unreleased `human_first`).
- `records_claim_ai_task`: Claim a task with lease + optimistic `base_revision_id`, returning case details, timeline comments, and context.
- `records_get_case`: Fetch current case state, attachments, timeline events, and revisions.
- `records_read_attachment`: Read authorized attachment content (respects `attachments:preview_only`).
- `records_submit_proposal`: Submit versioned facts, classification, funding, allocations, and asset suggestions with `base_revision_id` guard.
- `records_add_comment`: Append a comment to a case timeline.
- `records_list_assets`: List scoped inventory/warranty records.

---

## REST API & Example Client

The implemented OpenAPI 3.1.0 contract is available at [`docs/openapi.yaml`](docs/openapi.yaml) and served live at `GET /openapi.yaml`.

```bash
# List eligible AI tasks with a scoped Bearer token
curl -s -H "Authorization: Bearer $RECORDS_AGENT_TOKEN" \
  http://127.0.0.1:8080/api/v1/tasks/ai

# Capture a private receipt with a note using a browser session cookie + CSRF token
curl -s -b cookies.txt -H "X-CSRF-Token: $CSRF_TOKEN" \
  -F "processing_mode=normal" \
  -F "capture_note=Hardware purchase" \
  -F "files=@receipt.pdf" \
  http://127.0.0.1:8080/api/v1/cases
```

---

## Persistence, Backup & Portable Case Layout

### Persistent Directory Layout

```text
<data-dir>/
  records.db           # SQLite database (WAL mode)
  blobs/
    originals/<aa>/<sha256>   # Immutable original files (mode 0440)
    previews/<aa>/<sha256>    # Derived preview artifacts
```

### Backup & Restore

1. Take a consistent online SQLite snapshot (do not merely copy `records.db` without checkpointing WAL):
   ```bash
   sqlite3 /path/to/data/records.db ".backup '/tmp/records-backup.db'"
   ```
2. Archive `/tmp/records-backup.db` together with `<data-dir>/blobs/`.
3. To restore, stop the server, place `records.db` and `blobs/` into `<data-dir>`, ensure UID `10001` (in Docker) owns `/data`, and start the server.

### Portable Case Package Design Note

Live storage uses SQLite + immutable content-addressed blobs for crash-safe concurrent writes and indexed queries, while maintaining stable UUIDv7 IDs for instances, accounts, cases, attachments, revisions, events, and assets. Future portable case export/import is structured around versioned TAR archives containing `manifest.json`, `originals/<attachment-uuid>/<filename>`, `previews/<original-uuid>/<preview-uuid>`, and `events/<event-uuid>.json`.

---

## Development & Verification

```bash
gofmt -l .
go vet ./...
go test -race -v ./...
```

End-to-end persistence and domain tests are defined in `internal/service/scenario_test.go` using `txtar` fixtures in `testdata/scenarios/`, alongside HTTP/OpenAPI tests in `internal/api/api_test.go` and real Streamable HTTP + in-memory MCP client tests in `internal/mcp/mcp_test.go`.

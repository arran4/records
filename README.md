# Records

Records is a self-hosted, agent-first purchasing lifecycle and records management application built in Go with SQLite, Goose migrations, SQLC typed queries, MCP, and an embedded web UI.

Capture single or multi-document records (images, PDFs, emails, text) into private **Uncategorized**, your **Personal** group, or shared nested groups; let external AI agents claim eligible work over MCP or REST and propose structured extractions; review rapidly in the web UI; optionally allocate shared expenses with exact minor-unit arithmetic and record separate repayments; and promote purchase lines into tracked inventory and warranty records.

## Interactive Scenario Quick Start

Run an isolated, pre-populated loopback server without modifying any real data:

```bash
go run ./cmd/records scenario serve
```

This seeds a disposable SQLite database and blob store from the embedded `dogfood` `.txtar` scenario, starts a loopback server on `http://127.0.0.1:8080`, and prints disposable login credentials and an agent Bearer token. Data in the temporary directory is removed on shutdown.

To keep scenario data in a chosen empty directory for inspection (refuses to overwrite an existing `records.db`):

```bash
go run ./cmd/records scenario serve --listen 127.0.0.1:8080 --data-dir ./tmp-dogfood ./testdata/scenarios/dogfood.txtar
```

Run the embedded scenario assertion suite via CLI:

```bash
go run ./cmd/records scenario verify
```

## Docker Deployment (Persistent Storage)

### Docker Compose

```bash
docker compose up -d --build
```

By default `docker-compose.yml` binds `127.0.0.1:8080:8080` and persists SQLite (`records.db`) and immutable blobs (`blobs/`) in the `records_data` volume mounted at `/data`.

### `docker run`

```bash
docker build -t records:local .
docker volume create records_data
docker run -d --name records \
  -p 127.0.0.1:8080:8080 \
  -e RECORDS_COOKIE_SECURE=false \
  -v records_data:/data \
  records:local
```

When serving behind an HTTPS reverse proxy, set `RECORDS_COOKIE_SECURE=true`.

## Account Bootstrap & Users

Open `http://127.0.0.1:8080` on a fresh instance to complete first-run setup, or bootstrap via CLI:

```bash
records bootstrap --data-dir ./data --email you@example.com --name "Your Name" --password "choose-a-strong-password"
```

Create additional local user accounts:

```bash
records user create --data-dir ./data --email alex@example.com --name "Alex" --password "choose-a-strong-password"
```

## Configuration

Explicit CLI flags override environment variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `RECORDS_DATA_DIR` | `./data` (`/data` in Docker) | Base directory for SQLite database and blobs |
| `RECORDS_DB_PATH` | `<RECORDS_DATA_DIR>/records.db` | Override SQLite database file path |
| `RECORDS_BLOBS_DIR` | `<RECORDS_DATA_DIR>/blobs` | Override immutable blob storage directory |
| `RECORDS_LISTEN` | `:8080` | HTTP listen address (`serve`) |
| `RECORDS_MAX_UPLOAD_MB` | `50` | Maximum attachment upload size (MiB) |
| `RECORDS_COOKIE_SECURE` | `false` | Set `Secure` attribute on session/CSRF cookies |
| `RECORDS_LEASE_MINUTES` | `10` | AI task lease duration in minutes |
| `RECORDS_AGENT_TOKEN` | unset | Bearer token used by `records mcp` stdio mode |
| `RECORDS_BOOTSTRAP_PASSWORD` | unset | Optional password input for `records bootstrap` |

Inspect resolved settings (with secrets redacted):

```bash
records config --data-dir ./data
```

## Connecting an External MCP Agent

### 1. Create a Constrained Agent Token

Issue a scoped Bearer token bound only to the required scopes and groups:

```bash
records token create \
  --data-dir ./data \
  --email you@example.com \
  --name "receipt-worker" \
  --scopes "cases:read,tasks:claim,proposals:write,context:read,attachments:read" \
  --allow-uncategorized=false \
  --groups "<group-uuid>"
```

Available scopes: `cases:capture`, `cases:read`, `tasks:claim`, `proposals:write`, `context:read`, `attachments:read`, `attachments:preview_only`, `human:approve`.

Privacy and scope boundaries are enforced identically in the shared service layer:
- Cases marked `human_only` or unreleased `human_first` are invisible (`404` / omitted from queues, search, assets, notes, rules, and context) to agents.
- Nested groups do not inherit visibility or obligations from parents or children.
- Tokens with `--allow-uncategorized=false` cannot access private Uncategorized cases, Personal items, or private vendors/notes/rules.

### 2. Streamable HTTP MCP (`/mcp`)

Point an MCP client at `http://127.0.0.1:8080/mcp` with header:

```text
Authorization: Bearer <agent_token>
```

### 3. Stdio MCP (`records mcp`)

```bash
RECORDS_AGENT_TOKEN="<agent_token>" records mcp --data-dir ./data
```

Stdio MCP writes strictly MCP protocol messages to `stdout` without polluting the stream.

## Purchasing, Review, Allocation & Inventory Workflow

1. **Capture**: Upload one or more original receipts/invoices/emails/text files (and optional previews) to Uncategorized or any group, choosing `normal`, `human_first`, or `human_only` processing mode.
2. **Agent Claim & Proposal**: An authorized agent polls eligible `ai_tasks`, claims a task lease, reads case attachments/context/notes/rules, and submits an extraction + suggested scope + optional itemization/split/asset proposal against `base_revision_id`.
3. **Human Review & Reprocessing**: Review side-by-side evidence and extracted fields, edit facts or add comments, click **Ask AI to redo** to re-queue with your feedback (`base_revision_id` prevents silent overwrites by stale proposals), or mark **Needs information**.
4. **Optional Allocation & Discrepancy Handling**: Enable **Split this expense** when sharing costs inside a group; specify independent merchant funding payers and per-line or whole-expense allocations (`amount`, `percent`, or `shares`). Unresolved financial discrepancies block normal approval unless a human explicitly overrides with a recorded reason (excluding unresolved amounts from balances until corrected).
5. **Inventory & Warranty**: Mark purchase lines (personal or shared, split or unsplit) with **Make asset**, independent owner, model/serial, and warranty terms; approval promotes marked lines once per `(case_id, line_id)`.
6. **Repayments**: Record settlements in group ledgers as separate repayment events without mutating historical merchant payments.

## Backup, Restore & Upgrading

### Backup

All state lives inside `RECORDS_DATA_DIR`:

```bash
# Consistent hot SQLite snapshot + immutable blobs directory
sqlite3 ./data/records.db ".backup './backup-records.db'"
tar -czf records-backup-$(date +%Y%m%d).tar.gz backup-records.db -C ./data blobs
```

### Restore

Stop the running container/process, restore `records.db` and `blobs/` into the data directory, verify permissions (`uid 10001` in Docker), and start `records serve` (or `records migrate` first).

### Upgrade Without Losing Data

Embedded Goose migrations run automatically on startup (or explicitly via `records migrate --data-dir ./data`). Keep your `/data` Docker volume intact and recreate the container with the new image:

```bash
docker compose build
docker compose up -d
```

## Local Development & Code Generation

Requires **Go 1.25+** and **Node.js 20+** (for `node --test` JS helper checks). Optional code generation tools: `github.com/sqlc-dev/sqlc/cmd/sqlc@v1.30.0` (invoked automatically via `go generate`) and `gosubc` (`arran4/go-subcommand`).

```bash
# Regenerate SQLC typed queries from Goose migrations + internal/db/queries/*.sql
go generate ./...

# Validate and regenerate CLI wiring (do not hand-edit cmd/)
gosubc validate --dir .
gosubc generate --dir .

# Run full verification suite
go vet ./...
go test -count=1 ./...
go test -count=1 -race ./...
node --test internal/web/static/helpers.test.mjs
```

## API Contract & Current Limitations

- **Authoritative OpenAPI 3.1.0 contract**: [`docs/openapi.yaml`](docs/openapi.yaml) (also served live at `/openapi.yaml`).
- **Deferred / out of scope**: Native/Flutter client, server-side LLM calls, automated email inbox polling, bank statement import/reconciliation, Splitwise history migration, portable `.tar` case exchange/federation, and release packaging automation.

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

### Option A: Local Source Build (`docker-compose.yml`)

```bash
docker compose up -d --build
```

`docker-compose.yml` builds from source, binds `127.0.0.1:${RECORDS_PORT:-8080}:8080`, and persists SQLite (`records.db`) and immutable blobs (`blobs/`) in the `records_data` volume mounted at `/data` (running as non-root UID `10001`).

### Option B: Pinned GHCR Release Image (`docker-compose.ghcr.yml`)

Once a release tag has been published to `ghcr.io/arran4/records`:

```bash
RECORDS_IMAGE_TAG=v0.1.0 docker compose -f docker-compose.ghcr.yml pull
RECORDS_IMAGE_TAG=v0.1.0 docker compose -f docker-compose.ghcr.yml up -d
```

For HTTPS reverse-proxy deployments (recommended outside localhost), keep `RECORDS_COOKIE_SECURE=true` (the default in `docker-compose.ghcr.yml`), keep port `8080` bound to `127.0.0.1`, and forward requests from Caddy or Nginx:

```caddyfile
records.example.com {
  reverse_proxy 127.0.0.1:8080
}
```

## Account Bootstrap & Users

- **`records serve`** initializes/migrates the SQLite database automatically and starts the HTTP server. On an uninitialized instance, open `http://127.0.0.1:8080` in your browser to create the first admin account via the web setup screen (no password appears in shell history or process arguments).
- **`records bootstrap`** is an administrative, non-serving command that creates the first admin account, self-contact, and `Personal` group directly against the database without starting the HTTP server. Prefer setting `RECORDS_BOOTSTRAP_PASSWORD` via environment rather than passing `--password` on a command line:

```bash
RECORDS_BOOTSTRAP_PASSWORD="choose-a-strong-password" \
  records bootstrap --data-dir ./data --email you@example.com --name "Your Name"
```

Inside Docker Compose (when bootstrapping from CLI instead of the web UI):

```bash
docker compose exec -T records records migrate
docker compose exec -T -e RECORDS_BOOTSTRAP_PASSWORD="choose-a-strong-password" \
  records records bootstrap --email you@example.com --name "Your Name"
```

Create additional local user accounts (`RECORDS_USER_PASSWORD` overrides `--password`):

```bash
RECORDS_USER_PASSWORD="choose-a-strong-password" \
  records user create --data-dir ./data --email alex@example.com --name "Alex"
```

## Configuration

Explicit CLI flags override environment variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `RECORDS_DATA_DIR` | `./data` (`/data` in Docker) | Base directory for SQLite database and blobs |
| `RECORDS_DB_PATH` | `<RECORDS_DATA_DIR>/records.db` | Override SQLite database file path |
| `RECORDS_BLOBS_DIR` | `<RECORDS_DATA_DIR>/blobs` | Override immutable blob storage directory |
| `RECORDS_LISTEN` | `:8080` | HTTP listen address (`serve`) |
| `RECORDS_PORT` | `8080` | Loopback host port in Docker Compose |
| `RECORDS_IMAGE_TAG` | `v0.1.0` | Image tag used by `docker-compose.ghcr.yml` |
| `RECORDS_MAX_UPLOAD_MB` | `50` | Maximum attachment upload size (MiB) |
| `RECORDS_COOKIE_SECURE` | `false` (`true` in `docker-compose.ghcr.yml`) | Set `Secure` attribute on session/CSRF cookies |
| `RECORDS_LEASE_MINUTES` | `10` | AI task lease duration in minutes |
| `RECORDS_PUBLIC_URL` | unset | Explicit public HTTPS base URL (e.g. `https://records.arran.net.au`) enabling OAuth 2.1 discovery & `/oauth/*` endpoints (never inferred from `X-Forwarded-*`) |
| `RECORDS_OAUTH_ALLOW_DCR` | `false` | Opt-in hardened RFC 7591 Dynamic Client Registration (`/oauth/register`, rate-limited and capped; registration alone grants zero data access) |
| `RECORDS_AGENT_TOKEN` | unset | Bearer token used by `records mcp` stdio mode |
| `RECORDS_BOOTSTRAP_PASSWORD` | unset | Optional password input for `records bootstrap` |
| `RECORDS_USER_PASSWORD` | unset | Optional password input for `records user create` |

Inspect resolved settings (with secrets redacted):

```bash
records config --data-dir ./data
```

## Agent Skill & Connecting an External MCP Agent

### Canonical Agent Skill (`skills/records/SKILL.md`)

Records ships a canonical [Agent Skill (`skills/records/SKILL.md`)](skills/records/SKILL.md) and detailed workflow reference ([`skills/records/references/mcp-workflow.md`](skills/records/references/mcp-workflow.md)). External agents can also read `records://skill/SKILL.md` directly over MCP.

Discover, export, or install the bundled skill from the `records` binary without silently modifying existing agent folders:

```bash
# Discover skill subcommands without side effects
records skill

# Print canonical SKILL.md to stdout without touching disk
records skill export

# Export complete skill bundle to <dir>/records
records skill export --output ./exported-skills

# Offline create-only install (defaults: --scope project --agent common -> .agents/skills/records)
records skill install --scope project --agent gemini
records skill install --scope user --agent antigravity
```

Supported `--scope`: `project` (default), `user`. Supported `--agent`: `common` (default), `gemini`, `antigravity`, `codex`, `claude`.

### 1. Hosted Clients via OAuth 2.1 (Gemini Connected Apps)

When `RECORDS_PUBLIC_URL` is configured (e.g. `https://records.arran.net.au` behind an HTTPS reverse proxy), Records serves standards-compliant OAuth 2.1 discovery and authorization for `/mcp` and the authenticated REST attachment fallback:

- **Protected resource metadata (RFC 9728)**: `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`
- **Authorization server metadata (RFC 8414)**: `/.well-known/oauth-authorization-server` and `/.well-known/openid-configuration`
- **Endpoints**: `/oauth/authorize` (Authorization Code + mandatory PKCE `S256` with interactive sign-in & consent), `/oauth/token` (rotating refresh tokens when `offline_access` is consented), `/oauth/revoke` (RFC 7009), and opt-in `/oauth/register` (RFC 7591 only when `RECORDS_OAUTH_ALLOW_DCR=true`).

All OAuth grants map to the scoped Agent actor (`IsAdmin: false`), **never** grant `human:approve`, enforce exact redirect URI matching and RFC 8707 `resource` audience checks, and preserve `human_only` / unreleased `human_first` privacy isolation.

**Connecting Gemini Connected Apps (manual client registration):**

1. Set `RECORDS_PUBLIC_URL=https://records.arran.net.au` and `RECORDS_COOKIE_SECURE=true` on your Records deployment and restart/upgrade the container (embedded Goose migrations apply automatically).
2. In Gemini's custom MCP connection dialog, enter your MCP URL (`https://records.arran.net.au/mcp`), open additional OAuth settings, and click **Copy redirect URI**.
3. Register a confidential client in Records **Settings & MCP tokens -> OAuth 2.1 Clients** (or via CLI below), pasting that exact callback URI and selecting any group/uncategorized ceiling:

```bash
records oauth client-create \
  --data-dir ./data \
  --email you@example.com \
  --name "Gemini Connected App" \
  --redirect-uri "<exact-redirect-uri-from-gemini>"
```

4. Copy the generated `client_id` and one-time `client_secret` into Gemini, then complete sign-in and consent when redirected to Records.
5. Manage or revoke clients and active grants at any time from **Settings & MCP tokens** or via CLI (`records oauth client-list`, `client-revoke`, `grant-list`, `grant-revoke`).

*Compatibility & limitations*:
- **Dynamic Client Registration (`POST /oauth/register`)** is **off by default** (`RECORDS_OAUTH_ALLOW_DCR=false`); enable it only if a client requires URL-only automated registration. Registration never grants data access without interactive user login and consent, and is rate-limited/capped with private/reserved IP redirect rejection.
- **Client ID Metadata Documents (CIMD)** are not currently enabled (`client_id_metadata_document_supported: false`) to avoid outbound server-side metadata fetches/SSRF until explicitly needed.
- Hosted client UIs (Gemini Connected Apps, ChatGPT custom MCP, Muse) differ in callback formats, PKCE handling, and refresh behavior; verify live connectivity against your own deployed HTTPS instance after upgrading.

### 2. Create a Constrained Manual Agent Token (CLI / Local MCP)

Issue a revocable scoped Bearer token bound only to the required scopes and groups:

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
- Cases marked `human_only` or unreleased `human_first`, their linked inventory assets, and repayments linked to them are hidden (`404` / omitted from queues, search, ledger, and context) from agents.
- Restricted-token group/uncategorized visibility is filtered before `LIMIT` and pagination cursors.
- Nested groups do not inherit visibility or obligations from parents or children.
- Tokens with `--allow-uncategorized=false` cannot access private Uncategorized cases, Personal items, or private vendors/notes/rules.

### 3. Streamable HTTP MCP (`/mcp`) & Gemini CLI Configuration

Point an MCP-capable client (such as Gemini CLI via `~/.gemini/settings.json` or `.gemini/settings.json`) at your Records endpoint using HTTPS behind a reverse proxy or loopback HTTP, keeping the token in an environment variable rather than committed files:

```json
{
  "mcpServers": {
    "records": {
      "httpUrl": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer ${RECORDS_AGENT_TOKEN}"
      }
    }
  }
}
```

### 4. Stdio MCP (`records mcp`)

```bash
RECORDS_AGENT_TOKEN="<agent_token>" records mcp --data-dir ./data
```

Stdio MCP writes strictly MCP protocol messages to `stdout`.

### 5. Attachment Formats & >5 MiB Fallback

- **Supported attachments**: JPEG, PNG, WebP, HEIC/HEIF photos, PDF, plain text / HTML / Markdown, and `.eml` emails (original evidence bytes are stored verbatim).
- **MCP 5 MiB bound**: `records_read_attachment` inline reads are capped at **5 MiB**. For larger phone photographs or multi-page PDFs (up to `RECORDS_MAX_UPLOAD_MB`, default **50 MiB**), either read an attached smaller `preview` via MCP or fetch the exact original bytes over authenticated REST with the same Bearer token:

```bash
curl -fsSL \
  -H "Authorization: Bearer ${RECORDS_AGENT_TOKEN}" \
  "http://127.0.0.1:8080/api/v1/cases/${CASE_ID}/attachments/${ATTACHMENT_ID}/content" \
  -o receipt-original.bin
```

## Purchasing, Review, Allocation & Inventory Workflow

1. **Capture**: Upload one or more original receipts/invoices/emails/text files (and optional previews) from mobile or desktop into Uncategorized or an authorized group (`normal`, `human_first`, or `human_only`).
2. **Triage & AI Processing**:
   - `normal` uploads without extraction enter initial AI processing (`ai_status: "queued"`), showing **"Awaiting initial AI processing."** (no duplicate queueing or premature redo prompt) and an explicit audited **"Approve & skip AI"** action if you choose to file immediately.
   - `human_first` uploads stay concealed from AI until you choose **"Release to AI & next"** (or explicitly bypass with **"Approve & skip AI"**).
   - `human_only` uploads are never exposed to AI tools and offer ordinary **"Approve & next"**.
3. **Agent Proposal & Redo**: Authorized agents claim task leases, read evidence/context/notes/rules, submit proposals against `base_revision_id`, and only once an actual `ai_proposal` revision exists does the UI switch to ordinary **"Approve & next"** + **"Request AI redo"** (or post-filing **"Request AI enhancement"**).
4. **Optional Allocation & Discrepancy Handling**: Enable **Split expense** inside a group to track separate merchant payers and per-line or whole-expense allocations (`amount`, `percent`, or `shares`). Unresolved financial discrepancies block normal approval unless explicitly overridden with an audited reason.
5. **Inventory & Warranty**: Mark purchase lines (personal or shared, split or unsplit) with **Make asset**, independent owner, model/serial, and warranty terms; approval promotes marked lines once per `(case_id, line_id)`.
6. **Repayments**: Record settlements in group ledgers as separate repayment events without modifying historical merchant payments.

## Docker Volume Backup, Restore & Upgrading

### Backing Up a Named Docker Volume

Replace `<project>_records_data` with your Compose volume name (`docker volume ls`, e.g. `records_records_data`). Stopping the container ensures zero stale SQLite `-wal`/`-shm` files, or create a hot SQLite `.backup` first:

```bash
# Stop the service briefly for a clean point-in-time archive of records.db + blobs/
docker compose stop records
docker run --rm \
  -v records_records_data:/data:ro \
  -v "$PWD/backups:/backup" \
  alpine:3.21 \
  sh -c 'tar -czf /backup/records-$(date +%Y%m%d-%H%M%S).tar.gz -C /data records.db blobs'
docker compose start records
```

### Restoring into a Fresh Isolated Docker Volume

Restore into a brand-new volume (never copy stale `-wal` or `-shm` sidecar files alongside `records.db`):

```bash
docker volume create records_data_restored
docker run --rm \
  -v records_data_restored:/data \
  -v "$PWD/backups:/backup:ro" \
  alpine:3.21 \
  sh -c 'rm -f /data/records.db-wal /data/records.db-shm && tar -xzf /backup/records-YYYYMMDD-HHMMSS.tar.gz -C /data && chown -R 10001:10001 /data'
```

You can then run `records migrate` against `/data` or start a container with `-v records_data_restored:/data`.

### Upgrading Without Losing Data

Embedded Goose migrations run automatically on `records serve` startup. Keep the `/data` volume mounted and recreate the container against the new source build or pinned GHCR tag:

```bash
# Local Compose:
docker compose up -d --build

# Pinned GHCR Compose:
RECORDS_IMAGE_TAG=v0.1.1 docker compose -f docker-compose.ghcr.yml up -d
```

## Releases & First Tag Prerequisites

Before making the repository public and cutting the first release tag (e.g. `v0.1.0`):

1. Add an explicit `LICENSE` file approved by the repository owner.
2. Confirm repository visibility and GitHub Actions package write permissions (`contents: write`, `packages: write` on tag builds).
3. Run the release checklist (`go test -race ./...`, `node --test`, `go run ./cmd/records scenario verify`, `goreleaser check`), create an annotated or lightweight SemVer tag (`git tag v0.1.0 && git push origin v0.1.0`) or dispatch `ci.yml`, and allow the tag pipeline to publish `ghcr.io/arran4/records:v0.1.0` and `latest`.

## Local Development & Code Generation

Requires **Go 1.25+** and **Node.js 20+** (for `node --test` JS helper checks). Generation tools: `github.com/sqlc-dev/sqlc/cmd/sqlc@v1.30.0` (invoked via `go generate`) and `gosubc` (`arran4/go-subcommand`).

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
- **Deferred / out of scope**: Native/Flutter client, server-side LLM calls, automated email inbox polling, bank statement import/reconciliation, Splitwise history migration, portable `.tar` case exchange/federation, and native OS/pull-packager distribution.

# Records: setup, operation and integration

[Back to Records](../README.md) · [Published releases](https://github.com/arran4/records/releases)

This guide is for people installing or administering Records, connecting an AI assistant, or developing the application. For a plain-language introduction, see the README.

## Interactive Scenario Quick Start

Run an isolated, pre-populated loopback server without modifying any real data:

```bash
go run ./cmd/records scenario serve
```

This seeds a disposable SQLite database and blob store from the embedded `dogfood` `.txtar` scenario, starts a loopback server on `http://127.0.0.1:8080`, and prints disposable login credentials and an agent Bearer token. Data in the temporary directory is removed on shutdown.

With a downloaded `records` binary, use `records scenario serve` instead of `go run ./cmd/records scenario serve`.

To keep scenario data in a chosen empty directory for inspection (refuses to overwrite an existing `records.db`):

```bash
go run ./cmd/records scenario serve --listen 127.0.0.1:8080 --data-dir ./tmp-dogfood ./testdata/scenarios/dogfood.txtar
```

Run the embedded scenario assertion suite via CLI:

```bash
go run ./cmd/records scenario verify
```

## Installing and Running Records

A native installation does not require Docker or Docker Compose. Download a binary from [Releases](https://github.com/arran4/records/releases) and run:

```bash
records serve --listen 127.0.0.1:8080
```

Or run from the repository with Go installed:

```bash
go run ./cmd/records serve --listen 127.0.0.1:8080
```

These commands keep persistent data in `./data` by default. Open `http://127.0.0.1:8080` to set up the first account. Use `records scenario serve` instead when you want disposable sample data.

### Optional Docker Compose deployment example

The published container image is available at `ghcr.io/arran4/records`. It runs as non-root UID 10001 and stores the database and original files under `/data`. Docker Compose is an optional way to manage a hosted deployment, not a development prerequisite.

In a directory on your server, save the following as `compose.yaml`:

```yaml
services:
  records:
    image: ghcr.io/arran4/records:${RECORDS_IMAGE_TAG:?Set a published release tag}
    ports:
      - "127.0.0.1:${RECORDS_PORT:-8080}:8080"
    environment:
      RECORDS_PUBLIC_URL: "${RECORDS_PUBLIC_URL:?Set the public HTTPS URL}"
      RECORDS_COOKIE_SECURE: "true"
    volumes:
      - records_data:/data
    restart: unless-stopped

volumes:
  records_data:
```

Create a `.env` in the same directory with your deployment details (choose an existing release tag):

```dotenv
RECORDS_IMAGE_TAG=REPLACE_WITH_PUBLISHED_TAG
RECORDS_PUBLIC_URL=https://records.example.com
```

Use your existing HTTPS reverse proxy, ingress or hosting platform (for example, Traefik, Caddy, Nginx or Apache). Records does not require a particular proxy or a separate proxy installation.

Configure the route as follows:

| Setting | Example |
| --- | --- |
| Public address | `https://records.example.com` |
| Upstream, proxy on the same host | `http://127.0.0.1:8080` |
| Upstream, proxy on a shared container network | `http://records:8080` (use the actual service name) |

- Replace the example hostname with yours and set `RECORDS_PUBLIC_URL` to the same complete public HTTPS URL. This enables remote OAuth discovery with the correct URLs.
- Forward the entire site, including `/mcp`, `/oauth/*`, `/.well-known/*` and `/api/*`, without rewriting paths or dropping authorization headers or query parameters. Allow streamed MCP responses, and configure upload size and timeouts to accommodate your documents.
- Keep `RECORDS_COOKIE_SECURE=true` for HTTPS. The backend needs only to be reachable by the proxy; it does not need a public port. With a shared container network, you can omit the example's host port mapping.

If Records is only used locally, no reverse proxy is needed. See the configuration reference below for optional settings, including OAuth client registration.

```bash
docker compose pull
docker compose up -d
```

Open your HTTPS site to create the initial account. Preserve the same volume and Compose project when upgrading.

**Already running Records?** Existing Compose files remain valid; you do not need to replace them. Keep your existing data mount (whether a named volume or a bind mount) and update the image tag and relevant configuration in place.

For container development or smoke testing, the repository's `Dockerfile` remains available:

```bash
docker build -t records:local .
docker run --rm records:local scenario verify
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
| `RECORDS_PORT` | `8080` | Loopback host port in the Compose example |
| `RECORDS_IMAGE_TAG` | Set explicitly to a published release | Image tag used by the optional Compose example |
| `RECORDS_MAX_UPLOAD_MB` | `50` | Maximum attachment upload size (MiB) |
| `RECORDS_COOKIE_SECURE` | `false` (`true` in the HTTPS Compose example) | Set `Secure` attribute on session/CSRF cookies |
| `RECORDS_LEASE_MINUTES` | `10` | AI task lease duration in minutes |
| `RECORDS_LOG_LEVEL` | `info` | Structured log level on stderr: `debug`, `info`, `warn`, or `error` |
| `RECORDS_PUBLIC_URL` | unset | Explicit public HTTPS base URL (e.g. `https://records.example.com`) enabling OAuth 2.1 discovery & `/oauth/*` endpoints (never inferred from `X-Forwarded-*`) |
| `RECORDS_OAUTH_ALLOW_DCR` | `false` | Opt-in hardened RFC 7591 Dynamic Client Registration (`/oauth/register`, rate-limited and capped; registration alone grants zero data access) |
| `RECORDS_AGENT_TOKEN` | unset | Bearer token used by `records mcp` stdio mode |
| `RECORDS_BOOTSTRAP_PASSWORD` | unset | Optional password input for `records bootstrap` |
| `RECORDS_USER_PASSWORD` | unset | Optional password input for `records user create` |

Inspect resolved settings (with secrets redacted):

```bash
records config --data-dir ./data
```

### Troubleshooting Logs

Records emits structured `log/slog` entries to `stderr` (quiet on normal `/healthz` and static asset requests at `info` level). Every REST, OAuth, and MCP request receives a correlation `request_id` (`X-Request-Id`), and OAuth/MCP events record safe stage and reason codes without logging passwords, tokens, codes, secrets, full redirect URIs, query strings, or receipt content.

For live OAuth or MCP troubleshooting, set `RECORDS_LOG_LEVEL=debug` (or pass `--log-level debug`) and inspect `stderr` or container logs:

```bash
docker compose logs -f records
```

## Agent Skill & Connecting an External MCP Agent

### Canonical Agent Skill (`skills/records/SKILL.md`)

Records ships a canonical [Agent Skill (`skills/records/SKILL.md`)](../skills/records/SKILL.md) and detailed workflow reference ([`skills/records/references/mcp-workflow.md`](../skills/records/references/mcp-workflow.md)). External agents can also read `records://skill/SKILL.md` directly over MCP.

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

Use a release that includes OAuth support (introduced for the v0.0.3 release). When `RECORDS_PUBLIC_URL` is configured (e.g. `https://records.example.com` behind an HTTPS reverse proxy), Records serves standards-compliant OAuth 2.1 discovery and authorization for `/mcp` and the authenticated REST attachment fallback:

- **Protected resource metadata (RFC 9728)**: `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`
- **Authorization server metadata (RFC 8414)**: `/.well-known/oauth-authorization-server` and `/.well-known/openid-configuration`
- **Endpoints**: `/oauth/authorize` (Authorization Code + mandatory PKCE `S256` with interactive sign-in & consent), `/oauth/token` (rotating refresh tokens when `offline_access` is consented), `/oauth/revoke` (RFC 7009), and opt-in `/oauth/register` (RFC 7591 only when `RECORDS_OAUTH_ALLOW_DCR=true`).

All OAuth grants map to the scoped Agent actor (`IsAdmin: false`), **never** grant `human:approve`, enforce exact redirect URI matching and RFC 8707 `resource` audience checks, and preserve `human_only` / unreleased `human_first` privacy isolation.

Open **AI Connections & MCP** in Records to copy the canonical MCP address and see the configured OAuth and registration status. The page distinguishes the browser URL, REST OpenAPI contract, and MCP endpoint.

**Automatic onboarding when supported:** If the server has `RECORDS_PUBLIC_URL` configured and Dynamic Client Registration enabled, paste the MCP URL into a compatible assistant and let it register its application identity. Complete user sign-in and consent to authorize data access. A separate manually registered App ID or secret is needed only for clients that require this fallback. CIMD is currently unsupported. Hosted client compatibility depends on live deployment and client behavior.

**Manual OAuth fallback (e.g. Gemini Connected Apps):**

1. Set `RECORDS_PUBLIC_URL=https://records.example.com` and `RECORDS_COOKIE_SECURE=true` on your Records deployment and restart/upgrade the container (embedded Goose migrations apply automatically).
2. In Gemini's custom MCP connection dialog, enter your MCP URL (`https://records.example.com/mcp`), open additional OAuth settings, and click **Copy redirect URI**.
3. Register a confidential client in Records **AI Connections & MCP → Manual OAuth client registration** (or via CLI below), pasting that exact callback URI and selecting any group/uncategorized ceiling:

```bash
records oauth client-create \
  --data-dir ./data \
  --email you@example.com \
  --name "Gemini Connected App" \
  --redirect-uri "<exact-redirect-uri-from-gemini>"
```

4. Copy the generated `client_id` and one-time `client_secret` into Gemini, then complete sign-in and consent when redirected to Records.
5. Manage or revoke clients and active grants at any time from **AI Connections & MCP** or via CLI (`records oauth client-list`, `client-revoke`, `grant-list`, `grant-revoke`).

To regenerate a lost confidential client secret, use **Regenerate secret** in AI Connections & MCP or run `records oauth client-rotate-secret --client-id <app-id>`. The App ID and permission ceilings stay the same. Existing grants and pending authorization codes are invalidated by default, so reconnect. Use `--revoke-grants=false` for planned rotation when you intend to preserve grants. Refresh and code exchange require the new secret. Public PKCE clients have no secret to regenerate.

*Compatibility & limitations*:
- **Dynamic Client Registration (`POST /oauth/register`)** is **off by default** (`RECORDS_OAUTH_ALLOW_DCR=false`); enable it only if a client requires URL-only automated registration. Registration never grants data access without interactive user login and consent, and is rate-limited/capped with private/reserved IP redirect rejection.
- **Client ID Metadata Documents (CIMD)** are not currently enabled (`client_id_metadata_document_supported: false`) to avoid outbound server-side metadata fetches/SSRF until explicitly needed.
- Hosted client UIs differ in callback formats, PKCE handling, and refresh behavior. Use the connection diagnostics on the page from the assistant’s network. For OAuth deployments, discovery endpoints should return JSON and an unauthenticated request to `/mcp` should return `401` with `WWW-Authenticate: Bearer resource_metadata="..."`. Internal configuration status alone cannot verify reverse-proxy reachability.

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

Choose workflow stories in AI Connections & MCP or use `--stories upload_receipts,process_inbox,find_records,manage_merchants` with the CLI, selecting only the workflows required. The advanced scopes are `cases:capture`, `cases:read`, `tasks:claim`, `proposals:write`, `context:read`, `attachments:read`, `attachments:preview_only`, `assets:read`, and `vendors:write`. Approval requires a human session. `organise_records` is planned and grants no permissions.

Use `--group-access-mode selected --groups <group-id>` to restrict access, or `--group-access-mode none --allow-uncategorized=true` for private-only access. `all` means all accessible groups. Private access is independent. OAuth also exposes `offline_access` as an independent consent choice.

Privacy and scope boundaries are enforced identically in the shared service layer:
- Cases marked `human_only` or unreleased `human_first`, their linked inventory assets, and repayments linked to them are hidden (`404` / omitted from queues, search, ledger, and context) from agents.
- Restricted-token group/uncategorized visibility is filtered before `LIMIT` and pagination cursors.
- Nested groups do not inherit visibility or obligations from parents or children.
- Tokens with `--allow-uncategorized=false` cannot access private Uncategorized cases, Personal items, or private vendors/notes/rules.

A lost manual token can be regenerated with **Regenerate** or `records token rotate --email <account-email> --token-id <token-id>`. The old token stops working immediately. Copy the new token when issued.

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
   - `normal` uploads without extraction enter initial AI processing (`ai_status: "queued"`), showing **"Awaiting initial AI processing."**. Save your draft and move to the next record while AI work remains queued, or use the explicit audited **"Approve & skip AI"** action if you choose to file immediately.
   - `human_first` uploads stay concealed from AI until you choose **"Release to AI & next"** (or explicitly bypass with **"Approve & skip AI"**).
   - `human_only` uploads are never exposed to AI tools and offer ordinary **"Approve & next"**.
3. **Agent Proposal & Redo**: Authorized agents claim task leases, read evidence/context/notes/rules, submit proposals against `base_revision_id`, and only once an actual `ai_proposal` revision exists does the UI switch to ordinary **"Approve & next"** + **"Request AI redo"** (or post-filing **"Request AI enhancement"**).
4. **Optional Allocation & Discrepancy Handling**: Enable **Split expense** inside a group to track separate merchant payers and per-line or whole-expense allocations (`amount`, `percent`, or `shares`). Unresolved financial discrepancies block normal approval unless explicitly overridden with an audited reason.
5. **Inventory & Warranty**: Mark purchase lines (personal or shared, split or unsplit) with **Make asset**, independent owner, model/serial, and warranty terms; approval promotes marked lines once per `(case_id, line_id)`.
6. **Repayments**: Record settlements in group ledgers as separate repayment events without modifying historical merchant payments.

## Docker Volume Backup, Restore & Upgrading

### Backing Up a Named Docker Volume

Replace `<project>_records_data` with your Compose volume name (`docker volume ls`, e.g. `records_records_data`). Stop the service for a consistent database and blob backup. For a live backup, ensure the SQLite snapshot and referenced blobs are captured consistently. The following example assumes a named volume; if using a bind mount, back up that directory instead. Create the backup directory first:

```bash
mkdir -p backups
# Stop the service briefly for a consistent archive of records.db + blobs/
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

Back up the database and original files together before upgrading. Embedded Goose migrations run automatically on `records serve` startup. For a native installation, stop Records, replace the binary with the new release, and restart using the same data directory. For a container, keep the `/data` mount and existing Compose project. Change the image tag in your deployment's `.env` or configuration, then:

```bash
docker compose pull
docker compose up -d
```

Run the commands from your deployment directory (use `-f` if you use a non-default Compose filename).

## Local Development & Code Generation

Requires **Go 1.25+** and **Node.js 20+** (for `node --test` JS helper checks). Generation tools: `github.com/sqlc-dev/sqlc/cmd/sqlc@v1.30.0` (invoked via `go generate`) and `gosubc` (`arran4/go-subcommand`).

```bash
# Regenerate SQLC typed queries from Goose migrations + internal/db/queries/*.sql
go generate ./internal/db/...

# Validate and regenerate CLI wiring (do not hand-edit cmd/)
# The project template forwards the generated runtime build metadata to Records.
gosubc validate --dir .
gosubc generate --dir . --config gosubc.mdc

# Run full verification suite
go vet ./...
go test -count=1 ./...
go test -count=1 -race ./...
node --test internal/web/static/helpers.test.mjs
```

## API Contract & Current Limitations

- **Authoritative OpenAPI 3.1.0 contract**: [`docs/openapi.yaml`](openapi.yaml) (also served live at `/openapi.yaml`).
- **Deferred / out of scope**: Native/Flutter client, server-side LLM calls, automated email inbox polling, bank statement import/reconciliation, Splitwise history migration, portable `.tar` case exchange/federation, and native OS/pull-packager distribution.

### Optional OAuth diagnostics

To collect additional protocol diagnostics, temporarily add
`RECORDS_OAUTH_DIAGNOSTICS: "true"` to the Records service's Compose
`environment` and recreate the container. The setting defaults to off.
Diagnostics report the server's own request ID, known endpoint, response status
and whether protocol inputs were present. They do not include request/response
bodies, credentials, callback URLs, or query/form values. This does not change
OAuth configuration or access. Remove the setting again after troubleshooting.

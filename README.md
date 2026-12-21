# Records

**Give your AI assistant somewhere to keep the records that matter — and stay in control of what gets filed, shared and approved.**

Records helps you organise receipts, invoices, purchases and the things you own. Instead of leaving evidence scattered across emails, downloads and photographs, keep the original documents together with the useful information they contain.

Connect an AI assistant to help with the data entry, so you can spend less time typing and more time making decisions. Use Records on your phone or computer, whether for yourself, a household, a group of friends or a small business.

## Get started

### Try it without real data

Download and extract a binary from [GitHub Releases](https://github.com/arran4/records/releases) for Linux, macOS or Windows (amd64 or arm64). Put the binary on your path or run it from its extracted directory.

```sh
records scenario serve
```

Open the loopback address printed by Records and sign in using the disposable credentials it prints. This demonstration uses temporary sample data, not your real records.

### Run a persistent local instance

```sh
records serve --listen 127.0.0.1:8080
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080) and create your first account. Records stores your SQLite database and original documents in `./data` by default. Use `--data-dir /path/to/records-data` to choose a different directory.

If you already have Go and a source checkout, use `go run ./cmd/records serve --listen 127.0.0.1:8080` instead.

### Docker Compose

For a container installation, create a new project directory and save this as `compose.yaml`. The example uses the published v0.1.0 release; choose another published tag if appropriate.

```yaml
services:
  records:
    image: ghcr.io/arran4/records:v0.1.0
    ports:
      - "127.0.0.1:8080:8080"
    volumes:
      - records_data:/data
    restart: unless-stopped

volumes:
  records_data:
```

```sh
docker compose config --quiet &&
docker compose pull &&
docker compose up -d
docker compose logs -f records
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080) on the Docker host. The named volume preserves your data between container recreations. Keep the same project and volume on upgrades.

### Hosted instance and AI connections

For remote access, use an HTTPS reverse proxy that forwards the entire site without rewriting paths or stripping authorization headers. If your proxy is on a shared Docker network, route to the Records service on port 8080 instead of publishing it directly. Add these settings to the Records service for an external OAuth connection:

```yaml
environment:
  RECORDS_PUBLIC_URL: "https://records.example.com"
  RECORDS_COOKIE_SECURE: "true"
  RECORDS_OAUTH_ALLOW_DCR: "true"
```

Replace the URL with your actual public HTTPS address, not the `/mcp` URL. Enable dynamic client registration only for clients that need it. Recreate the container with `docker compose up -d` after changing settings. In Records, open **AI Connections & MCP**, copy the MCP URL and grant the access your assistant needs.

For troubleshooting, temporarily set `RECORDS_LOG_LEVEL=debug` and `RECORDS_OAUTH_DIAGNOSTICS=true` in the container environment, recreate the container, and inspect `docker compose logs -f records`. Return the settings to normal after troubleshooting.

See the [setup and integration guide](docs/setup.md) and [configuration reference](docs/configuration.md) for additional installation options, backups, upgrades and diagnostics.

## What can I use it for?

| Situation | How Records helps |
| --- | --- |
| Personal finances | Keep receipts and invoices together, find past purchases by merchant, date or amount, and organise them in your personal records. |
| Small business | Keep supporting documents for purchases, organise expenses by business or project, and review what your AI has extracted. |
| Shared expenses | Split a dinner, household purchase or event by amount, percentage or shares. Track who paid, who owes what and subsequent repayments. Expense splitting is optional. |
| Inventory and warranties | Turn a purchased item into an inventory record, track its owner and warranty information, and keep the original proof of purchase linked to it. |

## Let AI do the data entry

1. **Capture** — upload a photo of a receipt, a PDF invoice, an email or other supported documents. A record can contain multiple files.
2. **Process** — your connected AI assistant can read queued records, extract details such as vendors, dates, currencies, purchase lines and amounts, and suggest where to file them. It can use your notes and rules for context.
3. **Review** — check the suggestions, correct mistakes, ask the AI to try again, or save a draft and move on. Approval remains a deliberate human action in the ordinary AI workflow.
4. **Keep and use** — find the original evidence and structured information later, allocate shared costs when needed, and track the purchases you want to retain in inventory.

You can also process records yourself, or require human review before making a record available to AI. Records does not require every receipt to be shared or split.

## Your records, your choices

- Keep personal, household and business records in separate groups, with the option to organise groups within groups.
- Choose what a connected assistant is allowed to access and revoke its access when necessary.
- Keep sensitive records in human-only mode, where they are not available to the agent.
- Retain original documents and review the history of changes rather than relying on an AI-generated summary alone.
- Host your own instance so you can decide where your records are stored. A connected external AI provider may receive the documents you authorise it to process.

## Connecting an AI assistant

Records is designed to work with external assistants through **MCP (Model Context Protocol)**. It does not run its own AI model or require a particular AI subscription.

The [connection guide](docs/setup.md#agent-skill--connecting-an-external-mcp-agent) covers OAuth connections for hosted assistants, scoped tokens for local tools, and the [bundled agent skill](skills/records/SKILL.md) that explains how assistants should work with your records.

Hosted assistants such as Gemini Connected Apps still need to be tested against a live deployment. Support depends on the assistant and the Records version you install.

## Project status

Records is in early development. The focus is currently on capturing purchases, AI-assisted review, expense allocation, repayments and inventory with warranty information. It is not a payment processor or a replacement for a full accounting system. Automated bank reconciliation, direct email collection, importing Splitwise history and cross-server sharing are future work.

## Documentation

[Read the documentation portal](https://arran4.github.io/records/). The source guides are also available below.

- [Installation, backups and upgrades](docs/setup.md)
- [Configuration and troubleshooting](docs/configuration.md)
- [AI assistant connection and workflow](docs/setup.md#agent-skill--connecting-an-external-mcp-agent)
- [Agent skill](skills/records/SKILL.md)
- [API reference (OpenAPI)](docs/openapi.yaml)
- [Development and code generation](docs/development.md)
- [Report an issue or request a feature](https://github.com/arran4/records/issues)

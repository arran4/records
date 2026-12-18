# Records

Records is a self-hosted, agent-first system for recording purchases, documents, shared and personal expenses, and acquired assets.

Capture receipts, invoices, email, PDFs and other evidence; let an external AI agent extract and classify them; review rapidly; file into personal or shared groups; optionally allocate costs and track repayments; promote individual purchases into inventory and warranty records. Groups can be nested and have their own inbox, records and inventory.

The long-term direction is the purchasing lifecycle, including ownership, storage and disposal. The first version focuses on useful receipt capture, review, allocation and warranty records. No payment execution or dependency on a particular AI provider.

## Development status

Private, pre-release project. Implementation has not started. Documentation is directional: the agent should make practical engineering decisions and update the actual contract as it implements it. The reference UI is a fictional-data static prototype, not working application code.

- [Product and architecture direction](docs/design.md)
- [Interactive reference UI (download/open locally)](docs/reference-ui.html)
- [Implementation handoff for the coding agent](docs/agent-handoff.md)
- [Illustrative draft OpenAPI contract](docs/api-draft.yaml)
- [Implementation issues](https://github.com/arran4/records/issues)

First deployment target: a Docker/OCI container, persistent SQLite and original document storage. Go server, Goose migrations, documented API and responsive embedded web UI; MCP for external agents. No release artifacts or public service yet.

# Records MCP Workflow & Client Configuration Reference

## 1. Streamable HTTP MCP Client Configuration

Point any MCP client that supports Streamable HTTP (`/mcp`) at your Records instance (use HTTPS for non-loopback deployments):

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

For **Gemini CLI** (`~/.gemini/settings.json` or `.gemini/settings.json`), define the same `mcpServers` block and export `RECORDS_AGENT_TOKEN` in your shell environment rather than hardcoding secrets in config files. *(Note: host client capabilities vary across Gemini surfaces; verify your installed Gemini CLI version supports `httpUrl` or stdio `command` MCP servers.)*

## 2. Local Stdio MCP Configuration

When the agent runs on the same host as the SQLite data directory, use stdio transport so no HTTP port is required:

```json
{
  "mcpServers": {
    "records": {
      "command": "records",
      "args": ["mcp", "--data-dir", "/path/to/records-data"],
      "env": {
        "RECORDS_AGENT_TOKEN": "${RECORDS_AGENT_TOKEN}"
      }
    }
  }
}
```

## 3. Large Attachment (>5 MiB) Fallback Flow

`records_read_attachment` refuses inline responses larger than **5 MiB** so MCP JSON payloads stay bounded. When an original phone photo or PDF exceeds 5 MiB:

1. Check `case.attachments` for any smaller `role: "preview"` entry with `derived_from_id == original.id` and read it via `records_read_attachment`.
2. To inspect the verbatim original (>5 MiB), download it over authenticated REST using the same Bearer token:

```sh
curl -fsSL \
  -H "Authorization: Bearer ${RECORDS_AGENT_TOKEN}" \
  "http://127.0.0.1:8080/api/v1/cases/${CASE_ID}/attachments/${ATTACHMENT_ID}/content" \
  -o "/tmp/evidence-${ATTACHMENT_ID}"
```

Original evidence bytes on the server remain immutable regardless of how previews or extractions are submitted.

## 4. Submitting a Proposal Example

```json
{
  "case_id": "<case-uuid>",
  "base_revision_id": "<current-revision-uuid>",
  "lease_id": "<lease-uuid-from-claim>",
  "suggested_scope": { "kind": "group", "group_id": "<group-uuid>" },
  "source_attachment_ids": ["<attachment-uuid>"],
  "model": "example-vision-model",
  "facts": {
    "document_kind": "receipt",
    "vendor_name": "Bunnings",
    "vendor_location_name": "Ringwood",
    "record_date": "2026-12-18",
    "currency": "AUD",
    "total_minor": 24900,
    "payment_status": "paid",
    "split_enabled": false,
    "lines": [
      {
        "id": "line-1",
        "description": "Cordless Drill Kit",
        "quantity": "1",
        "line_total_minor": 24900
      }
    ],
    "asset_proposals": [
      {
        "line_id": "line-1",
        "promote": true,
        "name": "Cordless Drill Kit",
        "serial": "DRILL-9921",
        "warranty_duration": "5 years",
        "owner": { "kind": "member", "id": "<member-account-uuid>" }
      }
    ]
  },
  "questions": ["Confirm whether drill belongs to Personal or Workshop group."],
  "comment": "Extracted line item, serial, and 5-year warranty."
}
```

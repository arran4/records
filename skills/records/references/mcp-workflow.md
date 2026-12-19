# Records MCP Workflow & Client Configuration Reference

## 1. OAuth 2.1 Remote MCP (Hosted Clients / Gemini Connected Apps)

When `RECORDS_PUBLIC_URL` is explicitly configured (for example, `https://records.arran.net.au`), Records exposes:

- Protected resource metadata (RFC 9728): `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`
- Authorization server metadata (RFC 8414): `/.well-known/oauth-authorization-server` and `/.well-known/openid-configuration`
- Authorization Code + PKCE (`S256`) consent flow: `/oauth/authorize` and `/oauth/login`
- Token & revocation endpoints: `/oauth/token` and `/oauth/revoke`
- Opt-in Dynamic Client Registration (RFC 7591, disabled unless `RECORDS_OAUTH_ALLOW_DCR=true`): `/oauth/register`

OAuth grants map strictly to the scoped Agent actor (`IsAdmin: false`, `human:approve` disallowed), support exact redirect URI matching, audience validation (`resource`), rotating refresh tokens when `offline_access` is consented, and per-client or per-grant revocation.

Register a confidential OAuth client using the exact callback URI shown by the hosted client (e.g., Gemini Connected Apps **"Copy redirect URI"**):

```sh
records oauth client-create \
  --data-dir /data \
  --email you@example.com \
  --name "Gemini Connected App" \
  --redirect-uri "https://oauth-redirect.googleusercontent.com/r/<your-id>"
```

Unauthenticated calls to `/mcp` or `/api/v1/cases/{case_id}/attachments/{attachment_id}/content` return `401 Unauthorized` with a `WWW-Authenticate: Bearer resource_metadata="..."` challenge.

## 2. Streamable HTTP MCP Client Configuration (Manual Bearer Token)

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

## 3. Local Stdio MCP Configuration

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

## 4. Large Attachment (>5 MiB) Fallback Flow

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

## 5. Submitting a Proposal Example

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

---
title: Connecting an AI assistant
weight: 30
---

# Connecting an AI assistant

Records is an MCP server, not an AI model. Your assistant receives only the data it is authorised to access. For sensitive records, use the human-only mode or keep them human-first until reviewed.

Open **AI Connections & MCP** in your instance. Copy the MCP endpoint and choose which actions the assistant can perform. New connections use a single data-access option — **Access all my groups, contacts and merchants** (including your own private Uncategorized records, still strictly within your account's visibility rights and respecting human-only / unreleased human-first boundaries). Already-issued restricted tokens or OAuth grants remain restricted until you explicitly reauthorize them.

- [Hosted OAuth clients](setup.md#1-hosted-clients-via-oauth-21-gemini-connected-apps): configure the public HTTPS URL, then use automatic registration where supported or register the client's exact callback manually.
- [Scoped agent tokens](setup.md#2-create-a-constrained-manual-agent-token-cli--local-mcp): use a revocable bearer token for clients that can supply one.
- [HTTP MCP and local CLI clients](setup.md#3-streamable-http-mcp-mcp--gemini-cli-configuration).
- [Stdio MCP](setup.md#4-stdio-mcp-records-mcp).
- [Canonical agent skill](https://github.com/arran4/records/blob/main/skills/records/SKILL.md) and [export/install instructions](setup.md#canonical-agent-skill-skillsrecordsskillmd).

Hosted compatibility depends on the client and the deployed server version; successful local MCP tests do not prove hosted account linking. If a connection fails, follow the [configuration and diagnostic guide](configuration.md#troubleshooting-oauth-and-mcp).

---
title: "Configuration and troubleshooting"
weight: 50
---

# Configuration and troubleshooting

[Back to Records](https://github.com/arran4/records) · [Installation and integration](setup.md)

## Server configuration

These are the runtime settings for Records. Set environment variables before starting the server. For a container, add them to the service's `environment` or `env_file` in Compose; a Compose `.env` file by itself supplies interpolation values, not arbitrary container environment variables.

| Environment variable | Default | Purpose | CLI override |
| --- | --- | --- | --- |
| `RECORDS_DATA_DIR` | `./data` (container: `/data`) | Persistent database and attachment directory. | `--data-dir` |
| `RECORDS_DB_PATH` | `<data-dir>/records.db` | SQLite database path. | — |
| `RECORDS_BLOBS_DIR` | `<data-dir>/blobs` | Original attachment storage path. | — |
| `RECORDS_LISTEN` | `:8080` | HTTP listen address. Use `127.0.0.1:8080` for a local-only native installation. | `serve --listen` |
| `RECORDS_MAX_UPLOAD_MB` | `50` | Maximum attachment upload size in MiB. | — |
| `RECORDS_COOKIE_SECURE` | `false` | Set the Secure attribute on session and CSRF cookies. Enable for HTTPS deployments. | — |
| `RECORDS_LEASE_MINUTES` | `10` | AI task lease duration, in minutes. | — |
| `RECORDS_PUBLIC_URL` | Unset | Public base URL for hosted OAuth/MCP discovery, e.g. `https://records.example.com` (not the `/mcp` URL). Unset disables OAuth. | `serve --public-url` |
| `RECORDS_OAUTH_ALLOW_DCR` | `false` | Enable dynamic OAuth client registration. Requires a public URL; registration alone grants no data access. | `serve --oauth-allow-dcr` (enable only) |
| `RECORDS_OAUTH_DIAGNOSTICS` | `false` | Additional OAuth/MCP protocol diagnostics. Enable temporarily when investigating a connection failure. | — |
| `RECORDS_LOG_LEVEL` | `info` | Structured log level: `debug`, `info`, `warn` (or `warning`), `error`. | `serve --log-level` |

Non-empty string flags override their corresponding environment variables. Explicit database and blob paths remain independent of `--data-dir`. Boolean environment settings are enabled with `true` (case-insensitive) or `1`; otherwise they are disabled. To disable DCR, unset its environment variable or set it to `false` and do not pass the enabling flag. Upload and lease values must be positive integers; invalid or non-positive values fall back to their defaults. An invalid log level is a startup error.

## Command-specific credentials

These settings supply credentials to individual CLI commands; they do not configure a hosted OAuth client.

| Environment variable | Default | Command | Purpose |
| --- | --- | --- | --- |
| `RECORDS_AGENT_TOKEN` | Unset | `records mcp` | Scoped agent bearer token for stdio MCP; `--token` takes precedence. |
| `RECORDS_BOOTSTRAP_PASSWORD` | Unset | `records bootstrap` | Initial administrator password; `--password` takes precedence. |
| `RECORDS_USER_PASSWORD` | Unset | `records user create` | New user's password; `--password` takes precedence. |

Prefer the browser's first-account setup over storing a bootstrap password in Compose. Avoid committing secrets or passing them in command-line arguments.

## Docker Compose

For a hosted installation, the following is a fragment to add to your existing Records service, not a replacement Compose file:

```yaml
services:
  records:
    environment:
      RECORDS_PUBLIC_URL: "https://records.example.com"
      RECORDS_COOKIE_SECURE: "true"
      RECORDS_OAUTH_ALLOW_DCR: "true"
```

Enable DCR only if you want automatic OAuth registration. The public URL must match the external HTTPS address; it is not inferred from forwarded headers. See [installation and reverse-proxy setup](setup.md#optional-docker-compose-deployment-example).

The sample Compose file uses two additional interpolation variables. These are not Records server environment settings:

| Compose variable | Default | Purpose |
| --- | --- | --- |
| `RECORDS_IMAGE_TAG` | Required in sample | Published image release tag. |
| `RECORDS_PORT` | `8080` | Local host port mapped to the container's port 8080. |

## Inspect configuration

```bash
records config
```

For the example Compose service:

```bash
docker compose exec -T records records config
```

The command shows environment-derived settings and redacts the agent token and bootstrap password. It does not inspect a separate running process's command-line flags. In v0.1.0 it also omits `RECORDS_OAUTH_DIAGNOSTICS` and does not print the user password.

## Troubleshooting OAuth and MCP

Temporarily add these two values to the existing Records service's `environment`:

```yaml
RECORDS_LOG_LEVEL: "debug"
RECORDS_OAUTH_DIAGNOSTICS: "true"
```

Recreate the container to apply changed environment settings, then watch its logs:

```bash
docker compose up -d --force-recreate records
docker compose logs -f --since=5m records
```

For a native server, start it with the same environment values (or use `--log-level debug` for the log level). The extra protocol diagnostics are emitted at info level, so they are visible at either `info` or `debug`.

Try the connection again. Look for the first failing stage:

- An initial unauthenticated `401` from `/mcp` is expected; the client should discover the OAuth metadata.
- Discovery requests to the well-known endpoints should succeed.
- If DCR is enabled and the client uses it, registration should succeed before authorization. A registration rejection is not an account-linking or token-exchange failure.
- Follow authorization, token exchange and authenticated MCP initialization separately. Successful discovery or registration alone does not prove that the connection works.

Records logs to stderr and records correlation IDs (`request_id`, returned as `X-Request-Id`) and safe stage/reason codes. The optional protocol diagnostics describe known endpoints, response status and input presence. They do not include raw request/response bodies, credentials, authorization codes, full callback URLs or query/form values. They do not change permissions or OAuth requirements. Redact any sensitive information from logs collected elsewhere (especially reverse-proxy access logs) before sharing.

Successful `GET /healthz` and `HEAD /healthz` probes are counted rather than logged individually. At debug level, the first successful probe at least five minutes after the previous summary (or the first probe) emits an `http.health_checks` record with the successful probe count and elapsed window in milliseconds. Counts are per process and are not persisted across restarts. Non-200 responses are still logged individually, and other request logging is unchanged.

After testing, remove `RECORDS_OAUTH_DIAGNOSTICS` (or set it to `false`), return the log level to `info`, and recreate the container again.

For hosted connections, see the [AI assistant connection guide](setup.md#agent-skill--connecting-an-external-mcp-agent).

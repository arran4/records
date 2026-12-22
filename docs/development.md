---
title: "Development and contribution"
weight: 70
---

# Development and code generation

[Back to Records](https://github.com/arran4/records) · [Operator setup guide](setup.md)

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
node --test internal/web/static/fragments.test.mjs
```

## Run from source

```bash
go run ./cmd/records serve --listen 127.0.0.1:8080
```

## Interactive scenarios

```bash
go run ./cmd/records scenario serve
```

To keep scenario data in a chosen empty directory for inspection (refuses to overwrite an existing `records.db`):

```bash
go run ./cmd/records scenario serve --listen 127.0.0.1:8080 --data-dir ./tmp-dogfood ./testdata/scenarios/dogfood.txtar
```

Run the embedded scenario assertion suite via CLI:

```bash
go run ./cmd/records scenario verify
```

## Container smoke test

For container development or smoke testing, the repository's `Dockerfile` remains available:

```bash
docker build -t records:local .
docker run --rm records:local scenario verify
```

# Agent instructions

Follow Arran's published engineering guidance (`arran4/blog`, including `go-subcommand`, executable `txtar` scenarios, SQLC-over-Goose, GoHTML/JS verification seams, and coding standards) together with the project rules below.

## Working on the public repository

- One focused PR per change; report verification and leave merging/releases to the owner unless explicitly authorized.
- Prefer simpler implementations, fewer dependencies, and existing project tooling. Simplify incrementally without weakening the invariants below.

## Documentation

Maintain the [Hugo Book portal](https://arran4.github.io/records/) under `docs/` following [the published documentation guidance](https://arran4.github.io/blog/post/2026/058-hugo-book-github-pages-for-go-documentation/). Existing operator and development guides are mounted directly into Hugo; update those canonical Markdown files rather than copying them. Build with `hugo --source docs --minify` after initializing the theme submodule. Keep generated site output untracked.

## Core Invariants

- **Go + SQLite + Goose + SQLC**: `internal/db/migrations/` is the single authoritative SQL schema. Define routine queries in `internal/db/queries/*.sql` and regenerate `internal/db/sqlc/` with `go generate ./...` (`sqlc@v1.30.0`). Never hand-edit generated files or duplicate schemas.
- **CLI generation via `gosubc`**: Define commands and flag doc-comments in `internal/cli/` and regenerate `cmd/` with `gosubc validate --dir . && gosubc generate --dir . --config gosubc.mdc`. Never hand-edit generated `cmd/` files.
- **Application rules in package records**: UI, REST (`internal/api`), and MCP (`internal/mcp`) must call the root `records` package rather than duplicating business policy, validation, authorization, or money arithmetic.
- **Exact money & privacy boundaries**: Use integer minor units and `internal/money` (`math/big.Rat` Hamilton rounding). Preserve original attachment evidence bytes verbatim, immutable revisions/events, separate funding vs. allocation vs. repayments, independent asset ownership, and strict server-side scope/privacy isolation (`human_only` / unreleased `human_first`).
- **Executable `txtar` scenarios & real persistence tests**: Use real temporary SQLite databases, Goose migrations, and file blob storage — never mock out persistence or permission checks. Keep `README.md` strictly user-facing and use GitHub issues for planning/decisions.
- **Canonical Agent Skill & Releases**: User/agent usage instructions live canonically in `skills/records/SKILL.md` (embedded via `skills/embed.go`, distinct from contributor instructions). CI/CD and GoReleaser v2 live in `.github/workflows/ci.yml` and `.goreleaser.yaml` sharing `Dockerfile`'s `runtime-base` stage.

## Web UI migration (#66)

- Prefer ordinary resource-oriented URLs, Go `html/template` embedded views, native links/forms, typed view models and progressively enhanced HTML fragments. Preserve REST/MCP contracts, session/CSRF and service-layer authorization; personalized HTML must not enter shared caches. Do not add new SPA-style page rendering or client-side routing during migration.
- Keep the existing SHA-256 embedded asset registry and immutable cache contract; test served bytes against the URL digest and ETag. Use Go template render tests, real handler/scenario integration, and browser verification for navigation, fragment injection and interactive controls. Follow [asset fingerprinting](https://arran4.github.io/blog/post/2026/039-asset-hashing-in-go/) and [UI verification seams](https://arran4.github.io/blog/post/2026/040-programmable-ui-verification-seams/).

## Recorded Architectural Exceptions

Documented and tracked in GitHub Issue #10:
- `Records.ListCases` keeps a dynamic multi-facet filter/search/cursor SQL query on `s.db` because SQLC does not cleanly express optional dynamic filter/search facets.
- HTTP transport uses Go 1.22+ stdlib `net/http.ServeMux` (`internal/api/server.go`) instead of `gorilla/mux`, avoiding extra dependencies while preserving explicit route patterns.
- During the migration tracked by #66, the web UI (`internal/web`) still renders an embedded GoHTML shell (`templates/index.gohtml`) loading ES modules (`static/app.js`, testable pure logic in `static/helpers.js`) without a heavy JS build pipeline.

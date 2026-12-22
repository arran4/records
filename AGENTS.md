# Agent instructions

Follow Arran's published engineering guidance (`arran4/blog`, including `go-subcommand`, executable `txtar` scenarios, SQLC-over-Goose, GoHTML/JS verification seams, and [PR forests & merge order](https://arran4.github.io/blog/post/2026/061-pr-forests-and-merge-order/)) together with the invariants below.

## Working on the public repository

- One cohesive PR per change; stack dependent PRs on their actual parent branch so diffs stay isolated, and leave merging/releases to the owner unless explicitly authorized.
- Prefer simpler implementations, fewer dependencies, and existing project tooling. Keep `README.md` strictly user-facing and use GitHub issues for planning/decisions.

## Documentation

Maintain the [Hugo Book portal](https://arran4.github.io/records/) under `docs/` following [the published documentation guidance](https://arran4.github.io/blog/post/2026/058-hugo-book-github-pages-for-go-documentation/). Update canonical Markdown guides directly rather than copying them, build with `hugo --source docs --minify`, and keep generated output untracked.

## Core Invariants

- **Go + SQLite + Goose + SQLC**: `internal/db/migrations/` is the single authoritative SQL schema. Define routine queries in `internal/db/queries/*.sql` and regenerate `internal/db/sqlc/` with `go generate ./internal/db/...` (`sqlc@v1.30.0`). Never hand-edit generated files or duplicate schemas.
- **CLI generation via `gosubc`**: Define commands and flag doc-comments in `internal/cli/` and regenerate `cmd/` with `gosubc validate --dir . && gosubc generate --dir . --config gosubc.mdc`. Never hand-edit generated `cmd/` files.
- **Application rules in package `records`**: Web (`internal/web`), REST (`internal/api`), and MCP (`internal/mcp`) must call the root `records` package rather than duplicating business policy, validation, authorization, or money arithmetic.
- **Exact money & privacy boundaries**: Use integer minor units and `internal/money` (`math/big.Rat` Hamilton rounding). Preserve original attachment evidence bytes verbatim, immutable revisions/events, separate funding vs. allocation vs. repayments, independent asset ownership, and strict server-side scope/privacy isolation (`human_only` / unreleased `human_first`).
- **SSR & asset contracts**: Use resource-oriented URLs, embedded Go `html/template` views, native links/forms, typed view models, and progressively enhanced HTML fragments (`internal/web/static/fragments.js`). Personalized HTML must not enter shared caches. Keep the SHA-256 embedded asset registry and immutable cache contract ([asset fingerprinting](https://arran4.github.io/blog/post/2026/039-asset-hashing-in-go/), [UI verification seams](https://arran4.github.io/blog/post/2026/040-programmable-ui-verification-seams/)). Do not introduce an SPA or client-side routing.
- **Real persistence & executable `txtar` scenarios**: Test against real temporary SQLite databases, Goose migrations, and file blob storage — never mock out persistence or permission checks.
- **Canonical Agent Skill & Releases**: User/agent usage instructions live canonically in `skills/records/SKILL.md` (embedded via `skills/embed.go`). CI/CD and GoReleaser v2 live in `.github/workflows/ci.yml` and `.goreleaser.yaml` sharing `Dockerfile`'s `runtime-base` stage; releases remain restricted to `main` and `v*` tags.

## Recorded Architectural Exceptions

Documented and tracked in GitHub Issue #10:
- `Records.ListCases` keeps a dynamic multi-facet filter/search/cursor SQL query on `s.db` because SQLC does not cleanly express optional dynamic filter/search facets.
- HTTP transport uses Go 1.22+ stdlib `net/http.ServeMux` (`internal/api/server.go`) instead of `gorilla/mux`, avoiding extra dependencies while preserving explicit route patterns.

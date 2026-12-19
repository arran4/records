# Agent instructions

Follow Arran's published engineering guidance (`arran4/blog`, including `go-subcommand`, executable `txtar` scenarios, SQLC-over-Goose, GoHTML/JS verification seams, and coding standards) together with the project rules below.

## Working on the public repository

- Treat each coherent change as one issue-scoped pull request. Develop on a branch, open the PR with the issue it closes and concrete verification results, and leave merging to the owner. No direct commits to main, automatic merges, or release tags without explicit authorization. A change that needs several files or related tests still belongs in one PR; keep unrelated fixes and independently reviewable refactors separate. Order dependent PRs explicitly.
- Follow the [AI-assisted repository process](https://github.com/arran4/blog/blob/main/content/post/2026/059-ai-assisted-repository-process/index.md) and [coding standards](https://arran4.github.io/blog/guidance/coding-standards/). Record decisions, progress and verification in issues/PRs, not tracked development journals.
- Simplify progressively: prefer a small, cohesive Go implementation, flatter packages where useful, standard library facilities and existing project tooling. Remove duplicated policy, redundant wrappers, unnecessary dependencies, stale documentation and accidental complexity when their justification has disappeared. Avoid mechanically splitting files/packages, inventing generic frameworks, or rewriting the application solely for stylistic consistency. Use a separate focused PR for substantial independent cleanup; test observable behavior before and after. Do not weaken access control, exact money, audit history, evidence integrity, migration compatibility, or the established SQLC/gosubc/Goose and scenario tooling for a reduction in line count.

## Core Invariants

- **Go + SQLite + Goose + SQLC**: `internal/db/migrations/` is the single authoritative SQL schema. Define routine queries in `internal/db/queries/*.sql` and regenerate `internal/db/sqlc/` with `go generate ./...` (`sqlc@v1.30.0`). Never hand-edit generated files or duplicate schemas.
- **CLI generation via `gosubc`**: Define commands and flag doc-comments in `internal/cli/` and regenerate `cmd/` with `gosubc validate --dir . && gosubc generate --dir .`. Never hand-edit generated `cmd/` files.
- **Single shared service layer**: UI, REST (`internal/api`), and MCP (`internal/mcp`) must call `internal/service` rather than duplicating business policy, validation, authorization, or money arithmetic.
- **Exact money & privacy boundaries**: Use integer minor units and `internal/money` (`math/big.Rat` Hamilton rounding). Preserve original attachment evidence bytes verbatim, immutable revisions/events, separate funding vs. allocation vs. repayments, independent asset ownership, and strict server-side scope/privacy isolation (`human_only` / unreleased `human_first`).
- **Executable `txtar` scenarios & real persistence tests**: Use real temporary SQLite databases, Goose migrations, and file blob storage — never mock out persistence or permission checks. Keep `README.md` strictly user-facing and use GitHub issues for planning/decisions.
- **Canonical Agent Skill & Releases**: User/agent usage instructions live canonically in `skills/records/SKILL.md` (embedded via `skills/embed.go`, distinct from contributor instructions). CI/CD and GoReleaser v2 live in `.github/workflows/ci.yml` and `.goreleaser.yaml` sharing `Dockerfile`'s `runtime-base` stage.

## Recorded Architectural Exceptions

Documented and tracked in GitHub Issue #10:
- `Service.ListCases` keeps a dynamic multi-facet filter/search/cursor SQL query on `s.db` because SQLC does not cleanly express optional dynamic filter/search facets.
- HTTP transport uses Go 1.22+ stdlib `net/http.ServeMux` (`internal/api/server.go`) instead of `gorilla/mux`, avoiding extra dependencies while preserving explicit route patterns.
- The web UI (`internal/web`) renders an embedded GoHTML shell (`templates/index.gohtml`) loading ES modules (`static/app.js`, testable pure logic in `static/helpers.js`) without a heavy JS build pipeline.

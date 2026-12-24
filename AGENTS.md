# kata — agent guidance

## What Kata Is

Kata is a single-binary, local-first issue tracker built for coding agents as primary writers and the humans supervising them. Coding agents need a durable task ledger rather than chat transcripts or ad-hoc markdown lists; humans need clear visibility and auditability without maintaining a heavyweight hosted tracker. By default Kata stores state in a local SQLite database so repositories stay clean, and it scales cleanly to shared PostgreSQL daemons, remote private-network access, and hub/relay/spoke federation when teams share work.

Three design priorities shape every subsystem: **agent ergonomics** (stable JSON, structured errors, idempotency keys, search-before-create), **auditability** (every mutation appends an attributed event to an immutable log), and a **small, sharp surface** (explicit issue lifecycle, relationships, labels, owners, optional priority `0`–`4`, and evidence-backed closure—deliberately not a general workflow or execution engine).

## Architecture and Mental Model

- **Single HTTP service access path:** The CLI (`cmd/kata`, `internal/cli`), Bubble Tea TUI (`internal/tui`), MCP server (`internal/mcp`), embedded Svelte Web UI (`web/`, `packages/kata-ui`), and embedded Go hosts (`service.go`) all go through the HTTP service in `internal/daemon`. No client opens SQLite or PostgreSQL directly, so resolution, validation, authorization, and event ordering stay identical across local, remote, and embedded modes.
- **Append-only event log and backend parity:** `internal/db` defines `db.Storage` with concrete SQLite (`internal/db/sqlitestore`) and PostgreSQL (`internal/db/pgstore`) backends kept in behavioral parity via shared conformance tests (`internal/db/dbtest`). Issues and projects carry immutable ULID `uid`s (surfaced as short suffix `short_id`s) so history survives renames, JSONL cutovers, and federation without ID collisions.
- **Explicit project binding and explicit closure:** Workspaces declare their project via committed `.kata.toml` (and normalized Git remote identity, never host filesystem paths) so agents never silently write to the wrong namespace. Closure is always an explicit, evidence-backed API mutation—never inferred from Git commits or branches.
- **Explicit trust boundaries:** Local mode trusts the OS user over an owner-only Unix socket (or loopback TCP on Windows). Remote/shared modes add explicit bearer/identity or trusted-proxy boundaries; federation (`internal/federation`) shares projects across explicitly enrolled peers; and the Web UI is treated as a distinct ambient-credential boundary to prevent drive-by browser and DNS-rebinding attacks.

Rely on linters and hooks (`prek`, `make lint`, `make nilaway`, `make docs-check`) for mechanical checks, and read the owning guide below before changing a specialized subsystem.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Repo layout, local checks, hooks, CI runners, native agent plugins | [Contributing](docs/development/contributing.md) |
| Core architecture principles, event/purge durability, embedding | [Architecture](docs/design/architecture.md), [Data model](docs/design/data-model.md) |
| HTTP API, OpenAPI schema & generated Go client (`make api-generate`) | [API contracts](docs/development/contributing.md#api-contract-changes) |
| Schema changes, PostgreSQL migrations & markers, SQLite upgrades | [PostgreSQL migrations](docs/development/postgres-migrations.md), [Schema evolution](docs/design/data-model.md#schema-evolution) |
| Web UI dev (`make web-dev`), Playwright E2E, asset validation | [Web UI dev](docs/development/contributing.md#browser-ui-development) |
| Web UI security, `/mcp` mount, CSP, snapshot & event consistency | [Web UI trust model](docs/design/architecture.md#web-ui-trust-model-and-snapshot-consistency), [Browser endpoints](docs/reference/http-api.md#browser-ui-endpoints), [MCP transport](docs/reference/mcp.md#transport) |
| Federation topology, token boundaries, security-review triage | [Tokens & trust](docs/design/federation.md#tokens-and-trust-boundaries), [Peer auth](docs/design/federation.md#project-authorization-and-trusted-peers) |
| Remote private-network daemon & hosted `$PORT` mode | [Remote daemon](docs/operations/remote-daemon.md), [Hosted mode](docs/operations/hosted-mode.md) |
| Docs style, frontmatter, release notes, Vercel deploy | [Docs standards](docs/development/contributing.md#documentation-standards), [Frontmatter](docs/development/contributing.md#page-frontmatter), [Deploying docs](docs/development/deploying-docs.md) |
| Packaging, containers, GoReleaser, external releases | [Packaging](docs/development/packaging.md) |

## Build and Test

- **Toolchain**: Pinned in `go.mod`, `mise.toml`, and `.node-version` (`mise install` matches CI).
- **Go**: `make test` (or `go test ./internal/<pkg> -run <Name>`), `make vet`, `make lint`, `make nilaway`, `make api-check`, `make api-breaking`.
- **Trimmed builds (`-trimpath`)**: `Makefile` sets `-trimpath` so clones and worktrees share one Go build cache. Because compiled paths are module-relative and trimmed test binaries cannot fall back to GOROOT's tzdata, never locate files via `runtime.Caller` or stack traces (use package-relative paths), and blank-import `time/tzdata` in `_test.go` whenever a test loads a named time zone.
- **Web UI** (`web/`, `packages/kata-ui/`): `make web-install`, `make web-check`, `make web-test`, `make web-e2e`, `make web-dev` (isolated temp daemon), `make web-release-check`.
- **Docs**: `make docs-check` (frontmatter, Zensical, Vercel staging, built-site checks), `make docs-build`, `make docs-serve`.

## Code and Testing Conventions

- **Test first (TDD)**: Write a failing test before production code, make it pass, then refactor.
- **Evidence-gated regression tests**: Reproduce the failure or name the explicit product contract before adding a regression test so tests pin real behavior rather than guessed causes. Browser-specific coverage requires a reproduced browser-specific failure; otherwise use the default test browser.
- **No bash content-assertion tests**: Grepping scripts, workflows, or configs for implementation text is tautological—it proves only that a string exists, not that the artifact works. Exercise the tool directly, use its own validator, or write a parser-backed test (or document the manual check).
- **Contexts**: Functions doing I/O, subprocesses, waits, or daemon/hub/connector/DB calls take `ctx context.Context` first and derive from it. Create root contexts only where no caller context exists (`main`, `TestMain`, signal handling, service/daemon lifetimes, or contextless framework callbacks like Bubble Tea). Connector and hook children run under `internal/processtree`, which owns tree termination grace, so those `exec.Command` calls carry a documented `//nolint:noctx` reason. Detach only work that must outlive its caller (post-cancel cleanup with a timeout, lease/lock release, `Close`) via `context.WithoutCancel(ctx)` with a short comment. Per-invocation values (`daemonAPI`) may carry a context; longer-lived structs must not unless they own and cancel it. Tests use `t.Context()`; because it cancels before cleanups run, `t.Cleanup` and outliving fixtures use `context.WithoutCancel(t.Context())`.
- **Test cleanup order**: Stop a worker, watcher, or server and wait for it to exit in a `t.Cleanup` registered after the cleanups that remove its temp directory and close its database, so it runs before them. Remove that directory and close that database in a `t.Cleanup` too, since a `defer` runs before every cleanup.
- **Roborev**: Never invoke `roborev review` in any form or roborev skills (`roborev-fix`, `roborev-design-review-branch`) unless explicitly asked; other `roborev` CLI commands (e.g., `roborev job list`) are fine.

## Core Invariants

- **Database migrations**: SQLite upgrades either in place (index/empty-table steps) or via deterministic JSONL cutover; PostgreSQL uses immutable forward-only migrations. Any persisted schema change requires a forward PostgreSQL migration plus updated canonical schemas and version markers together. Keep at most one new migration per PR (amended in place until merge), never edit/rename/delete a migration on `main`, and never run branch builds or migrations against a live database ([PostgreSQL migrations](docs/development/postgres-migrations.md)).
- **Validate in Go, not SQL**: Never add `CHECK` constraints to SQLite or PostgreSQL schemas or migrations; validate values in Go before store writes and share that validation with JSONL import and federation ingest so both backends and import paths enforce identical rules. Existing `CHECK` constraints remain until a forward migration removes them.
- **No private project data**: Keep tracked tests, docs, examples, design notes, issues, review responses, PR text, and fixtures free of private project, workspace, customer, host, or repository names; use neutral placeholders (`spoke-project`, `hub-project`, `example-workspace`, `daemon.example`) unless explicitly asked in an operational command.
- **Trust boundaries (security-review triage)**:
  - *Repository writers* are trusted maintainers who can already alter source and releases (`docs-assets` is intentionally mutable generated storage). Do not add ceremony against malicious writers; keep flagging fork/PR secret exposure, unverified external execution, cross-origin credential leaks, artifact publish races, and ignored/private files entering public builds ([Repository-writer trust model](docs/development/contributing.md#repository-writer-trust-model)).
  - *Federation* is mutual trust between a spoke and each hub it joins for authorized projects—a hostile authorized hub is out of scope, whereas credential origin misrouting and partial/stranded leave or teardown state are real defects to fix ([Peer auth](docs/design/federation.md#project-authorization-and-trusted-peers)).
  - *Web UI & daemon*: Because browsers carry ambient credentials, preserve exact-`Host` DNS-rebinding checks, split cookie + `X-Kata-Web-Session` + CSRF sessions, principal-derived capabilities, server-side credential brokering in the daemon switcher, strict CSP, and atomic snapshot/event consistency ([Web UI trust model](docs/design/architecture.md#web-ui-trust-model-and-snapshot-consistency)).
- **External releases**: Releases are published externally; never add local release scripts or workflows that create tags or publish releases ([Release ownership](docs/development/packaging.md#release-ownership)).

## Documentation

- Follow [Docs standards](docs/development/contributing.md#documentation-standards), [Frontmatter](docs/development/contributing.md#page-frontmatter) (`docs/guide/`, `docs/operations/`, `docs/reference/`), and the [API contract workflow](docs/development/contributing.md#api-contract-changes).
- Update docs as behavior lands rather than waiting for a release sweep; frame post-release changelog PRs as routine release finalization ([Release notes](docs/development/contributing.md#release-notes)). Run `make docs-check` before committing.

## Git and PR Rules

1. Commit accepted changes at the end of a task (or explain why not); never squash, amend, or rewrite history unless explicitly asked. Revert or ask before keeping rejected experiments.
2. Run `prek run` before committing (`huma-check`, `migration-history`) and `prek run --stage pre-push` before pushing (`api-check`, `lint`, `nilaway`).
3. Use Conventional Commits (`type(scope): summary`, `!` + `BREAKING CHANGE:` footer) for commits and PR titles (`feat`, `fix`, `perf`, `refactor`, `test`, `docs`, `build`, `ci`, `chore`); PRs squash-merge and drive changelog headings and version bumps.
4. End every commit with a `Co-authored-by:` trailer naming the agent; end every PR description with `Model used: <model>` and `Co-authored-by:` (squash-merge keeps only the description).
5. Write issues and PRs in English; state whether the benefit is user-facing or developer experience; omit testing/test-plan/verification sections in PR descriptions; never post unrequested GitHub comments on issues or PRs.
6. **Before opening a PR**: build for a real use and run on your own real data where applicable (note what it did); make the PR useful on its own; extend existing repo code (or say why not); omit unused flags, options, or API surface; review the diff as a maintainer and rethink designs when findings cluster; verify schema, API, and protocol version numbers against `main` before pushing.
7. **Fork PRs only**: keep at most one unreviewed PR per stack and 10 open PRs total; at 10, hold the next PR and tell the user.

## Project management (`kata`)

This repo tracks its own work in **kata**. Run `kata quickstart` at session start for the full contract:

- **Refs & actor**: ULID `short_id`s (`abc4`, `kata#abc4`, or 26-char ULID; legacy numeric refs do not resolve). Actor defaults to `$KATA_AUTHOR > $USER > git user.name`.
- **Discover & update**: Run `kata list --json`, `kata show <ref> --json`, and `kata search "<keywords>" --json` before creating; update existing issues (`kata comment`, `kata label add`, `kata edit --blocks/--blocked-by/--related/--parent`, `--remove-*`) over creating duplicates. Stream live updates with `kata events --tail`.
- **Close discipline**: Closing asserts completion, which is stronger than a comment. Never close unfinished work or an open, unmerged PR—leave it open, update `work.attention`/`work.attention_msg`, and add `needs-review`. Close verified work immediately with substantive prose and typed evidence (`kata close <ref> --done --message "..." --commit <sha>`, or `--duplicate-of`, `--superseded-by`, `--wontfix`, `--audit-no-change --evidence ... --reviewed ...`). Parent close is refused while children remain open; review/undo via `kata audit closes` and `kata reopen <ref>`.
- **Destructive commands**: Never run `kata delete` or `kata purge` without explicit user authorization.

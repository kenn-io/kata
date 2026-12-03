# kata — agent guidance

Instructions for coding agents working in Kata. Keep changes minimal, rely on linters and hooks (`prek`, `make lint`, `make nilaway`, `make docs-check`) for mechanical enforcement, and read the owning guide before editing a specialized area.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Repo layout, local checks, hooks, CI runners, native agent plugins | [Contributing](docs/development/contributing.md) |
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
- **Trimmed builds (`-trimpath`)**: `Makefile` sets `-trimpath` to share one build cache across checkouts. Never locate files via `runtime.Caller` or stack traces (use package-relative paths), and blank-import `time/tzdata` in `_test.go` whenever a test loads a named time zone.
- **Web UI** (`web/`, `packages/kata-ui/`): `make web-install`, `make web-check`, `make web-test`, `make web-e2e`, `make web-dev` (isolated temp daemon), `make web-release-check`.
- **Docs**: `make docs-check` (frontmatter, Zensical, Vercel staging, built-site checks), `make docs-build`, `make docs-serve`.

## Code and Testing Conventions

- **Test first (TDD)**: Write a failing test before production code, make it pass, then refactor.
- **Evidence-gated regression tests**: Reproduce the failure or name the explicit product contract first; never encode inferred causes or hypothetical failures. Browser-specific tests require a reproduced browser-specific failure; otherwise use the default test browser.
- **No bash content-assertion tests**: Never add bash tests that grep scripts, workflows, or configs for implementation text; exercise the tool directly, use its validator, or write a parser-backed test (or document the manual check).
- **Contexts**: Functions doing I/O, subprocesses, waits, or daemon/hub/connector/DB calls take `ctx context.Context` first and derive from it. Create root contexts only in `main`, `TestMain`, signal handling, service/daemon lifetimes, or contextless callbacks (e.g., Bubble Tea). Connector and hook children use `internal/processtree` with a documented `//nolint:noctx` reason. Detach only post-cancel cleanup (with timeout), lease/lock release, or `Close` via `context.WithoutCancel(ctx)` with a short comment. Per-invocation values (`daemonAPI`) may carry a context; longer-lived structs must not unless they own and cancel it. Tests use `t.Context()`; `t.Cleanup` and outliving fixtures use `context.WithoutCancel(t.Context())`.
- **Roborev**: Never invoke `roborev review` in any form or roborev skills (`roborev-fix`, `roborev-design-review-branch`) unless explicitly asked; other `roborev` CLI commands (e.g., `roborev job list`) are fine.

## Core Invariants

- **Database migrations**: Persisted schema changes require a forward PostgreSQL migration plus updated canonical schemas and version markers together. Keep at most one new migration per PR (amended in place until merge); never edit, rename, or delete a migration on `main`, and never run branch builds or migrations against a live database ([PostgreSQL migrations](docs/development/postgres-migrations.md)).
- **Validate in Go, not SQL**: Never add `CHECK` constraints to SQLite or PostgreSQL schemas or migrations; validate in Go before writes and share validation with import and federation ingest. Existing constraints stay until a forward migration removes them.
- **No private project data**: Never put private project, workspace, customer, host, or repository names in tests, docs, examples, design/planning notes, issues, review responses, PR text, or fixtures; use neutral placeholders (`spoke-project`, `hub-project`, `example-workspace`, `daemon.example`) unless explicitly asked in an operational command.
- **Trust boundaries (security-review triage)**:
  - *Repository writers* are trusted maintainers (`docs-assets` is mutable generated storage); keep flagging fork/PR secret exposure, unverified external execution, cross-origin credential leaks, artifact publish races, and ignored/private files entering public builds ([Repository-writer trust model](docs/development/contributing.md#repository-writer-trust-model)).
  - *Federation* trusts enrolled peers for authorized projects (a hostile authorized hub is out of scope); fix credential origin misrouting and stranded leave/teardown state ([Peer auth](docs/design/federation.md#project-authorization-and-trusted-peers)).
  - *Web UI & daemon*: Preserve exact-Host DNS-rebinding checks, split cookie + `X-Kata-Web-Session` + CSRF auth, principal-derived capabilities, credential-brokering switching, strict CSP, and atomic snapshot/event consistency ([Web UI trust model](docs/design/architecture.md#web-ui-trust-model-and-snapshot-consistency)).
- **External releases**: Releases happen externally; never add local release scripts or workflows that create tags or publish releases ([Release ownership](docs/development/packaging.md#release-ownership)).

## Documentation

- Follow [Docs standards](docs/development/contributing.md#documentation-standards), [Frontmatter](docs/development/contributing.md#page-frontmatter) (`docs/guide/`, `docs/operations/`, `docs/reference/`), and the [API contract workflow](docs/development/contributing.md#api-contract-changes).
- Update docs as behavior lands; frame post-release changelog PRs as routine release finalization ([Release notes](docs/development/contributing.md#release-notes)). Run `make docs-check` before committing.

## Git and PR Rules

1. Commit accepted changes at the end of a task (or explain why not); never squash, amend, or rewrite history unless explicitly asked. Revert or ask before keeping rejected experiments.
2. Run `prek run` before committing (`huma-check`, `migration-history`) and `prek run --stage pre-push` before pushing (`api-check`, `lint`, `nilaway`).
3. Use Conventional Commits (`type(scope): summary`, `!` + `BREAKING CHANGE:` footer) for commits and PR titles (`feat`, `fix`, `perf`, `refactor`, `test`, `docs`, `build`, `ci`, `chore`); PRs squash-merge and drive releases/changelogs.
4. End every commit with a `Co-authored-by:` trailer naming the agent; end every PR description with `Model used: <model>` and `Co-authored-by:`.
5. Write issues and PRs in English; state whether the benefit is user-facing or developer experience; omit testing/test-plan/verification sections in PR descriptions; never post unrequested GitHub comments on issues or PRs.
6. **Before opening a PR**: build for a real use and run on your own real data where applicable (note what it did); make the PR useful on its own; extend existing repo code (or say why not); omit unused flags, options, or API surface; review the diff as a maintainer and rethink designs when findings cluster; verify schema, API, and protocol version numbers against `main` before pushing.
7. **Fork PRs only**: keep at most one unreviewed PR per stack and 10 open PRs total; at 10, hold the next PR and tell the user.

## Project management (`kata`)

This repo tracks work in **kata**. Run `kata quickstart` at session start for the full contract:

- **Refs & actor**: ULID `short_id`s (`abc4`, `kata#abc4`, or 26-char ULID; numeric refs do not resolve). Actor defaults to `$KATA_AUTHOR > $USER > git user.name`.
- **Discover & update**: Run `kata list --json`, `kata show <ref> --json`, and `kata search "<keywords>" --json` before creating; update existing issues (`kata comment`, `kata label add`, `kata edit --blocks/--blocked-by/--related/--parent`, `--remove-*`) over creating duplicates. Stream live updates with `kata events --tail`.
- **Close discipline**: Never close unfinished work or an open, unmerged PR—update `work.attention`/`work.attention_msg` and add `needs-review`. Close verified work immediately with prose and typed evidence (`kata close <ref> --done --message "..." --commit <sha>`, or `--duplicate-of`, `--superseded-by`, `--wontfix`, `--audit-no-change --evidence ... --reviewed ...`). Parent close is refused while children remain open; review/undo via `kata audit closes` and `kata reopen <ref>`.
- **Destructive commands**: Never run `kata delete` or `kata purge` without explicit user authorization.

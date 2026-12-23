# Contributing

kata is a Go project with a local daemon, CLI, TUI, SQLite store, JSONL
import/export path, and federation tests. Keep changes small, verified, and
documented.

## Repository layout

| Path | Responsibility |
| --- | --- |
| `cmd/kata` | CLI commands and output modes. |
| `internal/daemon` | HTTP routes, daemon runtime, auth, SSE, federation routes. |
| `internal/db` | Storage contract, backend implementations, schemas, projections, events, queries, federation state. |
| `internal/embedding` | OpenAI-compatible embeddings client and text recipe (storage-free). |
| `internal/vector` | Backend-native semantic index: SQLite sidecar/sqlite-vec or canonical PostgreSQL/pgvector tables, plus mirror, generation lifecycle, fill, and query. |
| `internal/client` | Client discovery, auto-start, remote daemon, bearer handling. |
| `internal/tui` | Bubble Tea TUI. |
| `web` | Svelte browser source, generated API types, component tests, Playwright fixtures, and asset tooling. |
| `internal/jsonl` | Export/import, cutover, fixture compatibility. |
| `internal/federation` | Spoke-side federation client and runner. |
| `docs` | Public Zensical documentation source and maintained design notes. |

## Building

Release binaries are pure Go (`CGO_ENABLED=0`): `modernc.org/sqlite` provides
the database driver and `modernc.org/sqlite/vec` provides the sqlite-vec
extension. Development builds on machines with a C toolchain default to
`CGO_ENABLED=1`. On Unix those builds open the vector sidecar with
`mattn/go-sqlite3` and load the cgo sqlite-vec binding before the first
connection. kit's sqlitevec does not pick a driver or register the extension;
Kata does both in `internal/vector/driver_*.go`, and there is nothing to
configure. Keep the mattn dependency: the cgo sqlite-vec binding links against
its C SQLite, even though release builds don't use it.

### Shared build cache and debugging

`make` targets build and test Go code with `-trimpath`. Compiled code then
records module-relative source paths instead of absolute ones, so every clone
and git worktree shares one Go build cache. Without it, each checkout compiles
and caches its own copy of every package.

- To opt out for one command, run `make test GOFLAGS=-trimpath=false`.
- To get the same sharing from plain `go` commands outside `make`, run
  `go env -w GOFLAGS=-trimpath` once.

Trimmed binaries do not record where their source lives, so Delve needs help
finding it:

- `dlv debug` and `dlv test` inherit `GOFLAGS`. Pass
  `--build-flags=-trimpath=false` so Delve can show source. Debug builds turn
  off optimizations, so they never shared cache entries anyway.
- For `dlv exec` or `dlv attach` on a trimmed binary, start Delve from the
  repository root and run `config substitute-path -guess` (Delve 1.24 or
  newer). It maps the module path to your checkout, the standard library to
  `GOROOT`, and dependencies to the module cache.

## Local checks

Install the pinned Go and lint tools, then run the checks:

```sh
mise install
make test
make vet
make lint
make nilaway
```

`make lint` and `make nilaway` build a custom golangci-lint, `custom-gcl`, with
[fastgcl](https://github.com/kenn-io/fastgcl) and the plugins listed in
[.custom-gcl.yml](https://github.com/kenn-io/kata/blob/main/.custom-gcl.yml):
Kit's analyzers and [NilAway](https://github.com/uber-go/nilaway). The binary
lands in `.cache/golangci-lint/` and is rebuilt only when `.custom-gcl.yml` or
`go.mod` is newer than it, or when the fastgcl version in the `Makefile` changes. `make nilaway` runs it with
[.golangci.nilaway.yml](https://github.com/kenn-io/kata/blob/main/.golangci.nilaway.yml),
which enables NilAway alone. Both targets cache each package's results in the
same directory, so a later run analyzes only the packages your edits affect.
Delete `.cache/golangci-lint/` to start from scratch.

`make lint` reports only issues on lines changed since `origin/main`, so it
analyzes only the packages that contain those lines. A change to the linter
configuration or to `go.mod` analyzes every package, and so does each push to
`main`. Run `make lint LINT_PACKAGES=./...` to do the same locally.

Pull requests select checks based on the changed files. See the filters and job conditions in [test.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/test.yml) for the selection rules. Pushes to `main` run every check except the API and schema history comparison, which needs a base commit.

Documentation pages, web source, and npm dependency updates do not start the PostgreSQL, Windows, lint, or API jobs. Pages that the binary embeds still run the full Go tests job, and web changes run only its e2e tests. The release builds in [release-validation.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/release-validation.yml) run on pull requests that change release definitions or dependencies. They also run on `main` after any web change.

The PostgreSQL and federation Docker tests run in the merge queue and on `main`. A pull request runs them only when it changes `internal/db/pgstore`, the federation Docker files, or `test.yml`. Run the PostgreSQL tests locally before you queue a change to shared storage behavior, because a failure there removes the pull request from the queue.

The Windows tests run on `main`. A pull request runs them only when it changes a file with `windows` in its name or `test.yml`. Lint and `go vet` for Windows still run on every Go pull request, but a test that fails only on Windows is found after merge.

The merge queue runs a smaller set, because each pull request has already passed its own checks. It keeps the Linux tests, PostgreSQL tests, lint, and the API and schema checks, to catch pull requests that pass alone but break together. The Windows lint pass, federation stress, first paint, and released-command checks run on pull requests and on `main` only. `CI gate` fails a merge group if any job listed in the `queue-results` output of `test.yml` did not succeed, so add a job there when the queue should run it.

### PostgreSQL tests

Put tests that need a PostgreSQL database in a package of their own, so the PostgreSQL CI job does not repeat every other test. Daemon tests go in `internal/daemon/storetest` and federation tests in `internal/federation/storetest`. The fixtures they share with the general tests are in `internal/daemon/daemontest` and `internal/federation/federationtest`. Keep the SQLite and PostgreSQL cases of one test together there.

`POSTGRES_PACKAGES` in [test.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/test.yml) lists the packages that the PostgreSQL job runs and the Go job leaves out. `POSTGRES_TESTS` does the same for single tests that remain in other packages, and `cmd/kata` tests with `Postgres` in their name are included too. Any other test that asks `internal/testenv` for PostgreSQL fails in the Go job, because it would run in no job. The Windows job has no database. It runs the SQLite cases in every package.

On your machine these tests start a container, or use the server in `KATA_TEST_POSTGRES_DSN`. They skip when neither is available.

### CI runners

CI test jobs use GitHub-hosted runners: `ubuntu-26.04` for Linux and `windows-2025` for Windows. Use the versioned label for new Linux jobs. Jobs in this repository that asked for `ubuntu-latest`, which was the same image, waited for hours while `ubuntu-26.04` jobs started at once. Merge queue runs are the exception: every job that runs on `merge_group` uses a Namespace profile, because one job waiting for a hosted runner can hold the queue past its time limit. Give each new queue job the same `runs-on` expression. Pull request checks do not exercise the Namespace path. Pull requests call the reusable test workflow (`test-pr.yml` → `test.yml`) from the same commit so workflow changes are exercised before merge.

Lightweight coordination jobs (`CI gate` in `test-pr.yml`, `changes` in `test.yml`, and `sibling-pins.yml`) run on the Namespace profile `namespace-profile-linux-1cpu` so they do not wait in the GitHub-hosted queue. That profile uses Namespace's [Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels), which disables workload access to Namespace features and APIs. GitHub fork approvals, token permissions, and secrets are separate controls.

### Repository-writer trust model

Repository write access is trusted maintainer authority. A hostile party who can push branches or tags, replace generated asset branches, or modify workflow definitions is outside Kata's threat model: that authority can already alter product source, release processes, and published artifacts directly. Do not add operator ceremony or block normal release and deployment workflows solely to defend against a malicious repository writer.

In particular, `docs-assets` is intentionally mutable generated storage maintained by trusted repository writers. Fetching its current value for a standalone docs deployment is not a security finding merely because a writer could replace it. Concrete boundaries that remain real defects include:

- untrusted fork or pull-request code receiving secrets or write credentials;
- external input executing before its provenance is established;
- credentials crossing origins;
- benign races that publish stale or mismatched artifacts; and
- ignored or private local files entering a public build.

### Git hooks

Install the hooks to catch common CI failures before you push. The repository
does not pin prek, so install it once per machine, version 0.6.1 or newer:

```sh
mise use --global prek@latest
prek install
```

[prek.toml](https://github.com/kenn-io/kata/blob/main/prek.toml) lists the
hooks for each stage. The commit hooks are fast. The push hooks run the API,
lint, and nil-safety checks that CI also runs.

To run the push hooks without pushing, commit your work and run:

```sh
prek run --stage pre-push --from-ref origin/main --to-ref HEAD
```

The push hooks run `make` targets on your working tree, not on the commits
being pushed. Uncommitted changes are checked too, and a branch you push from
another checkout is not checked at all.

Hooks do not replace CI. The pull request's checks run on the pushed commit,
and those are the ones a maintainer reads.

### Local review (optional)

Each pull request gets a `roborev` review status next to its CI checks. You do
not need [Roborev](https://github.com/kenn-io/roborev) to contribute. If you
already run it, you can read the same kind of review before you push.

To review the whole branch and wait for the result:

```sh
roborev review --branch --wait
```

Agents follow [AGENTS.md](https://github.com/kenn-io/kata/blob/main/AGENTS.md)
and start a review only when you ask for one.

A review covers your work only when its `git_ref` ends at the commit you are
about to push. Compare `git rev-parse HEAD` with the jobs for your branch:

```sh
roborev job list --json
```

| `status` | `verdict` | `git_ref` ends at | Meaning |
| --- | --- | --- | --- |
| `done` | `P` | your `HEAD` | Reviewed, no findings. |
| `done` | `F` | your `HEAD` | Reviewed with findings. Read them with `roborev job show --job <id>`. |
| `queued` or `running` | none | your `HEAD` | Not reviewed yet. |
| `failed` | none | your `HEAD` | The reviewer did not finish, for example a rate limit or a timeout. `error` says why. This is not a verdict. |
| any | any | an older commit | Stale. You committed, amended, or rebased after the review. |

No job for your `HEAD` means it has not been reviewed.

Roborev's own Git hooks only queue reviews. They never block a commit or a
push, so a successful push does not mean a review ran or passed.

As of Roborev 0.75, `roborev job show <sha>` and `roborev job wait <sha>` find
a review of that single commit only. They report no review for a commit that
a range review covers, so read `roborev job list --json` instead.

### API contract changes

Every HTTP wire-contract change, including an optional response field, needs a new `APISchemaVersion`.

1. Bump `APISchemaVersion` and run `make api-generate`.
2. Run `go test ./internal/daemon -run '^TestAPISchemaVersionMatchesRecordedContract$'`.
3. Add the suggested marker with a one-line summary. Keep all base markers and their summaries; you may correct a summary in its existing file.

If another change takes your version, move your marker and any feature minimum checks introduced by your change to the next minor version. Regenerate the combined contract and use its digest in the marker name, retaining the summary suffix.

### Native agent plugins

The `go-checks` job in
[test.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/test.yml)
installs pinned published packages into a temporary directory and runs the
native loader and SDK checks. Use the same install and test commands locally.
The tests use temporary application state and do not need provider credentials.

| Variable | Package location |
| --- | --- |
| `KATA_NATIVE_PLUGIN_SDK_ROOT` | Install prefix containing the Amp and OpenCode SDKs in `node_modules`. |
| `KATA_PI_TEST_RUNTIME` | Absolute `dist` directory of the published Pi package. |
| `KATA_OPENCLAW_TEST_RUNTIME` | Published OpenClaw package directory. |

Pi and OpenClaw tests exercise their native loaders and runners. Amp and
OpenCode checks compile against published declarations and exercise callbacks;
the OpenCode v2 checks also load the published `Plugin.define` implementation.
These checks do not replace a session in each agent's full application.

### Browser UI development

The web toolchain is pinned to Node `26.12.1` and Bun `1.4.4`; use those exact
versions so the frozen lockfile and generated output match CI.

CI's browser job runs `web-e2e` and `web-e2e-firefox` with browser processes in
the public Playwright image. Go, Bun, and Make run on the host. The `web-e2e`
target includes the proxy checks, so CI runs them once. Keep the image tag and
digest aligned with `@playwright/test`; Renovate groups their updates.

Install the pinned web dependencies, then start the current Go checkout and
Vite together:

```sh
make web-install
make web-dev
```

`web-dev` builds the repository binary without installing it and creates an
owned temporary home, workspace, and database beneath the ignored
`.kata-web-dev/` directory. Development launchers and browser tooling construct
child environments from an explicit OS/toolchain allowlist before applying those
temporary paths so daemon, database, server, config, credential, proxy, and
hosted `PORT` variables are never inherited. On Windows, `web-dev` explicitly
binds the daemon's shared TCP listener to the selected temporary backend port
because the separate web listener is unused. Vite serves `http://127.0.0.1:5173`
and proxies API and event-stream requests to that isolated daemon using the same
configured origin, browser-session, CSRF, and SSE policy as production. It does
not add a development authentication or Origin bypass. Set `KATA_WEB_DEV_PORT` to
use a different Vite port.

Run the static, unit, and browser checks with:

```sh
make web-check web-test
make web-e2e
```

The browser check creates a real session inside its isolated run; it
does not use an installed daemon or a developer database.
Install PowerShell (`pwsh`) to run the copied PowerShell diagnostic in the
project sync browser test. The Bash diagnostic runs without it.

#### Snapshot performance traces

Use an isolated synthetic workspace for performance traces; do not export or
copy a personal database. Record the fixture seed, open and closed issue counts,
body sizes, links, server revision, browser version, network latency and
bandwidth. Run the same fixture and network conditions directly and through a
gateway to a separate daemon. Keep the browser tab visible and disable unrelated
traffic. Repeat each scenario before and after a change, reporting individual
runs and a median rather than comparing different datasets.

In the browser network and performance panels, preserve the request log and
capture first open, selecting a task, a quiet return to Inbox, a return after a
synthetic write, and five minutes idle on the visible proxied tab. Mark each
click, the destination heading appearing, and the selected detail becoming
editable; pending detail is not editable detail. For every snapshot request,
record status (including 200 and 304), encoded transfer bytes, decoded body
bytes, first-byte time, and the `Server-Timing` fields. Sum statuses and wire
bytes separately for each scenario and the idle interval. Note whether the
cache was cold or warm and whether a synthetic write occurred. Preserve the
sanitized trace and report direct and gateway results separately: downstream
wire bytes do not describe bytes between gateway and upstream.

`Server-Timing` gives rounded milliseconds for completed pre-header phases:
`cursor`, total `store` and its `projects`, `issues`, `links`, and `detail`
subphases, and the gateway's `upstream`, `body`, and `rewrite`. A gateway
prefixes recognized upstream metrics with `target_`; it drops unrecognized
upstream timing fields. Missing phases mean that path was not executed (for
example, a 304 does not read a snapshot body). `upstream` includes time to
upstream headers, while `body` includes the upstream body read and any automatic
transport decompression. The direct daemon's completion log reports JSON
serialization time as `encode_ms`; the gateway rewrite is measured separately.
`encode_measured` distinguishes a measured sub-millisecond encode from a path
that did not serialize a JSON body, such as a 304 or a remote gateway response.
Both logs include status, downstream bytes written, and `transfer_ms`, the
time blocked in downstream writes. This is not proof of delivery to the browser,
and compression work is not included in `encode_ms`. Browser transfer bytes
are authoritative for browser-side comparison.

Match each browser response's `X-Kata-Snapshot-Trace` to the completion log's
`trace_id`. For a remote gateway response, match its `upstream_trace_id` to the
target daemon's `trace_id`. Each daemon generates its own random identifier;
incoming caller identifiers are ignored, and invalid upstream values are
discarded. The gateway log's `bytes` describe writes to the browser, while the
target log's `bytes` describe writes to the gateway. Both exclude HTTP headers
and may reflect compression. Headers cannot include work performed after they
were sent. Do not include issue titles, bodies, authorization headers, cookies,
or query values in shared traces. Stop both fixture daemons and remove their
temporary homes after the run.

Before release packaging, run:

```sh
make web-build web-assets-check web-embed
make web-release-check
```

`web-release-check` builds a full Kata binary and refuses the harmless Go-only
asset stub or an incomplete production graph. Published archives must all use
the same validated embedded distribution.

Federation-specific checks:

```sh
make test-stress
make test-federation-docker
```

The pre-commit hook protects released PostgreSQL migration history. Install
it with the other [Git hooks](#git-hooks); see [PostgreSQL
migrations](postgres-migrations.md) before proposing a schema change.

`make test-stress` runs randomized and failpoint tests through gotestsum. It
reruns a failed test up to twice, lists those reruns in its summary, and writes
the test events to `gotestsum/`. The target sets
`RAPID_CHECKS=5`; a direct test run defaults to 100 generated cases. Rapid
shrinks failing inputs, saves them for replay, and prints a failing seed.
Reproduce a failure with that seed and the same case count:

```sh
RAPID_CHECKS=5 RAPID_SEED=<seed> go test -tags federation_stress ./e2e \
  -run TestFederationStressRandomizedWorkload \
  -count=1 \
  -timeout 2m
```

## Documentation checks

Install Zensical:

```sh
make docs-install
```

Build the site:

```sh
make docs-check
```

Preview locally:

```sh
make docs-serve
```

Zensical's preview server is for local preview only. Publish the generated
static files from `site/` with a real static host, CDN, or web server.

The release command check compares README and installer examples with the latest
release. For a command that hasn't shipped, put a visible
`Not in the latest release yet` paragraph before its README block. In an installer, put
`# Not in the latest release yet` before the output lines and leave a blank
source line after them. Remove the note once the command ships.

## Documentation standards

Write for the person trying to use or maintain Kata:

- Lead with the outcome, name who does what, use short sentences, and explain
  unfamiliar terms.
- Organize around reader questions. Put purpose and current capabilities
  first; separate limitations and future work. Use only the sections needed.
- Give each bullet one main idea. Use numbered steps for sequences,
  paragraphs for reasons, and tables or diagrams when they clarify a flow or
  comparison.
- State rules directly. Preserve exact commands, field names, authorization
  checks, limits, and failure behavior when simplifying the wording.
- Give each fact an owning guide or reference and link to it elsewhere.
  Update that section instead of appending a history of the latest change.
  Indexes should route readers to the details.
- Describe current architecture separately from approved but unbuilt work,
  proposals, and historical decisions. Preserve rationale, approvals, and
  active exceptions with their removal conditions. Label superseded designs
  and keep them outside normal navigation.
- Keep the website, its Markdown companions, README, and documentation in
  agreement. Distinguish the latest release from newer `main` functionality.

Technical notes under `docs/design/` explain design decisions and constraints.
Keep them current as decisions change.

### Release notes

Lead each entry with what the reader can do or what now works. Explain the
problem before naming an internal component. For example, write "Read issue
titles while editing in a narrow pane" instead of "Improve responsive editor
layout."

Check claims against the tagged source. Include required upgrade steps and
link to the owning guide for setup and detailed rules. Release versions and
daemon API versions are separate; preserve the exact compatibility requirement.
Verify publication and downloads before describing a tag as the latest
available release. Credit contributors using the commits and merged pull
requests since the previous release.

When simplifying an older changelog, preserve its release date, behavior at
that version, limits, and contributor credits. Do not describe a later feature
as part of the older release.

Update documentation as behavior lands whenever practical: CLI flags, config
keys, operator workflows, installation paths, and user-facing contracts should
not wait for a release-only sweep when they can be documented with the code.

After a release is tagged and confirmed available, run a normal post-release
documentation pass using the tagged changelog to add or refresh release notes,
check overview and navigation paths, and verify that public docs describe the
shipped state accurately. Frame post-release docs pull requests as standard
release finalization (for example, "Finalizes the public docs for the 0.6.0
release using the tagged changelog"), not as a surprising docs gap, a failure of
prior work, or a problem caused by the release tag.

### Pages and publication

`docs/website/` owns the product website and its Markdown companions. Zensical
renders the reference site from the Markdown pages listed in
`docs/zensical.toml`. The build combines both into `docs/site/`: the website at
`/`, the introductory guide at `/guide/`, and the documentation at `/docs/`.
Keep `docs/llms.txt` links aligned with those public routes.

Pages must not paint before their stylesheets and fonts load. The build embeds
each `/fonts/<name>.woff2` that `docs/website/styles/site.css` references, and
inlines `docs/website/hold-first-paint.js` right after each built page's
`<meta charset="utf-8">`. The Zensical theme's font loading stays off;
`docs/stylesheets/extra.css` sets the docs faces. The First paint CI job reads
the HTML and CSS of the built site and of the web UI the daemon serves. When
you move that job's pin, copy the pinned commit's `hold-first-paint.js` code
too.

When changing behavior:

- update CLI help when flags or contracts change;
  `go test ./cmd/kata -run 'TestHelp'` parses every
  advertised command without running it;
- update `README.md` if the project overview or quickstart changes;
- update `docs/` for public user/operator behavior;
- record durable design rationale in `docs/design/` when the "why" is not
  obvious from the code.

Run the [documentation checks](#documentation-checks) before committing.
Follow [Deploying docs](deploying-docs.md) for how the public site is built and
published.

### Page frontmatter

Every Markdown page under `docs/guide/`, `docs/operations/`, and
`docs/reference/`, including subdirectories, must start with YAML frontmatter.
`README.md` files are exempt. Use this format:

```yaml
---
title: Configuration reference
description: "Configure Kata's daemon and clients."
last_edited: 2026-09-15
---
```

- Set `title` to the page heading and `description` to a short sentence about
  what the reader can learn or do. Both must be non-empty strings.
- Set `last_edited` to the creation date in `YYYY-MM-DD` format. Update it when
  the page content changes; do not bump dates on unchanged pages.
- Run `make docs-check` before submitting. It checks these required fields
  with `docs/scripts/check_frontmatter.py`.

## Commit discipline

Do not leave accepted repository changes uncommitted at the end of a task.
Do not squash or amend history unless explicitly asked.

End the pull request description with a `Model used:` line naming the model, such as
`Model used: Opus 5.5` or `Model used: GPT-6.1 Sol`. Add a `Co-authored-by:`
trailer for the tool to each commit it wrote and to the end of the description,
because squash-merge keeps only the description.

When closing kata issues, close with a substantive message and typed evidence:

```sh
kata close abc4 --done \
  --message "Updated docs for remote daemon auth and verified docs-check passes." \
  --commit <sha> \
  --test "make docs-check"
```

If work is incomplete, leave the issue open and add a comment explaining what
was attempted and what remains.

# Contributing

kata is a Go project with a local daemon, CLI, TUI, SQLite store, JSONL
import/export path, and federation tests. Keep changes small, verified, and
documented.

Only collaborators can open pull requests. Read the
[contribution policy](https://github.com/kenn-io/kata/blob/main/CONTRIBUTING.md)
to learn how to become one, report a bug, or request a feature.

## Repository layout

| Path | Responsibility |
| --- | --- |
| `cmd/kata` | The main package. It only starts the CLI. |
| `internal/cli` | What every command shares: global flags, output and error formats, the daemon client, and project and issue lookup. |
| `internal/cli/setupcmd` | The commands that set up and check a folder and its agents: `init`, `agent`, and `agent-hook`. |
| `internal/cli/guidecmd` | `quickstart`, and the instruction files for agents without hooks. |
| `internal/cli/doctorcmd` | `doctor`, which checks the configuration, the agents, and the daemon. |
| `internal/cli/issuecmd` | The commands that read and change issues, from `create` and `list` to `inbox` and `wait`. |
| `internal/cli/daemoncmd` | The commands that run and look after the daemon: `daemon`, `update`, and embedding setup. |
| `internal/cli/mcpcmd` | `kata mcp`, and the MCP endpoint and events that the daemon serves. |
| `internal/cli/transfercmd` | `export`, `import`, and `storage`. |
| `internal/cli/projectcmd`, `croncmd`, `synccmd`, `fedcmd` | One package each for projects, teams and tokens; cron; provider sync; and federation, bridges and connectors. |
| `internal/cli/commands` | The root command that joins these packages, plus small commands such as `ui`, `tui`, and `health`. |
| `internal/cli/clitest` | Fixtures that the command tests share, including a fake daemon that answers from memory. |
| `internal/cli/endtoend`, `realdaemon` | The tests that run commands against a real daemon, and their fixtures. |
| `internal/daemon` | The complete HTTP server, its OpenAPI document, and the routes that describe the daemon itself, such as health. |
| `internal/daemon/httpd` | Server code that every route shares: configuration, auth, project authorization, and event publishing. |
| `internal/daemon/*api` | One package for each area of routes, such as `issueapi`, `claimapi`, `cronapi`, `federationapi`, and `webapi`. |
| `internal/daemon/replica`, `search`, `sweep` | Federation hub membership, ranking and embeddings, and background passes. |
| `internal/db` | Storage contract, backend implementations, schemas, projections, events, queries, federation state. |
| `internal/db/crondb`, `feddb`, `mcpevent` | Logic that both stores share, for recurring jobs, for federation and for MCP event subscriptions. |
| `internal/embedding` | OpenAI-compatible embeddings client and text recipe (storage-free). |
| `internal/vector` | Backend-native semantic index: SQLite sidecar/sqlite-vec or canonical PostgreSQL/pgvector tables, plus mirror, generation lifecycle, fill, and query. |
| `internal/client` | Client discovery, auto-start, remote daemon, bearer handling. |
| `internal/tui` | Bubble Tea TUI. |
| `internal/tui/tuiclient` | Daemon client of the TUI. |
| `web` | Svelte browser source, generated API types, component tests, Playwright fixtures, and asset tooling. |
| `internal/jsonl` | Export/import, cutover, fixture compatibility. |
| `internal/federation` | Spoke-side federation client and runner. |
| `docs` | Public Zensical documentation source and maintained design notes. |

## Building

### Icon assets

`docs/website/favicon.svg` is the canonical icon. After editing it, run
`scripts/generate-icons.sh` to update the committed assets, or run the script
with `--check` to compare without changing files. Generation uses
`rsvg-convert` (librsvg 2.63.5, Cairo 1.18.6), `icotool` (icoutils
0.32.3), and ImageMagick 7.1.2-36 to losslessly optimize the MCP PNG;
rendering libraries and encoders can affect the bytes. The ICO
contains 16, 32, and 48 pixel images. The Apple icon uses the SVG's
near-black background (`#0a0a0a`) to fill its transparent corners. Ordinary
builds consume the committed files and do not need these tools.

For the pinned CI environment, build `scripts/icons.Dockerfile` for
`linux/amd64` and run the generator in that image with the repository mounted
at `/work`. The image uses the 2025-02-24 Debian package snapshot, including
librsvg 2.54.7, icoutils 0.32.3, and ImageMagick 6.9.11. Its output matches
the versions above. To regenerate using that environment:

```sh
docker build --platform linux/amd64 -f scripts/icons.Dockerfile -t kata-icon-generator .
docker run --rm --platform linux/amd64 --network none --user "$(id -u):$(id -g)" \
  --volume "$PWD:/work" --workdir /work kata-icon-generator scripts/generate-icons.sh
```

The pinned Docker `--check` is the authoritative byte-for-byte verification.
For verification, append `--check` to the second command and mount the
checkout read-only with `--volume "$PWD:/work:ro"`.

Pull request CI runs the same check when the SVG, generated assets, or
generator scripts change. The `icon-assets` pre-commit hook inspects the Git
index (staged paths only) and does not run image tools locally. When
icon-related paths are staged, it rejects generated binaries
(`assets/icons/favicon.ico`, `assets/icons/apple-touch-icon.png`, and
`internal/mcpicon/assets/icon.png`) unless `docs/website/favicon.svg` or a
correct `docs/overrides/assets/images/favicon.svg` symlink is also staged,
allows generator script or Dockerfile updates alongside generated files, and
rejects replacing or deleting that symlink or repointing it away from the
canonical SVG. Pull request CI verifies bytes with the pinned Docker environment.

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

Install the pinned Go and lint tools, then run the checks. mise asks you to trust
`mise.toml` once per clone:

```sh
mise trust
mise install
make test
make vet
make lint
make nilaway
```

`make lint`, `make api-check` and the commit hooks use `mise run`. It fails here
if your global mise config lists a tool with no lockfile entry, even if the tool
is installed. To exempt your own tools, run
`mise settings set locked_scopes project` once. This changes your global mise
settings, so it applies in every repository.

`make lint` and `make nilaway` build a custom golangci-lint, `custom-gcl`, with
[fastgcl](https://github.com/kenn-io/fastgcl) and the plugins listed in
[.custom-gcl.yml](https://github.com/kenn-io/kata/blob/main/.custom-gcl.yml):
Kit's analyzers and [NilAway](https://github.com/uber-go/nilaway). The binary
lands in `.cache/golangci-lint/` and is rebuilt only when `.custom-gcl.yml`,
`go.mod` or `mise.toml`, which names the fastgcl version, is newer than it. `make nilaway` runs it with
[.golangci.nilaway.yml](https://github.com/kenn-io/kata/blob/main/.golangci.nilaway.yml),
which enables NilAway alone. Both targets cache each package's results in the
same directory, so a later run analyzes only the packages your edits affect.
Delete `.cache/golangci-lint/` to start from scratch.

`make lint` reports only issues on lines changed since `origin/main`, so it
analyzes only the packages that contain those lines. A change to the linter
configuration, `go.mod` or `mise.toml` analyzes every package, and so does each
push to `main`. Run `make lint LINT_PACKAGES=./...` to do the same locally.

Pull requests select checks based on the changed files. See the filters and job conditions in [test.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/test.yml) for the selection rules. Pushes to `main` run every check except the API and schema history comparison, which needs a base commit.

Documentation pages, web source, and npm dependency updates do not start the PostgreSQL, Windows, lint, or API jobs. Pages that the binary embeds still run the Go tests job. The release builds in [release-validation.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/release-validation.yml) run on pull requests that change release definitions or dependencies. They also run on `main` after any web change.

The PostgreSQL and federation Docker tests run in the merge queue and on `main`. A pull request runs them only when it changes `internal/db/pgstore`, the federation Docker files, or `test.yml`. On other pull requests the Go tests job runs the same PostgreSQL packages without a database, so only the tests that need one are skipped. Run the PostgreSQL tests locally before you queue a change to shared storage behavior, because a failure there removes the pull request from the queue.

The Windows tests run on `main`. A pull request runs them only when it changes a file with `windows` in its name or `test.yml`. Lint and `go vet` for Windows still run on every Go pull request, but a test that fails only on Windows is found after merge.

The merge queue runs a smaller set, because each pull request has already passed its own checks. It keeps the Linux tests, PostgreSQL tests, lint, and the API and schema checks, to catch pull requests that pass alone but break together. The Windows lint pass, federation stress, first paint, and released-command checks run on pull requests and on `main` only. `CI gate` fails a merge group if any job listed in the `queue-results` output of `test.yml` did not succeed, so add a job there when the queue should run it.

### PostgreSQL tests

Put tests that need a PostgreSQL database in a package of their own, so the PostgreSQL CI job does not repeat every other test. Daemon tests go in `internal/daemon/storetest` and federation tests in `internal/federation/storetest`. The fixtures they share with the general tests are in `internal/daemon/daemontest` and `internal/federation/federationtest`. Keep the SQLite and PostgreSQL cases of one test together there.

Tests that start a server use `internal/testenv`. Each test package sets `testenv.NewServer` in an `init` function. Pass `testenv.Routes` only the route areas that the tests call, because Go reruns a test package when any package it imports changes. Use `daemon.NewServer` for tests of the whole server.

`POSTGRES_PACKAGES` in [test.yml](https://github.com/kenn-io/kata/blob/main/.github/workflows/test.yml) lists the packages that the PostgreSQL job runs and the Go job leaves out. `POSTGRES_TESTS` does the same for single tests that remain in other packages, and tests with `Postgres` in their name in `internal/cli/daemoncmd` and `internal/cli/transfercmd` are included too. Any other test that asks `internal/testenv/pgenv` for PostgreSQL fails in the Go job, because it would run in no job. The Windows job has no database. It runs the SQLite cases in every package.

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
hooks for each stage. The commit hooks are fast. `icon-assets` runs only when
icon-related paths are staged. The push hooks run the API, lint, and
nil-safety checks that CI also runs.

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

After every HTTP API edit, run `make api-generate`, then `make api-breaking` to compare the result with `origin/main`.

Keep the current `APISchemaVersion` for additive changes, such as an optional response field, a new endpoint, or an optional request input. Bump it only when:

- The change breaks existing clients. This includes handler behavior that the OpenAPI document doesn't show, which `make api-breaking` can't detect.
- A client must refuse an older daemon. For example, an older daemon could ignore a new filter and return unfiltered rows.

To bump the version:

1. Raise `APISchemaVersion` and run `make api-generate`.
2. Run `go test ./internal/daemon -run '^TestAPISchemaVersionMatchesRecordedContract$'`.
3. Add the suggested marker with a one-line summary. Keep all base markers and their summaries; you may correct a summary in its existing file.
4. Run `make api-breaking`.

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
the test events to `gotestsum/`. The target sets `HEGEL_TEST_CASES=5`; a direct
test run defaults to 100 generated cases. It also sets
`HEGEL_PHASES=explicit,reuse,generate` to skip shrinking, which would rerun the
workload thousands of times. `HEGEL_DERANDOMIZE=false` makes CI try new workloads
on every run, and `HEGEL_DATABASE` saves a failure there, so the rerun repeats it.

A failure prints a `hegel.WithReplay("...")` option. To reproduce it, add that
option to the `hegel.Test` call in `TestFederationStressRandomizedWorkload`,
then run only that workload:

```sh
go test -tags federation_stress ./e2e \
  -run TestFederationStressRandomizedWorkload \
  -count=1 \
  -timeout 2m
```

Remove the option when the failure is fixed. Hegel fails a replay that no longer
fails.

### Property tests

Write property tests with [Hegel](https://hegel.dev) (`hegel.dev/go/hegel`).
Native `Fuzz*` targets stay for coverage-guided byte input.

- Hegel has no engine for Intel Macs. Put properties in a file with Hegel's build
  constraint, such as `internal/cron/passover_property_test.go`, and keep
  deterministic tests in files without it.
- Draw collections with `hegel.Lists`, so a failure can shrink to fewer elements.
- A property runs 100 cases unless it sets `hegel.WithTestCases`. That option
  overrides `HEGEL_TEST_CASES`, and `go test -short` overrides both with 10 cases.
- A failure shrinks, then prints a `hegel.WithReplay` option. Outside CI, Hegel
  also saves it in `.hegel/`, which Git ignores, and tries it first on the next
  run. In CI it saves nothing by default and uses a fixed seed, so a rerun repeats
  the same cases.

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
  `go test ./internal/cli/commands -run 'TestHelp'` parses every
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

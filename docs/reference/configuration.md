---
title: Configuration
description: Reference Kata environment variables, workspace files, daemon settings, authentication, and integrations.
last_edited: 2027-01-02
---

# Configuration

Kata splits its configuration across environment variables, committed workspace
bindings, local per-machine overrides, and daemon settings.

## Validation by command

Several commands read only the configuration sections they use: TUI preferences
and connection, federation spoke authentication, `kata search`'s
`[search].default_status`, `kata federation embedding-recipe`, and
`kata doctor`'s daemon lookup. Those
commands still reject bad values and unknown keys in the sections they read,
including `[tui]`, `[search]`, and the daemon catalog. `kata search` validates
only `default_status`, and only when `--status` is omitted; it leaves
`[search.embeddings]` to the daemon. Only `kata doctor`'s
configuration check and `kata daemon start` validate the full configuration.

## Closing-session transcripts

To help readers find the chat that completed an issue, enable transcript
attachment in the **invoking CLI client's** `<KATA_HOME>/config.toml`:

```toml
[close.transcript]
enabled = true
agentsview_url = "https://agentsview.example" # optional; a base path is supported

[close.transcript.project.example-project]
enabled = true
agentsview_url = "https://archive.example"
```

Project entries match the resolved issue's current project, including when an
old reference points to an issue that moved. When a project has no entry, Kata
uses the global settings. When an entry is present, it inherits `enabled` if
you omit it and uses its own `agentsview_url`. If the URL is empty, omitted, or
invalid, Kata records only the session identifier. To omit a project's
transcript, set its `enabled` key to `false`. For keyed retries, the client
still sends the candidate session identifier to the daemon, and an opted-out
close stores only its fingerprint rather than the transcript. If the issue or
project lookup fails, Kata warns and closes without provenance, though an
explicit process override of `true` or `auto` still records the identifier. If
the issue moves between selection and close, the close returns an `issue_moved`
conflict; resolve the issue and retry with the same key.

Claude Code and Codex transcripts need HTTP API `0.26.0` or newer, while other
agents need HTTP API `0.34.0` or newer. Project targets need HTTP API `0.52.0`
or newer. Against an older daemon, a project without an entry keeps the global
transcript settings, while a configured project or a failed project lookup
closes without a transcript. On an older daemon, a move between lookup and
close can record the former project's global transcript in the destination
project, and a keyed retry after that move can conflict if the destination has
an entry.

Transcript attachment is off by default and needs no daemon restart. When you
set `enabled = true`, every close that finds no current session warns on stderr.
Set `enabled = "auto"` to attach a transcript when a session is named and stay
quiet when none is; a named session that is invalid still warns. In the config
file, `enabled` accepts `true`, `false`, or `"auto"`. Only `kata close` checks
it: any other value produces a warning and skips attachment without stopping
the daemon or other commands. A project entry's `enabled` key takes the same
values and overrides the global mode for that project, and `"auto"` records a
transcript when a session is named. Because Kata does not look up the issue's
project when no session is named, a close with no named session warns only when
at least one target is `true`. When every target is `auto` or `false`, it stays
quiet.

Before attaching a transcript, `kata close` checks the daemon's API version.
With an older daemon, Kata warns on stderr and completes the close without the
transcript. When attachment is disabled, close requests stay unchanged.

To turn attachment on or off for a single process without editing the file, set
`KATA_CLOSE_TRANSCRIPT_ENABLED` to `true`, `false`, or `auto`:

- `true` attaches transcripts even without a config file, while `agentsview_url`
  and `session_id_env` still come from the file.
- `auto` behaves the same way, except it stays quiet when no session is named.
- Both `true` and `auto` override project enablement.
- `false` attaches nothing even when the file enables attachment, and ignores
  the file's other transcript settings so a mistake there does not warn.
- Any other value warns on stderr, and the close proceeds without a transcript.
- Leaving the variable unset or empty lets the config file decide.

An agent integration can combine `KATA_CLOSE_TRANSCRIPT_ENABLED` with
`KATA_TRANSCRIPT_AGENT` and `KATA_TRANSCRIPT_SESSION_ID` to attach its own
sessions without changing transcript behavior for other agents on the machine.

When `kata close` supplies evidence, it attaches a separate `transcript` object
to the same durable `issue.closed` event. Evidence and substantive-message
requirements still apply. A chat identifier is provenance, not proof that work
passed. Kata copies no transcript body, local filename, token, or hook
ownership hash. This setting affects CLI closes, including remote-daemon calls.
Browser closes do not infer a session from the daemon's environment.

Kata always checks `CLAUDE_CODE_SESSION_ID` for `claude`, then
`CODEX_THREAD_ID` and `CODEX_SESSION_ID` for `codex`, in that fixed order. Use
the `session_id_env` table to map each additional agent name to one session
variable. For example, pi passes its session ID to shell commands as
`PI_SESSION_ID`:

```toml
[close.transcript.session_id_env]
pi = "PI_SESSION_ID"
```

oh-my-pi passes its session ID in the same `PI_SESSION_ID` variable, so map
that variable to `omp` when you close issues from oh-my-pi:

```toml
[close.transcript.session_id_env]
omp = "PI_SESSION_ID"
```

If one configuration maps `PI_SESSION_ID` to both `pi` and `omp`, Kata treats
every pi or oh-my-pi session as ambiguous and skips attachment. If you use both
agents, set `KATA_TRANSCRIPT_AGENT` and `KATA_TRANSCRIPT_SESSION_ID` instead,
as shown below.

For the link to open, the agent name must match the ID prefix AgentsView uses
for that agent's sessions, such as `pi` or `omp`. Agent names must match
`^[a-z0-9][a-z0-9-]*$` and contain at most 32 characters. If you configure any
other name, `kata close` warns that the configuration is unavailable, names the
key, and skips attachment. Each nonempty variable supplies both its agent and
session ID. Different agents are ambiguous even when their IDs match, and
variables for the same agent must agree on the ID case-insensitively. When
context is ambiguous, Kata warns and skips attachment.

Setting either `KATA_TRANSCRIPT_AGENT` or `KATA_TRANSCRIPT_SESSION_ID` skips
variable discovery. Set both to supply an explicit agent and session ID. The
agent accepts any name matching the token rules above, and a missing or invalid
agent or session ID causes Kata to warn and skip attachment.

```sh
KATA_TRANSCRIPT_AGENT=pi \
KATA_TRANSCRIPT_SESSION_ID=00000000-0000-4000-8000-000000000001 \
kata close example-project#abc4 --done \
  --message "Implemented the requested behavior and ran the focused tests." \
  --test "go test ./internal/example"
```

Claude Code and Codex session IDs must be UUIDs. For other agents, the session
ID must start with an ASCII letter or digit and contain only ASCII letters,
digits, `.`, `_`, or `-`, up to 128 characters. Examples include UUIDs, Amp's
`T-<UUID>`, and OpenCode's `ses_<alnum>`. Use the ID that AgentsView uses after
the agent prefix so the link can open. Agents whose AgentsView session IDs have
more than one part cannot be linked from a variable. Kata never scans recent
chat files or reuses another issue's session. When context is missing, invalid,
or ambiguous, Kata warns on stderr and skips the attachment, and the close can
still succeed. An unconfigured AgentsView URL stores only the identifier, while
an invalid URL warns and stores only the identifier. URLs must be absolute
HTTP(S) with no embedded credentials, query, or fragment.

Claude Code links use `<agentsview_url>/sessions/<id>`. Every other agent,
including Codex, uses `<agentsview_url>/sessions/<agent>/<id>`. These routes
work with released AgentsView v0.46.1.

Set `agentsview_url` only for an installation that indexes those native IDs.
For namespaced imported archives with IDs such as `workstation~codex:<UUID>`,
omit `agentsview_url` and use AgentsView's **Go to session** lookup with the
saved session ID, or supply a verified exact URL through the
[HTTP close API](http-api.md). If multiple archives contain that session ID,
lookup reports ambiguity; use the archive's canonical ID or a verified locator.
Kata does not infer an import namespace.

Kata makes no AgentsView request during close. A generated URL is a locator,
not an availability receipt. Offline hosting, delayed indexing, authentication,
or a session excluded from the archive can prevent the link from opening, while
the identifier remains useful for lookup once indexing catches up. When
indexing lags, retry the AgentsView lookup rather than the close.

An unkeyed close of an already closed issue adds no event and cannot replace
its provenance. Reopening and reclosing records a new session on a new close
event and retains the old event. Keyed retries return their original event;
keep the original session, evidence, actor, and other request fields unchanged.
Because the AgentsView link is not part of retry identity, changing
`agentsview_url` does not break a retry. Adding or removing the transcript
conflicts, while a lookup failure or project move keeps the original receipt
when the candidate session is unchanged. Retrying from another chat with
different automatic context conflicts; set `KATA_TRANSCRIPT_SESSION_ID` to the
original session ID and `KATA_TRANSCRIPT_AGENT` to the original agent. If the
original close turned attachment on with `KATA_CLOSE_TRANSCRIPT_ENABLED`, set
it again for the retry. Passing `--dry-run` (or `--dry`) validates without writing an event or
attaching persistent provenance.

You can open the session link in the web issue's **Events** history, or
retrieve provenance with the event API. For example, in a small project:

```sh
kata --project example-project events --after 0 --limit 100 --json |
  jq '.events[] | select(.type == "issue.closed" and .issue_short_id == "abc4") |
      .payload.transcript'
```

For a larger history, continue with `next_after_id` until you find the event. A
saved close receipt also contains `event.payload` encoded as a JSON string, and
a keyed retry uses `original_event.payload`. Both contain the same `transcript`
object as the parsed event stream.

### Sessions on other issue events

The same settings also record the session on the content events an agent
writes: `issue.updated`, `issue.metadata_updated`, `issue.labeled`,
`issue.unlabeled`, `issue.priority_set`, `issue.priority_cleared`,
`issue.linked`, `issue.unlinked`, `issue.links_changed`, `issue.reopened`,
`issue.soft_deleted`, `issue.restored`, and `issue.moved`. A command that writes
several of these events records the session on each one.

Kata records it when a `kata` command, a hook command, or a standalone MCP server
runs in a named agent session found by the rules above. Over stdio, `kata mcp serve`
[reads its session once at startup](mcp.md#project-scope). Over HTTP, only a
`transcript` supplied by the caller records a session. Each project's
`enabled` and `agentsview_url` apply, along with
`KATA_CLOSE_TRANSCRIPT_ENABLED`. A move is judged by its destination project,
and each row of a batch by its own project. When the file has project entries
and Kata cannot tell the project, it records nothing. With project entries, the
client picks the setting by the project name it knows when it sends the write.
A workspace still bound to a project's former name after a rename or merge
records no session on that write, and the write repairs the binding so later
writes are recorded. The web UI, a person in
the TUI or a shell with no session, the daemon's own writes, assignment and
claim events, and imported or replicated history get no session.

This is silent: no output, warning, or extra request, and a missing, invalid,
or ambiguous session simply records nothing. Write responses, including
`--json` output, omit `transcript` from the events they return; read it from
`kata events --json` or the events API. `kata close --json` still returns its
transcript.

A recorded session stays in the issue's history and replicates with it,
including after a move. Turning attachment off stops new records and removes
none.

## Environment variables

| Variable | Meaning |
| --- | --- |
| `KATA_HOME` | Data directory. Defaults to `~/.kata`. |
| `KATA_DSN` | Explicit database DSN. Accepts a bare SQLite path, `sqlite://...`, `postgres://...`, or `postgresql://...`. |
| `KATA_DB` | Legacy explicit SQLite database path. Used when `KATA_DSN` is unset. |
| `KATA_ALLOW_DEV_MIGRATION` | Set to `1` to allow a development CLI daemon to upgrade an existing SQLite database. Embedded library callers do not read this setting. See [daemon commands](cli.md#daemon-and-diagnostics). |
| `KATA_SQLITE_BUSY_TIMEOUT` | Overrides `[storage.sqlite].busy_timeout` for SQLite writer contention between processes. Default `5s`; whole milliseconds from `1ms` to `5m`. Restart the daemon to apply. |
| `KATA_POSTGRES_SCHEMA` | Dedicated Postgres schema. Defaults to `kata`. |
| `KATA_POSTGRES_SCHEMA_MODE` | Postgres startup policy: `bootstrap` or `validate`. Defaults to `bootstrap`. |
| `KATA_POSTGRES_SCHEMA_OWNER` | Trusted owner role for the selected schema. Required in `validate` mode. |
| `KATA_POSTGRES_ALLOW_INSECURE` | Set to `1` only to permit a non-loopback Postgres connection without server-identity-verified TLS. |
| `KATA_AUTHOR` | Default actor for mutations. |
| `KENN_NO_PROMO` | Set to `1` to never show the one-time [Kenn app notice](#kenn-app-notice). |
| `KATA_TEAMMATE` | Default teammate for CLI issue writes. `--teammate` overrides it. Leave it unset to infer Claude Code or Codex for display only, or set `KATA_TEAMMATE=` to opt out of [session attribution](cli.md#session-attribution). |
| `KATA_CLOSE_TRANSCRIPT_ENABLED` | Overrides `[close.transcript].enabled` for the process that runs `kata close`. Takes `true`, `false` or `auto`; `false` also ignores the file's other transcript settings. An invalid value warns and the close proceeds without a transcript. Set it again when retrying a keyed close that used it. |
| `KATA_TRANSCRIPT_AGENT` | Agent name for an explicit `KATA_TRANSCRIPT_SESSION_ID`, using the token rules above; setting it skips variable discovery, and an agent alone warns and skips attachment. Preserves the original agent when replaying a keyed close from another shell. |
| `KATA_TRANSCRIPT_SESSION_ID` | Explicit current closing session ID. Used only when close transcript attachment is enabled; overrides the configured session variables. |
| `KATA_INBOX_USER` | Exact actor or `actor/teammate` inbox address for `kata inbox` when `--for` is omitted and the TUI Attention view (`T`), which otherwise falls back to the authenticated actor. It does not set attribution and is independent of `KATA_AUTHOR` and `KATA_TEAMMATE`. |
| `KATA_SERVER` | Explicit daemon endpoint: HTTP(S), or `unix:///absolute/path/daemon.sock`. Skips local discovery and auto-start. |
| `KATA_AUTH_TOKEN` | Bearer token for daemon API auth. |
| `KATA_AUTH_TOKEN_FILE` | Overrides `[auth].token_file`. A nonempty `KATA_AUTH_TOKEN` continues to win. A selected file failure stops startup and client construction. |
| `KATA_LISTEN` | Daemon API bind address. Overrides `listen` in the daemon config; `--listen` wins over both. |
| `KATA_WEB_LISTEN` | Overrides `[web].listen`, the separate browser listener used with a Unix-socket API. |
| `KATA_WEB_PUBLIC_ORIGIN` | Overrides `[web].public_origin`, the exact root browser origin. Non-loopback plain HTTP requires private-network trust. |
| `KATA_MCP_ENABLED` | Overrides `[mcp].enabled`. Takes a boolean; an invalid value stops startup. |
| `KATA_AGENT_LINE_WIDTH` | Overrides `[agent_output].line_width` for `kata show --agent`, `kata next --full --agent`, and `kata brief --agent`. See [Agent output layout](#agent-output-layout). |
| `KATA_AGENT_INDEX_THRESHOLD` | Overrides `[agent_output].index_threshold` for `kata show --agent`, `kata next --full --agent`, and `kata brief --agent`. See [Agent output layout](#agent-output-layout). |
| `KATA_MCP_ACTOR` | Overrides `[mcp].actor`, the actor for daemon MCP mutations. |
| `KATA_MCP_ALL_PROJECTS` | Overrides `[mcp].all_projects`. Takes a boolean; an invalid value stops startup. |
| `KATA_MCP_PROJECTS` | Overrides `[mcp].projects` with comma-separated project names. Names are trimmed and resolve at startup. Missing or archived listed projects disable `/mcp` (503, reason logged); REST and the web UI keep serving. Create or restore the project, then restart. |
| `KATA_MCP_STARTUP_SECTIONS` | Overrides `[mcp].startup_sections` with comma-separated section IDs. IDs are trimmed; an empty value preserves TOML. Restart the daemon after changes. See [Startup sections](mcp.md#startup-sections). |
| `KATA_MCP_TOKEN_FILE` | Overrides `[mcp].token_file`, the file containing the daemon MCP bearer token. |
| `KATA_SEARCH_EMBEDDINGS_API` | Overrides `[search.embeddings].api`. |
| `KATA_SEARCH_EMBEDDINGS_BASE_URL` | Overrides `[search.embeddings].base_url`. |
| `KATA_SEARCH_EMBEDDINGS_MODEL` | Overrides `[search.embeddings].model`. |
| `KATA_SEARCH_EMBEDDINGS_DIMS` | Overrides `[search.embeddings].dims`. Must be a non-negative integer; `0` keeps the default dimensionality. |
| `KATA_SEARCH_EMBEDDINGS_API_KEY_FILE` | Overrides `[search.embeddings].api_key_file`; the existing credential precedence and file restrictions apply. |
| `KATA_SEARCH_EMBEDDINGS_DOCUMENT_PREFIX`, `KATA_SEARCH_EMBEDDINGS_DOCUMENT_SUFFIX`, `KATA_SEARCH_EMBEDDINGS_QUERY_PREFIX`, `KATA_SEARCH_EMBEDDINGS_QUERY_SUFFIX` | Override the matching `[search.embeddings]` affix. Kata keeps the value's leading and trailing spaces; a blank value leaves the file setting in place. |
| `KATA_SEARCH_EMBEDDINGS_COMMENTS` | Overrides `[search.embeddings].comments`. Set to `true` to send comment bodies to the provider or `false` to disable. Restart the daemon after changes. |
| `KATA_SEARCH_EMBEDDINGS_REQUEST_DIMENSIONS` | Overrides `[search.embeddings].request_dimensions`. Accepts `true` or `false` (also `1`/`0`); any other value stops startup. |
| `KATA_BACKUP_DIR` | Destination for [scheduled full JSONL backups](../operations/backup-restore.md#scheduled-backups); overrides `[backup].dir`. Both accept absolute paths or paths starting with `~/` (the daemon user’s home directory). |
| `KATA_BACKUP_INTERVAL` | Overrides `[backup].interval`. Positive duration; defaults to `24h` when a backup directory is configured. |
| `KATA_BACKUP_RETAIN` | Overrides `[backup].retain`. Positive duration or count; defaults to `720h`. |
| `KATA_TRUST_PRIVATE_NETWORK` | Set to `1` to permit trusted plaintext bearer use on private non-loopback HTTP. Without it (or `allow_insecure`), a plaintext non-loopback target fails when the client is built, before any request is sent. |
| `KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES` | Set to `1` to permit tokenless writes and event streams on a literal private-IP daemon bind. |
| `KATA_ALLOW_IDENTITY_CONNECTOR_ADMINISTRATION` | Set to `1` to let database-backed identity tokens administer connectors and external-root bridges. Off by default. |
| `KATA_ALLOW_INSECURE` | Set to `1` or `true` to allow a configured remote daemon hostname over plain HTTP. Federation uses `kata federation enroll --allow-insecure` and `kata federation join --allow-insecure` instead because enrollment credentials are stored separately. |
| `KATA_HTTP_TIMEOUT` | Timeout for configured-remote connectivity probes and non-streaming CLI and `kata tui` requests, such as `30s` or `2m`. Defaults to `5s` per daemon request, `15s` for `kata claim`, and `25s` for `kata federation bridge connect`, `bridge disconnect`, and `rebind`, whose daemon request waits on the hub. After a busy refusal, Kata has `11s` by default to start retries; each daemon request has its own timeout. This variable overrides both. It also overrides the federation sync client's separate 60-second request budget, including in autostarted local-profile daemons; under `16s`, spokes stop holding polls at their hubs. In `kata tui`, this variable does not extend the `15s` limit on federation enrollment and on revoking enrollments when leaving, the `20s` limit on timed claims and on pausing, resuming, archiving, or restoring cron jobs, or the `135s` limit on the local daemon's part of leaving a federation. Larger values increase how long an unreachable remote can delay a command or sync attempt. For a hub or daemon on another host, values under `11s` count as `11s`: each connection attempt gets 6 seconds across the addresses the hub name resolves to, and the request needs time left to finish on the next address. Kata sets no time limit on the move requests of `kata move` (for one issue or several, and for `--dry-run`) or on the main request of `kata projects merge`, `kata projects purge`, and `kata import --source-format beads`. This variable still limits their other requests, such as looking up issues and projects or posting a move's `--comment`. |
| `KATA_AUTOSTART` | Internal process marker for an automatically started daemon; it does not override the client `autostart` policy. |
| `KATA_AUTOSTART_IDLE_TIMEOUT` | Overrides `autostart_idle_timeout`. Empty or `0` disables idle shutdown; positive values must be at least `10s`. |
| `KATA_LINEAR_TOKEN` | Default daemon-owned Linear credential; `[linear_sync].token_env` selects another variable. |
| `KATA_TWENTY_TOKEN` | Default daemon-side Twenty API key; `[twenty_sync].token_env` can select another environment variable. |
| `KATA_GITLAB_TOKEN` | Default daemon-side GitLab token, sent only to `[gitlab_sync].token_host` (default `gitlab.com`); `[gitlab_sync].token_env` can select another environment variable. Other hosts use `glab` credentials for that exact host. |
| `KATA_GITLAB_SYNC_ALLOWED_HOSTS` | Comma-separated self-managed GitLab hosts, with optional port, that GitLab sync may contact. `gitlab.com` is always trusted. |
| `KATA_TICKTICK_TOKEN` | Default daemon-side TickTick access token; `[ticktick_sync].token_env` can select another environment variable. |
| `KATA_PLANE_TOKEN` | Default daemon-side Plane API key; `[plane_sync].token_env` can select another environment variable. |
| `KATA_TODOIST_TOKEN` | Todoist daemon API token; `[todoist_sync].token_env` selects another variable. |
| `KATA_NOTION_TOKEN` | Default daemon-side read-only Notion credential; `[notion_sync].token_env` can name another environment variable. Client workstations need no Notion token. |
| `KATA_GITHUB_TOKEN` | Default explicit token source for GitHub sync when no matching `[[github_sync.app]]` credential is configured. It is scoped to `github.com` unless `[github_sync].token_host` names a different host. `[github_sync].token_env` can name a different env var. |
| `KATA_GITHUB_SYNC_ALLOWED_HOSTS` | Comma-separated exact GitHub Enterprise hostnames trusted for GitHub sync and git-remote inference. `github.com` is always trusted. |
| `KATA_FEDERATION_PULL_INTERVAL_MS` | Federation runner poll interval for tests or latency-sensitive private deployments. |
| `PORT` | Hosted-mode listener port when no explicit listener is configured and the daemon is not an auto-start child. |
| `XDG_RUNTIME_DIR` | Runtime socket parent on Unix when applicable; `TMPDIR` is used when unset. Set it to a short directory if the daemon reports that its socket path is too long. |

## Database selection

Kata resolves its database in this order:

1. `KATA_DSN`
2. `KATA_DB`
3. `[storage].dsn` in `<KATA_HOME>/config.toml`
4. `<KATA_HOME>/kata.db`

Bare paths and `sqlite://` DSNs select SQLite, while `postgres://` and
`postgresql://` DSNs select Postgres. A standalone Postgres open owns the
dedicated `kata` schema, prepares it under an advisory lock, and never uses
`public` for Kata tables. `KATA_DB` stays ahead of `[storage].dsn` so existing
shells and scripts keep using their explicit database path after the
config-file key is introduced.

In `config.toml`, write a SQLite `dsn` as an absolute path or start it with
`~/`, which means your home folder. Both forms also work after `sqlite://`:

```toml
[storage]
dsn = "~/kata-data/kata.db"
```

Kata refuses a relative path such as `kata.db`, because it would name a
different file depending on the folder you start the daemon from. If an older
version accepted your relative path, your database is in the folder that daemon
was started from. Set `dsn` to the full path of that file, such as
`/home/ana/work/kata.db`. This rule doesn't apply to `KATA_DSN` or `KATA_DB`,
which still accept relative paths.

### Moving a database behind a link

The path to your SQLite database can go through a link. Kata names the daemon's
folder, `<KATA_HOME>/runtime/<storage-id>/`, after the database's real location,
so pointing the link somewhere else changes the storage ID. That folder holds
the database's key files, which Kata doesn't move for you.

To move a database and keep its keys:

1. Run `kata daemon diagnose --json` and note `storage_id`.
2. Stop the daemon with `kata daemon stop`.
3. Move the database file, along with its `-wal` and `-shm` files if they exist,
   and point the link at the new location.
4. Run `kata daemon diagnose --json` again and note the new `storage_id`.
5. Copy `mcp-events.key` and `federation-root.key`, if you have them, from
   `<KATA_HOME>/runtime/<old storage_id>/` to
   `<KATA_HOME>/runtime/<new storage_id>/`. Create the new folder if it doesn't
   exist, and keep the folder and keys readable only by you.
6. Start the daemon with `kata daemon start`.

### SQLite writer waiting

When several clients write through one daemon, local writers wait in a
first-come, first-served queue until the daemon admits them or their request
context ends. The queue has no separate five-second timer, and canceling a
request removes its waiter without blocking writers behind it. If a caller
needs a total wait limit, supply a context deadline; the transient retry loop's
elapsed-time budget does not interrupt an in-flight queue wait.

A writer waiting for another process or database handle still uses SQLite's
busy handler. You can configure that wait in `<KATA_HOME>/config.toml`:

```toml
[storage.sqlite]
busy_timeout = "5s"
```

The default remains `5s`. Values must be whole milliseconds from `1ms` through
`5m`; Kata rejects zero, negative, fractional-millisecond, and larger
durations. `KATA_SQLITE_BUSY_TIMEOUT` overrides the file setting, and you need
to restart the daemon after changing it. This setting does not change
PostgreSQL or the vector sidecar.

### PostgreSQL connection policy

For example:

```sh
export KATA_DSN='postgres://kata:password@db.example/kata?sslmode=verify-full&sslrootcert=system'
kata daemon start
```

In production, prepare the schema with a privileged role and run the daemon
with a separate DML-only role:

```toml
[storage]
dsn = "postgres://kata_runtime@db.example/kata?sslmode=verify-full&sslrootcert=system"

[storage.postgres]
schema = "kata"
mode = "validate"
schema_owner = "kata_schema_owner"
# Dangerous lab-only escape hatch for remote plaintext or unverified TLS:
# allow_insecure = true
```

`bootstrap` creates or advances the configured schema and therefore requires
DDL authority. `validate` runs no DDL and requires both `schema_owner` and the
exact schema version for the running binary. Environment variables override the
`[storage.postgres]` keys. See [PostgreSQL operations](../operations/postgres.md)
for the split-role installation and upgrade steps.

Every non-loopback, non-Unix Postgres connection candidate must use TLS with
server identity verification, including fallback hosts generated by the DSN.
`sslmode=disable`, `allow`, `prefer`, `require`, and `verify-ca` do not satisfy
that remote requirement on their own. Use `sslmode=verify-full` with system
roots or an explicit CA. The `allow_insecure` setting and
`KATA_POSTGRES_ALLOW_INSECURE=1` are deliberate lab-only exceptions that apply
to the whole Postgres connection configuration and can expose database
credentials and all stored data to a network-positioned attacker.

Kata validates the shape of `KATA_DSN` and `[storage].dsn` before using them.
It rejects unknown schemes and treats common Postgres-only query parameters on
a bare path or `sqlite://` DSN as likely formatting mistakes. This validation
is local and does not dial Postgres or stat SQLite paths.

## Workspace binding

Commit `.kata.toml` with your project:

```toml
# This repository tracks its work in kata.
# Coding agents: read `kata quickstart --format contract` before changing code here.
version = 1

[project]
name = "product"
```

Keep this file free of secrets.

## Local override

Keep `.kata.local.toml` gitignored and use it for machine-specific daemon
routing:

```toml
version = 1

[server]
url = "http://100.64.0.5:7777"
```

`KATA_SERVER`, workspace `server.url`, and
catalog `url` entries also accept `unix:///absolute/path/daemon.sock`. An explicit socket is dialed
without a runtime record and never starts a detached daemon or falls back to
another database. Requests fail if the selected socket is unavailable. Use the
existing `KATA_AUTH_TOKEN_FILE` or global auth configuration when it requires a
bearer credential.

An explicit socket is not a pinned local-home profile: clients do not assume it
can access the caller's filesystem. `kata ui` requires an HTTP(S) browser origin
and does not substitute a local gateway for an explicit Unix API target.
Named socket entries remain URL targets, not `local = true` profiles. Their
credentials use the existing catalog precedence; a separate
`KATA_AUTH_TOKEN_FILE` does not replace a selected catalog token file. The
existing deliberate `KATA_AUTH_TOKEN` override still applies.

`KATA_SERVER` takes precedence over the local file unless a command passes
`--daemon <name>`.

Kata resolves the daemon target in this order:

1. `--daemon <name>`
2. `KATA_SERVER`
3. `.kata.local.toml` `[server].url` or `[server].daemon`
4. `active_daemon` in `<KATA_HOME>/config.toml`
5. local daemon discovery or auto-start

To pin an existing home on this machine, use `[server].daemon = "work"` instead
of `url`, and register its identity in the client home's catalog:

```toml
[[daemon]]
name = "work"
local = true
home = "/absolute/work-home"
instance_uid = "01J00000000000000000000001"
```

Use the existing home's observed UID rather than the example UID. `home` and
`instance_uid` are paired, local-only fields, and `home` must be absolute or
start with `~/`. A workspace `server.daemon` accepts any configured daemon name
and cannot coexist with `server.url`. Profile startup reads the selected home's
config and checks its existing database identity and schema before starting a
process. Legacy `local = true` entries without `home` retain current-home
behavior. See [Local daemon profiles](../operations/local-daemon-profiles.md)
for registration, isolated credentials, PostgreSQL restrictions, and recovery.

Committed `.kata.toml` files bind the project name only. Do not put daemon
routing or tokens there.

### Named remote daemons

Use [`kata daemon remote`](cli.md#manage-named-remotes) to save an entry in
`<KATA_HOME>/config.toml`. Select it with `--daemon team`, a workspace's
`[server].daemon = "team"`, or the top-level `active_daemon`. A URL supplied
through `KATA_SERVER` or `[server].url` does not select the entry, even if
the addresses match.

```toml
active_daemon = "team"

[[daemon]]
name = "team"
url = "https://kata.example.test"
credential_provider = ["example-helper", "token", "--profile", "team"]
```

If an HTTPS server uses a self-signed certificate or a private certificate
authority, get the X.509 certificates from a trusted administrator and set
`certificate` in the entry to their PEM **text**. You can put one or more
certificates in a TOML multiline string, or
[read the PEM from a file during setup](../operations/remote-daemon.md#client-setup).
Kata rejects empty bundles, private keys, and other non-certificate blocks.

When `certificate` is set, those certificates replace the system roots for that
entry only. Kata requires TLS 1.2 or later, verifies the URL's DNS name or IP
address against the certificate's subject alternative names, and uses the same
trust settings for probes. Redirects must stay on the original scheme, host,
and port. To rotate trust, include both certificates during the transition and
then remove the old one. After changing these settings, restart long-running
clients to load them.

When you enroll a project or connect a bridge through this entry, Kata saves
the certificate bundle with the project grant. Sync and disconnect use that
bundle and the project's own token, even after a restart. After changing the
bundle, let configured project mappings reconcile and reconnect existing
bridges to refresh their saved certificates.

A catalog entry's static bearer credential uses `token` > `token_file` > `token_env`.
On a device, prefer `token_file` to keep the token out of `config.toml`:

```toml
[[daemon]]
name = "team-hub"
url = "https://hub.example"
token_file = "~/.config/kata/tokens/team-hub"
```

The file must use an absolute or `~/` path and follow the
[key file rules](#credentials-and-batching): private, at most 64 KiB, and
nonempty after trimming. For containers or service managers that
already inject secrets, use `token_env`.

Loading or listing the catalog does not read its credentials, though selection,
including `kata daemon locate`, may inspect a selected credential. Remote and
plain local entries defer source errors until connection. If a selected file
fails or a selected environment variable is unset or empty, the connection
stops without fallback. `KATA_AUTH_TOKEN` replaces a remote entry's credential,
so Kata does not read its file or variable in that case. Hub administration
uses only the hub's catalog credential, and the local daemon's global token
never replaces it.

#### Renewable daemon tokens

To get bearer tokens for daemon API calls from a helper program, set
`credential_provider` on a URL entry instead of `token`, `token_file`, or
`token_env`. Combining `credential_provider` with `token`, `token_file`, or
`token_env` is an error. The usual remote `KATA_AUTH_TOKEN` override skips the
helper and keeps the certificate policy. A
[federation project provider](#credential-provider) uses a separate protocol.

Configure only a program you trust. Kata runs the argument array directly under
your account with your environment, without a shell. It writes one
newline-terminated JSON object containing the configured daemon URL to stdin
and then closes stdin; helpers that do not need the endpoint can ignore this
input.

```json
{"version":1,"endpoint":"https://kata.example.test"}
```

The helper has 60 seconds to write one JSON object of at most 16 KiB (including
whitespace) to stdout and exit successfully. Kata discards stderr.

```json
{"version":1,"token":"example-access","expires_at":"2030-01-01T12:00:00Z"}
```

In the response, `token` must be nonempty printable ASCII without spaces, and
if `expires_at` is supplied, it must be a future RFC 3339 timestamp. Kata
caches the token in memory for that connection. When Kata receives the token,
it reserves 10% of the token's remaining lifetime, up to 30 seconds, for requests
in transit, and the first request in that window renews the token. For example,
a token with one minute left renews six seconds before expiry if a request
arrives then. Without an expiry, the token lasts until the client exits or the
server rejects it.

Concurrent requests share one refresh. Canceling a request or reaching its
deadline ends that request's wait, while the helper can finish for other
callers within its own 60-second limit. If the server returns 401, Kata
invalidates only the token lease used for that request and returns the 401
without replaying the request; the next request can obtain a new token. If the
helper fails, Kata stops the request without trying other credentials.

### Plain HTTP for a workspace

For trusted private-network hostnames that cannot be represented as literal
non-public IP addresses, opt in per target:

```toml
version = 1

[server]
url = "http://hub.internal:7777"
allow_insecure = true
```

## Client display preferences

`[display]` belongs to the client reading `<KATA_HOME>/config.toml`. Kata does
not send it to a remote daemon, and it does not change daemon rendering or API
responses.

By default, `kata show --render` uses the built-in terminal Markdown renderer.
To use an external stdin/stdout renderer instead, set `markdown_renderer`:

```toml
[display]
markdown_renderer = ["leaf"]
```

The value is an argv array. Kata passes it verbatim without a shell, appended
flags, width injection, or environment changes. For example:

```toml
[display]
markdown_renderer = ["glow", "-", "-s", "dark", "-w", "80"]
```

Kata starts the configured program once per non-empty Markdown field, with a
10-second timeout per invocation. When that timeout expires, Kata spends up to
2 seconds on platform-specific termination: Unix signals and then force-kills
the renderer process group, while Windows waits through the grace period and
then force-kills only the renderer process. Kata then bounds any remaining
process or captured-pipe wait by a separate 2-second interval, so a timed-out
call can take about 14 seconds to return. Because Kata captures the child's
stdout, you are responsible for renderer-specific color and width flags or
inherited environment variables such as `CLICOLOR_FORCE`. After capture, Kata
normalizes the output and ANSI-safely hard-wraps it to the terminal width for a
description or the remaining field width for a comment. Kata treats output with
or without a final newline the same while preserving internal blank lines.
Because a program may echo the Markdown input to stderr, Kata discards renderer
stderr; run the configured argv directly to diagnose renderer-specific
failures.

The common daemon-config path recognizes `[display]` without decoding or
semantically validating it, so unknown display keys and invalid display values
do not break daemon startup. A TOML syntax error anywhere in `config.toml`
still prevents common config parsing. Kata validates this client section only
when `show --render` is active on a terminal, so display-only semantic mistakes
do not break plain output or redirected output.

## Default priority for issue creation

To set a default priority for `kata create`, add `[create]` to the invoking CLI
client's `<KATA_HOME>/config.toml`:

```toml
[create]
default_priority = 3
```

Values are integers from `0` (highest) through `4` (lowest). An explicit
`--priority` overrides the default, including `--priority 0`. To leave one
creation unprioritized without changing the default, pass `--priority none`. To
leave priority unset when the flag is omitted, remove or comment out
`default_priority`; TOML has no `null` value. Without this setting,
creation keeps its existing behavior.

The CLI reads this setting for each creation, so you do not need to restart the
daemon. It uses the invoking client's config even when connecting to a remote
or named daemon. This default applies only to `kata create` and does not change
API, MCP, TUI, or import behavior. When `--priority` is omitted, an invalid
value or a misspelled key under `[create]` makes `kata create` fail before it
contacts the daemon. Passing an explicit valid priority skips these defaults.

The daemon ignores `[create]` values and keys, `kata doctor` checks them, and
config readers still reject TOML syntax errors.

Retries with the same idempotency key and effective fields reuse the issue.
Because retries compare the effective priority, a retry whose effective
priority changed, for example because the default changed between attempts,
gets `idempotency_mismatch`; see [the CLI reference](cli.md).

## Default status for search

To make `kata search` skip closed issues by default, add `[search]` to the
invoking CLI client's `<KATA_HOME>/config.toml`:

```toml
[search]
default_status = "open"
```

Valid values are `open`, `closed` and `all`. An explicit `--status` overrides
the default, so `--status closed` searches closed issues and `--status all`
searches both again. Without this setting, `kata search` finds open and closed
issues.

The CLI reads this setting for each search, so you do not need to restart the
daemon. It uses the invoking client's config even when connecting to a remote
or named daemon, and it applies only to `kata search`. When `--status` is
omitted, an invalid value makes `kata search` fail before it contacts the
daemon. The daemon ignores `default_status`, and `kata doctor` checks it.

When the default leaves the first page of a search empty but an issue with the
other status matches the query, `kata search` prints a hint with a
`--status all` retry. An explicit `--status` never prints it, and `--quiet`
hides it outside JSON output.

## Agent hook preferences

When another plugin or tool already delivers the Kata contract for an agent and
you only want Kata's user-scope attention hooks, configure `[agent_hooks.<agent>]`
in `<KATA_HOME>/config.toml`:

```toml
[agent_hooks.claude]
contract = false
```

`kata agent-hook install <agent> --contract=false` writes this setting
automatically in user scope (unless `--config` is passed), and a later user-scope
`kata agent-hook install <agent>` with contracts enabled clears it. You can also
set it by hand when another tool manages the agent's hook files.

With `contract = false` set for an agent, `kata agent setup --check` and
`kata doctor` report `ok` with a `contract supplied elsewhere` note when the
attention hooks are current, and `kata agent setup` does not add the contract
hook back. Each table name must be a canonical harness name (such as `claude` or
`codex`), and `contract` must be a boolean; omitting `contract` defaults to
`true`.

The daemon ignores `[agent_hooks]`, `kata doctor` validates it alongside other
client sections in `<KATA_HOME>/config.toml`, and TOML syntax errors still fail
common config parsing.

## Agent output layout

`kata show --agent`, `kata next --full --agent`, and `kata brief --agent` print
the whole issue in one output. Two client settings shape it for the agent
harness that reads it:

```toml
[agent_output]
line_width = 720
index_threshold = 16384
```

- `line_width` is the most bytes on one line of a description or comment.
  Longer lines are wrapped as described in
  [Agent output format](agent-output.md#wrapped-text). `0` leaves lines whole;
  other values start at `80`.
- `index_threshold` adds a comment index after the description when the output
  would be larger than this many bytes. `0` never adds it; other values start at
  `4096`. The default is `16384`.

When `line_width` is not set, Kata wraps at 720 bytes when the `OMPCODE=1`
marker shows it runs under omp, which cuts every output line at 768 bytes. Other
harnesses checked (pi, Claude Code, Codex, Gemini CLI, opencode) keep long lines
whole, so Kata leaves lines whole there and when no harness is detected.

`KATA_AGENT_LINE_WIDTH` and `KATA_AGENT_INDEX_THRESHOLD` override the file.
Mistakes print a `warning:` line on stderr and the command still succeeds: a
value out of range, or an environment value that is not a whole number, is
skipped so the next source applies, and an `[agent_output]` section that cannot
be read (a misspelled key, a value that is not a number) is skipped as a whole.
`kata doctor` reports mistakes in the file. The daemon ignores `[agent_output]`, and
the settings do not change `--json`, human output, or API responses.

## TUI preferences

You can configure the terminal UI in `<KATA_HOME>/config.toml`:

```toml
[tui]
confirm_quit = false
limit = 5000
```

When `confirm_quit = false`, pressing `q` quits immediately when no input or
dialog is open. Omit the setting or set it to `true` to keep the default quit
confirmation. `Ctrl+C` remains an immediate quit shortcut in those views.

`limit` sets the maximum number of issues `kata tui` loads into its list view.
When omitted, `kata tui` loads up to 2,000 issues. Set `limit = 0` to disable
the cap and load every matching issue. Passing `--limit` to `kata tui` overrides
this setting for one run. Negative values are rejected.

These settings are client preferences and do not change the daemon or other
clients.

## Daemon config

Use `<KATA_HOME>/config.toml` to configure storage, listeners, authentication,
and named daemon targets:

```toml
listen = "100.64.0.5:7777"
active_daemon = "shared"
timezone = "America/Los_Angeles"

[[daemon]]
name = "shared"
url = "http://100.64.0.5:7777"
token_env = "KATA_SHARED_TOKEN"

[storage]
dsn = "/var/lib/kata/kata.db"

[auth]
token = "change-me"
trust_private_network = true

[web]
listen = "127.0.0.1:27777"
public_origin = "https://daemon.example"

[twenty_sync]
api_origin = "https://api.twenty.com"
web_origin = "https://app.twenty.com"
token_env = "KATA_TWENTY_TOKEN"

[gitlab_sync]
token_env = "KATA_GITLAB_TOKEN"
token_host = "gitlab.com"

[ticktick_sync]
token_env = "KATA_TICKTICK_TOKEN"

[plane_sync]
api_origin = "https://api.plane.so"
web_origin = "https://app.plane.so"
token_env = "KATA_PLANE_TOKEN"

[notion_sync]
token_env = "KATA_NOTION_TOKEN"

[github_sync]
token_env = "KATA_GITHUB_TOKEN"
token_host = "github.com"

[[github_sync.app]]
host = "github.com"
owner = "example-org"
app_id = 12345
installation_id = 67890
private_key_path = "/var/lib/kata/github-app.pem"
```

The optional `[mcp]` section serves `/mcp` on the daemon's listener. It is
disabled by default, and you need to restart the daemon after changing it:

```toml
[mcp]
enabled = true
actor = "gateway-agent" # optional; defaults to the normal actor
projects = ["alpha"]  # or all_projects = true; set exactly one
token_file = "/run/secrets/mcp-token"
# Alternatively: token_env = "KATA_MCP_TOKEN"
startup_sections = ["issue_discovery", "docs"] # optional; defaults to []
```

Choose the project scope explicitly by listing `projects` or setting
`all_projects = true` for daemon-wide access. Setting neither, setting both, or
leaving `projects` empty stops daemon startup. If any listed project is missing
or archived, `/mcp` is disabled with HTTP 503 and the reason is logged, while
REST and the web UI keep serving; create or restore the project and restart the
daemon. `kata daemon status` reports the endpoint as `serving` or
`unavailable`.

Outside identity mode, set `token_file` or `token_env` for the separate MCP
bearer. `token_file` takes precedence, and Kata resolves secrets at startup.
Set `startup_sections` to existing section IDs to publish their typed tools in
the first `tools/list` after every restart. Omitting `startup_sections` or
leaving it empty keeps loader-only progressive loading, and loaders remain
available in both modes. Unknown, duplicate, or unavailable sections disable
`/mcp` with HTTP 503 and log the reason while REST and the web UI keep serving;
fix the setting and restart. See [Startup sections](mcp.md#startup-sections)
for IDs and availability rules.

In Kata 0.23.0 and later, identity mode (`[auth] require_token_identity = true`)
uses each caller's identity bearer at `/mcp`. Kata ignores `[mcp] token_file`
and `token_env` in this mode; releases before API `0.123.0` refuse to start
with either one. Because the token determines the actor, Kata also ignores
`[mcp] actor`. See
[Daemon mount with identity tokens](mcp.md#daemon-mount-with-identity-tokens)
for authentication and session behavior. Kata 0.21.0 and 0.22.0 require
`kata mcp serve --http` with a user token in this mode.

Proxy actor mode (`[auth.proxy] trusted_actor_header`) requires
`kata mcp serve --http` when the daemon's REST self-calls use a listener in
`trusted_proxy_listeners`, because those calls carry no proxy actor header. The
sidecar must reach the daemon through a REST listener outside
`trusted_proxy_listeners` or through the proxy that sets the actor header. See
[MCP transport](mcp.md#transport) for gateway setup and scope.

Configure local startup policy at the top level of `<KATA_HOME>/config.toml`:

| Key | Default | Behavior |
| --- | --- | --- |
| `autostart` | `true` | `false` prevents implicit daemon starts and replacement. Commands wait up to 30 seconds (or their shorter deadline) for the service manager's daemon, then fail; if a SQLite or PostgreSQL migration is still running, the error says so, and you should let it finish rather than restart the daemon. Recovery retains its storage and project checks before waiting. Restart an incompatible daemon through its service manager. Explicit `kata daemon start` remains available. |

Idle shutdown is meant for the default owner-local daemon rather than the
shared-daemon configuration above. Its minimal configuration is:

```toml
autostart_idle_timeout = "15m"
```

Listener precedence is `--listen`, `KATA_LISTEN`, top-level `listen`,
hosted-mode `PORT`, and then the platform default. Kata trims environment
overrides, and empty or whitespace-only values leave the config-file value
unchanged. Plain `kata daemon start` starts the daemon in the background and
returns once startup is confirmed; for service-manager and hosted deployments,
use `kata daemon start --foreground`. Auto-started daemons also read the
config-file listener value.

On Linux, `socket_activation = "systemd"` adopts
one systemd-owned Unix stream listener and requires foreground startup. It conflicts
with API bind overrides and disables detached startup, stale-version replacement
and Kata-controlled restart for that home, even while the daemon is stopped.
`kata daemon stop` refuses only a running managed daemon.
The empty or absent value preserves ordinary behavior. Use the service manager
for lifecycle changes; see [Unix socket activation](../operations/socket-activation.md)
for listener permissions, credentials and systemd user units.

An empty `[storage].dsn` means no storage override,
and environment variables or the default database path still apply.

Daemon bearer credentials resolve in the order `[auth].token` >
`[auth].token_file` > `[auth].token_env` (the name of a variable containing the
token). A nonempty `KATA_AUTH_TOKEN` overrides the inline token. Token files
follow the [key file rules](#credentials-and-batching): absolute or `~/` paths,
regular files owned by the daemon user, no Unix group or world permissions, no
inherited Windows permissions or access for other users, and at most 64 KiB.
Kata trims whitespace and a trailing newline. An unusable selected file or
named environment variable fails loudly without falling back. For example,
mount a `0600` secret file owned by the daemon user and set
`KATA_AUTH_TOKEN_FILE=/run/secrets/daemon-token`.

An auto-started daemon checks its Kata home and local SQLite database every
five seconds. It exits if either disappears or is replaced, even when idle
shutdown is off. Explicitly started daemons skip this check.

`autostart_idle_timeout` lets an implicitly started, owner-local daemon exit
after a period without client activity. It is off by default. Kata ignores this
setting for explicit daemon starts and for daemons exposed through non-loopback
listeners, a public web origin, trusted-proxy configuration, shared-listener
host aliases, an enabled `[federation.ingress]` listener, or an enabled `[mcp]`
endpoint. Running `kata daemon start` replaces a running idle-eligible
auto-started daemon with an explicit one so it stays resident, while
`kata daemon restart` retains the running daemon's idle policy. When the daemon
exits for idle shutdown, it writes one `kata daemon: idle shutdown after ...`
line to its log. Active requests and already-admitted finite background work
receive a bounded drain before process exit, so exit can happen after the
configured interval. Ordinary health probes do not renew the timeout. A running
`kata mcp serve` process discovers the effective timeout from `/health` and
sends marked `GET /api/v1/ping` keepalives after applicable listener policy
checks in both stdio and streamable-HTTP modes, so the bridge remains usable
for its full lifetime. Scheduled backups keep an auto-started daemon running
until backups are disabled. If GitHub, GitLab, Notion, Plane, Linear, Twenty, or
TickTick sync, federation, or timed-claim maintenance must stay continuously scheduled
without a client present, run an explicit daemon service.

A hidden browser tab closes its live update connection, so it doesn't keep the
daemon running. With `autostart_idle_timeout` on, an auto-started daemon can exit
while all your Kata tabs are hidden. Run `kata ui` to start it again. It opens at
the same address unless another program has taken the port. If the address
changes, the old tab stays disconnected, so copy any unsaved text from it.

The optional top-level `timezone` setting supplies the default for date-only
and local date-time schedules and deadlines that have no explicit zone or issue
timezone. If `timezone` is unset too, Kata uses UTC. UTC instants ending in `Z`
do not use this setting.

You can change the default in **Settings** under **General**, where it applies
at once; if you edit `timezone` or `[backup]` by hand, run
`kata daemon restart`. New repeats use this default first, then the zone of the
browser or terminal that created them, and finally UTC, while existing repeats
keep their zone. Daemons sharing a database should use the same default time
zone.

The web UI's daemon selector lists URL entries and home-less local entries.
Home-bearing profiles are omitted and cannot alias the serving daemon. A plain
`kata ui` opens a selected local profile directly. Otherwise, it starts or
discovers the local browser gateway and initially selects `active_daemon`;
changing the selection keeps configured tokens on the daemon side. Use
`kata ui --daemon <name>` only when you prefer to open one named target
directly. Identity-authenticated tabs can read remote gateway targets, but must
open the target directly for writes because the gateway does not delegate
browser identities. Request-actor tabs can write when the target advertises the
same request-actor policy or its `[[daemon]]` token belongs to an account. An
account-bound target records each write as the token's account, the same as
`kata --daemon <name>`. Before every mutation, the gateway rechecks that
target's authenticated capabilities.

`[web].listen` selects the browser listener when the normal daemon transport
cannot also serve HTTP. If you omit it, Kata uses `127.0.0.1` with a free port
and shows the address in `kata daemon status`. It saves the port for each data
folder and database, and uses it again each time it starts. If another program
has taken the port, Kata picks a free one and saves that instead. Setting
`[web].listen` with port `0` behaves the same way, but with `[web].public_origin`
set, Kata doesn't save the port. With a Unix-socket API, set a nonzero port when
the address must never change. The top-level `listen` remains the daemon API listener and is
shared with the browser when it is TCP, including on Windows and in hosted mode.
With a TCP `listen`, Kata doesn't open `[web].listen`, but startup still rejects
a value that isn't allowed.

When the TCP `listen` address is non-loopback, Kata also opens a browser address
on `127.0.0.1` with a free port and reports it through `kata daemon status`.
It saves and reuses this port in the same way. A changed port [resets browser preferences and breaks bookmarks](../guide/web-ui.md#browser-authority-and-deployment).
Kata does not open this address with `[auth].require_token_identity`,
trusted-proxy authentication, `[web].public_origin`, or `--insecure-readonly`.
See [Browser authority and deployment](../guide/web-ui.md#browser-authority-and-deployment)
for who can use it.

On a direct-loopback origin, a fresh browser tab transparently receives a
local-web session. A static daemon token does not disable this owner-local
path. Kata disables it when the address you open or the public origin is
non-loopback and not in `[web].local_hostnames`, a forwarding header is present, or identity or trusted-proxy
authentication is configured. Authenticated browser requests still require both the HttpOnly
cookie and the tab-local session header. If the browser listener is itself
named in `[auth.proxy].trusted_proxy_listeners`, the browser transparently
exchanges the proxy-asserted actor for that tab-scoped session instead of
showing token login.

`[web].public_origin` declares the exact HTTP or HTTPS origin visible to the
browser when a same-origin TLS terminator or development proxy sits in front of
Kata. It must contain only scheme and authority, with no credentials, path,
query, or fragment. Kata never derives this security boundary from forwarded
request headers. The proxy must preserve streaming for `/api/v1/events/stream`
and route the SPA, assets, session endpoints, and data API to the same daemon.

`[web].local_hostnames` lists exact hostnames that reach Kata only from the
computer it runs on. When it includes the `public_origin` hostname, the browser
signs in without a token, as it does on `127.0.0.1`, and plain HTTP does not need
`trust_private_network`:

```toml
[web]
listen = "127.0.0.1:7788"
public_origin = "http://kata.localhost"
local_hostnames = ["kata.localhost"]
```

Entries have no scheme, port, wildcard, or IP address. Every listen address must be
loopback, and requests with a forwarding header still need a token. Kata does not
start if `public_origin` is missing or names another host, or if you also set
`allowed_hosts`, `[auth.proxy]`, or
`[auth].allow_unauthenticated_private_network_writes`. With
`require_token_identity`, the browser asks for a token, and plain HTTP needs
`trust_private_network` as usual. See
[Use a local hostname](../guide/web-ui.md#use-a-local-hostname) for the proxy setup.

`[web].allowed_hosts` is an exact allowlist of additional HTTP `Host`
authorities accepted by a shared TCP listener. Use it when a daemon bound to a
wildcard address is intentionally reached through a container alias or another
backend-only name that is neither the bind authority nor `public_origin`:

```toml
[web]
allowed_hosts = ["daemon.example:7777"]
```

Entries contain only `host` or `host:port`, with no scheme, path, credentials,
query, or fragment. For ephemeral deployments, `KATA_WEB_ALLOWED_HOSTS`
supplies a comma-separated environment override. Kata rejects unlisted `Host`
values before API or browser route handling, even when a request presents a
bearer header; this prevents credentials from turning DNS rebinding into an
authority bypass.

`[notion_sync].token_env` names the daemon environment variable containing its
Notion read-content credential, which defaults to `KATA_NOTION_TOKEN`. Share
each task database with the Notion internal connection. The credential is
shared across Notion bindings, resolved once per run, and sent only to fixed
`https://api.notion.com:443`; Kata rejects redirects. Supply this variable in
the daemon's service environment, including for remote daemons, and restart
after service environment or config changes. Tokens and environment-variable
selectors never enter binding config or JSONL. Source and mapping IDs,
interval, and cutoff are project binding settings managed by
`kata sync notion enable`, not keys in `[notion_sync]`. See
[Notion sync](../operations/notion-sync.md).

`[github_sync]` controls daemon-side GitHub credentials. For a shared daemon,
the recommended path is `[[github_sync.app]]`, matched exactly by normalized
`(host, owner)`. The GitHub App needs only Metadata read and Issues read
permissions. If no App matches a binding, Kata reads the environment variable
named by `[github_sync].token_env` (default `KATA_GITHUB_TOKEN`) only when the
binding host matches `[github_sync].token_host` (default `github.com`). If no
host-bound env token matches, Kata falls back to
`gh auth token --hostname <host>` for local or single-user deployments. You
still must list GitHub Enterprise hosts in `KATA_GITHUB_SYNC_ALLOWED_HOSTS`,
and Enterprise env-token deployments should set both `token_env` and
`token_host`.

For a single-user private network where the private IP itself is the access
boundary, omit `token` and use:

```toml
listen = "100.64.0.5:7777"

[auth]
allow_unauthenticated_private_network_writes = true
```

This permits writes and event streams without bearer auth, with client-supplied
actor attribution. It requires a literal private-IP bind and cannot be combined
with `token`, `require_token_identity`, or `--insecure-readonly`. Token
administration endpoints remain blocked.

Postgres DSNs may carry credentials. Runtime redaction strips userinfo and
query parameters before a DSN appears in daemon metadata, health output, import
output, errors, or per-database namespace hashing. Use environment variables or
secret-managed configuration rather than committing a credential-bearing DSN.

### Connector instances

Each `[[connector]]` table configures one external-root connector process for
[issue bridges](cli.md#external-root-bridges):

```toml
[[connector]]
id = "notes"
command = "/usr/local/bin/kata-connector-notes"
args = ["--workspace-mode"]
timeout_seconds = 30

[connector.env]
NOTES_TOKEN = "KATA_NOTES_TOKEN"

[connector.settings]
workspace = "example-workspace"
```

- `id` is the unique lowercase instance name used by `kata connector` and
  `kata bridge --connector`.
- `command` is the absolute path of the connector executable, and `args` sets
  its fixed arguments.
- `timeout_seconds` bounds each connector call; omit it for the default.
- `connector.env` maps child environment variable names to daemon environment
  variable names. Only these variables reach the connector process, and Kata
  redacts their values from connector errors as secrets.
- `connector.settings` is non-secret JSON-compatible configuration passed to
  the connector on every call.

The daemon validates this structure at startup and refuses to start if a
`[[connector]]` table is invalid. It does not run the executable or read the
mapped environment sources until a connector call needs them. Check connector
health with `kata connector status`. Because bridge reconciliation workers
always run, durable bindings are still handled when you remove their connector
from configuration.

### Federation request signing and ingress

`[federation.signing]` configures hub-controlled `required`, the fixed HTTPS
`external_url` (including a prefix), `replay_state_file`, and
`[[federation.signing.key]]` entries. Each key entry binds `key_id`,
`enrollment_id`, and exactly one of `key_env` or `key_file` (which follows the
[key file rules](#credentials-and-batching)); an optional Unix
`not_after` bounds retirement overlap.

`[federation.ingress]` enables an independent allowlisted listener with
`enabled` and a literal private `listen` address. It requires signing
configuration and valid signatures regardless of `required` on ordinary
listeners. It is disabled by default, and uses `127.0.0.1:0` when enabled
without an address. See
[Federation request signing](../operations/federation-signing.md) for key setup,
replay initialization, topology, limits, and recovery.

### Declarative federation mappings

A spoke daemon maps local projects to projects on remote daemon-catalog
targets. Each mapping uses either catalog administration credentials or a local
credential provider, and cannot mix them.

#### Catalog administration credentials

This form creates projects and enrolls or adopts direct-spoke replicas at
startup. Outside identity mode, it requires the hub owner's administration
credential. To connect with an ordinary account token, configure a catalog
entry and use [`kata federation bridge connect`](../guide/project-relays.md);
do not add a `[[federation.project]]` mapping for that bridge.

```toml
[[daemon]]
name = "team-hub"
url = "https://hub.example"
token_env = "KATA_TEAM_HUB_TOKEN"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
```

`hub` names a remote `[[daemon]]` entry. Kata reuses its URL, authentication,
and `allow_insecure` policy without falling back to the spoke daemon's global
bearer token. To keep the hub administration credential out of `config.toml`,
prefer `token_file` on a device, or `token_env` when the service environment
already injects secrets. A failed selected file or an unset or empty selected
variable causes a runtime authentication failure: the spoke stays available and
retries without sending another credential.

Each mapping makes sure the named hub project and a `pull,push,lease`
enrollment exist, then creates the local `spoke_project` if it is missing or
adopts the existing standalone project. Kata generates enrollment credentials
automatically and stores them in the spoke's owner-only federation credential
store, durably reserving a generated credential once under the resolved hub
project UID before enrollment. A database-backed account token is refused on
this legacy enrollment path with `federation_enrollment_requires_relay`.
Credential-file updates use a same-directory, failure-atomic replacement so a
failed write cannot truncate the last readable credential set.

If the named hub project is deleted and recreated, its UID changes. Kata
reports a conflict instead of silently enrolling the replacement:
`configuration_conflict` before adoption and `binding_conflict` after the local
project is bound. To recover, run `kata federation leave <spoke-project>` to
clear the old managed reservation, verify the mapping, and restart the daemon
to enroll again.

Kata loads mappings once when the daemon starts. Restart the daemon after adding
or changing one. Reconciliation runs asynchronously: hub outages,
authentication failures, and runtime conflicts do not delay daemon readiness or
make `/health` unhealthy. Each mapping retries independently with exponential
backoff from one second up to a five-minute cap.

Changing a named catalog entry's URL does not silently rewrite existing spoke
bindings. For a config-managed spoke, reconciliation reports `binding_conflict`
and changes nothing during the window after you edit the catalog and before you
rebind, including after a restart. Resolve that expected migration state
explicitly:

```sh
kata federation rebind spoke-project --hub team-hub
```

The selected spoke daemon resolves `team-hub` from its own startup config. It
requires HTTPS, validates the existing enrollment against the same hub project
ID and UID at the new endpoint, and then updates the stored endpoint without
changing the enrollment token, capabilities, actor, project identity, or sync
cursors. This validation does not use the catalog entry's administration
`token`, `token_file`, or `token_env`. If the daemon has not yet loaded the
edited catalog, restart it first.

Before changing either local endpoint record, rebind drains in-flight
federation transport for that project and blocks new transport until the
credential and binding agree. A queued sync then rereads the new endpoint.

Removing a mapping and restarting stops managing it, but does not detach the
existing replica or revoke its hub enrollment. Teardown is always explicit:

```sh
kata federation leave spoke-project
```

Explicit leave also removes exact config-managed credential reservations left
by an interrupted startup reconciliation, including reservations created before
local adoption completed. Kata retains conflicting or manual credentials and
reports them as cleanup errors instead of deleting them. If leave removes a
reservation while hub enrollment or rotation is in flight, reconciliation
compensates by revoking the completed enrollment rather than stranding it.
Before contacting the hub, leave durably marks the reservation and drains any
earlier reconciliation request. A completed enrollment ID remains recorded
until local teardown finishes, so a retry or daemon restart can repeat the
idempotent revoke. If a crash happens before that ID is recorded,
reconciliation replays the reserved token to recover the exact enrollment and
then revokes it. After leave completes, the mapping stays suppressed for the
lifetime of that daemon process; restart when you deliberately want the
configured mapping to enroll again.

Structural mistakes still fail config loading, including missing fields, a hub
that is not a remote catalog entry, duplicate `spoke_project` values, or two
mappings that select the same canonical hub origin and hub project. `actor` is
required and cannot be the reserved `bootstrap` identity, even when a DB-backed
token identity overrides the requested actor at reconciliation time.

#### Credential provider

Use this form when the hub supplies a helper to approve access without giving
Kata its administration credentials:

```toml
[[daemon]]
name = "team-hub"
url = "https://hub.example/tasks"

[[federation.project]]
hub = "team-hub"
spoke_project = "spoke-project"
hub_project = "hub-project"
intent = "collaborate"
credential_provider = ["access-helper", "credentials", "--profile", "work"]
```

| Field | Rule |
| --- | --- |
| `hub` | Names a remote catalog entry with an HTTPS URL. |
| `spoke_project`, `hub_project` | Required local project name and destination project key. |
| `intent` | Required: `read_only`, `collaborate`, or `migrate`. |
| `credential_provider` | Nonempty executable/argument array. Kata executes it directly, without a shell. |
| `actor` | Must be absent; the provider supplies the approved actor. |
| Catalog `token`, `token_file`, `token_env`, `credential_provider` | Must be absent for a provider mapping. |

Provider mappings require HTTPS even if the catalog sets `allow_insecure`. The
helper approves a credential for an exact HTTPS destination, and the catalog's
plaintext opt-in does not change that contract. To trust a private certificate
authority for this hub alone, set [`certificate` on the named daemon](#named-remote-daemons).

Each `intent` value controls what the hub grants:

- `read_only` permits pull only.
- `collaborate` permits pull and push; the hub may also grant task claiming.
  Both `read_only` and `collaborate` attach an empty project or rejoin a
  detached project matching the hub UID. Collaborative rejoin reoffers
  local-origin events; the hub deduplicates them, and new events must use the
  enrollment actor.
- `migrate` asks the hub to approve importing local tasks and authors.

The helper cannot silently downgrade write access or upgrade read-only access.

An attached replica can switch between `read_only` and `collaborate`: edit
`intent` and restart the daemon; see
[Change replica intent](../operations/federation.md#change-replica-intent).
Changing to or from `migrate` still requires leaving the hub first.

Kata retains the request across restarts and failed exchanges. If a helper
exits `2`, reconciliation health reports `configuration_conflict`; check its
command and protocol version. Unlike catalog-admin mappings, removing a
provider mapping releases its saved request and detaches the replica on
restart. See
[External credential providers](../operations/federation.md#external-credential-providers)
for approval, status, and cleanup, and the
[helper protocol](../development/embedding.md#federation-credential-providers)
for the exact exchange.

## Token identity mode

For a shared daemon where each user needs stable attribution, enable
`require_token_identity`:

```toml
[auth]
token = "bootstrap-admin-token"
trust_private_network = true
require_token_identity = true
```

Restart the daemon with this configuration, or
[switch from **Settings** > **Access**](../guide/web-ui.md#switch-to-per-person-tokens)
in the web UI. Then create per-user tokens with the bootstrap token:

```sh
export KATA_AUTH_TOKEN=bootstrap-admin-token
kata tokens create --actor member --name laptop
kata tokens list
kata tokens revoke 1
```

Unscoped `tokens create` prints the plaintext token once, and the daemon stores
only a SHA-256 hash. If you lose a token, revoke it and create a new one. To
bound an ordinary token's lifetime, pass `--expires-in 4h`; omitting it keeps
the existing non-expiring lifetime.

For a viewer who should read the daemon's issues but never appear as an
author, create a read-only token:

```sh
kata tokens create --actor viewer --name laptop --read-only
```

The token reads what its account can read, except a deleted issue's history
view and connector administration, and cannot change issues, projects, tokens
or settings from the CLI, TUI, web UI, or MCP tools; the TUI and web UI show
the connection as read-only. See [Read-only tokens](http-api.md#read-only-tokens)
for the error codes.

Kata refuses `tokens create` when a shared token is configured but
`require_token_identity` is false, preventing you from minting a credential
that the daemon would immediately reject as a bearer token. A local no-auth
daemon may still pre-provision unscoped tokens before you restart it in
identity mode.

Scoped creation always requires `require_token_identity = true`, even without
a shared token. `allow_unauthenticated_private_network_writes` is incompatible
with identity mode and refuses token administration, so it cannot mint scoped
credentials. See [token CLI usage](cli.md#remote-and-identity-tokens).

In identity mode, the bootstrap/admin token can manage tokens and perform
reads, while attributed writes require a DB-backed token. The daemon derives
the actor from that token.

Connector administration is off for DB-backed tokens by default. To grant it,
add this setting to the same `[auth]` table:

```toml
allow_identity_connector_administration = true
```

Every active DB-backed token can then use all connector and external-root
bridge routes across the daemon. For attributed mutations, the token actor
overrides any `actor` in the request body.

This setting changes only DB-backed token authority. The identity-mode
bootstrap token, browser sessions, trusted-proxy principals, insecure read-only
requests, and unauthenticated private-network requests still cannot administer
connectors.

## Close throttle

Kata refuses structurally dangerous close patterns. The parent-completeness
guard always refuses closing an issue while it has open children, and normal
CLI and API close paths also require close evidence and a substantive message.

By default, Kata does not throttle sibling close bursts. If you want stricter
pacing, you can enable two additional guards daemon-wide:

- **Sibling burst.** Kata refuses closing more than three sibling issues within
  the configured window.
- **Repeated message.** Kata refuses closing a second sibling with an identical
  `done` or `audit-no-change` message within thirty minutes.

Enable these optional throttles in `<KATA_HOME>/config.toml`:

```toml
[close.throttle]
enabled = true
window = "60s"
```

`enabled` defaults to `false`. `window` controls only the sibling-burst
lookback and defaults to `"60s"`; use Go duration syntax such as `"30s"`,
`"2m"`, or `"1h"`. When Kata refuses a sibling-burst close, the error message
reports the resolved window.

Normal CLI and API close paths still run the parent-completeness refusal,
message-substance checks, and evidence checks. The TUI close path skips the
message-substance and evidence checks only when the daemon accepts the request
over an owner-local Unix socket or direct loopback TCP connection with no
forwarding headers, because an interactive human confirms each close. Users of
a forwarded or non-loopback TUI, including a TUI authenticated with an
issue-scoped credential, see a completion form for the substantive message and
typed evidence required by the normal close contract. The TUI discovers that
requirement from `/instance` and does not trust its own `source=tui` marker to
widen authority. Structural guards still apply to every transport.

## File evidence

Configure allowed local roots for file close evidence under
`[file_evidence.sources.<alias>]` in `<KATA_HOME>/config.toml`:

```toml
[file_evidence.sources.docs]
root = "/var/lib/example-workspace/docs"
sha256 = true
```

Each alias must match `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$` and point to an
absolute directory path. Setting `sha256 = true` captures a SHA-256 digest when
closing with `file:<alias>:<relative-path>`. Kata reads files through the
configured root, rejects symlinks and non-regular files, caps reads at 16 MiB,
and fails capture if the file changes during the read.

Choose a narrow directory whose contents you can share with issue readers.
A user who can close an issue can cite a file under that root with
`--file docs:runbooks/restore.md`. Readers with access to the evidence on the
origin daemon can request the current contents with `kata evidence --content`.

## MCP Events

`[mcp_events]` turns on daemon-owned MCP Events. While the daemon runs, it
stores webhook subscriptions and delivers signed inbox events to them;
`kata mcp serve` only forwards requests to the daemon.

```toml
[mcp_events]
enabled = false
max_ttl = "720h"
allow_no_expiry = true
```

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Starts Events delivery and accepts subscriptions. |
| `max_ttl` | `"720h"` (30 days) | Longest lifetime of a finite subscription grant. Go duration syntax; at least `"60s"`. |
| `allow_no_expiry` | `true` | Honors requests for a subscription that never expires. Set `false` to give those requests a `max_ttl` grant instead. |
| `trusted_callbacks` | `[]` | Grants exact HTTPS origins static private addresses; see [Trusted private callbacks](#trusted-private-callbacks). |

Subscribers choose their own lifetime. A request without one gets 24 hours
capped by `max_ttl`, and a finite request is clamped between 60 seconds and
`max_ttl`. A request for no expiry is honored unless `allow_no_expiry = false`.
Subscriptions created before you change the setting keep their lifetime until
the subscriber next refreshes.

The daemon seals subscription secrets with a 32-byte key in
`<KATA_HOME>/runtime/<storage-id>/mcp-events.key`. The first time Events starts
against a database with no Events data, the daemon creates this file readable
only by its owner. Daemons that share one PostgreSQL database must use the same
key file.

Events failures never stop the daemon. If the key file is missing, unreadable,
or different from the one the database was written under, Events stays
disabled, the daemon logs why, and every other daemon function keeps working.
The daemon never replaces a missing or corrupt key. The status route,
`GET /api/v1/mcp-events/subscriptions`, reports `enabled: false` and a
`reason`: `events_not_configured`, `events_key_unavailable`,
`events_key_mismatch`, or `events_start_failed`.

Programs that embed the Go `Service` set `Config.MCPEvents.Enabled` and supply
`Config.MCPEvents.Key` instead. `Config.MCPEvents.MaxTTL` and
`Config.MCPEvents.RefuseNoExpiry` match `max_ttl` and `allow_no_expiry = false`.
Without a key provider, Events stays disabled with `events_not_configured` and
the other workers still run.

### Trusted private callbacks

You can grant one exact HTTPS origin access to static private addresses:

```toml
[[mcp_events.trusted_callbacks]]
origin = "https://receiver.example"
addresses = ["100.64.0.1", "fd00::1"]
```

Each entry needs at least one numeric address from RFC1918 IPv4
(`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), CGNAT (`100.64.0.0/10`), or
IPv6 ULA (`fc00::/7`). Loopback, link-local, unspecified, multicast, public,
and other reserved addresses are not permitted, and the metadata addresses
`100.100.100.200`, `fd00:ec2::254`, and `fd20:ce::254` are also excluded. Do
not put CIDRs, zones, or hostnames in `addresses`.

An origin includes the scheme, hostname, and optional port. The default HTTPS
port `:443` equals an omitted port, and hostname case is ignored. Origins
cannot contain credentials, wildcards, non-root paths, queries, or fragments.
Exact pinned `.internal`, `home.arpa`, and `.local` names are permitted, while
`localhost` remains forbidden. Duplicate origins or duplicate addresses within
an entry disable Events. A private literal-IP origin must pin only that same
IP.

A matching callback always connects to its pins without DNS or a public
fallback. Other callbacks remain public-only: every address in a DNS answer
must be public before Kata attempts any connection. TLS still checks the
original callback hostname and certificate using system roots. Install a
trusted certificate chain on the receiver; literal-IP callbacks need a matching
IP subject alternative name. Signing and receiver verification remain required,
and subscribers cannot grant private access.

Restart the daemon after changing these entries. Removing an entry withdraws
its private access, and subsequent delivery attempts and subscription refreshes
that resolve to private addresses are refused. Native MCP subscribe and refresh
return `Forbidden` (`-32024`) with `destination_not_allowed`. Daemon REST and
operator delivery status report `destination_not_allowed`, while native delivery
status omits that policy failure; see
[MCP Events webhook delivery](../operations/mcp-events.md#subscribe).
Unsubscribe remains available. Cached public consent can still be refreshed
during a DNS outage; delivery independently checks DNS when it connects. An
invalid policy that parses successfully disables Events with
`events_start_failed` while the daemon keeps serving other requests, whereas
malformed configuration prevents the daemon from starting. The diagnostic
identifies the zero-based entry index and `origin` or `addresses` field, plus
the address index when applicable, without logging supplied origins or
addresses. No environment variable grants callback trust.

## AgentsView usage

The serving daemon can read live cost for recorded cron sessions from
AgentsView v0.47.0 (API 15) or newer. Kata refuses usage from older versions.
If a newer version's reply lacks a field Kata needs for the cost, usage reads as
unavailable.

```toml
[agentsview]
url = "https://agentsview.example/archive"
browser_url = "https://agentsview.example" # optional; defaults to url
former_urls = ["https://old.example/archive"] # optional
token_file = "/etc/kata/agentsview-token"   # optional
token_env = "KATA_AGENTSVIEW_TOKEN"          # optional
```

Recorded agent names, including custom names, must match the names used by
AgentsView for those sessions. A different valid agent reports an agent mismatch;
check the recorded agent. An invalid producer identity reports usage as
unavailable.

Leaving `url` empty turns usage off even when other keys are set, and Kata does
not resolve the token in that case. A configured `url` can include a base path,
but no credentials, query, or fragment. Use HTTPS, loopback HTTP, or a literal
private IP with `[auth].trust_private_network = true`. The `browser_url`
setting follows the [transcript link rules](#closing-session-transcripts) and
does not change the separate closing-session transcript configuration.

Set `former_urls` to previous AgentsView base URLs to rebuild matching close
history links against `browser_url` from the recorded agent and session ID.
Other recorded URLs remain unchanged, and stored events are never modified.
List each base the closing clients used; a link is rebuilt only when it was built from one of them.
Escaped slashes remain distinct from path separators. You can set `browser_url` and `former_urls` without `url` when usage is disabled.
You must set `browser_url` in that case.

If both credential sources are set, `token_file` wins. If the selected
credential is missing or unusable, daemon startup fails. When `url`,
`browser_url`, and `former_urls` are unchanged, `kata daemon reload` rereads
the credential. Changing any of those URLs or turning the source on or off
requires a daemon restart; reload keeps the running source. At startup, Kata
logs the source state and origin host, never the token, and
[Doctor](../operations/doctor.md) probes the selected daemon's source.

## Semantic search

This section is the field reference. See the
[Semantic search guide](../guide/semantic-search.md) for setup and behavior.

Semantic search is opt-in. To turn it on, choose **Turn on** in Settings or run
`kata daemon local-embeddings`, which asks before replacing a configured
provider. Kata downloads the built-in server and model, saves the setting, and
starts indexing on a running daemon. On platforms without a built-in server,
Kata looks for a running Ollama. To configure the built-in server directly, set:

```toml
[search.embeddings]
local = true
```

`local` defaults to Granite with 384 dimensions. Saved stock Nomic settings
move to Granite without changing the file. On platforms with a built-in server,
this includes stock Nomic at `http://127.0.0.1:11434/v1` or
`http://localhost:11434/v1` without credentials. Set
`KATA_SEARCH_EMBEDDINGS_BASE_URL` to keep using Ollama at that address.
Customized Nomic settings remain on Nomic; widths below 768 require `request_dimensions = true`. A shared-project
receiver stays on stock Nomic until its root changes the pin, then switches on
its next daemon start. A non-root pinned producer also stays on Nomic until its
root changes the pin. A daemon that roots any project moves to Granite; other
projects it receives from a root still on Nomic use keyword search until that
root moves. A `base_url` from any source, including `KATA_SEARCH_EMBEDDINGS_BASE_URL`, takes
precedence over `local = true`. Kata ignores API key settings only while the
built-in server is selected. The setup command refuses to run while that
environment variable is set and restores the config if a provider switch fails. On SQLite, a recorded shared choice enables the built-in server when
no provider is configured, while PostgreSQL requires explicit setup. The daemon
reuses installed files. On SQLite, a saved stock built-in configuration or a
recorded shared choice allows it to download missing built-in files; otherwise,
run the setup command to approve the download. Older Kata releases reject the
`local` key.

To use word matching, choose **Turn off** in Settings, which sets `off = true` in
`[search.embeddings]` and takes effect without a restart. If you edit the file
yourself, restart the daemon. `off` overrides saved, environment, and shared
providers while keeping their settings. Turn on search by meaning to remove `off`
and restore the provider. On SQLite, if Kata has no provider of its own, it uses
the current shared choice. Older Kata releases reject the `off` key.

Set `comments = true` to [find decisions in comments](../guide/semantic-search.md#find-decisions-in-comments).
The default is `false`. Restart the daemon after changing this setting.

With embeddings disabled, search matches words only. To use an external
OpenAI-compatible provider, set `local = false` and configure its endpoint and
model:

```toml
[search.embeddings]
# api = "openai"              # openai (default) or vertex
base_url = "http://localhost:11434/v1"  # any OpenAI-compatible /embeddings
model    = "mxbai-embed-large"
dims     = 1024
# api_key = "..."               # only for providers that require a key
# api_key_file = "~/.config/kata/embedding.key"
# api_key_env  = "VOYAGE_API_KEY"
# fingerprint_salt = ""         # bump to force re-embed when model weights change
# document_prefix = ""          # literal affix applied to each indexed chunk
# document_suffix = ""
# query_prefix = ""             # literal affix applied to each search query
# query_suffix = ""
# comments = false              # true sends comment bodies to the provider
# request_dimensions = false    # send dims only if the provider supports it
# batch_size                    # inputs per request (default 64; built-in server 8)
# model_context_tokens          # model's maximum tokens for one input
# max_batch_tokens              # provider's aggregate input-token cap per request
# timeout_seconds               # per-request timeout (default 30; built-in server 300)
# trust_private_network = false # allow plaintext HTTP to literal non-public IPs
```

For an external provider, both `base_url` and `model` are required; setting
only one causes a startup error rather than a silent disable. When no
credential source is configured, requests omit the `Authorization` header, and
keyless local providers such as Ollama need only `base_url` and `model`.

To use Vertex AI, configure a publisher-models endpoint and Google Application
Default Credentials. For local development, run `gcloud auth application-default login`;
hosted services can use their attached service account. Do not set an API key
or `request_dimensions`. For executable-sourced credentials, set
`GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES=1`.

```toml
[search.embeddings]
api = "vertex"
base_url = "https://us-central1-aiplatform.googleapis.com/v1/projects/PROJECT_ID/locations/us-central1/publishers/google/models"
model = "gemini-embedding-001"
dims = 768
```

Changing the API creates a separate vector generation.
Semantic search is unavailable while the new generation is built and returns
when it is ready.
Kata sends one input per request to `gemini-embedding-001` on Vertex.
Credential failures appear in health and search; a later request retries after
the credentials are repaired.

The built-in server defaults to 8 inputs per request and a 300-second request
timeout, whereas configured endpoints default to 64 inputs and 30 seconds. Set
`batch_size` or `timeout_seconds` to override either default. During indexing,
Kata sends one embedding request at a time. If a multi-input request times out,
Kata splits it into smaller requests. If a single input also times out, later
fills use smaller batches until the daemon restarts.

Affixes preserve every space and newline. Kata applies document affixes once
around each prepared issue chunk and query affixes once around the search query
text, which Kata sends as entered. With empty affixes and
`request_dimensions = false`, existing generation fingerprints stay unchanged
and Kata reuses stored vectors. Setting any affix or enabling dimension requests
creates a separate generation. `dims` always validates response width, while
`request_dimensions` also sends that width as the request's `dimensions` field.
Kata never slices vectors to fit.

### Nemotron 3.5 Embed 8B

To use the `Q4_K_M` artifact on an external Kennembed server, replace the
example URL with the server's `/v1` base and restart the daemon.

```toml
[search.embeddings]
local = false
base_url = "http://127.0.0.1:8080/v1"
model = "maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M"
dims = 4096
request_dimensions = false
query_prefix = "query: "
document_prefix = "passage: "
batch_size = 8
timeout_seconds = 300
```

Keep the trailing spaces. Kata joins the issue title and body with two
newlines, splits the text into 2,000-rune chunks with 200 runes of overlap,
then prefixes each chunk once. It prefixes each query once. Send plain text
to Kata and leave server-side prefixing off. The 300-second timeout allows
for long indexing batches. If a cold model takes more than three seconds to
embed a query, automatic search falls back to keyword matches.

An explicit provider takes precedence over a shared choice. If a named
Kennembed server lists Kata and advertises this exact model at 4,096
dimensions, a SQLite daemon uses the same prefix, batch and timeout defaults
unless you override them. If the server advertises a different width for
this model, Kata logs the mismatch and keeps keyword search active without
switching to a built-in model.
Named servers running other models known to Kit get their model's prefixes,
but not these batch and timeout defaults.

Named servers receive the role and width at `/embed`. The example above
uses `/embeddings` without `dimensions`. Switching APIs triggers a
[rebuild](../guide/semantic-search.md#change-the-model) because the fingerprint
includes the API, model ID, width and text recipe. Change `fingerprint_salt`
if the weights change under the same model ID.

On PostgreSQL, [prepare pgvector](../operations/postgres.md#create-the-roles)
and configure the endpoint explicitly as shown above. Kata uses all 4,096
dimensions for exact cosine search. Attachment content and vectors stay in Docbank.

### Optional EmbeddingGemma 2 text endpoint

For a conforming OpenAI-compatible text server, this optional configuration
uses the [EmbeddingGemma 2 model card](https://ai.google.dev/gemma/docs/embeddinggemma/model_card_2)
retrieval recipe and native 768 dimensions:

```toml
[search.embeddings]
base_url = "http://127.0.0.1:8080/v1"
model = "embeddinggemma-2-text-r914f7f8-bf16" # example server alias
fingerprint_salt = "914f7f89142e33e77833254d9c9b90c3cef7303b"
dims = 768
document_prefix = "title: none | text: "
query_prefix = "task: search result | query: "
```

You must bind that alias to `google/embeddinggemma-2` at the specified
revision, tokenizer, pooling, precision, and dimension policy. The alias and
salt record that assertion; Kata does not verify the server's weights. Use mean
pooling including prompts, L2 normalization, and bfloat16 or float32
activations, rather than float16. Configure the server to accept literal client
prompts without adding them again. Kata sends text only; this transport does
not enable image, audio, or video input.

The model card recommends `title: {title}` when a title exists. Because affixes
are fixed text, every chunk uses `title: none` and the issue title stays at the
start of the first chunk's text.

The server must enforce the shared 8192-token input window, including prompt
overhead. Kata's `model_context_tokens` and `max_batch_tokens` only bound batch
packing; they do not tokenize or enforce admission for an individual input.
Character-based chunk limits also do not establish that token bound.

Kata does not download weights or configure the serving runtime.

For 512, 256, or 128 dimensions, set `dims` to that width and set
`request_dimensions = true` only if the server supports explicit truncation
followed by L2 renormalization. Both queries and documents must use the same
width, and Kata rejects a server that returns the wrong width. Changing these
settings requires a restart and backfill before semantic search can resume.

### Credentials and batching

Credential resolution follows `api_key` > `api_key_file` > `api_key_env`, and
the first selected source wins. If its file is missing, unreadable, or empty,
or its environment variable is unset or empty, Kata makes no provider requests
and keeps issues in the backlog. It reports the source problem without falling
back to a lower-priority source.

Key files must use an absolute path or start with `~/`, which expands to the
daemon user's home directory rather than `KATA_HOME`. Other relative paths are
rejected. The same rules
cover daemon catalog `token_file`, AgentsView and MCP token files, embedding and
Docbank `api_key_file`, the generated `auth-token`, federation signing
`key_file`, and GitHub App `private_key_path`. The last two also accept other
relative paths. These path rules do not cover `federation-root.key`,
`previous_key_file`, or the MCP Events key.

- The file must be regular. On Unix, a file owned by the daemon's effective user
  must have mode `0600` or `0400` (`chmod 600`). A root-owned file that only
  root can write, such as a mounted container secret, is also accepted. If
  group or others can read that root-owned file, it is accepted only in a folder
  they cannot access.
- On Unix, every folder and symlink on the path must belong to root or the
  daemon user. A folder that group or others can write is rejected unless it has
  the sticky bit.
- On Linux and macOS, a file or parent folder on a network or FUSE file system
  is rejected, as is one with an extra access list.
- On Windows, the file must be owned by the current user and must not inherit
  permissions from its folder. It may grant access only to the current user,
  SYSTEM, and Administrators. A file created in a user profile inherits its
  folder's permissions and is rejected even when they list only those accounts.
  To fix it, run this in PowerShell as the daemon user:
  `icacls <file> /inheritance:r /grant:r "${env:USERNAME}:R"`. Folder
  permissions are not checked.
- Kata refuses files larger than 64 KiB and bounds reads to enforce that limit.

Error messages for these settings never include the file's path or contents.
Token, API key, and signing key file contents are trimmed, including a trailing
newline.

Kata resolves the selected credential once at startup and once per
`kata daemon reload`. Reloading wakes the embedding backlog, while changes to
provider settings, including `base_url` or `model`, require a restart. An
environment key must be present in the daemon's environment, not only in the
shell running a later CLI command.

Missing credentials and provider access failures appear in health and search.
Health warns on stderr in human and agent formats while JSON stays clean.
Default search labels its lexical fallback without an extra stderr warning, and
explicit semantic or hybrid searches return readable validation errors. See
[Missing or rejected credentials](../guide/semantic-search.md#missing-or-rejected-credentials)
for status meanings and recovery.

Kata attaches the embedding API key only to requests whose origin matches
`base_url`, following the same bearer-token trust ladder as daemon catalog
tokens: HTTPS is always allowed, HTTP to loopback is allowed, and HTTP to other
private IPs needs `trust_private_network = true`.

Some providers cap the total input tokens across one embedding request in
addition to the number of inputs. When that applies, set
`model_context_tokens` to the model's per-input context limit and
`max_batch_tokens` to the provider's aggregate request limit. Kata passes both
limits to kit, which conservatively treats every input as capable of filling
the model context and reduces `batch_size` as needed. This avoids repeatable
oversized-request errors from providers that truncate each input before
enforcing their aggregate limit.

Both settings are optional and default to zero, so existing deployments keep
count-only batching. When you use either setting, both must be positive and
`max_batch_tokens` must fit at least one `model_context_tokens` input; kit
checks this during daemon startup before Kata processes documents.

Configuring an endpoint sends issue titles and bodies to it on every embed.
That is the privacy consent boundary: the operator who writes this section
authorizes the data flow. For sensitive projects, prefer a local endpoint (for
example Ollama on loopback) so issue text never leaves the host. Each daemon
embeds its own private, unshared projects. Direct spokes use their hub to
search shared projects and do not embed those projects locally. A shared
project can use one producer whose issue vectors are reused; see
[Sharing embedding vectors](../operations/federation.md#sharing-embedding-vectors).

### Index freshness

The daemon keeps the index fresh on its own with a background reconciler that
embeds new and edited issues within seconds. `kata` reports its state under
`embeddings` in the `/health` response (`configured`, `last_success_at`,
`last_error_status`, `embedded`, `skipped`, and `backlog`). During a backfill,
it also reports `started_at` and `last_progress_at`, then adds a smoothed
`rate_per_second` and `eta_seconds` after two positive progress samples. Search
never blocks on embedding lag: an issue is findable lexically the instant it is
created and gains semantic recall once the reconciler catches up.

Kata chunks issue text before embedding rather than embedding a single
truncated vector, so long issues get full semantic coverage instead of losing
everything past a fixed length cutoff.

With SQLite, embeddings live in a sidecar database that the daemon creates next
to the main database (`kata.vectors.db` for the default `kata.db`). With
PostgreSQL, they live in `halfvec` tables in the selected Kata schema when the
optional pgvector extension is installed; core PostgreSQL storage works without
pgvector. See [PostgreSQL operations](../operations/postgres.md) for extension
and role requirements. Both forms are derived state. The only vectors in
JSONL exports are retained embedding artifacts. Issue vectors indexed before
v0.19.0 and not re-embedded since or too large for an artifact are left out and
embedded again after a restore. Comment vectors are also left out, and embedded
again after a restore only when comment embeddings are enabled.

When you upgrade to a Kata version that resets the SQLite sidecar, Kata rebuilds
the index on the first daemon start after the upgrade, re-embedding issues
without a matching embedding artifact and, when enabled, the comments this
daemon embeds.
The rebuilt index starts serving immediately, so search returns partial
semantic results while the backfill drains; the `embeddings` backlog in
`/health` reports the remaining coverage. An ordinary reconciler backlog with
an active index does not degrade search, though fresh or edited issues lack
semantic recall until they are embedded. When the model isn't ready, automatic and hybrid
searches return keyword matches with a reason and semantic search returns 503.
Both explicit modes still return 503 if filters exhaust the candidate limit
before filling the requested page. Unavailability includes the period
before any index is activated (fresh vector storage before the first reconcile
cycle) and embedding configuration changes while the replacement index is still
backfilling.

Changing `model`, `dims`, `fingerprint_salt`, any literal affix, or
`request_dimensions` builds a new index generation in the background and cuts
over automatically once it finishes filling. During that backfill, the vector
leg is unavailable (queries embedded under the new configuration cannot be
scored against the old generation's vectors), so automatic and hybrid searches
return keyword matches with a reason and `--semantic` returns
503 until the cutover.

<a id="telemetry"></a><a id="reporting-rules"></a>

## Usage reporting

Kata can send general, anonymous usage telemetry. Telemetry stays off unless
you opt in or set `TELEMETRY_ENABLED=1`. Setting any of
`KATA_TELEMETRY_ENABLED=0`, `TELEMETRY_ENABLED=0`, `DO_NOT_TRACK`, or `CI`
turns it off. Development builds never send telemetry.
Tagged `go install` builds report their release version but send no usage telemetry because they lack version control revision metadata.

## Kenn app notice

Kata mentions the Kenn app private beta once per `KATA_HOME`. The notice appears
as a line on stderr after `kata init`, `kata daemon start`, or
`kata daemon restart` succeeds in a terminal, or as a banner in the web UI,
whichever comes first. The banner appears only in your own browser on a daemon
without accounts, never on a shared one. People who already have the Kenn app
never see it: Kata checks for the `Kenn` folder that the app creates in your user
config directory. The file `kenn-app-notice-seen` in `KATA_HOME` records that it
was shown.

If you turned on [usage reporting](#usage-reporting), Kata reports that the
banner was shown and that its link was clicked, with no other details about the
notice. Otherwise it reports nothing. The terminal line never reports anything.
The signup link itself tells kenn.io that the visitor came from Kata.

To never show it, set `disable_promo = true` at the top of
`<KATA_HOME>/config.toml` or `KENN_NO_PROMO=1` in the environment of the daemon
and your shell.

## Federation credentials

Federation enrollment tokens are separate from daemon API tokens. The hub
stores only token hashes, while a spoke stores the plaintext enrollment token
in its local federation credentials file so it can call hub federation
transport routes.

Do not put federation enrollment tokens in `.kata.toml`.

## Hosted mode

When `PORT` is set and no explicit listener is configured, a foreground daemon
binds `0.0.0.0:$PORT`. Hosted mode still requires daemon API auth and explicit
private-network trust. See [Hosted mode](../operations/hosted-mode.md).

`[plane_sync]` sets daemon-owned `api_origin`, `web_origin`, and `token_env`.
The Plane Cloud defaults are `https://api.plane.so`, `https://app.plane.so`, and
`KATA_PLANE_TOKEN`. A self-hosted API origin also becomes the default web
origin. Origins must be root HTTPS origins or HTTP on literal loopback IPs.
Kata resolves API keys once per run, sends them only to the configured API
origin through `X-API-Key`, and rejects redirects. Binding requests cannot
choose origins or credentials. Set workspace, project UUID, cutoff, interval,
and title presentation with `kata sync plane enable`. See
[Plane sync](../operations/plane-sync.md).

## Linear credentials

`[linear_sync]` selects daemon-owned `token_env` (default `KATA_LINEAR_TOKEN`)
and `auth_type` (`api-key` by default, or `oauth` for an operator-managed
Bearer token). All requests go to `https://api.linear.app/graphql`, and Kata
rejects redirects and does not refresh OAuth tokens. Configure workspace/team
UUIDs and an optional project restriction with `kata sync linear enable`. See
[Linear sync](../operations/linear-sync.md).

## Twenty credentials

`[twenty_sync]` selects daemon-owned `api_origin`, `web_origin`, and
`token_env`, defaulting to `https://api.twenty.com`, `https://app.twenty.com`,
and `KATA_TWENTY_TOKEN`. Self-hosted HTTPS root origins and literal-loopback
HTTP are supported, and an omitted web origin follows a custom API origin. Kata
captures keys once per run, sends them as bearer credentials only to the
configured API origin, and rejects redirects. Enabling the sync discovers the
key's workspace UUID, and bindings cannot choose origins, keys, or another
workspace. See [Twenty sync](../operations/twenty-sync.md).

## Todoist credentials

`[todoist_sync]` selects daemon-owned `token_env` (default
`KATA_TODOIST_TOKEN`). Requests go to `https://api.todoist.com`; the only
alternative `api_origin` is literal loopback HTTP for isolated fixture APIs.
Kata captures tokens once per run, rejects redirects, and does not let binding
requests select credentials or origins. Configure the selected project and
history floor with `kata sync todoist enable`. See
[Todoist sync](../operations/todoist-sync.md).

`[gitlab_sync]` selects the daemon-owned token environment variable through
`token_env`, which defaults to `KATA_GITLAB_TOKEN`, and the one host that token
may reach through `token_host`, which defaults to `gitlab.com`. Every other host
uses the `glab` credential stored for that exact host. Self-managed hosts must
also appear in `KATA_GITLAB_SYNC_ALLOWED_HOSTS`. Select the project, cutoff,
and status direction with `kata sync gitlab enable`. See
[GitLab sync](../operations/gitlab-sync.md).

`[ticktick_sync]` selects the daemon-owned token environment variable through
`token_env`, which defaults to `KATA_TICKTICK_TOKEN`. The API origin is fixed
to `https://api.ticktick.com`. Select project scope and status direction with
`kata sync ticktick enable`. See [TickTick sync](../operations/ticktick-sync.md)
for access tokens, field ownership, completion writeback, and recovery limits.

## Docbank attachments

In Kata 0.21.0 and later, `[docbank]` enables issue file uploads and reads
through a Docbank, either separately hosted (`url`) or running on the same
machine (`local`). `kata docbank setup` writes and checks this section. See
[Issue attachments](../guide/attachments.md#configure-the-daemon) for setup and
the shared-vault trust boundary. Shared projects use the root daemon's configuration; upgrade every daemon on the route. The configured folder is visible to enrolled project readers and metadata writers, and `/` exposes the entire vault.

| Key | Default | Meaning |
| --- | --- | --- |
| `url` | empty (disabled) | Docbank base URL; HTTPS or loopback HTTP, without userinfo, query, or fragment. With `trust_private_network`, also plain HTTP to a private address or a host name. |
| `api_key` | empty | Inline key, preferred over file and environment sources. |
| `api_key_file` | empty | Key file, preferred over the environment source; it must follow the [key file rules](#credentials-and-batching). |
| `api_key_env` | empty | Name of the environment variable containing the key. |
| `folder` | `/kata` | Clean absolute Docbank folder; uploads go under a project-UID subfolder. |
| `local` | `false` | Use the Docbank running on this machine, found through its runtime record. |
| `home` | empty | Pin the local Docbank vault directory (absolute path or `~/...`) when `local = true`, ignoring `DOCBANK_HOME` in the daemon environment. `kata docbank setup` writes it automatically. |
| `trust_private_network` | `false` | Allow plain HTTP `url` to a private, link-local, or carrier-grade NAT address, or to a host name such as a container name (`http://docbank:8485`). Public IP literals stay refused; host names are not resolved to check their addresses. `kata docbank setup --trust-private-network` writes it. |

A configured URL requires a key source. If the selected source cannot supply a
key, Kata does not fall back to another source and sends nothing to Docbank;
attachment requests fail with `docbank_key_unavailable` (see
[attachment endpoints](http-api.md#attachment-endpoints)). `kata doctor`
(`daemon.docbank`) shows the failing source and asks Docbank once whether it
answers and accepts the key. Kata resolves keys on each request.

A `url` in the file or `KATA_DOCBANK_URL` takes precedence over `local`. With
`local`, `api_key`, `api_key_file`, and `api_key_env` are unused, while
`folder` still applies.

Over plain HTTP the API key and attachment contents travel unencrypted, so set
`trust_private_network` only for a network you trust, such as a private
container network. Redirects stay refused and the key is still sent only in a
header.

`KATA_DOCBANK_URL`, `KATA_DOCBANK_API_KEY_FILE`, `KATA_DOCBANK_FOLDER`, and
`KATA_DOCBANK_TRUST_PRIVATE_NETWORK` override their corresponding file settings.

## Replica cron execution

In Kata 0.25.0 and later, choose which shared execute jobs and workflows local
adapters may run on a spoke or relay. Set these daemon-local keys in
`<KATA_HOME>/config.toml`, then run `kata daemon restart`:

```toml
[cron]
replica_execute = "none"

[[cron.project]]
name = "company-project"
execute = "owned"
```

Both `replica_execute` and each override's `execute` field accept `none`,
`owned`, or `all`, and `replica_execute` defaults to `none`. The `owned` mode
runs only jobs and workflows whose stored creator is this replica's member
actor; the creator is preserved across edits, so a colleague's edit on the hub
does not change eligibility. Neither the policy nor its capability
advertisement replicates.

Each `[[cron.project]]` override needs a unique, valid local project name and
an explicit `execute` mode. Overrides match the current local project name
exactly as stored, including leading or trailing spaces. Renaming a project
removes its old match immediately, and reusing a name applies that name's
override to the project that now has it. Unknown names warn at startup and can
match a later join. Local/hub projects always use `all` and warn about
ineffective overrides.

Embedded hosts supply `kata.Config.CronExecution` using
`kata.CronExecutionConfig` and `kata.CronExecutionProjectConfig`, rather than
reading process config files. The zero value selects the same replica default.
See the [cron adapter contract](cron.md#adapter-responsibilities) for exact
ownership, admission, and upgrade behavior.

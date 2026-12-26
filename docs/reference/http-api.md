---
title: HTTP API schema
description: Generate clients and inspect Kata's versioned OpenAPI schema, compatibility rules, and authentication.
last_edited: 2026-12-24
---

# HTTP API schema

The daemon exposes an HTTP API that the CLI, TUI, and remote clients use. Kata
publishes its shape as an OpenAPI 3.1 document so out-of-process clients can
generate typed clients instead of copying wire structs by hand.

To find the endpoint and transport with the same selection rules as the CLI, use
[`kata daemon locate`](daemon-discovery.md). If you write in Go, you can use the
generated [Go client](go-client.md), which includes discovery. For job and
workflow resources, see [Cron](cron.md).

## Cron run usage

`GET /api/v1/projects/{project_id}/cron/runs/{run_uid}/usage` reads live
AgentsView session cost. Ordinary project read authority is required; anonymous
read-only callers receive `403`. When the source is off, the daemon returns
`503` with `usage_source_disabled`. A total that cannot fit in a signed 64-bit
integer returns `502` with `usage_total_overflow`. Responses are private and
non-cacheable. Read cron capabilities first: `usage.source` is `agentsview` or
`none`. Each request fetches current usage. See
[Live run cost](cron.md#live-run-cost) for states and limitations.

## Search configuration header

When the answering daemon has an embeddings provider, search responses include
`X-Kata-Embeddings-Configured: true`, even if the index is empty or read-only
mode forces lexical search. When no provider is configured, the header is
`false`. The response body does not change.

## Project lookup by name

Call `GET /api/v1/projects/resolve?name=...` to look up a project by its exact
name. You need read access to that project, and this route does not resolve
aliases or filesystem paths.

## Local embeddings setup

`GET /api/v1/embeddings/local` returns the configured provider, missing download
bytes, Ollama availability, setup job, indexing progress, `can_change`,
`can_turn_off`, and `can_restart`. While the daemon keeps retrying after an
indexing error, `indexing.failed` reports that error. Daemon administrators also
see aggregate indexing counts, time estimates, and detailed setup errors. The
provider's endpoint, model, and dimensions are shown to administrators and to
the local owner of a read-only daemon. Issue-scoped credentials and remote
daemon views get progress and failure state without provider details. For the
built-in provider, `endpoint` is omitted until its local server is running;
reading status does not start a server.

To start setup, call `POST /api/v1/embeddings/local`. It returns `202` with the
same status payload, runs the same download and config checks as the CLI, saves
the setting, and reports the `restart` job state until the daemon restarts. To
turn search by meaning off while keeping saved provider settings (API
`0.132.0`), call `DELETE /api/v1/embeddings/local`. It returns `202` with the
status payload, writes `off = true` under `[search.embeddings]`, and reports a
`restart` job with `turning_off: true` until the daemon restarts (returning
`403` without daemon administration, `404` when setup is unavailable, and `409`
when a job is already active or search by meaning is already off). When
`can_restart` is true, a daemon administrator can call
`POST /api/v1/embeddings/local/restart`. That route returns `202` with an empty
body, keeps the job state at `restart`, sets `restart_in_progress`, disables
`can_restart`, and briefly disconnects all projects and clients. It returns
`404` if setup is unavailable, `403` if the caller lacks daemon administration,
and `409` if restart is unavailable or setup is not ready. You cannot trigger a
restart through the daemon switcher. For other daemons, run
`kata daemon restart` on the host or use your service manager. Afterward, if the
address changed, reopen `kata ui`, or sign in again to check indexing progress.

Setup is available only when no embeddings provider is configured and no setup
job is active. You need a local owner browser session, a bootstrap token, or a
static daemon token, along with a writable browser session manager when one is
present. The route returns `403` for other viewers and through the daemon
switcher proxy, `404` when setup is unavailable, and `409` while setup is
already running. Status reads are allowed through the switcher proxy.

## Getting the schema

The schema is committed at `api/openapi.yaml`, and you can regenerate it with
the `kata` binary:

```sh
kata openapi > openapi.yaml
```

`kata openapi` builds the document in-process from the daemon's route
definitions, so you do not need a running daemon or a database. The runtime
`/openapi.json` route stays disabled; the committed file and this command are
the supported ways to get the schema.

## Errors

Daemon API errors return an `error` object with a stable `code` and a readable
`message`. An optional `hint` suggests a next step, and optional `data` holds
structured details. When a `kata` command can trigger the error, the hint names
CLI commands and flags, such as `--force`, rather than request fields. Hints for
errors that only direct API calls can trigger may name request fields. In
scripts, branch on `code` instead of matching `message` or `hint`.

HTTP 429 with code `server_busy` means an upstream hub refused the request
because it is busy. The message names the hub. A `Retry-After` header, when
present, states when to retry.

HTTP 499 with code `client_closed` means the caller canceled the HTTP request
before the daemon finished answering (for example, disconnecting a held
federation watch or long poll). Deadlines, custom cancel causes, and real
server errors keep their own error status instead of returning `499`.

HTTP 503 with code `shutting_down` means Kata ended the request because it is
shutting down. A write that gets this response may already have been saved, so
check before you repeat it.

When Kata cannot find a project, the error looks like this:

```json
{"error":{"code":"project_not_initialized","message":"no .kata.toml ancestor and no git ancestor","hint":"run \"kata init --project <name>\" in the workspace root, or pass --project <name>"}}
```

`project_not_initialized` includes the looked-up name in `data` when the
message names it. For an unregistered Git alias, `data` also carries `project`:
the project the hint names.

| Request | `data` |
| --- | --- |
| An alias that points at an archived project | `alias` |
| Only a Git alias, not registered (the CLI in a git workspace with a remote, without `.kata.toml`) | `alias`, `project` |
| Only a local alias, not registered | `alias` |
| A project name that is not registered, from `--project`, `.kata.toml`, or a `name:` project selector, with or without an alias | `project` |
| A `start_path` whose `.kata.toml` names an unregistered project | `project` |
| A `start_path` in a git workspace whose alias is not registered | none |
| No `.kata.toml` and no git ancestor | none |

An unregistered Git alias whose derived project name is invalid returns HTTP
400 with error code `validation`.

```json
{"error":{"code":"project_not_initialized","message":"alias github.com/example/spoke-project is not registered","hint":"run \"kata init\": it attaches this workspace to the active project \"spoke-project\", or creates it if none exists","data":{"alias":"github.com/example/spoke-project","project":"spoke-project"}}}
```

The CLI keeps the hint in human, agent, and JSON errors. See
[agent output](agent-output.md#errors) for the stderr format.

On routes that take `{project_id}` in the path or as a `project_id` query
parameter, a missing ID returns `404 not_found`. An archived project that the
caller may read returns `404 project_not_found` with a hint naming
`kata projects restore id:<ID>`. A `project_not_found` response with a hint means
the project is archived; check whether a hint is present rather than parsing its
text.

```json
{"error":{"code":"project_not_found","message":"project not found","hint":"project docs is archived; run 'kata projects restore id:42' to bring it back"}}
```

You also get `project_not_found` without a hint in two cases:

- An issue-scoped credential requests an archived project.
- A caller without a principal on a lease, claim, or cron-job write route (on the
  local socket or using the daemon's own `[auth].token` over TCP) requests a
  missing ID, because those routes authenticate in the handler.

If the project access policy denies a caller, the daemon returns
`404 not_found`, the same as for a missing ID. If a host access controller
denies a caller, the caller gets `not_found` on most routes and never gets the
hint on any route.

On `/federation/` routes that a peer calls with its enrollment token, the daemon
checks the token against the project first, so a missing or archived project
returns `403 auth_invalid` without the hint. `federation/relay:disconnect` is an
exception: whenever the presented relay token matches, it revokes that token
even in an archived project, and otherwise it returns `404 not_found`.

When a spoke or relay forwards a lease action and the upstream rejects its
credential with `401` or `403 auth_invalid`, the client receives
`502 hub_credential_rejected`.

## Editing an issue safely

Issue rows track two independent revision counters:

- `revision` advances when an issue's status, owner, priority, metadata, labels,
  or links change (a link write advances both endpoint issues' revisions;
  replacing a parent also advances the old and new parent). Creating an issue
  with initial links advances each linked existing issue's `revision` once; the
  new issue starts at `1`. Read linked targets again before sending `If-Match`.
- `content_revision` starts at `0` on a new issue and advances when an edit
  changes the title or body.

Existing-issue write routes accept an optional `If-Match: "rev-N"` header
checked against `revision` in the same transaction as the write: `PATCH`
`/projects/{project_id}/issues/{ref}`, `POST` `.../actions/reopen`, `POST`
`.../actions/assign`, `POST` `.../actions/unassign`, `POST` `.../actions/priority`,
`POST` `.../labels`, `PATCH` `.../labels`, `DELETE` `.../labels/{label}`,
`POST` `.../links`, and `DELETE` `.../links/{link_id}` (in addition to
metadata patches, close, and move). Omit `If-Match` for an unconditional write.
An empty or malformed `If-Match` header returns HTTP `400` with code
`validation`. A stale `If-Match` returns HTTP `412` with code
`revision_conflict` and writes nothing, even when the requested write would be a
no-op. No-op writes with a matching `If-Match` return `200` without advancing
`revision`.

To guard title or body edits on `PATCH /projects/{project_id}/issues/{ref}`,
send the `content_revision` you read as `expected_content_revision`. You can
combine `If-Match` and `expected_content_revision` in the same request; the
daemon checks both in the write transaction, so a mismatch on either returns
HTTP `412` with code `revision_conflict` and writes nothing, including any
priority, owner, or link changes in the same payload. Omit
`expected_content_revision` to skip the content check, or send `0` for an
unedited issue.

## Recurrence timezones

When you create a recurrence with
`POST /api/v1/projects/{project_id}/recurrences`, use an IANA time zone such as
`America/New_York` or `UTC`:

```json
{
  "actor": "user-a",
  "rrule": "FREQ=WEEKLY",
  "dtstart": "2026-11-02",
  "timezone": "America/New_York",
  "template": {"title": "Weekly review"}
}
```

Creation, including attachment through `initial_issue_ref`, rejects the exact
value `Local` with HTTP 400 and error code `validation`, and changing another
timezone to `Local` with PATCH returns the same error. `Local` depends on the
daemon host, so moving the daemon could change the schedule's timezone.

Existing recurrences stored with `Local` continue to run and remain readable.
When you edit their schedule or template with PATCH, you may omit `timezone` or
echo `Local`. To make an existing schedule portable, update its timezone to an
IANA zone or `UTC` with PATCH. Every PATCH requires the current
`If-Match: "rev-N"` revision; stale requests return HTTP 412 with code
`revision_conflict`, including stale `Local` values. Other loadable timezone
names and aliases keep their existing behavior.

## What the schema is

The schema is a **per-release snapshot** of the daemon's current HTTP API. It
describes the routes and wire types as they exist at that commit and is useful
for client generation and review.

It is **not** a promise of a forever-stable API. Treat it as the contract for
the daemon version you generated it against, not a guarantee that a future
daemon accepts the same calls.

## Detecting the API version

The schema stores its version in `info.version` (`APISchemaVersion`), and
[`GET /api/v1/health`](#health-diagnostics) reports the same value at runtime as
`api_schema_version`:

```json
{
  "ok": true,
  "schema_version": 29,
  "api_schema_version": "0.23.0",
  "version": "1.4.2",
  "uptime": "5m0s",
  "idle_shutdown": {
    "timeout": "15m0s",
    "state": "armed",
    "deadline": "2026-08-17T17:15:00Z"
  }
}
```

`idle_shutdown` appears only when the process is an implicitly started,
owner-local daemon with an effective timeout. Its `state` is one of:

| State | Meaning |
| --- | --- |
| `armed` | No foreground request is active; `deadline` is the next eligible shutdown time. |
| `foreground` | Client work is active and the idle deadline is suspended. |
| `blocked` | The prior deadline elapsed, but already-admitted finite background work is still draining. |
| `stopping` | New work is no longer admitted and root shutdown has started. |

`deadline` is present for `armed` and `blocked`, and absent while foreground
work suspends the deadline or shutdown is already committed. Monitoring reads
of health, ping, and instance state do not reset the deadline.

The response includes three version fields that answer different questions:

| Field | Meaning |
| --- | --- |
| `api_schema_version` | The HTTP API contract version. It changes for breaking changes and for features that clients must check for. Daemons on the same version can still have different optional fields and endpoints. |
| `schema_version` | The database/storage schema version (`meta.schema_version`), an internal storage concern. |
| `version` | The daemon build version. |

Some request features have a minimum API version, such as the filters listed
below. Read `api_schema_version` before using one. Because versions increase in
semantic-version order, your client can compare the daemon's version against
that minimum. The check confirms that the daemon supports the feature, not that
every part of a generated client matches the daemon.

[Additive changes](#compatibility-expectations) don't get a version of their
own, so `api_schema_version` can't tell you whether the daemon has one. Accept
missing optional response fields, and handle errors from daemons that lack a
newer endpoint or request body field. An older daemon ignores a query parameter
it doesn't know, so you get a normal response. Generate clients from the schema
of your target release.

The first-party CLI checks `api_schema_version` before sending requests where an
older daemon could ignore a filter and return unfiltered rows. Status-filtered
`search` requires API `0.20.0`, label-filtered `search` and filtered
`ready --all` require API `0.8.0`, filtered `list --all` requires API
`0.9.0`, and reason-filtered `cron run list` and MCP `kata_cron_runs` require
API `0.102.0`. If the daemon is too old, the CLI stops before running the
filtered query and tells the operator to upgrade. `kata mcp serve` runs the
same check once at startup and requires API `0.11.0`, because its relationship
tools always send the pinned-target fields and its close-audit paging relies on
`event_id`. Status-filtered `kata_search` calls also check for API `0.20.0`
before project fanout. Paginated `kata_list` and explicit single-project
lexical `kata_search` require API `0.27.0`, and the CLI checks that same
version before using new list options or explicit lexical pagination.

The daemon rejects a `duplicate` or `superseded` close with a `400` `validation`
error if it would leave issues pointing at each other in a loop. For example, if
B is already closed as a duplicate of A, closing A as a duplicate of B fails. A
`dry_run` request returns the same error.

Close requests may include an explicit `transcript`. See the
[configuration reference](configuration.md#closing-session-transcripts) for
agent names, session IDs, and daemon API compatibility:

```json
{
  "actor": "agent-one",
  "reason": "done",
  "message": "Implemented the requested behavior and ran the focused tests.",
  "evidence": [{"type": "test", "command": "go test ./internal/example"}],
  "transcript": {
    "agent": "pi",
    "session_id": "00000000-0000-4000-8000-000000000001",
    "url": "https://agentsview.example/sessions/pi/00000000-0000-4000-8000-000000000001"
  }
}
```

`agent` is required and names the coding agent. `session_id` follows the session
ID rules in the configuration reference, and `url` is an optional absolute
HTTP(S) URL without credentials, a query string, or a fragment. For namespaced
imported archives, supply a verified locator. The daemon stores `transcript`
separately from evidence in the close event and does not fetch or verify the
chat. `agent` and `session_id` are part of retry identity, while `url` is not,
and the object stays intact in scoped responses and history. Automatic capture
is a [CLI client preference](configuration.md#closing-session-transcripts), not
daemon-side session discovery; see that reference for AgentsView compatibility.

From API `0.158.0`, `GET /api/v1/audit/closes` returns the stored `transcript`
on each close that recorded one. Supply `project_id` and optionally `issue`
(a short ID, qualified ref in that project, or issue UID) or `session`
(the exact, case-sensitive `session_id`). Encode `#` as `%23` in a query.
All filters apply together. The session filter matches across agents.
A malformed transcript is omitted and cannot match `session`.

A close stays in the project that recorded it. With `issue`, the response
includes the issue's closes from every project it has been in that the caller
can access. With `session`, it includes the session's closes from every project
the caller can access. Without either filter, it includes only closes recorded
in `project_id`. If the issue now belongs to a project other than `project_id`,
the row's `issue` field contains its current `project#short_id`.

The `actor` filter selects who closed the issue. Check the daemon version
before using these filters because older daemons can silently ignore them.

Starting in API `0.52.0`, close requests accept `transcript_selection` with
`project_id` and a required `record` flag. A recorded selection requires a
candidate `transcript`, while an opt-out can omit it. When you supply a
candidate, its agent and session identify keyed retries even when `record` is
false. A positive `project_id` binds the policy to that project, and if the
issue moved to another project, the daemon returns `issue_moved` before a fresh
close commits. For an unknown target, use project ID zero and omit the candidate
URL. The selection choice and URL do not change retry identity.

Guarded close requests check compatibility in the request itself rather than
with a separate health probe. Whenever you send `Idempotency-Key` or `If-Match`,
also send `retry_protocol: "close-v1"`. Current daemons require that marker, and
older daemons reject the unknown field before the close can run.
Choose a unique key for each close request. A receipt that carries
`actor_subject` replays only for the same host principal subject.

Starting in API `0.69.0`, a successful close can include
`parent_ready`, an issue reference for an open parent with no open children.
The field is omitted for retries, dry runs, unchanged closes, inaccessible
parents, and when the advisory lookup fails.

Closing an issue as a duplicate or superseded, or
previewing that close with `dry_run`, can include `successor` and `unblocked`.
`successor` is an issue reference for the replacement, which is still open.
`unblocked` lists references for the other open issues left with no open blocker.
The two fields always appear together. They are omitted for retries, unchanged
closes, and inaccessible issues, and when no issue is left without an open
blocker or the advisory lookup fails.

Starting in API `0.156.0`, a successful issue PATCH can include
`blocking_cycles`, which lists cycles of open issues completed by newly added
blocking links. Each `path` starts with the new link's blocker, then the issue
it blocks. Each issue blocks the next, and the last blocks the first.

The daemon checks after commit, so concurrent edits can change the result. It
reports at most one path per new link, and reports a cycle completed by two new
links once. Links that already existed and paths through closed or hidden issues
do not count. On a mounted host, the search skips issues in projects the host
denies, and the host must also authorize all reported projects together.

The daemon omits the field if it finds no cycle, a lookup or that authorization
fails, or the check takes more than one second. Creating a link with
`POST /api/v1/projects/{project_id}/issues/{ref}/links`, as the TUI does, skips
the check.

`api_schema_version` is **optional in the schema** even though current daemons
always send it. A version-detection field has to survive version skew, so a
client generated from a newer schema can still parse responses from an older
daemon that predates the field. Treat an **absent or empty**
`api_schema_version` as a daemon older than this field, not as a parse error.
Embedding hosts using `@kenn-io/kata-ui` must treat that state as incompatible
and refuse to render issue detail.

API contract versions advance independently of Kata release versions:

- Kata 0.28.0 includes API `0.153.0` (the changes from `0.131.0` through
  `0.153.0` below; `0.137.0`–`0.145.0` and `0.147.0`–`0.150.0` were skipped).
  `include_descendants` on UI snapshots requires `0.131.0`, turning off search
  by meaning (`DELETE /api/v1/embeddings/local`) requires `0.132.0`,
  `name_candidates` for same-named local repositories requires `0.133.0`,
  relay-offered root key transitions require `0.134.0`, `timed_claim_actor`
  status reporting requires `0.135.0`, rebuilt browser `transcript_url` history
  links require `0.136.0`, `docbank_config` health diagnostics require
  `0.146.0`, read-only identity tokens require `0.151.0`, look-alike create
  options and enriched candidates require `0.152.0`, and `from_title` /
  `to_title` on `selected.links` require `0.153.0`.
- Kata 0.27.0 includes API `0.130.0` (the changes from `0.109.0` through
  `0.130.0` below; `0.111.0` was skipped). Cross-project cron fleet reads and
  run filters require `0.109.0`, link server and relay refusal codes require
  `0.110.0`, `kata cron export --all` requires `0.112.0`, cron run pruning
  requires `0.114.0`, local cron runtime heartbeats require `0.115.0`, cron job
  latest-run filtering requires `0.117.0`, native recurring dispatch
  explanations require `0.118.0`, opt-in delivery status requires `0.119.0`,
  `kata notify --follow-up` requires `0.120.0`, closed-issue `successor` fields
  require `0.121.0`, streaming attachment SHA-256 verification requires
  `0.122.0`, upstream issue publishing requires `0.123.0`, web per-person token
  switching requires `0.124.0`, web Docbank setup requires `0.125.0`, close
  claim verification and local file evidence require `0.127.0`, separate cron
  `define` and `observe` grants require `0.128.0`, remote-derived project naming
  requires `0.129.0`, and web search-by-meaning snapshot reporting requires
  `0.130.0`.
- Kata 0.26.0 includes API `0.108.0` (the changes from `0.102.0` through
  `0.108.0` below). Structured cron run summaries (`cron_run_summary_v2`)
  require `0.102.0`, cron definition `updated_by` requires `0.106.0`, literal
  `argv` workflow steps (`cron_workflow_argv_v1`) require `0.107.0`, and
  reaping abandoned cron runs requires `0.108.0`.
- Kata 0.25.0 includes API `0.101.0` (the changes from `0.72.0` through
  `0.101.0` below). `If-Match` write guards require `0.75.0`,
  `kata notify --no-replace` requires `0.78.0`, replica cron execution policy
  requires `0.79.0`, daemon settings require `0.80.0`, cron pause and runtime
  requests require `0.91.0`, `skipped` cron runs require `0.92.0`, cron
  validation requires `0.94.0`, board closed-issue paging requires `0.96.0`, and live
  AgentsView run usage requires `0.100.0`.
- Kata 0.24.0 includes API `0.71.0` (the changes from `0.44.0` through `0.71.0`
  below). Direct-spoke hub semantic search requires `0.55.0`, held federation
  polls require `0.67.0`, atomic label swaps require `0.70.0`, and multiplexed
  federation event watches require `0.71.0`.
- Kata 0.23.0 includes API `0.43.0`. Local embeddings setup requires `0.42.0`,
  and MCP Events require `0.43.0`.
- Kata 0.22.0 includes API `0.41.0`, and Kata 0.21.0 includes API `0.40.0` (the
  changes from `0.32.0` through `0.40.0` below).
- Kata 0.20.0 includes API `0.31.0`. Bridge preflight checks for cross-project
  issue links require hub API `0.31.0`, and acknowledging a request in the TUI
  Attention inbox requires `0.13.0`.
- Kata 0.19.0 includes API `0.28.0` (the changes from `0.22.0` through `0.28.0`
  below). Timed claims require API `0.22.0`, move previews require `0.23.0`,
  close session references require `0.26.0`, paginated issue lists require
  `0.27.0`, and comment replies require `0.28.0`.
- Kata 0.18.0 includes the changes from `0.18.0` through `0.21.0`. Teammate
  comments require API `0.18.0`, issue-scoped credentials use `0.19.0`,
  status-filtered search requires `0.20.0`, and oldest-first lists require
  `0.21.0`.
- Kata 0.17.0 includes API changes `0.15.0` through `0.17.0`. Custom clients
  upgrading from earlier releases must send array fields as `[]` (or omit
  optional fields), use exact request field names, and accept empty response
  collections as `[]` or `{}`.

### Event type filters

With API `0.154.0` or newer, pass `type` and `exclude_type` on
`GET /api/v1/events`, `GET /api/v1/projects/{project_id}/events` (including
`issue=` history), and `GET /api/v1/events/stream`. Older daemons ignore
these parameters. Each value is a literal, case-sensitive prefix. Repeat
`type` or `exclude_type` for multiple prefixes. Omit `type` to include all
types; any matching `exclude_type` wins. Blank values return
`400 validation`. Filters never suppress reset signals.

For example, `?type=issue.&type=project.&exclude_type=issue.commented`
returns issue and project events except new comments (`issue.comment_edited`
still matches). To hide cron run events, use `?exclude_type=cron.run.`.

Resume global and project feeds with `next_after_id`, even on an empty page.
An unrestricted feed filters before applying `limit`. If no events match, the
cursor advances to the daemon's head at the start of the poll. Project- and
issue-restricted feeds check access before filtering and scan at most 1,000
events per poll. A page can be short or empty while later events still match,
so keep polling until `next_after_id` stops advancing.

When reconnecting to a stream, repeat the same filters with the last received
event ID.

### Issue event history

HTTP API `0.32.0` adds an `issue` query parameter to
`GET /api/v1/projects/{project_id}/events?issue={ref}` to return one issue's
history, filtered before the page limit is applied. Pass a short ID, a qualified
reference, or a full UID within the URL project as `ref`, and page through
results with `after_id` and `limit`. If you omit `issue`, the route polls the
project feed instead. Filtered history never returns `reset_required`: purging
another issue removes only events that name it, and the daemon omits events that
name an issue the caller cannot see. After a move, history includes events from
earlier projects only when the caller can access those projects. Scoped
credentials receive the same authorized history projection as issue detail.

For `issue=` history, `next_after_id` tracks the last event scanned for that
issue. Unrestricted readers scan only matching types. For project- or
issue-restricted readers, the daemon checks access before filtering, so
`next_after_id` advances over events omitted by scope or by the type filter.
If the scan finds no events, `next_after_id` stays at `after_id`.

Callers that the restore action would accept can read a soft-deleted issue's
history, including its `issue.soft_deleted` event. Pass the actor you would
restore as in the `actor` query parameter; an authenticated principal's own
actor takes precedence, as it does for restore. The same attributed write and
claim checks apply, so on a federated project only the claim holder can read the
history while another actor's claim is live. Every refusal (any API error below
500 other than a hub error), including an anonymous `--insecure-readonly`
caller, returns `issue_not_found`; 5xx errors, `federation_offline`, and
`hub_claim_failed` keep their status. When the daemon is embedded under a host
access controller, a soft-deleted issue's history always returns
`issue_not_found`. The daemon uses `actor` only with `issue=` on a soft-deleted
issue and ignores it otherwise.

`POST /api/v1/projects/{project_id}/issues/{ref}/actions/delete` records its
optional `reason` on the `issue.soft_deleted` event, so whoever reads that
history sees why the issue was deleted.

If you need close evidence, pass `include_effective_close_event_uid=true`. When
a visible native close currently supplies the issue's closed status, the
response includes `effective_close_event_uid`. The daemon chooses that event
using the same federation clock order as issue projection, so scoped clients do
not need the redacted origin identity or status transitions to pick evidence. If
no visible effective close exists, the field is omitted.

Every successful filtered response, including empty pages, returns the resolved
issue UID in `X-Kata-Events-Issue-UID`. Require this header on every page: older
daemons can ignore the `issue` query and return unfiltered project events. When
the header is missing or changes between pages, the TUI stops pagination and
prompts you to upgrade the daemon.

### Request contribution

Native issue and claim mutations accept an optional `X-Kata-Teammate` header
(1–64 ASCII letters, digits, dots, underscores, or hyphens, starting with a
letter or digit). An empty value suppresses contribution. After authenticating
the request, the daemon rejects an invalid handle with HTTP `400`
(`invalid_teammate`).

The daemon records valid handles as `attributed_teammate` in the raw JSON
payload of native issue and claim events before hashing, and preserves the
field in full and scoped issue history. It is display-only: it never changes
the accountable actor, comment `teammate`, issue metadata, inbox routing, or
idempotency keys. System writes, project/cron/snapshot mutations, imported
history, and background sync do not inherit request contribution. Retries keep
the committed event's attribution. Older daemons ignore the header with no
version preflight required; see the [CLI](cli.md) and [MCP](mcp.md) references
for client flags and tool inputs.

### Request session provenance

Issue mutations other than close accept an optional `X-Kata-Transcript`
header holding a JSON transcript of at most 1 KiB, for example
`{"agent":"claude","session_id":"00000000-0000-4000-8000-000000000001","project":"example-project"}`,
with an optional `url`. The daemon adds it as `transcript` to the
[listed content events](configuration.md#sessions-on-other-issue-events) before
hashing, when the payload has none. When the value names a `project`, the
daemon skips events in any other project; the project name is never stored. A
missing, malformed, oversized, or repeated header records nothing and the
request proceeds. The header is not part of idempotency, so a keyed retry keeps
the first committed session. Older daemons ignore it.

Responses to issue mutations other than close omit `transcript` from every
returned event (`event`, `original_event`, `events`, `replay_events`) while preserving the stored `content_hash`. The hash corresponds to the stored
event; read the full event from the events API.

### Version history

This table highlights notable changes. Marker history starts at `0.44.0`.

| Version | Change |
| --- | --- |
| `0.158.0` | Close audit rows include recorded transcripts and accept `issue` and `session` filters. |
| `0.157.0` | Claim the next ready issue in one request. See [Claim the next ready issue](#claim-the-next-ready-issue). Federation status can also report `history_starts_at`, when a direct spoke's copy of the project's history starts. |
| `0.156.0` | Issue edits can report open blocking cycles through newly added links in `blocking_cycles`. |
| `0.155.0` | Filter issue references by status before applying the result limit. |
| `0.154.0` | Filter event polls and streams by repeatable `type` and `exclude_type` prefixes. Older daemons ignore these parameters. See [Event type filters](#event-type-filters). |
| `0.153.0` | `GET /api/v1/ui/snapshot` reports `from_title` and `to_title` on `selected.links`, so a client can name a linked issue that its filters omit. Links elsewhere in the snapshot omit both fields. |
| `0.152.0` | Issue create accepts `lookalike_body: "ignore"`, which compares titles only with order-preserving unstemmed word overlap, and `lookalike_exclude_labels`, which leaves issues with those labels out of the look-alike check. An existing issue with the same normalized title, as the linked reference defines it, now matches whatever the bodies say, though a closed one does not cause a conflict unless its text is similar too, and a single ASCII word no longer matches without body overlap unless `lookalike_body` is `ignore`. A `duplicate_candidates` conflict lists its `candidates` by score, then last update, and each one adds `exact_title`, `status`, `closed_reason`, `owner`, `metadata`, `labels`, `holder`, and `close_message`. With `lookalikes: "report"` the create succeeds and returns the same list as `lookalikes`; combining it with `force_new` is a `validation` error. See [issue lifecycle](cli.md#issue-lifecycle) for the rule, including what counts as a word, and the fields. |
| `0.151.0` | Adds the token access level: `POST /api/v1/tokens` accepts `access: "read"`, token listings report `access`, and `GET /api/v1/instance` reports `auth.access`. Mutations made with a read-only token return `403 token_read_only`. See [Read-only tokens](#read-only-tokens). |
| `0.146.0` | Health diagnostics report Docbank configuration separately from key health. |
| `0.136.0` | Browser issue history events (`UIHistoryEvent`) include optional `transcript_url` on `issue.closed`, rebuilt against `[agentsview].browser_url` when recorded under `[agentsview].former_urls`. |
| `0.135.0` | Issue and lease status may report `timed_claim_actor`, the actor the hub assigns to a forwarded timed claim. |
| `0.134.0` | Relays can offer signed root key transitions to recover a restored hub. |
| `0.133.0` | `POST /api/v1/projects` accepts `name_candidates` for path-free init with a local alias and no `name`, and takes the first name no other repository holds. |
| `0.132.0` | Adds `DELETE /api/v1/embeddings/local` to turn off search by meaning. |
| `0.131.0` | `GET /api/v1/ui/snapshot` accepts `include_descendants` and returns `descendants`, so a client can nest the collection's subtrees without reading each child. |
| `0.130.0` | `GET /api/v1/ui/snapshot` reports `search_by_meaning` when its text search also lists meaning matches from every project. |
| `0.129.0` | `POST /api/v1/projects` accepts path-free init without `name` when a git alias is supplied: the daemon names the project from the remote, using a longer name when another remote holds the short one. |
| `0.128.0` | Adds owner-only `GET` and `PUT /api/v1/projects/{project_id}/cron/access` for separate `define` and `observe` cron grants, and the `access` object on cron capabilities reports the caller's effective grants. Older daemons do not enforce or report these grants. |
| `0.127.0` | Adds close-time claim verification (`confirmed`, `refuted`, `verify.required`), local file evidence (`file:<source>:<path>`), `GET /api/v1/projects/{project_id}/issues/{ref}/file-evidence`, and `verification`, `close_evidence`, and `close_event_uid` on issue `show`. |
| `0.126.0` | Federation `sync_retry` also reports downloads held by a hub-wide pause after a `429` or `503`, with `failures` 0 when the project made no attempt of its own. Every daemon on a shared PostgreSQL database reports the runner leader's `sync_retry` until the runner retries or the leader stops. |
| `0.125.0` | Daemon settings report the Docbank connection in `docbank`, and `connect_docbank` connects the Docbank on the daemon's machine and restarts the daemon. A relayed attachment request whose hub has no Docbank returns `docbank_hub_not_configured` in place of `docbank_not_configured`, so clients can tell which daemon to set up. |
| `0.124.0` | Saving daemon settings accepts `require_token_identity`, which switches the server to per-person tokens and restarts it. Send it without other settings. The server returns a `validation` error and tries to restore the old setting when its startup check fails with the setting. After the save returns, if the restart can't begin, the server tries to set `require_token_identity` back to `false` in `config.toml` and leaves other edits. If the restarted server fails to start, for example because its database is unreachable, the setting can stay `true`, and the next start uses per-person tokens. |
| `0.123.0` | Adds `POST /projects/{project_id}/issue-sync/{provider}/publish`, which creates an upstream object for an open native issue and attaches its mapping. `adopt` attaches a confirmed remote object instead, and `attempt` with `resolve_not_created` settles an inspected uncertain attempt. Issue sync status reports a retained attempt in `pending_publication`. |
| `0.122.0` | Attachment references include optional `sha256` (lowercase 64-hex content digest), and federated Docbank content reads accept optional `sha256` so every hop verifies origin content size and checksum while streaming. |
| `0.121.0` | Show, list and search responses carry `successor` for issues closed as duplicate or superseded. |
| `0.120.0` | Notification requests accept `scheduled_on`, which sets the issue's shared schedule in the same transaction as the request; the returned issue carries the resulting date in its metadata. Older daemons reject the field. |
| `0.119.0` | Cron job show and list accept `include=delivery` for a consistent native recurring delivery view. |
| `0.118.0` | Adds `GET /api/v1/projects/{project_id}/cron/jobs/{cron_uid}/dispatch` for native recurring dispatch explanations. |
| `0.117.0` | `GET /projects/{project_id}/cron/jobs/{cron_uid}` includes `last_run`, the job's latest run or `null`. Both `GET /projects/{project_id}/cron/jobs` and `GET /api/v1/cron/jobs` return `last_runs` and accept a repeatable `status` filter, including `never_ran`. Older daemons omit both fields and ignore the filter. |
| `0.116.0` | Comment, reply-link, event, and UI history responses include retained display contributors separately from routing teammates. |
| `0.115.0` | Adds `GET /projects/{project_id}/cron/runtimes` and `PUT /projects/{project_id}/cron/runtimes/{runtime_uid}` for local adapter heartbeats. |
| `0.114.0` | Adds `POST /api/v1/projects/{project_id}/cron/runs/actions/prune` to preview and prune old terminal cron runs in bounded batches, returning pruned and retained counts and resetting replicas on committed deletions. |
| `0.113.0` | Native issue and claim mutations accept `X-Kata-Teammate` (returning `400 invalid_teammate` after auth on bad handles) and record `attributed_teammate` in event payloads. Older daemons ignore the header. |
| `0.112.0` | `GET /projects/{project_id}/cron/workflows` names omitted [held legacy workflows](cron.md#held-legacy-workflows) in `held_workflow_uids`. `kata cron export --all` requires this version. |
| `0.110.0` | Link writes refused because one project is a spoke and the other is not a spoke of the same hub return `409 link_server_mismatch` with `data.spoke_project` and `data.other_project`; link writes refused by a relay boundary return `409 relay_link_unsupported`. Both were `federated_read_only` before. See [Adopting an existing project](../operations/federation.md#adopting-an-existing-project). |
| `0.109.0` | Adds `GET /api/v1/cron/jobs` and `GET /api/v1/cron/runs` across active authorized projects. Both run lists accept `reason` plus repeated `status`, `issue_uid`, `executor_label`, `teammate`, and `since` filters and echo them in `filters`; fleet responses label referenced projects. A cursor outside the selected history returns `404 not_found`. See [cron fleet reads](cron.md#read-cron-across-projects). |
| `0.108.0` | Adds `POST /api/v1/projects/{project_id}/cron/runs/{run_uid}/reap` so operators can record an `unknown` outcome for abandoned running runs under their own attribution. |
| `0.107.0` | Cron workflow steps accept `kind: "argv"` with a literal `argv` string array, gated by event feature `cron_workflow_argv_v1`. See [Workflow definitions](cron.md#workflow-definitions). |
| `0.106.0` | Cron job and workflow responses include nullable `updated_by`, the actor of the winning definition event. Older daemons omit the field. |
| `0.102.0` | Cron run summaries accept `reason`, `trigger`, `usage`, `steps` and `log_ref`. `GET /projects/{project_id}/cron/runs` accepts `reason`; older daemons ignore this query. |
| `0.101.0` | `GET /api/v1/embeddings/local` can report `indexing.cause` while indexing fails. |
| `0.100.0` | Read live cron run usage, discover the configured usage source in cron capabilities, and inspect AgentsView status in doctor diagnostics. See [live run cost](cron.md#live-run-cost). |
| `0.99.0` | `GET /api/v1/ui/folders` lists the subfolders of an absolute or `~`-relative `path` for local web sessions, so the browser can pick a repository to link; other sessions get `403 web_local_operation_forbidden`. Project init responses can include a `warning` when the daemon cannot add `.kata.local.toml` to `.gitignore`. |
| `0.98.0` | Federation peers advertise `relay_receipt_revision_v1` before sending revised signed receipts. Older peers pause at a revised receipt until they upgrade. |
| `0.97.0` | Cron run summaries accept bounded agent session evidence (`sessions`) and an incomplete marker (`sessions_incomplete`). |
| `0.96.0` | `GET /api/v1/ui/snapshot` accepts `closed_limit` and returns `closed_total`, so a board can page closed issues; collection issues carry `comment_count`. |
| `0.95.0` | Adds advisory `staleness` to running cron runs returned by list and show reads. |
| `0.94.0` | Adds read-only `POST /projects/{project_id}/cron/jobs/validate` and `/projects/{project_id}/cron/workflows/validate` for unsaved definitions and hypothetical next fires. CLI and MCP job/workflow validation require this version; older daemons produce an upgrade message. See [Validate before saving](cron.md#validate-before-saving) for stages and write-authority limits. |
| `0.93.0` | Federation status carries `reconciliation` for a configured mapping that is pending or conflicted. The reconciliation error categories add `provider_failed`. |
| `0.92.0` | Cron run lists accept a repeatable `status` filter, and cron runs can have the `skipped` status. |
| `0.91.0` | Pause and resume cron jobs and projects, discard missed runs on resume, and submit runtime run and cancel requests. Cron capabilities and job lists include `controls` and `project_pause`; job reads include `passover`. |
| `0.90.0` | Adds `GET /api/v1/projects/{project_id}/notifications/actor` so project readers can resolve the effective notification actor for a project. |
| `0.89.0` | Adds `GET /projects/{project_id}/cron/runs/stats` for bounded retained-run statistics. |
| `0.88.0` | Import GitHub issues from the browser. |
| `0.87.0` | Federation status adds structured `last_hub_errors` entries with each hub's `code`, `message`, `hint`, and `data`, omitted when `omit_errors=true`. |
| `0.86.0` | Read locally retained cron job and workflow definition history. |
| `0.85.0` | Local embeddings status reports the configured endpoint, model, and dimensions. |
| `0.84.0` | Close events can include the host principal subject. |
| `0.83.0` | Federation claim requests accept `queued_age_seconds` to account for time spent waiting to reach the hub. |
| `0.82.0` | Federation `sync_retry` reports hub errors 500, 502, and 504, and sets `http_status` to 0 when the hub gives no answer. |
| `0.81.0` | Federation polls return `409 federation_cursor_ahead` when the spoke's cursor is ahead of the hub's history. |
| `0.80.0` | Daemon administrators can read and update the default time zone and backup schedule at `/api/v1/daemon/settings`; a save applies without a restart. The health response advertises `default_timezone` for clients creating repeats. |
| `0.79.0` | Cron capabilities include the daemon-local replica execution policy. New ineligible run observations return `403 cron_execution_not_enabled`; existing-run updates and replicated ingest remain available. |
| `0.78.0` | Notification requests accept `replace: false`, which refuses with `409 notification_held` while the recipient holds a request. The check applies only on the daemon that handles the request; it does not coordinate writes on separate writable federation spokes before sync. |
| `0.77.0` | `GET /api/v1/projects` accepts `include=aliases` (combinable with `stats` and `archived`) to return each active project's aliases in one request. |
| `0.76.0` | Adds `getCronJobInputs` to resolve declared cron inputs and diagnostics. |
| `0.75.0` | Existing-issue write routes (edit, reopen, assign, unassign, priority, labels, and links) accept an optional `If-Match: "rev-N"` precondition header; priority, label, and link changes (on both endpoints, including initial links on issue creation) advance `issues.revision`. |
| `0.74.0` | Direct-spoke ingest (`POST /api/v1/projects/{project_id}/federation/events:ingest`) accepts optional `partial_not_enrolled=true` and returns optional `refused_events` for events touching issues in unenrolled projects (plus intra-batch dependents) while accepting unrelated events in the same batch. |
| `0.73.0` | `POST /api/v1/projects/{project_id}/issues/{ref}/actions/delete` records its `reason` on the `issue.soft_deleted` event. |
| `0.72.0` | Forwarded hub requests report busy refusals as `429 server_busy` and preserve `Retry-After` hints. |
| `0.71.0` | Federation event watches hold one request for many projects; event polls advertise `X-Kata-Federation-Watch-Max`. |
| `0.70.0` | Added `PATCH /api/v1/projects/{project_id}/issues/{ref}/labels`, which applies `add` and `remove` label lists in one transaction and answers with the issue's resulting `labels`. |
| `0.69.0` | Close responses can include a `parent_ready` issue reference. |
| `0.68.0` | Rejects priority labels (`p0` through `p4` and `priority:` prefixes) on label add, issue create, and recurrence template writes. |
| `0.67.0` | Federation event polls accept `wait` and advertise `X-Kata-Federation-Poll-Wait-Max`. |
| `0.66.0` | Federation search accepts `auto` and reports its effective mode, matched fields, and any fallback reason. |
| `0.65.0` | Exposes the effective close event in selected task snapshots. |
| `0.64.0` | Routes shared-project attachments to their Docbank origin. Attachment references can include `origin`; the UI attachment capability is enabled when the daemon has a local Docbank or any enabled spoke binding. A disabled spoke rejects uploads and links with `503 federation_offline`, even when it has a local vault. Federation peers advertise `docbank_origin_v1` before receiving origin references. |
| `0.63.0` | Browser issue reference resolution accepts a project name or UID and qualified references without a project ID. |
| `0.62.0` | Federation peers advertise `relay_cross_links_v1` in `X-Kata-Event-Features`. A common root can link issues across projects with a shared relay audience. Relays check access to each referenced project they can resolve before releasing events or checkpoints, and pause for older peers with `409 unsupported_event_features` at crossing links or links with unresolved endpoints. An unresolved endpoint may belong to another project. |
| `0.61.0` | Federation status reports the runner retry schedule for a refused or unavailable spoke binding. |
| `0.60.0` | Enrollment join instructions use the signing hub's external URL and include signing key placeholders. |
| `0.59.0` | Schedule and deadline civil dates and times accept an explicit `[Zone]` suffix. |
| `0.58.0` | `GET /api/v1/projects/{project_id}/events` accepts `actor` so callers who may restore a soft-deleted issue can read its history. |
| `0.57.0` | Cron run rows carry `job_name`, `workflow_name` and `issue_short_id`, resolved when read; deleted jobs, workflows and issues still name their runs. |
| `0.56.0` | Direct-spoke ingest returns `403 federation_project_not_enrolled` instead of `403 auth_invalid` when pushed work touches an issue whose current project has no matching push enrollment for the spoke and actor. The message names the issue but not the project, which the spoke has not joined. |
| `0.55.0` | `GET /projects/{project_id}/federation/search` lets a direct spoke ask its hub to answer a search by meaning over a shared project. |
| `0.54.0` | `GET /api/v1/docbank/probe` makes one read-only request to Docbank and reports whether it answered and accepted the daemon's key. |
| `0.53.0` | Issue responses carry `content_revision`, which moves when a title or body edit changes the text. `PATCH /projects/{project_id}/issues/{ref}` accepts `expected_content_revision`; a different current value returns 412 `revision_conflict` and writes nothing. Older daemons reject the unknown field. |
| `0.52.0` | Close requests accept project-bound transcript selection and retain candidate session identity for keyed retries. |
| `0.51.0` | Signed federation requests return `503 signing_warming` with `Retry-After: 5` while replay protection warms up. |
| `0.50.0` | A hub that requires signing and the restricted ingress answer requests without signature headers with `428 hub_signing_required` instead of `401 signature_invalid`. A request with only a digest follows the unsigned path, including when signing is optional. |
| `0.49.0` | `GET /api/v1/projects/resolve` resolves a project by name for readers. Project federation status accepts `omit_errors=true` to withhold diagnostic error text. |
| `0.48.0` | Project federation status accepts `compact=true` to omit relay checkpoint capacity measurement. |
| `0.47.0` | Attachment uploads accept `reuse_existing`. Reuse on uploads and links returns `attachment_invalid` when the daemon cannot read an existing reference. |
| `0.46.0` | Federation ingest responses add optional `superseded_event_uids`, the adoption snapshots the hub did not store. |
| `0.45.0` | Adds `POST /api/v1/embeddings/local/restart` to restart the daemon after local embeddings setup. Older daemons do not serve this route. |
| `0.44.0` | Attachment routes return `503 docbank_key_unavailable` instead of `502 docbank_unauthorized` when the daemon cannot resolve its own Docbank key. Health diagnostics add a `docbank` block. |
| `0.43.0` | Adds the daemon-owned MCP Events routes `POST /api/v1/mcp-events/list`, `POST /api/v1/mcp-events/subscribe`, `POST /api/v1/mcp-events/unsubscribe`, and `GET /api/v1/mcp-events/subscriptions` (status). Subscribe and unsubscribe arguments name either a non-empty `project_uids` list or `all_projects: true`. Failures return an `mcp_events` error whose `data` carries `mcp_code` and `mcp_data`. Older daemons do not serve these routes. Both issue list routes accept `compact=true`. |
| `0.42.0` | Adds daemon-wide local embeddings setup and status at `GET` and `POST /embeddings/local`, and the `X-Kata-Embeddings-Configured` search response header. |
| `0.41.0` | Adds `sort=priority` to both ready routes. `kata next` and MCP `kata_next` request one priority-ordered row; older daemons retain the full-queue fetch and client-side selection. |
| `0.40.0` | Issue history accepts `include_effective_close_event_uid=true` and returns the visible native close event that currently supplies the issue's closed status. |
| `0.39.0` | `POST /projects/{project_id}/issues/{ref}/attachments/links` accepts `reuse_existing=true` to reuse the smallest existing attachment reference for the resolved Docbank version, creating one if none exists. Omission keeps creating a new reference. |
| `0.38.0` | Publishes `POST /projects/{project_id}/issues/{ref}/attachments/links`, which saves a reference to an existing Docbank file version without uploading its bytes. `kata docbank attachments link` refuses older daemons. |
| `0.37.0` | `POST /projects/{project_id}/recurrences` accepts `If-Match: "rev-N"` with `initial_issue_ref`; a different issue revision returns 412 `revision_conflict` and writes nothing. An empty `If-Match` returns 400. Older daemons ignore the header. |
| `0.36.0` | Issue list rows, show output and ready rows carry `scheduled_on_date` and `deadline_on_date`, the `scheduled_on` and `deadline_on` metadata as `YYYY-MM-DD` calendar dates, each omitted when its key is absent or its value cannot be read. Older daemons omit both fields. |
| `0.35.0` | Moves include the issue subtree by default; `single` keeps the move to one issue. `X-Kata-Project-Scope` narrows requests to fixed projects and is enforced in the transaction, including historical issue references. Older daemons do not enforce this header. |
| `0.34.0` | Close transcripts accept agent names beyond Claude Code and Codex, with non-UUID session IDs for those agents. Claude Code and Codex session IDs remain UUIDs. |
| `0.33.0` | Publishes the issue attachment upload and content routes, and UI capabilities include `attachments` when the daemon has Docbank configured. Older daemons omit the field. |
| `0.32.0` | Project event polling accepts an `issue` filter and acknowledges the resolved subject in `X-Kata-Events-Issue-UID`. |
| `0.31.0` | Project federation metadata accepts optional `relay_protocol_version=1` to check existing cross-project issue links before relay enrollment. It returns `409 relay_cross_project_links` with a remedy, or sets `relay_links_checked` when the check passes. Bridge connect returns `hub_links_checked` and preserves this conflict. Older daemons ignore the parameter. |
| `0.28.0` | Comments accept typed replies through `reply_to`, `kind`, and `force`. Issue detail supports `thread`, `inbound`, `kind`, and `since` selectors and includes comment handles, reply targets, backlinks, and edit timestamps. |
| `0.27.0` | Adds filter-bound creation cursors, `complete`, optional filtered `total`, `priority=none`, and repeatable `project_ids` to issue listing. Explicit lexical search with `sort=oldest` supports continuation beyond the ranked candidate cap. |
| `0.26.0` | Close requests accept optional transcript provenance, stored alongside evidence in close events and retained in scoped history and retry receipts. |
| `0.23.0` | Added transactional move previews with the optional `dry_run` request field. Preview responses omit `new_short_id` until a move allocates the target ID. Generated clients now type `new_short_id` as optional; read `issue.short_id` for the issue's current short ID. |
| `0.22.0` | Added temporary assignments: claim requests accept `ttl_seconds`, claim responses return ordered `events`, issue projections include `assignment_expires_on`, and assignment renewal and expiry have distinct event types. |
| `0.21.0` | Added optional `sort=oldest` to both issue-list routes. Matching rows are ordered by `created_at` ascending and `id` ascending before `limit`; omission preserves each route's default. |
| `0.20.0` | Added optional `status=open` or `status=closed` to project search. Omission searches both statuses; explicit empty values are invalid. The predicate applies to lexical candidates and canonical semantic hits before result limits. |
| `0.19.0` | Added issue-subtree token scope and expiration, capability discovery, and redacted credential lifecycle state with a server observation time. Health storage, embedding, and federation diagnostics are optional and depend on caller authority. |
| `0.18.0` | Comments accept optional `teammate` attribution and preserve it in responses and retry fingerprints. |
| `0.17.0` | Create issue, edit issue, create comment, and add label accept a numeric project ID or `name:<project>` in the project path. Optional alias headers use alias-first resolution. Successful responses include `X-Kata-Project-Name`. Generated clients represent these four path parameters as strings. |
| `0.16.0` | Ordinary API array fields are non-null. Empty and nil Go slices serialize as `[]`, generated clients omit `null` from ordinary array types, and requests reject `null` for those arrays. JSON object member names are case-sensitive. |
| `0.15.0` | Added close idempotency and revision headers, the `close-v1` request marker, and retry receipt fields. |
| `0.14.0` | Added `external` close evidence with its required `account` field. |
| `0.13.0` | Added optimistic revision guards to issue and project metadata patch requests. |
| `0.12.0` | Added the optional `idle_shutdown` health block for effective auto-start idle shutdown state and capability discovery. |
| `0.11.0` | Added optional `to_project_uid` on create-time initial links and `expected_project_uids` on edit link deltas so clients can pin resolved relationship targets to immutable project identities inside the mutation transaction. Close-audit rows gain a required `event_id` (stable pagination cursor) and optional `parent_uid`. |
| `0.10.0` | Added the repeatable `issue_uid` query parameter to UI references so embedding hosts can hydrate summaries by stable issue UID. |
| `0.9.0` | Added owner, label, exclusion, and metadata filters to the cross-project issue list. Global list rows now include `project_name`. |
| `0.8.0` | Added repeatable `label` and `exclude_label` query parameters to project-scoped search. It also identifies daemons that support filtered global ready queries. |
| `0.7.0` | Added transactional federation enrollment rotation, idempotent replay semantics for caller-supplied enrollment tokens, and the optional `federation_config` health block used by startup reconciliation. |
| `0.6.0` | Ready responses now return fully hydrated issues. Project-scoped ready rows are `IssueOut` instead of the slimmer `Issue` projection, and global ready rows (`ReadyGlobalIssueOut`, renamed from `ReadyGlobalIssue`) embed `IssueOut` plus `project_name`, so both gain `labels`, `qualified_id` (required), link peers (`parent`, `blocks`, `blocked_by`, `related`), `blocked`, and `child_counts`. Clients regenerated from the schema see the new component name; the shipped Go client keeps `ReadyGlobalIssue` as a deprecated alias. |
| `0.5.0` | Added metadata patch endpoints for issues and projects, issue create metadata, and metadata-key filters on project issue lists. Generated clients can patch metadata with `If-Match` revisions, send initial metadata in create requests, and request selected metadata keys with the `meta` query parameter. |
| `0.4.0` | Added semantic-search response mode metadata and embeddings health fields. Search responses now always include the effective `mode`; configured daemons may also report sanitized embedding reconciler status from `/health`, including backlog and provider HTTP status without raw provider diagnostics. |
| `0.3.0` | Moved the author identity rewrite endpoint from `POST /api/v1/projects/{project_id}/federation/rewrite-author` to `POST /api/v1/projects/{project_id}/actions/rewrite-author`. The operation is project current-state hygiene rather than a federation command, so generated clients should use the project action route. |
| `0.2.0` | Removed `links[].project_id` from link projections. Links are now project-independent edges that may span projects, so a single `project_id` no longer describes a link. `links[].from` and `links[].to` (and the edit response's `changes` block peers) gain `project` and `qualified_id`, always populated. `IssueOut.parent_short_id` is replaced by `parent` (a `LinkPeer` object with all four fields). The cross-project link feature lands across this version. Event payloads are unchanged: a cross-project link mutation currently emits its event in the subject issue's project only (mirrored peer-project events are planned). |
| `0.1.0` | Initial published contract. |

The `0.16.0` wire format uses Go's JSON v2 defaults. Along with non-null slices,
nil maps encode as `{}`, the daemon rejects duplicate object member names and
invalid UTF-8, and struct field names are case-sensitive. JSON object member
order is unspecified. Request schemas still control unknown request members and
reject them on strict request objects.

## Health diagnostics

An unauthenticated `GET /api/v1/health` returns liveness and version fields.
`db_path`, `embeddings`, `docbank`, `federation_config`, and `root_signing` are
optional diagnostics that the daemon includes when configured. From API
0.146.0, `docbank_config` is always included, even when Docbank is unconfigured.
These diagnostics are only available to daemon-owner credentials and genuine
owner-local transport. Public remote probes and scoped credentials do not
receive them. An explicit scoped bearer stays scoped even over loopback, and an
invalid bearer returns an authentication error. Your client must handle the
public response without those fields. `idle_shutdown` keeps its availability
rules from above.

`root_signing` appears only when the daemon cannot sign root receipts for a hub
project it roots:

| Field | Meaning |
| --- | --- |
| `key_file` | Path of `federation-root.key` on the daemon host. |
| `key_loaded` | Whether the daemon holds a usable signing key. |
| `key_problem` | Why no key is loaded, such as `key file is missing`. |
| `projects` | Hub projects whose pin the loaded key cannot satisfy. Signed writes to them return `409 root_signing_key_unavailable`. |

From API 0.146.0, `docbank_config` reports the daemon's configuration without
starting or contacting Docbank. Its `state` is `unconfigured` (`configured: false`),
`local` (runtime discovery) or `remote` (a configured URL). Both configured
modes report `configured: true` even when Docbank is unreachable. An absent
block means the mode is unknown.

`docbank` appears when `[docbank]` names a key source. When `local = true` and
no `url` is set, the key comes from the local Docbank's runtime record and the
block is absent. On each health request, the daemon resolves its key source
without contacting Docbank (use the [Docbank probe](#docbank-probe) to check
live connectivity):

| Field | Meaning |
| --- | --- |
| `credential` | `ok` when the key resolves, otherwise `missing`. |
| `credential_source` | The source that failed, `file` or `env:<NAME>`; absent when `ok`. |
| `credential_reason` | Why that source cannot supply a key; absent when `ok`. |

`GET /api/v1/federation/status` adds `root_signing_key` (`available` or
`unavailable`) to every hub project the daemon roots, and adds
`relay_checkpoint_bytes` and `relay_checkpoint_capacity_bytes` to each rooted
project that has a live relay enrollment. Those checkpoint fields show the
estimated size of the signed reset checkpoint the root would build now and the
capacity limit that refuses new relay enrollments and resets once exceeded. If
the measurement fails, the project includes `relay_checkpoint_error` instead of
the size fields, and the rest of the response is unaffected.

A project pulled directly from a hub includes
`history_starts_at`, the time the spoke's copy of the project's history starts.
The field is absent for hubs, relay spokes, and spokes that have not pulled the
project yet.

A spoke's `last_error` is display text: each hub error response in it reads
`code: message`. Starting with API 0.87.0, `last_hub_errors` lists those hub
responses in order, each with the hub's `code`, `message`, and any `hint` and
`data`. Match on `code`, such as `auth_invalid` for a credential the hub no
longer accepts, instead of parsing `last_error`.

To skip relay checkpoint capacity measurement while keeping diagnostic errors,
call `GET /api/v1/projects/{project_id}/federation/status?compact=true`.
Starting with API 0.49.0, you can also pass `omit_errors=true` to withhold
sync, held-batch, embedding, and relay checkpoint error text, including
`last_hub_errors`. In that mode, `has_sync_error` shows whether a non-empty
sync error exists while status facts stay intact. Omit `omit_errors` when you
want the full diagnostic.

`POST /api/v1/federation/root-keys/{project_name}/repin` is owner-only. It pins
that hub project to the daemon's loaded root signing key and creates the key
file if it is missing. The request body accepts `preflight`,
`previous_key_file` (an absolute path on the daemon host that requires
daemon-owner transport or token), and `strand_relays`. The response reports
`status` (`ready`, `current`, `pinned`, `repinned`, or `rotated`), `method`
(`none`, `pin`, `signed_rotation`, or `unsigned_repin`), `key_file`,
`creates_key_file`, `key_id`, `previous_key_id`, `active_relay_enrollments`,
and `consequence`. Calling it on a project this daemon does not root returns
`409 root_key_not_local`, and a previous key that does not match the pin
returns `409 root_signing_key_mismatch`. An `unsigned_repin` while
`active_relay_enrollments` is above zero returns
`409 root_repin_strands_relays` unless `strand_relays` is true. See
[Root signing key](../operations/federation.md#root-signing-key).

### Docbank probe

`GET /api/v1/docbank/probe` (API 0.54.0) sends one authenticated read-only
request to Docbank and reports the result. It answers the same callers that
receive the `docbank` block in health, and returns `404 not_found` to everyone
else as well as when `[docbank]` has no key source (including `local = true`).
If the key does not resolve, the daemon sends nothing and returns
`503 docbank_key_unavailable`, matching the attachment routes. The request
times out after five seconds, and the result is advisory:

| Field | Meaning |
| --- | --- |
| `reachable` | Docbank answered. |
| `key_accepted` | Docbank answered with a 2xx whose body is a folder with an id and directory type, so it accepted the key. `false` when it answered `401` or `403`, answered with another error, answered with a body that is not Docbank's, or was not reached. |
| `http_status` | Docbank's status when it answered with an error; absent otherwise, including when it answered `200` with a body that is not Docbank's. |

## Project access

Team visibility and credential-bound relay enrollment require Kata 0.19.0 or
later.

### Project visibility

Ordinary identity credentials can read, write, and administer a project when
its visibility is `all`, or when their authenticated actor belongs to any team
assigned to a project with visibility `teams`. That rule includes archived
projects: `GET /api/v1/projects?include=archived` lists the archived projects
the credential can access. If a project is restricted to teams and has no teams
assigned, ordinary credentials cannot access it. The system project is
administrative state. Requests with no proxy identity and anonymous clients see
only unrestricted projects, and a request-supplied actor grants no team
membership. Explicit tokenless private-network writes stay limited to
unrestricted projects.

Project access applies across direct references, collections, search
candidates, counts, graphs, relationships, audit events, and browser snapshots.
Unauthorized references return a generic `404`, including references sent in
request bodies. Project access intersects issue-subtree and hosted grants.
Writes, including purge and merge, recheck the current state of the issue or
projects inside their transaction.

### Requests during access changes

Before sending a read or write response, the daemon rechecks project access. It
withholds the response and returns `404` if the caller lost access to one of
the projects admitted for the request, or if an issue the request read (for a
list, a preview, a reload after a commit, or a plain show) now sits in a
project the caller does not hold. For an event page, digest, or issue history,
that check covers every issue its events name: the subject, the related issue,
and any issues in the payload. A write that committed stays committed even when
its response is withheld. Check current state before retrying: a `404` after an
access change does not prove the write failed. Unrelated changes, such as a new
team, a new project, an issue move elsewhere, the deletion of an issue the
request read, or a project that the request itself merged or purged away, do
not affect an in-flight request. Archiving a project does not remove access
from its holders, so an issue linked to a peer in an archived project remains
readable.

An open event stream picks up projects created or restored after it connected,
including one created while the stream was being admitted. The stream closes
when the caller loses an admitted project, or gains a project whose creation or
restore the stream has already passed or is inside the batch it is delivering;
the client then reconnects and reloads. Before sending each frame, the stream
rechecks that frame's event against the caller's current projects. If the
event's issue, or an issue it references, now sits in a project the caller does
not hold, the stream sends `sync.reset_required` at that event's ID instead of
the frame and closes, regardless of the credential's issue scope. Browser cache
validators include the principal and policy revision.

### Administration

Project administration follows project access. Any credential that can access a
project can rename it, archive it (`DELETE /api/v1/projects/{project_id}`),
restore it, purge it, detach its aliases, purge its issues, rewrite its author
identities, prune its old cron runs, and enable, disable, inspect, or run its issue sync. Merging
requires access to both the source and target projects. Every operation rechecks
access to all projects it names inside its transaction.

Daemon-owner credentials keep administration that reaches beyond a single
project: listing, creating, and revoking tokens; managing teams and project
visibility; reading diagnostics; managing federation status, replica creation,
bridges, and the enrollment catalog; and configuring root signing keys. Token
administration stays owner-only because a credential that could mint a token
for another actor would inherit that actor's team access.

### Relay enrollment

Ordinary user credentials may create a credential-bound relay enrollment (by
sending `relay` in the request) for an authorized project. Use
`relay.rebind_parent` to re-attach an existing relay grant to a live
same-account credential while keeping its transport token; the enrollment
rotation route refuses account tokens, so a relay grant is never rotated.
Attempting a legacy project grant with an account token returns
`403 federation_enrollment_requires_relay` regardless of
`[auth].require_token_identity`, because a legacy grant would outlive that
token. An all-project grant requires owner authority and returns
`404 not_found` to anyone else. If a relay enrollment's handshake advertised a
root key that was replaced before the grant committed, the daemon returns
`409 relay_root_changed`; the peer enrolls again and receives the current key. If
a project's signed reset checkpoint would exceed the 64 MiB relay checkpoint
capacity, relay enrollment returns `409 relay_project_too_large` with the
measured size in the message and creates no grant. Purging unused issues can
shrink the checkpoint, though permanent receipts set a floor that purge cannot
remove; see
[Relay checkpoint capacity](../operations/federation.md#relay-checkpoint-capacity).
Enrollment transport checks the actor bound to its authenticated credential
against current project access and cannot claim team authority from an event's
source labels.

If project policy hides at least one project from a principal, or if its token
is limited to an issue subtree, the browser gateway hides configured daemon
targets from that principal. For that principal, the daemon roster omits
non-local targets, and proxied requests return `403` with code
`project_authority_not_delegated` before the gateway contacts the target. A principal that can see every project
keeps the configured targets under the ordinary gateway rules, and daemon-owner
credentials are never limited this way. Project delegation across the browser
gateway requires a separate protocol.

An ordinary account token may also include `expires_in_seconds` without
`scope`. The lifetime must be positive and within the server's duration range.
The token keeps its account authority until it expires; omitting the field or
passing zero keeps the existing non-expiring ordinary credential.

## Read-only tokens

`POST /api/v1/tokens` accepts `access`, either `write` (the default) or `read`:

```json
{ "actor": "viewer-1", "name": "laptop", "access": "read" }
```

A read-only token reads what its account can read, except a deleted issue's
history view and connector administration, and cannot change issues, projects,
tokens or settings. It reads issues, comments, events, the event stream,
issue-sync status, and the UI snapshot. The `?issue=` history of a deleted
issue stays limited to callers who could restore it. For a token without an
issue scope, the global and project event feeds, their stream and the MCP
`kata_events` tool carry every event of a readable project, deleted issues'
included, as they do for any reader of the project. Connector administration
stays refused even with `allow_identity_connector_administration`. Every
request that changes an issue, project, token or setting returns
`403 token_read_only`; MCP write tools stay listed and fail the same way. Besides
reads, the token may resolve projects and make two requests that change none of
these: MCP event subscriptions, whose inbox-change pings carry no issue or
project content, and anonymous usage telemetry. It resolves a project by name, alias, or `start_path` (including a
`.kata.toml` workspace) without attaching an alias or repairing `.kata.toml`.
The access level is fixed when the token is
created. A token created read-only is stored so that a daemon from before this
release cannot authenticate it, including after a backup restore. Creating a
read-only token requires identity mode; otherwise the request returns
`409 token_identity_mode_required`.

Token rows include `access`. `GET /api/v1/instance` reports `auth.access` for a
database-backed token, and reports `web_ui_capabilities.writable` as `false`
for a read-only one. A browser session signed in with a read-only token keeps
the existing browser `403 read_only` code for refused mutations, and a
read-only issue-scoped token keeps `403 scoped_operation_forbidden` outside its
subtree. Federation connect refuses a read-only hub token with
`409 hub_readonly`, as it does a read-only listener.

## Issue-scoped credentials

`POST /api/v1/tokens` accepts `scope` and `expires_in_seconds` together:

```json
{
  "actor": "worker-a",
  "name": "worktree-a",
  "scope": {
    "kind": "issue_subtree",
    "project_uid": "01J00000000000000000000002",
    "root_issue_uid": "01J00000000000000000000001"
  },
  "expires_in_seconds": 14400
}
```

`scope.kind` is fixed to `issue_subtree`, both UIDs must identify an active
issue in its active project, and `expires_in_seconds` must be a positive whole
number of seconds within the server's duration range. The server calculates the
deadline. You need identity mode and token-administration authority to mint a
scoped token, and calling this on a spoke project returns
`scoped_token_spoke_forbidden`. Once created, scope, actor, and expiration are
immutable, and there is no renewal or worker-issued delegation endpoint.

Authenticated `GET /api/v1/instance` advertises `issue_subtree_tokens`. Check
that field before minting; if it is missing or false, the daemon does not
support scoped tokens. Token creation returns a one-time `plaintext` value
along with redacted token metadata. CLI and MCP provisioners write the scoped
plaintext to a protected file and keep it out of command output; see
[token CLI usage](cli.md#remote-and-identity-tokens).

The instance `auth` object describes the caller's authority, and browser
session responses, UI snapshot capabilities, and UI reference capabilities
carry the same fields:

| Field | Meaning |
| --- | --- |
| `scope` | `kind`, `project_uid`, and `root_issue_uid`; absent for an unscoped principal. |
| `expires_at` | The scoped token's absolute RFC 3339 UTC deadline. |
| `allowed_actions` | A fixed set derived from daemon policy; callers cannot select individual permissions. |
| `close_requires_evidence` | Requires the normal close message and typed evidence contract, including for TUI requests. |
| `token_audit_read` | Allows the redacted token inventory, independently of ordinary issue write access. |

Writable scoped credentials receive `issue.read`, `issue.create_child`,
`issue.edit`, `issue.comment`, `issue.labels`, `issue.metadata`, `issue.assign`,
`issue.claim`, `issue.close`, `issue.reopen`, `issue.link`, `issue.lease`, and
`activity.read`. Under a read-only policy, they receive only `issue.read` and
`activity.read`. Browser `writable`, `updates`, and `actor_policy` keep their
existing meaning. Clients reject unknown or incomplete scoped authority. Scope
support alone grants no token-administration permission, and domain constraints
can still refuse an otherwise allowed action.

`GET /api/v1/tokens` returns `observed_at` and redacted token rows that include
`scope`, `expires_at`, and `state`. All states use that single observation
time: `revoked` takes precedence over `expired`, and every remaining row is
`live`. A `live` row does not prove the worker is running or that its root
issue is still usable. See
[credential auditing](../guide/web-ui.md#manage-access) for
operator access and last-use limitations.

Scoped project responses keep their required field types by returning an empty
object for `metadata` and a zero timestamp for `created_at`, and alias
resolution returns an empty alias object. None of those placeholders expose
private project data. For membership, operation constraints, and
[event invalidation and revocation](../design/issue-scoped-credentials.md#events-concurrency-and-revocation),
see the [scope guide](../design/issue-scoped-credentials.md).

## Ready issues

Pass `sort=priority` to sort ready issues by lowest priority number first, with
unprioritized issues last and ties broken by `updated_at DESC, id DESC`. To
keep the default ready order, omit `sort` or send an empty value. Any other
value returns 400.

| Route | Parameter | Values |
| --- | --- | --- |
| `GET /api/v1/projects/{project_id}/ready` | `sort` | `priority` or empty; requires API `0.41.0`. |
| `GET /api/v1/ready` | `sort` | `priority` or empty; requires API `0.41.0`. |

To fetch the highest-priority due issue, combine `sort=priority` with
`limit=1`. Parked issues do not count toward the limit. The CLI and MCP `next`
check the API version first; against older daemons, they fall back to fetching
the full queue and selecting on the client.

## Claim the next ready issue

`POST /api/v1/projects/{project_id}/ready/actions/claim` takes `ttl_seconds`
(60 to 86400), optional `actor`, and optional `labels` and `exclude_labels`
arrays. The daemon picks the highest-priority ready issue that has no owner and
assigns it to the caller in one transaction, so two callers can't take the same
issue.

The response has three fields:

- `issue` is the claimed issue, or `null` if no issue is ready.
- `changed` is `true` if this request assigned the issue.
- `held` is `true` if the issue is open, the caller's actor name owns it, and that
  ownership hasn't expired. Start work only when it is `true`.

To retry safely, send an `Idempotency-Key` header (up to 256 characters). Within
a project, repeating a request with the same key returns the same issue, with
its current details. If no issue was ready, the key stays unused and you can send
it again. Purging the issue also removes its key, so the same key can then claim
another issue.

`held` compares actor names, not claims. A retry also reports `true` if the issue
was released or expired and then claimed again under the same actor name. If
concurrent runs need to tell their claims apart, use a different actor name for
each run.

The daemon returns HTTP 409 if:

- the key was already used with a different actor or options, or from another
  spoke
- the issue claimed with the key was deleted or moved, or the caller can't
  access it
- the project is on a read-only spoke (`federated_read_only`)
- the project is on a spoke that can't send the claim to its hub
  (`federated_claim_next_unsupported`)

A writable spoke sends its unsent changes and then the claim to its hub. It
returns the issue after syncing the assignment, or `issue: null` if the hub has
no ready issue. The owner is the enrollment's actor, whatever `actor` the
request names. The spoke never picks an issue itself.

After leaving the hub, a spoke can still replay the claims it sent, even with a
different local actor. It can't replay claims made on the hub or another spoke.

If the spoke gets no confirmed result, it returns one of these errors:

| Status and code | `error.data` | What to do |
| --- | --- | --- |
| `503 federation_offline` | `sent: false` | This attempt sent no claim. Send the request again with the same `Idempotency-Key`. |
| `504 claim_pending` | `sent: true`, `pending: true` | The hub may have assigned an issue. Repeat the request with the same `Idempotency-Key`. If you sent no key, check current assignments first. |

See [Claiming the next issue from a spoke](../operations/federation.md#claiming-the-next-issue-from-a-spoke)
for the requirements, and [Claim from a spoke](cli.md#claim-from-a-spoke) for
retries after the spoke leaves its hub.

## Temporary assignments

`POST /api/v1/projects/{project_id}/issues/{ref}/actions/claim` accepts an
optional `ttl_seconds` integer from 60 through 86400. If you omit it on an
unassigned issue, the daemon creates a permanent assignment. When the current
actor repeats a timed claim, the daemon renews its expiry; repeating a
permanent claim preserves any existing expiry. `if_unowned` refuses every live
assignment, including one held by the same actor, while `force` can replace
another actor.

The `events` array in the response is ordered. Taking over an expired
assignment returns `issue.assignment_expired` before the new `issue.assigned`
event, while the singular `event` field stays the final event for
compatibility. Renewal emits `issue.assignment_renewed`. Issue projections
expose the nullable absolute UTC deadline as `assignment_expires_on`.

At the expiry boundary, `ready` and `next` treat the issue as unassigned even
before the cleanup worker records the expiry event. Cleanup later clears the
stored owner and deadline conditionally, so a concurrent renewal or takeover is
preserved.

On a federated spoke, the hub is authoritative for temporary claims. The spoke
forwards the request with its enrollment credential, persists the returned
events in order, and does not fall back to a local claim when the hub is
unavailable. A hub may also include `replay_events` carrying the assignment
history needed to apply a renewal after the spoke missed earlier events. The
spoke persists those prerequisites before the mutation events and omits them
from the client-facing response.

A forwarded timed claim shares one deadline across pushing pending spoke events,
sending the claim to the hub, and synchronizing any cross-project move before
applying the response locally. When a client sends `X-Kata-Request-Timeout-Ms`,
the daemon leaves headroom inside that budget (up to 60 s) so it returns a
structured response before the client drops the connection; callers without the
header get a 15 s combined ceiling. If the deadline expires before the claim
reaches the hub, the spoke returns `503 federation_offline` (or `429
server_busy` when the hub refused with admission limits) naming the slow leg,
project, and hub, with `sent: false` in `error.data`. Once the request has been
written to the hub, a timeout returns `504 claim_pending` (`sent: true`,
`pending: true`) and logs the slow leg in `daemon.log`. For `--if-unowned` timed
claims, the spoke correlates ambiguous attempts with `X-Kata-Claim-Attempt` so
retrying the same claim on that spoke recovers the assignment if the earlier
attempt committed on the hub while still rejecting claims held by other sessions
or spokes.

## Resolving projects inside mutations

These operations accept either a numeric project ID or a `name:` selector:

| Method | Path |
| --- | --- |
| `POST` | `/api/v1/projects/name:example-project/issues` |
| `PATCH` | `/api/v1/projects/name:example-project/issues/{ref}` |
| `POST` | `/api/v1/projects/name:example-project/issues/{ref}/comments` |
| `POST` | `/api/v1/projects/name:example-project/issues/{ref}/labels` |
| `PATCH` | `/api/v1/projects/name:example-project/issues/{ref}/labels` |

URL-encode the project selector as a single path segment. Numeric paths such as
`/api/v1/projects/42/issues` remain valid, and the issue ref and mutation body
keep their existing meanings. Successful responses return the canonical project
name in `X-Kata-Project-Name`.

A `name:` request can also send `X-Kata-Project-Alias` (the workspace alias
identity) and `X-Kata-Project-Alias-Kind` (`git` or `local`). For issue-scoped
credentials, the daemon ignores both headers and requires a project name.

For other callers, the alias takes precedence over the name, preserving rename
and merge resolution. If the alias is unknown, the daemon uses the existing
named project and attaches the alias.
Sending `name:` with no name requires a registered alias. Resolution does not
create projects, and numeric selectors do not accept alias headers.

Attaching an alias requires attributed write authority and is unavailable to
local browser sessions. When a host access controller is installed, named
resolution requires all-project authority before resolution or attachment,
matching the standalone project-resolve endpoint. Project-scoped clients can
continue using numeric IDs.

## Closed issue successor

Issue rows in show, list and search responses carry `closed_reason`. For an
issue closed as `duplicate` or `superseded`, the show issue and each list row
also carry `successor`; a search hit carries it on the result beside `issue`. It
is an issue reference (`uid`, `short_id`, `qualified_id`, `title`, `status`) for
the issue its effective close names. The daemon computes it on read from that
close event. It is omitted when the close names no issue, when the issue no
longer exists, when its project is archived, and for every issue-scoped token.
Otherwise it is shown when the close is visible in the caller's history of the
issue and the caller can read the successor, so a caller whose history hides the
close (for example after the issue moved out of a project the caller cannot
read) gets none. Closes recorded before the successor was stored as a UID show
the reason without a successor. Embedded host principals are the exception: they
get a successor only when it is in the closed issue's own project and the issue
is still in the project it was closed in. A search hit whose row the shared
server served carries none. When the shared server answers semantically, the
local row wins for an issue both sides return and keeps its successor; when it
answers lexically, the higher-ranked copy wins. Requires API 0.121.0.

## Listing issues

Both `GET /api/v1/projects/{project_id}/issues` and `GET /api/v1/issues`
accept `sort=oldest` (creation ascending) and `sort=created` (creation
descending). Both break equal `created_at` timestamps by `id` in the same
direction and apply the sort before `limit`. `sort=oldest` requires API 0.21.0;
`sort=created` and the pagination contract below require API 0.27.0.

Responses include `issues`, `complete`, `truncated`, and, when another page
exists, `next_cursor`. To fetch the next page, pass the opaque `next_cursor` as
`cursor` with the same explicit sort and filters. Pass `limit=0` to return all
remaining matches, and pass `include_total=true` to add `total`, a SQL count
with the same filters and permissions that does not depend on the cursor or
page size.

Pass `compact=true` to omit `body` from each row and keep only the metadata
keys named by `meta` filters. Use this when only those keys matter: an imported
issue can carry a body, title, or metadata value larger than your client wants
to read. If a compact row exceeds 64 KiB, it carries only the issue's identity
and status along with `oversized: true`, so a page of up to 100 compact rows
stays under 8 MiB and still reaches the next cursor. `compact=true` requires
API 0.43.0; older daemons ignore it and return full rows.

Pass `omit_body=true` to return each row with an empty `body` (`""`). Rows keep
all their metadata, and large rows are not stubbed. Older daemons ignore it and
return full rows.

To filter for issues with unset priority, pass `priority=none`. That filter is
mutually exclusive with `max_priority`; numeric `priority` accepts 0 through 4,
and `max_priority` excludes unset priorities. The global route also accepts
repeated positive `project_ids` values to return one filtered page across
selected projects. The daemon rejects an empty or invalid selection.
`project_ids` and `project_id` are mutually exclusive, and you must have
authorization for every selected project.

If you omit `sort` or send an empty value, the project route defaults to
`updated_at` descending and the global route defaults to `created_at`
descending. The project default cannot continue with a cursor; use an explicit
creation sort for exhaustive scans.

Ordinary edits preserve creation order. Cursors validate the daemon instance,
project selection, authorization scope, sort, and filters, and changing any of
them returns HTTP 400. You may change the page size and `include_total` between
pages. These are live reads rather than snapshots. Restart pagination after
changes to filter membership, project membership, deletion, or imported
creation timestamps.

### Search continuation

`GET /api/v1/projects/{project_id}/search` accepts `cursor` only when you pass
explicit `mode=lexical&sort=oldest`. It returns oldest-creation pages with the
same `next_cursor`, `complete`, and `truncated` fields, without the
200-candidate ceiling of ranked search. The query, filters, daemon, and
authorization scope must stay the same across pages, and search does not
provide `total`.

Other searches keep ranked ordering and bounded candidate retrieval with no
continuation cursor. `complete` is false for truncated or degraded results and
whenever ranked retrieval cannot confirm exhaustion; do not treat a full
candidate window as the whole matching set.

## Compatibility expectations

These are the current intentions, not a contractual guarantee:

- **Additive changes keep `api_schema_version`.** New endpoints, optional
  response fields, and optional request inputs can arrive without a new
  version, so two daemons that report the same version can differ by them.
  Clients must accept a missing optional field. Response objects use
  `additionalProperties: true`, so older clients accept unknown optional
  response fields. Request schemas stay strict by default and reject unknown
  fields unless a type explicitly opts in. The OpenAPI 3.0 flavor
  (`kata openapi --version 3.0`) leaves `additionalProperties` unset on
  response schemas so generators model optional object-valued response fields
  as pointers.
- **Breaking changes bump `api_schema_version`.** Removing or renaming a field,
  changing a field's type, or removing an endpoint is a breaking change and
  bumps `api_schema_version`. A client that pins or checks the version it was
  generated against can catch the mismatch upfront instead of failing at an
  arbitrary call site.
- **Features that clients must check for bump `api_schema_version`.** If an
  older daemon could ignore a new filter and return unfiltered rows, the filter
  gets a new version. Clients can then
  [check the version](#detecting-the-api-version) and refuse an older daemon.
- **Regeneration stays honest.** A committed golden test fails if
  `api/openapi.yaml` drifts from the routes, so the published schema cannot
  silently fall out of date with the daemon it describes.

For version bumps and marker records, see the
[API contract workflow](../development/contributing.md#api-contract-changes).

If you build against this schema and hit a gap, open an issue. The contract is
meant to be useful to external clients, and your feedback shapes how far the
compatibility guarantees go.

## Operator diagnostics

`GET /api/v1/doctor` supplies the daemon-side hook findings that
[`kata doctor`](../operations/doctor.md) displays. Its `hooks` block reports
current executable and working-directory availability, queue capacity and
occupancy, process-lifetime dropped events, and counts of runs and failures
from the last seven days found in scanned history. `history_truncated` marks a
scan that hit the eight-MiB or 64-rotated-file budget, where counts may omit
recent runs. `history_incomplete` marks missing, unreadable, or malformed
history. Both flags are independent: a capped scan can also hit a read error.
The route never returns arguments, environment variables, hook output, or raw
errors. `available: false` means the hook sink does not supply diagnostics.

This endpoint requires owner-local or configured static/bootstrap-token
authority. Mounted hosts authorize it as a non-mutating
`integration_administration` operation with the `manage` capability. Ordinary
identity tokens, browser sessions, trusted-proxy principals, and
unauthenticated private-network modes cannot access these process diagnostics.
A 404 can mean either that the endpoint is unsupported or that it is hidden
from your principal.

The optional `/health` embeddings block also includes `error_present` when the
reconciler has an error, including failures without a provider HTTP status,
without disclosing the provider's raw diagnostic text.

## Browser UI endpoints

Local browser sessions can import a named github.com repository into its own
project. The daemon serving the page resolves credentials, and the daemon
gateway cannot forward this operation.

The daemon serves the production browser application and its canonical routes
from the same origin as the API. Browser reads use two native projection
endpoints published in OpenAPI, and the daemon also publishes a launch-target
endpoint there:

- `GET /api/v1/ui/snapshot` returns one coherent catalog, collection, optional
  selected detail/history/graph projection, capability envelope, durable event
  cursor, and strong ETag. `closed_limit` (1-1000) keeps every matching open
  issue but returns only that many of the most recently closed matching issues,
  newest close first, and adds `closed_total` with the number of matching
  closed issues. The today, upcoming, deadlines, and delegated views reject
  `closed_limit` with a `validation` error. Each collection issue carries
  `comment_count`, omitted when the issue has no comments.
  `include_descendants=true` adds `descendants`: `issues` holds every issue
  below a collection issue through parent links, at any depth and in any
  project the caller can read, and `links` holds the parent link of each one.
  The view and filters, `limit` and `closed_limit` included, choose only the
  collection; descendants of every status follow its returned issues. Issues
  already in `collection` are left out, and an issue the caller cannot read
  hides its descendants too.
- `GET /api/v1/ui/references` returns bounded projects, owners, labels, and
  qualified issue references for pickers and typeahead. Passing `q` returns
  only issue references, with empty projects, owners, and labels. Repeating
  `issue_uid` hydrates summaries for up to 200 stable issue UIDs and combines
  with the project, text, and status filters. With API `0.155.0` or newer,
  pass `status=open` or `status=closed` to filter issues before applying
  `limit`. Omit `status` to include both. Older daemons ignore `status`.
- `GET /api/v1/ui/issue-reference?ref=<ref>` resolves an issue reference to its
  issue and project UIDs. A bare reference needs `project_id` or `project`, an
  exact name or UID; `project` also returns `scope_project_uid`. When both are
  supplied, `project_id` takes precedence and `project` is ignored.
- `GET /api/v1/ui/folders?path=<absolute-path>` lists immediate child
  directories. Omit `path` to start at the daemon user's
  home. Only direct owner-local sessions can use it; the daemon-switcher proxy
  does not forward it.
- `GET /api/v1/ui/launch-target?issue_uid=<uid>` validates one active issue and
  returns a safe absolute route into the standalone browser application:

  ```json
  {"available": true, "url": "https://kata.example/kata?issue=<uid>#direct=1"}
  ```

  If no credential-safe browser origin is configured, it returns HTTP 200 with
  `{"available":false,"reason":"browser_origin_unavailable"}` and no URL.
  Unknown or deleted issues, archived projects, and host-denied resources
  still return not found. The `#direct=1` fragment keeps the standalone
  application on the daemon that issued the target even when its roster
  defaults to a different remote daemon.

When you pass `include_graph=true`, the snapshot returns only issues and links
reachable from the selected issue through parent, blocks, or related links in
either direction. Traversal stays within issues the caller can read, and the
graph is empty if no selected issue is available.

You can count a parent's open and total children from the snapshot alone,
without a second `GET /api/v1/issues` request. `collection_links` includes
every link between two issues the principal can read (non-deleted issues in
non-archived projects) that has at least one endpoint in `collection`,
regardless of the collection's view, project_uid, status, owner, label,
relationship, text, local_date, time_zone, or limit parameters. For each
`parent` link whose parent (`to_issue_uid`) is in `collection`, `from_status`
gives the child's status. Counting those links per parent produces the same
open and total counts as `child_counts` on `IssueOut` from `GET /api/v1/issues`
for the same principal at the same cursor, where an absent `child_counts` means
zero of zero. Children the principal cannot read are excluded from both. This
holds for every daemon whose snapshot reports `contract_version` `2`. The
daemon-switcher proxy (`/api/v1/ui/proxy`) does not forward
`GET /api/v1/issues` or project issue lists, so `collection_links` is how you
get child counts through it.

If a snapshot request sends a matching `If-None-Match`, the daemon returns
`304` without rebuilding the projection. For a newly built projection, the
daemon captures the response cursor in the same consistent storage read.
Browser events act as invalidations: the SPA refreshes the snapshot instead of
building a second state store from event payloads.

To load another issue without downloading the same list again, pass the
`list_version` from an earlier snapshot, unchanged, as the `list_version` query
parameter. If the list is still current, the response has `list_reused: true`
and empty `catalog`, `collection`, and `collection_links` arrays; keep those
three from the snapshot that supplied the version. Keep its `closed_total` too,
because a reused response can omit it even when you pass `closed_limit`.
`selected` and the other fields are returned as usual.

Changing `selected_issue_uid` or `include_history` keeps the version valid. A
new event cursor, or a change to the view, filters, limits, or the caller's
access, returns the full list with a new `list_version` and no `list_reused`.
Requests with the Ready filter, requests with `include_descendants=true`, and text searches that report the
`search_by_meaning` capability never reuse the list and omit both fields.
Older daemons ignore the parameter and also omit both.

An `issue.closed` event includes `actor_subject` when an embedding host supplies
a nonempty closing principal subject that is valid UTF-8 without NUL bytes.
The field is absent for other principals, empty or invalid subjects, and older
events. Issue-scoped readers do not receive it; project-scoped readers can read
it in project history.
Federation carries the payload to peers, so consumers must check
the event's origin before treating the subject as an identity from their own
host.

The browser-session routes are deliberately outside the generated client
contract. A fresh tab on a direct-loopback origin calls
`POST /api/v1/ui/session/local`, which checks the exact Host, peer address,
forwarding headers, and identity/proxy authentication policy before issuing a
local-web session. A static daemon token
does not disable this owner-local path. The mint normally requires the exact
Origin; an embedded owner-local browser may omit or send an empty Origin only
on this endpoint, while cross-site Fetch Metadata remains forbidden. Exact Host
validation runs first and remains the DNS-rebinding boundary.

Both the URL from `kata daemon status` and local `kata ui` open that loopback
origin directly. Configured origins exchange a bearer or identity token at
`POST /api/v1/ui/session/login`. To log out, call `DELETE /api/v1/ui/session`
with the issued cookie, `X-Kata-Web-Session`, `X-Kata-CSRF`, and the exact
configured `Origin`. A successful logout returns 204 and revokes that tab's
session immediately, including its event stream, while other tabs stay valid.
`/api/v1/ui/session/logout` does not exist, and there is no browser-session
refresh endpoint.

CLI federation enrollment can use the hub's admin bearer token even when the
web UI uses `login` mode. The CLI reads the variable named by
`--hub-token-env <env-name>` or uses a daemon catalog entry whose URL matches
the hub origin, and never forwards the local daemon's global token to the hub.
Ordinary API requests without browser credentials use daemon bearer
authentication on both browser and shared TCP listeners. Host validation still
applies, and requests carrying browser credentials or Fetch Metadata go through
browser session and Origin checks. On session-authentication errors, the daemon
returns the canonical browser origin in `X-Kata-Web-Origin` and its `loopback`
or `login` mode in `X-Kata-Web-Authentication`, so `kata ui` can tell a
configured direct loopback URL apart from a login-only deployment without
carrying a launch credential.

The daemon builds the launch-target URL only from its configured canonical
browser origin. Request `Host`, `Origin`, and forwarding headers never supply
authority, and origins with credentials, path prefixes, query strings, or
fragments are treated as unavailable rather than rewritten.

After creating a session, send both the instance cookie and
`X-Kata-Web-Session` on every browser data request. For browser data mutations,
also send the exact `Origin` and `X-Kata-CSRF`. The protected event stream
sends the session header and `Last-Event-ID` through `fetch`. In
unauthenticated `--insecure-readonly` mode, the UI advertises read-only
authority and polls snapshots because the event stream remains protected.

## Federation Enrollment and Health Endpoints

`GET /api/v1/projects/{project_id}/federation/events` accepts an optional
`wait` in seconds. A caught-up poll may wait up to 45 seconds for new events;
a zero or omitted wait answers at once. Successful responses advertise the
maximum wait in seconds in `X-Kata-Federation-Poll-Wait-Max`, and the most
projects one watch can name in `X-Kata-Federation-Watch-Max`. A hub that
requires signed federation requests advertises `0` watch projects.

`POST /api/v1/projects/{project_id}/federation/events:watch` holds one request
for the route project and up to 255 more. The bearer authorizes the route
project. Each other project in the body carries its own enrollment token:

```json
{"after_id": 120, "projects": [{"project_id": 7, "after_id": 33, "token": "..."}]}
```

The hub checks each token against its own project, as it would check a poll
by that token. It answers as soon as any named project has events or a reset
after its cursor, when no named project is left to watch, or when the `wait`
ends. The response names projects only; pull their events with the event
poll:

```json
{"ready": [7], "unwatched": []}
```

`ready` also names a project whose own poll would refuse the read, such as
for event features the spoke lacks; that poll says why. `unwatched` lists
projects the hub did not watch: their token does not authorize pulls from
them, they are outside the request's `X-Kata-Project-Scope`, or the request is
signed. A signed request proves only the route credential's key, so it
watches the route project alone. A list
with more than 255 other projects, a repeated project, the route project, a
negative cursor, or a missing token returns `400 validation`. The response
carries the same `X-Kata-Federation-Poll-Wait-Max` and
`X-Kata-Federation-Watch-Max` headers as the event poll.

`POST /api/v1/projects/{project_id}/federation/events:ingest` returns
`400 validation` when a fresh event references a stored sibling-project issue
through an added link, close parent, or duplicate/superseded evidence and
either project uses a relay. The error names the event UID and rolls back the
entire batch. Before retrying or skipping a refused batch, see
[quarantine recovery](../operations/federation.md#quarantine).

`POST /api/v1/federation/enrollments` accepts an optional `token`. If you omit
it, the endpoint creates one enrollment and returns a newly generated plaintext
enrollment token. If you supply a token, an exact retry with the same spoke
instance UID, project ID, canonical capabilities, resolved actor, and adoption
policy returns the same active enrollment. Reusing that token with different
attributes, or after its enrollment was revoked, returns `409` with
`federation_enrollment_token_conflict`. Actor resolution runs before this
comparison. A DB-backed account token may create a relay enrollment and
supplies its actor, and cannot create or rotate a direct grant. In identity
mode, the owner's bootstrap token may create or rotate direct grants with
`actor` naming an existing account that has an unscoped API token, including an
expired or revoked token. For a project-scoped grant, that account must be able
to see the project, or the request returns `400` with `validation`. The grant
follows that account's project visibility and stays valid after its API tokens
expire or are revoked. See
[Federation token boundaries](../operations/federation.md#token-boundaries).

Enrollment creation accepts both `lease` and `claim`, and returns sorted,
deduplicated capabilities using the canonical `claim` name. A project-scoped
grant with a supplied `hub_url` requires enabled hub federation. Once
federation is enabled, creation returns a `join` object with the hub project ID
and UID, local project name, baseline and replay cursors, actor, capabilities,
token, transport options, and `join_command`. Set `hub_url` to an HTTP(S) base
URL the spoke can reach, optionally with a federation API reverse-proxy prefix.
The server does not infer a federation address from its browser origin, and
dedicated browser listeners and authentication proxies may not serve federation
transport. For an ordinary join, non-loopback HTTP URLs, including private IP
addresses, require `allow_insecure: true`; without it, enrollment returns `400`
before issuing a token. The returned command includes `--allow-insecure` when
needed, and HTTPS still verifies certificates. A hub that requires signing
ignores any supplied `hub_url`; `join.hub_url` uses its signing `external_url`,
and the command includes signing key placeholders without `--allow-insecure`.

The returned command includes `--project`, the hub project ID, and any push or
adoption options. Join fetches the current UID and cursors from the hub when it
runs, so a purge after enrollment does not leave it on an old baseline. Treat
the response and command as secrets. Wildcard grants have no project `join`
object, and grants without `pull`, or without a supplied hub URL or a
required-signing external URL, have no runnable join command. Legacy API
callers that omit `hub_url` may issue a grant before enabling federation; those
responses omit `join` until hub metadata exists. Listing grants never returns
plaintext tokens or join commands.

To repair a project-scoped spoke whose local binding still exists after its
enrollment credential was lost, call
`POST /api/v1/federation/enrollments/actions/rotate`. It uses the same hub
administration authorization as enrollment creation and requires
`spoke_instance_uid`, a positive `project_id`, `capabilities`, and an explicit
replacement `token`; `actor` and `allow_adoption_snapshot_authors` work the
same way as on creation. In a single transaction, the hub revokes active grants
for that spoke and project and installs the replacement. After canonical
capability normalization and actor resolution (including explicit account
selection for bootstrap callers), retrying the same replacement token with the
same spoke instance UID, project ID, canonical capabilities, resolved actor,
and adoption policy returns the same active enrollment. An attribute mismatch
or a revoked replacement enrollment returns `409` with
`federation_enrollment_token_conflict`.

`POST /api/v1/federation/replicas/{project_id}/actions/leave` accepts three
mutually exclusive coordination flags:

- `preflight=true` runs the existing read-only eligibility check.
- `prepare=true` validates the same local conditions, durably marks any
  config-managed credential as leaving, blocks new config reconciliation for
  that mapping, and waits for earlier enrollment or rotation requests to drain.
  Its `pending_enrollment` response returns the non-secret hub coordinates
  needed for revoke, and `preparation_id` identifies this preparation. After
  hub cleanup, call the endpoint again without any flag for authoritative local
  teardown. Repeating prepare and finalization is safe after interruption.
- `abort=true` releases a preparation if hub cleanup fails or the prepare
  response is lost, so rebind and join work again without a daemon restart.

Send `prepare` a random `preparation_id` of at most 128 characters. Your client
then knows the ID even if the prepare response is lost and can retry prepare
with the same ID: repeated prepares with one ID hold a single preparation. If
you omit `preparation_id`, prepare generates one and returns it.

When you call `abort=true` with a `preparation_id`:

- Abort releases only the named preparation of this project on this daemon.
  Another client's preparation keeps the mapping blocked until it finishes or
  is released.
- Aborting an unknown or already released preparation succeeds and changes
  nothing, so your client can retry it safely.
- Abort returns `409 federation_leave_started` when a credential or
  config-managed reservation is marked for leave, the project is archived, or
  the binding is detached. Finish those leaves instead.
- Calling abort without `preparation_id`, or passing `preparation_id` with
  preflight or teardown, returns `400 validation`.

`POST /api/v1/federation/replicas/{project_id}/actions/rebind` accepts only
`{"hub_catalog":"<name>"}`. The server resolves that name from its own daemon
catalog, and callers cannot supply a replacement URL or credential. The catalog
entry must be a remote HTTPS entry. The endpoint deliberately sends the spoke's
existing enrollment token to that configured endpoint and proceeds only when
federation metadata returns the persisted hub project ID and UID. Catalog
administration tokens are never resolved for this call. On success, it returns
the local project, display-safe old and new origins, and `rebound`, `resumed`,
or `unchanged`. Retries safely converge from fully old,
credential-moved-first, binding-moved-first, or fully migrated state. Before
local convergence, the action drains project-scoped federation transport using
the old endpoint and prevents new transport from starting until both stores
name the target.

When config-driven mappings are present and the caller may read
[health diagnostics](#health-diagnostics), `GET /api/v1/health` adds an
optional `federation_config` object:

| Field | Meaning |
| --- | --- |
| `configured` | Number of startup mappings. |
| `reconciled` | Mappings that reached the requested active binding. |
| `pending` | Mappings awaiting their first attempt or retrying a runtime failure. |
| `conflicted` | Mappings whose latest attempt found incompatible configuration, credentials, or a local binding. They continue retrying in case an operator resolves the conflict. |
| `last_attempt_at` | Latest attempt time across all mappings, when any attempt has run. |
| `last_success_at` | Latest successful reconciliation time across all mappings, when any has succeeded. |
| `last_error_category` | Sanitized category from the most recent failed attempt; omitted until a failure occurs. |
| `last_error_status` | Remote HTTP status for that failure when one is available; omitted otherwise. |

Error categories are `configuration_conflict`, `binding_conflict`,
`credential_io`, `provider_failed`, `hub_unavailable`, `hub_authentication`,
`hub_validation`, `local_storage`, and `internal`, where `internal` marks an
unexpected sanitized reconciler failure.

The block is absent when no mappings are configured, and it never exposes
tokens, hashes, headers, URLs, project names, actors, or raw remote response
bodies. Reconciliation is fail-open: `ok` stays `true` while mappings are
pending or conflicted, so hub availability does not control spoke readiness.

## Comment Endpoints

Append a comment with
`POST /api/v1/projects/{project_id}/issues/{ref}/comments` and edit one in
place with
`PATCH /api/v1/projects/{project_id}/issues/{ref}/comments/{comment_ref}`.
Use the comment UID for `comment_ref`; numeric comment IDs are local storage
artifacts.

If you may need to retry comment creation, send `Idempotency-Key`. For seven
days, repeating the same issue, actor, body, and key returns the original
comment. Keys belong to individual issues, so a retry can survive an issue move
between projects. Reusing the key on that issue with a different actor or body
returns a conflict. To identify the issue across moves, use its full issue UID.

Editing a comment overwrites its current body while keeping the original
author, UID, creation time, and thread position. This is the supported way to
redact comment text before enrolling a project in federation; it does not purge
data that has already crossed into another federated event log.

## Label Endpoints

`POST /api/v1/projects/{project_id}/issues/{ref}/labels` attaches one label and
`DELETE /api/v1/projects/{project_id}/issues/{ref}/labels/{label}` detaches one.

To change several labels at once, for example moving an issue from
`ready-for-agent` to `ready-for-human`, send `PATCH
/api/v1/projects/{project_id}/issues/{ref}/labels` with `add` and `remove`
lists (API `0.70.0` or newer):

```json
{"actor": "reviewer", "add": ["ready-for-human"], "remove": ["ready-for-agent"]}
```

The daemon removes the `remove` labels, then attaches the `add` labels, in one
transaction. Labels already attached or already absent are skipped without an
event. The response carries `issue`, `labels` (the issue's labels after the
change, sorted, read in the same transaction), `events` (`issue.unlabeled` then
`issue.labeled`, empty when nothing changed), and `changed`.

A request returns `400 validation` and changes nothing when both lists are
empty, when a label in either list does not match `[a-z0-9._:-]` with length
1..64 (a mistyped `remove` entry included), or when the same label appears in
both lists. The PATCH route's project path accepts a `name:` selector.

Labels `p0` through `p4` and labels beginning with `priority:` are reserved.
Set issue priority through the priority field. You can remove a priority label
already attached to the issue.

## Attachment Endpoints

`POST /api/v1/projects/{project_id}/issues/{ref}/attachments?name=<file>`
uploads the raw request body as `application/octet-stream` to Docbank and
returns the `attachment_id` with its stored reference. Since API 0.47.0,
set the query parameter `reuse_existing=true` to return the smallest existing
attachment ID for the resolved Docbank version, or create a reference if none
exists. On uploads and links, reuse returns `attachment_invalid` if the daemon cannot read an existing reference. Omitting it or setting it to `false` creates a new reference. `GET
/api/v1/projects/{project_id}/issues/{ref}/attachments/{attachment_id}/content`
streams the file back. `POST /api/v1/projects/{project_id}/issues/{ref}/attachments/links` saves a reference to an existing Docbank file version. Its JSON body takes exactly one of `node_id` or `path`, an optional `version_id`, and `actor`. Set `reuse_existing` to `true` to return the smallest existing attachment ID for that version without adding another reference; if no reference exists, the route creates one. Omitting this field creates a new reference. Local routes return `docbank_not_configured` when the daemon has no Docbank (the hint names `kata docbank setup`), relayed routes return `docbank_hub_not_configured` when the project's hub has none, and `503 docbank_key_unavailable` when the daemon cannot resolve its Docbank key. See [Issue attachments](../guide/attachments.md).

Federation transport uses these routes under `/api/v1/projects/{project_id}/federation/docbank`:

- `GET /capabilities` identifies the project, origin, and protocol version.
- `POST /issues/{ref}/uploads` forwards bytes unless another holder has an active claim on the issue.
- `POST /issues/{ref}/links` resolves a file reference unless another holder has an active claim on the issue.
- `GET /versions/{version_id}/content` streams content from the origin.

An attachment upload or link checks the route's capabilities before forwarding; a read requests content directly. References without an origin resolve in the local vault, including when a standalone project later becomes a hub. The UI attachment capability is enabled when the daemon has a local vault or any enabled spoke. A project without an available route can still show attachment controls; individual requests report route errors.

## File Evidence Endpoint

`GET /api/v1/projects/{project_id}/issues/{ref}/file-evidence` verifies or
reads a file evidence reference recorded on a visible close event (API 0.127.0).
Query parameters select `event_uid` (defaults to the issue's effective close
event), `index` (zero-based index among file evidence items), and `content`
(`true` includes complete base64-encoded bytes). Responses report `status`
(`unchanged`, `changed`, `unverified`, `missing`, `invalid-file`, `too-large`,
`changed-during-read`, `unreachable`, `foreign-origin`, or `invalid`) alongside
the frozen `reference`.

## Project Hygiene Endpoints

Call `POST /api/v1/projects/{project_id}/actions/rewrite-author` to rewrite one
exact author identity across a project's current rows. Send `actor`, `from`,
and a non-empty `to` in the request body. The daemon updates every issue
author, issue owner, comment author, and link author that exactly matches
`from`, emits one `project.author_rewritten` event if anything changed, and
returns per-field counts. The endpoint refuses already-federated projects
because it cleans up local current-state rows rather than rewriting federated
history.

## Issue Graph Endpoint

Call `GET /api/v1/projects/{project_id}/issues/{ref}/graph` to fetch the
relationship graph reachable from one source issue. `ref` accepts the same
issue reference forms as other project-scoped issue endpoints. The optional
`depth` query parameter accepts either `full` (the default) or a non-negative
hop count such as `1`, `2`, or `3`. To keep the source issue while excluding
closed non-source issues from traversal and output, pass `hide_done=true`.

The response returns a canonical graph payload:

| Field | Meaning |
| --- | --- |
| `source_uid` | Stable UID of the source issue. |
| `depth` | Effective traversal depth, either `full` or the bounded hop count. |
| `hide_done` | Whether closed non-source issues were hidden. |
| `nodes` | Reached issues, including normal issue fields plus `qualified_id` (`project#short_id`) for display. |
| `edges` | Directed relationship edges with `from_uid`, `to_uid`, `kind`, and `layout`. |
| `unresolved_refs` | Link endpoints that exist in storage but could not be materialized as graph nodes. |

The daemon normalizes edge direction for clients: parent edges point from
parent to child, `blocks` edges point from blocker to blocked, and related
edges use Kata's canonical related-link ordering. `layout=false` keeps an edge
in the graph while telling layout engines they can omit it from force or layout
calculations; current daemons set that hint on transitive `blocks` edges.

The daemon hides soft-deleted issues and issues in archived projects instead of
reporting them as unresolved references. `unresolved_refs` is reserved for
dangling endpoints that can appear after imports, federation repair, or manual
database maintenance, so graph clients can show incomplete data without
discarding the reachable graph.

## Issue Sync Endpoints

Issue sync endpoints use the same project and provider as `kata sync <provider>`.
Sync imports issues by default. Providers such as `apple-reminders` also
support optional two-way status updates.
Each project can have one external issue-sync binding per provider.

The daemon handles all GitHub access itself. For the `github` provider, v1
accepts `github.com` and exact GitHub Enterprise hostnames listed in
`KATA_GITHUB_SYNC_ALLOWED_HOSTS`. The daemon looks up credentials in this
order:

1. A matching `[[github_sync.app]]` entry.
2. The explicit token environment variable named by `[github_sync].token_env`
   (default `KATA_GITHUB_TOKEN`), only when `[github_sync].token_host` matches
   the binding host.
3. `gh auth token --hostname <host>` as a local fallback.

Remote clients call these endpoints on the daemon, so client-side GitHub
credentials are not enough when the daemon runs elsewhere, for example behind
`https://daemon.example`.

For shared daemons, use a GitHub App credential; the App only needs Metadata
read and Issues read permissions. The `gh auth token` fallback is best suited
to local and single-user daemons. When the GitHub host exposes the queried
parent fields, the daemon imports GitHub-sourced parent links; unsupported
schemas are nonfatal and keep existing source-managed parent links intact.

The endpoint layout is provider-neutral, so other providers share the same
lifecycle routes. Provider-specific identity belongs
in `config`, which must not contain raw credentials; providers that need
credentials should use a credential reference or a daemon-local auth mechanism.

JSONL restore imports issue sync bindings in a disabled state. Verify the
restored host and daemon credentials before re-enabling them locally.

Enable sync:

```http
POST /api/v1/projects/{project_id}/issue-sync/github/enable
Content-Type: application/json

{
  "config": {
    "host": "github.com",
    "owner": "example-org",
    "repo": "example-repo",
    "title_prefix": true
  },
  "interval": "5m"
}
```

For GitHub, `config.host` defaults to `github.com`, and you may send
`interval_seconds` instead of `interval`. `config.title_prefix` defaults to
`true` initially and keeps the saved choice when omitted on re-enable. Set it
to `false` to keep GitHub issue titles as-is and add the plain `github` label,
or pass `true` explicitly to restore the `[GitHub #123]` prefix. Local title
edits and local labels are preserved, and matching upstream `github` labels are
deduplicated. The daemon validates the repository with its configured GitHub
credential chain, stores the repository identity, and returns the binding and
status.

For Notion, use `/api/v1/projects/{project_id}/issue-sync/notion/enable`. All
Notion reads use the daemon's token environment variable selected by
`[notion_sync].token_env` (default `KATA_NOTION_TOKEN`). The enable request
accepts:

| Notion `config` key | Meaning |
| --- | --- |
| `data_source_id` | Data source UUID. Initial enable requires this or `database`, never both. |
| `database` | Database UUID or supported Notion URL containing exactly one data source. |
| `status_property` | Status property ID or exact name; omitted initially selects the sole Status property. |
| `assignee_property` | People property ID or exact name. A People property is required; omit the selector initially only when exactly one exists. |
| `done_statuses` | Array of completed status IDs or exact names; at least one is required initially. |
| `title_prefix` | Boolean, initially true. False keeps source titles and adds the `notion` label. |
| `since` | Exclusive updated-after UTC date or whole-second RFC3339 timestamp; empty clears the cutoff. |

When you re-enable Notion, omitted selections, interval, cutoff, and
title-prefix choice keep their saved values. The response config includes
resolved `data_source_id`, `database_id`, `title_property_id`,
`status_property_id`, `assignee_property_id`, `done_status_ids`, `since`, and
`title_prefix`. Source and mapping IDs cannot change on re-enable. For access,
field ownership, polling limits, and recovery, see
[Notion sync](../operations/notion-sync.md).

If another edit modifies the binding while enable is running, the route returns
HTTP `409` with error code `issue_sync_binding_changed`; read the current
status before retrying your change. If Notion times out during enable, the
route returns HTTP `504` with error code `notion_timeout`.

Apple Reminders uses provider `apple-reminders` and the same lifecycle routes. It
requires macOS 14 or newer and a cgo-enabled daemon (`CGO_ENABLED=1`) for
direct EventKit access. The HTTP request carries no
Apple credential or native-access setting.

Optional `[apple_reminders_sync].allowed_list_ids` scopes access to opaque list IDs:
omit the key (nil) for unrestricted access, use `[]` to deny every list, or
provide a non-empty array to allow only those IDs. Only a local owner enabling
sync can request macOS Reminders permission; background sync never prompts.

Enable Reminders with an exact opaque list ID, or use an exact, case-sensitive
`list_name` for initial discovery:

```http
POST /api/v1/projects/{project_id}/issue-sync/apple-reminders/enable
Content-Type: application/json

{
  "config": {
    "list_id": "LIST_ID",
    "title_prefix": true,
    "since": "2026-12-01"
  },
  "status_sync": "two-way",
  "interval": "5m"
}
```

Initial enable requires exactly one of `config.list_id` or
`config.list_name`; `list_id` is preferred. When `allowed_list_ids` is
non-empty, name discovery considers only those lists; nil permits all and `[]`
permits none. It persists the resolved opaque ID, so a later re-enable cannot
retarget the binding. Omit saved options on re-enable to keep them.
`title_prefix` defaults to `true`; set it to `false` to keep the native title
and add the source-managed `apple-reminders` label. `since` accepts a UTC date or a
whole-second RFC3339 timestamp, and an empty string clears the cutoff. Top-level
`status_sync` defaults to `one-way` and accepts `one-way` or `two-way`; the
interval accepts `interval` or `interval_seconds`.

The daemon reads EventKit on the same logged-in Mac that owns the binding; a
Linux daemon, federation spoke, or remote hub cannot access it. One-way mode
imports title, notes, dates, priority, and completion from a complete scan.
Two-way mode sends only explicit close or reopen events for mapped,
non-recurring reminders, checks list write permission, and reads the exact
item back before acknowledging the write. Titles, notes, dates, and priority
remain incoming-only. Apple owns recurrence. A new due date or fallback start
date on a repeating item can reopen the same mapped issue. In two-way mode,
the daemon reconciles local status edits to Apple's state for repeating items
without writing to the series. Read-only lists in two-way mode, partial snapshots,
missing items, and ambiguous results fail closed; no destructive
fallback is taken, and provider errors appear in binding status where
applicable. See [Apple Reminders sync](../operations/apple-reminders-sync.md) for
allow-list setup and recovery.

Disable sync:

```http
POST /api/v1/projects/{project_id}/issue-sync/github/disable
Content-Type: application/json

{}
```

Disabling stops polling while keeping the binding, cursor, status, and import
mappings so re-enabling can resume against the same source identity. For Notion
and Reminders bindings, replace `github` with `notion` or `apple-reminders`,
respectively, in the disable, status, and once paths.

Read status:

```http
GET /api/v1/projects/{project_id}/issue-sync/github/status
```

Status returns a `not_enabled` state when the project has no binding, and
returns existing disabled bindings with their last run status.

Run once:

```http
POST /api/v1/projects/{project_id}/issue-sync/github/once
Content-Type: application/json

{}
```

`once` runs one immediate daemon-side sync for an enabled binding. It bypasses
the interval schedule while still respecting the in-flight guard; overlapping
runs return a conflict while the claim stays active. Operator edits fence an
older run from further writes or imports while it keeps its claim until it
finishes or the stale horizon expires.

The shared response body contains:

| Field | Meaning |
| --- | --- |
| `binding` | The stored provider binding, including provider, stable source key, remote ID, display name, opaque config, enabled flag, interval, cursor, and timestamps. It is absent only for a project with no binding for the requested provider. |
| `status` | Current state, `status_sync` mode, `pending_count`, and the last attempt, success, error, and import counts. |
| `status_updated` | Present on `once`; incoming status transitions committed separately from content imports. |
| `import` | Present only on `once`; reports created, updated, unchanged, comment, and link counts from the import run. |

GitHub owns the title, body, state, labels, owner, and imported GitHub comments
on synced issues. Treat those fields as read-mostly in Kata: newer GitHub
updates can overwrite local edits to them. Explicit close and reopen
write back when `status_sync` is `two-way`; other fields stay incoming-only.

V1 does not support outbound fields other than status, timeline events, pull
requests, deleted or transferred issue propagation, edited or deleted comment
propagation, or multiple assignees beyond the first GitHub assignee.

Plane uses the same issue-sync routes with provider `plane`. Initial enable
`config` requires string `workspace` and UUID string `project_id`, while
optional `since` and boolean `title_prefix` keep their saved values when
omitted on re-enable. Top-level `status_sync` accepts `one-way` or `two-way`
and keeps the saved choice when omitted. Optional config strings
`closed_state_id` and `open_state_id` pick UUIDs in the completed and unstarted
groups, and empty strings clear those overrides. Pass either `interval` or
`interval_seconds` for the poll interval. Origins and tokens are daemon-owned
and rejected in request config. Source identity is immutable, and validation
reads the project and states before a guarded upsert. See
[Plane sync](../operations/plane-sync.md).

Linear uses the same issue-sync routes with provider `linear`. Initial enable
`config` requires UUID strings `workspace_id` and `team_id`, and an optional
string `project_id` restricts the team to a single project. Scope is immutable.
Optional `since`, `closed_state_id`, and `open_state_id` are strings, and
`title_prefix` is a boolean. Top-level `status_sync` and the interval fields
follow the same issue-sync contract, and re-enable keeps omitted options.
Binding requests reject credentials and endpoint selection. See
[Linear sync](../operations/linear-sync.md).

Twenty uses the same issue-sync routes with provider `twenty`. Enable discovers
and verifies workspace identity from the daemon-owned credential. Optional
`config` keys are string `since`, boolean `title_prefix`, string
`closed_status`, string `open_status`, and string array `open_statuses`.
Top-level `status_sync` accepts `one-way` or `two-way`, and the interval
accepts `interval` or `interval_seconds`. Omitted settings keep their saved
values. The route rejects origins, credential selectors, keys, and workspace
IDs in request config, and validates status classification against live
metadata before a guarded upsert. Empty or whitespace-only `closed_status` and
`open_status` values are rejected; to keep a saved value, omit the key. See
[Twenty sync](../operations/twenty-sync.md).

Todoist uses the same issue-sync routes with provider `todoist`. Initial enable
`config` requires opaque string `project_id`. Optional string `history_since`
sets a UTC date or whole-second RFC3339 completion floor, defaulting to thirty
days ago when omitted initially. Boolean `title_prefix`, top-level
`status_sync`, and the interval fields keep their saved values when omitted on
re-enable. The daemon resolves `account_id`. Account, origin, project, and
history floor are immutable, and requests cannot supply tokens or origins.
Two-way delivery calls completion and reopen endpoints after fresh safety
checks. See [Todoist sync](../operations/todoist-sync.md).

GitLab uses the same issue-sync routes with provider `gitlab`. Initial enable
`config` requires string `project_path`, a namespace path that may include
nested groups. Optional `host` defaults to `gitlab.com`, and any other host must
be in the daemon's `KATA_GITLAB_SYNC_ALLOWED_HOSTS`. Optional `since` and
boolean `title_prefix` keep their saved values when omitted on re-enable, and
`since: null` clears the cutoff. Enable resolves the path to the numeric project
ID, which forms the immutable source key `gitlab:<host>:<id>`. Top-level
`status_sync` accepts `one-way` or `two-way`. Tokens are daemon-owned and
rejected in request config. See [GitLab sync](../operations/gitlab-sync.md).

TickTick uses the same issue-sync routes with provider `ticktick`. Initial
enable `config` requires string `project_id`, which is immutable, and optional
boolean `title_prefix` keeps its saved value when omitted on re-enable.
Top-level `status_sync` accepts `one-way` or `two-way`, and the interval
accepts `interval` or `interval_seconds`. Tokens and the API origin are
daemon-owned and rejected in request config. Enable reads the project to
validate its kind, archive state, and permission before a guarded upsert. See
[TickTick sync](../operations/ticktick-sync.md).

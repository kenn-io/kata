# Architecture and design principles

This note records why kata is shaped the way it is: the goals it optimizes for,
the invariants it refuses to break, and the boundaries it deliberately keeps.
It is written for maintainers and operators. For day-to-day usage start with the
[guide](../guide/concepts.md); for the durable data and event model see the
[data model and durability notes](data-model.md).

## What kata optimizes for

kata is a single-binary, local-first issue tracker with a long-lived daemon, a
SQLite database, a CLI, and a TUI. Agents are the primary writers; humans
observe and steer. Three goals drive almost every decision.

**Agent ergonomics.** Stable JSON, stable exit codes, search-before-create,
idempotency keys with fingerprints, structured error envelopes, and no implicit
`$EDITOR` invocation on machine paths. Project binding is explicit so an agent
never silently writes into the wrong namespace.

**Auditability.** Every state change appends to an immutable event log with the
actor recorded. Comments can be appended and body-edited while preserving their
identity and original attribution. Deletion has a reversible soft tier and an
irreversible hard tier, each gated behind explicit confirmation.

**A small, sharp surface.** Issue lifecycle, three relationship types
(`parent`, `blocks`, `related`, with `blocked_by` as the inverse of `blocks`),
labels, owners, comments, and an optional priority. The surface stays small on
purpose. kata has no `in_progress` status (use `owner` or a label), no severity
field, no threaded comment replies, no reactions, and no
markdown rendering. Priority is the one field that was added after v1: it is a
constrained integer `0`–`4` rather than an open taxonomy, so it earns its place
without reopening the door to arbitrary custom fields.

[Issue attachments](../guide/attachments.md) keep file bytes in Docbank and references on issues.

## Lineage: borrowed from roborev, narrowed on purpose

kata borrows its shape from roborev: pure-Go SQLite (`modernc.org/sqlite`, no
CGO), a Huma-based HTTP API over a Unix socket, per-PID runtime files, a durable
resumable SSE event stream, and directory-style installable agent skills. The
divergence is the point. Where roborev runs review and fix workloads, kata runs
only issue CRUD, an event broadcaster, and a small bounded hook runner. There is
no agentic worker pool and no daemon-driven code execution beyond the user's own
configured hooks. Adopting a proven runtime shape kept the build simple; refusing
roborev's execution surface kept kata a tracker rather than a workflow engine.

## The HTTP service is the single access path

All reads and writes go through kata's HTTP API. The standalone daemon owns that
service for CLI and TUI clients; a Go application can instead construct and
[mount the service](../development/embedding.md) in its own process. No client
opens SQLite or PostgreSQL directly. One access path means every client sees
identical resolution, validation, and event ordering, and it supports remote,
shared, and embedded deployments where the database is not on the caller's
machine (see [trust boundaries](#trust-boundaries) below).

A read-only direct-SQLite fast path was considered and deferred. It would create
an immediate split between local behavior and any networked deployment, so kata
does not pay that complexity until a measured hot path justifies it.

### Transport and discovery

The standalone daemon listens on a Unix socket by default on Unix platforms
(parent directory `0700`, socket `0600`) and loopback TCP by default on Windows;
TCP binds are validated as loopback unless an operator opts into a remote
listener. Runtime state is namespaced per database: a `<dbhash>` derived from
the absolute database path keeps two databases from colliding on sockets,
runtime files, or logs. Clients discover a running daemon by computing the
`<dbhash>`, scanning its runtime files, probing `/api/v1/ping`, and auto-starting
a daemon only if none is live.

The embedded service is listener-free. Its host application owns the network
listener, TLS, signal handling, and process shutdown, and must choose a kata
bearer token, an explicit trusted caller-authentication boundary, or the
host-owned access-controller contract. The access contract supplies identity in
process, authorizes the matched operation and its complete validated project
scope, and revalidates long-lived responses without defining the host's role
model. Kata-managed project-scoped federation credentials continue to
authenticate their own transport and lease routes. The service owns its
configured storage handle and its federation, GitHub sync, and timed-claim
background workers.
Hosts with an external catalog can idempotently ensure and archive projects by
stable UID through in-process application methods; they never need to write
Kata tables or loop back through the mounted HTTP handler.

## Startup and shutdown order

The daemon, the embedded `kata.Service`, and the one-shot CLI commands are
built as [fx](https://uber-go.github.io/fx/) graphs. kata uses fx where
components are shared between hosts or where the graph chooses what to build.
`kata mcp` and the TUI are plain code: each builds its own daemon connection in
a fixed sequence and shares no component with another graph, so a graph would
only restate that sequence.
Each component is a constructor that takes what it uses. A component that owns
a resource registers the release next to the acquisition, so fx stops
components in reverse dependency order and nothing is released before what
depends on it. The daemon's store closes after everything that reads it, and
the store owner lock is released after the store.

The daemon and the embedded `kata.Service` run the same background work: hub
synchronization, the external tracker integrations, the sweepers, semantic
indexing, and MCP Events delivery. `internal/components` defines each of them
once as an fx constructor and collects the workers in a value group. A host
supplies the store, the event publisher, the integrations, and a
`components.Host` value for what differs between hosts, such as idle admission
and sync intervals. The daemon logs a worker that fails and keeps running. The
Service ends its `Run` and returns the failure. A worker that panics does not
crash the process: kit's worker group recovers the panic and logs it with its
stack. The daemon then shuts down in the usual order and exits with the
failure, the Service ends its `Run` with an error that names the worker, and
the TUI quits and reports a panic in an event stream. A new background worker
goes in `internal/components` so both hosts get it.

A CLI command that runs once builds a small graph through `lifecycle.OneShot`
(`cmd/kata/cli_graph.go`). The command body asks for what it needs, such as a
`daemonCall`, a `projectCall`, or an `issueCall`, and fx builds only that. A
command that asks for no daemon connection never dials one. Dialing can
auto-start a daemon, so a check that must fail first belongs in the command's
`PreRunE`, which runs before the graph exists.

`kata mcp serve` and the TUI order their own startup and shutdown:

- `kata mcp serve` sends the first daemon keepalive only once nothing in
  startup can still fail, so a server that never served does not hold an
  idle-stopping daemon open.
- A stopping MCP server ends the requests in flight and waits up to 10 seconds
  for them. Over HTTP it withdraws its discovery record before that wait, so no
  client is sent to a listener that has stopped accepting. Over stdio it closes
  the stream itself, because the MCP SDK lets a request in flight finish and
  does not cancel it when the server's context ends.
- A cancelled TUI quits the way a keypress does. Bubble Tea then draws the
  final frame and joins its input reader before it restores the terminal, and
  `Run` joins the event streams before it returns.

fx builds the graph. kit's `lifecycle` package runs the start and stop hooks the
components register, because a process holding a database, a file lock, and
listeners needs guarantees fx's own hook runner does not give:

- A constructor that fails after earlier ones acquired resources. The stop
  hooks registered so far run before the failure is returned.
- A start that fails or is canceled by a signal. Every registered stop hook
  runs, including the ones registered after the hook that failed.
- Start and stop return only when no hook is running, so nothing is stopped
  while it is still starting and nothing runs after shutdown has returned.
- A second interrupt. fx's own signal handler would swallow it; kata keeps the
  CLI's handler, so a second Ctrl-C still forces an exit.

The daemon starts in two phases. Building the components binds the listener,
takes the owner lock, opens the store, and does everything else that can fail,
without starting a goroutine that uses them. Only then do the start hooks run:
write the runtime record and serve the listeners, in that order so a client
that got a response can rely on the record, then start the background workers. A daemon that fails to start has run no worker.

Shutdown has one deadline, 25 seconds for the daemon. The first stop hook keeps
the hook queue open for late producers, seals idle admission, cancels every
request and worker context, and joins the HTTP handlers. The next joins the
workers. The rest stop the hook dispatcher and release resources. A handler or
worker still running at the deadline is named in the error, and no later hook
runs: the store, the owner lock, and the hook dispatcher stay open until the
process exits, because the straggler may still be using them.

## Project binding over current directory

The single most load-bearing decision in kata is that a project is bound to a
workspace explicitly, never inferred from wherever a command happens to run.

A **project** is the namespace for issues, numbering, links, labels, and events.
A workspace declares its project through a committed `.kata.toml` file. Resolution
walks up from the start path to find that file and the enclosing git root. In a
git workspace the config walk stops at that root, so a binding outside the
repository cannot capture it; non-git workspaces walk to the filesystem root.
Resolution then resolves the project. Outside a bound workspace, and without
an explicit `--project`, every command except `kata init` fails with
`project_not_initialized`.
kata never silently namespaces issues to a random directory, and `kata init` is
the only command that creates a project row. Auto-creation on first read or write
is deliberately excluded; it is exactly how agents end up writing into the wrong
project.

### Identity comes from the git remote, not the path

A workspace's alias identity is derived from its git remote URL (normalized
across SSH and HTTPS forms and stripped of embedded credentials), not from its
filesystem location. Cloning a repository to a new path therefore resolves to the
same project, and two repositories that ship together can share one project by
committing the same project name. Because alias identity is unique per git
origin, one git repository attaches to exactly one project; genuine multi-project
monorepos are out of scope rather than silently approximated. Workspace paths are
not stored as project alias state, which keeps shared daemons and federated hubs
from churning on host-specific checkout locations the daemon cannot see or trust.

## Trust boundaries

Local mode and shared mode are distinct deployment modes. Shared mode is not
"expose the local daemon on a public interface"; conflating the two is the trap
this boundary exists to prevent.

**Local mode** trusts the OS user. The daemon listens on a Unix socket or
loopback only, runs without authentication, and treats the local user as the
boundary. To keep a loopback listener safe from drive-by browser requests, the
HTTP server rejects any non-empty `Origin` header, requires
`Content-Type: application/json` on mutations, and emits no CORS headers. The CLI
and TUI never set `Origin`, so they are unaffected.

The separate browser listener uses the established host-local, direct-loopback
trust boundary. A direct-loopback tab can create a local-web
session only with the exact configured Host and without forwarding headers. The
mint normally requires the exact Origin; an embedded owner-local browser may
omit or send an empty Origin only on this endpoint, and cross-site Fetch
Metadata remains forbidden. Exact Host validation stays ahead of the exception
as the DNS-rebinding boundary. All later data requests require both the HttpOnly
instance cookie and tab-local session header; mutations also require its CSRF
value and exact Origin. A static daemon token does not disable this path;
identity authentication, proxy authentication, a proxy origin, or a non-loopback
listener does. Other processes or users able to connect from the same host are
inside this ordinary browser-UI boundary; local-web authority does not include
token administration. On a shared host, any local user who can reach the browser
listener can list and link paths as the daemon owner; use identity or proxy
authentication to disable the local-web session mint.

**Shared and remote modes** add a network boundary. They require a bearer token
and an explicit trust opt-in before the daemon will put credentials on a
plaintext non-loopback connection, and they can derive the actor from the token
rather than trusting a client-supplied field. The resource model and HTTP API are
identical across modes; only transport, authentication, and how the actor is
established differ. Operational detail lives in the
[remote daemon](../operations/remote-daemon.md),
[hosted mode](../operations/hosted-mode.md), and
[federation](../operations/federation.md) guides.

## Web UI trust model and snapshot consistency

The web UI is another client of the Kata daemon, not a separate proxy or
authorization service. Because browsers carry ambient credentials, browser
changes must preserve these boundaries:

- **Direct local browser authority trusts the loopback host.** On Unix, the
  daemon normally keeps its API on the owner-only socket and binds a separate
  ephemeral loopback browser listener. A direct tab on that listener creates a
  local-web session only when the exact `Host` matches, the request arrives
  directly from loopback, no forwarding headers are present, and daemon
  identity/proxy authentication is unconfigured. A static daemon token does not
  disable this owner-local path. The mint normally requires the exact `Origin`;
  an embedded owner-local browser may omit or send an empty `Origin` only on
  this mint, while exact `Host` validation remains the DNS-rebinding boundary
  and cross-site Fetch Metadata remains forbidden. `kata ui` and the URL
  advertised by `kata daemon status` open this origin directly without a launch
  credential or CLI authorization ceremony. The local-session path grants
  ordinary UI authority, never token administration, and is disabled for
  non-loopback, proxied, and identity-authenticated deployments.
- **Browser sessions use split authority.** Every browser data request requires
  both the HttpOnly instance cookie and `X-Kata-Web-Session`; neither is
  sufficient alone. The cookie is ambient and shared across tabs for one daemon
  instance, while the session header and matching `X-Kata-CSRF` value are
  tab-local. Issuing or logging out one tab must not rotate or delete the
  ambient cookie or invalidate another tab. Mutations additionally require
  `X-Kata-CSRF` and same-origin validation. Database-token-backed sessions must
  stop working when their token is revoked, and all browser sessions have a
  bounded lifetime. SSE streams revalidate that authority before every event,
  reset, and heartbeat so logout, expiry, and revocation terminate open streams.
  Authenticated responses are private, non-cacheable, and vary on both session
  credentials so a proxy cannot replay one principal's data to another. Browser
  authentication and credentialed API fetches reject redirects so daemon tokens
  and session credentials cannot cross origins.
- **Capabilities follow the browser principal.** An owner-local direct session
  becomes a local-web principal that may perform ordinary attributed UI writes
  through the explicit SPA route allowlist. It may initialize a project with an
  absolute daemon-owner filesystem path, but cannot use aliases, replacement, or
  reassignment, administer tokens, federation, or integrations, or purge data.
  Configured logins retain their token principal; in identity mode the bootstrap
  principal remains non-writable. A
  browser `401` clears tab-local credentials and fences accepted snapshots and
  drafts from further writes. A direct loopback tab attempts one transparent
  local-session renewal; authenticated deployments return to explicit token
  login, which waits for token exchange before reading authority. Every mutation
  path, including project creation, uses that rejection path and keeps controls
  disabled while authority is stale or read-only or while another mutation is
  pending.
  A local browser can import a named GitHub repository into its own project
  through the daemon serving the page. The daemon gateway cannot forward it.
- **The daemon switcher is a credential broker, not an authority upgrade.**
  Configured target daemons and their tokens are operator-trusted, but target
  credentials stay server-side and exercise only the source browser principal's
  ordinary SPA authority. The gateway rejects source mutations when that
  principal is non-writable, intersects advertised capabilities with source
  policy, and hides credentialed targets from anonymous read-only clients. It
  builds outbound requests from an explicit API-header allowlist so browser
  credentials, forwarding headers, and trusted-proxy actor assertions never
  reach a target. Targets are canonical root HTTP(S) origins, bearer credentials
  are pinned to that origin, and redirects are rejected. Identity-bound browser
  principals stay read-only across a remote gateway hop because Kata has no
  delegated-identity protocol; request-actor sources stay writable when the
  target advertises the same actor policy or binds its credential to an account
  (recording writes as that account, just like the CLI with the same catalog
  token). Before every remote mutation, the gateway rechecks the exact target
  origin and credential's live writable and actor-policy capabilities without
  projection reads. Proxied SSE stays disabled until the gateway can revalidate
  source sessions before every event and heartbeat; remote workspaces poll
  meanwhile.
- **Host validation is the DNS-rebinding boundary.** Dedicated browser listeners
  validate the exact configured browser authority before session or route
  handling. A shared TCP listener validates every request `Host` against its
  configured public authority, concrete backend authority, and exact
  `[web].allowed_hosts` entries before classifying the request, including
  ordinary API reads with no browser markers. `allowed_hosts` lists explicit
  container, proxy, or backend authorities (not origins) and is never inferred
  from request headers. Browser routes and browser-bearing mutations require the
  exact configured `Origin` (with only the direct-loopback local-session mint
  exception above). Ordinary CLI, health, and federation requests continue
  through daemon bearer/private-network auth, bearer headers never bypass `Host`
  validation, and bearer CLI event streams remain CLI traffic.
- **The daemon `/mcp` mount is a gateway client class.** When `[mcp]` mounts
  `/mcp`, it requires its own constant-time MCP bearer (`[mcp].token_file` or
  `token_env`) outside identity mode, or each caller's database identity token
  when `[auth].require_token_identity = true` (where static `[mcp]` token
  settings are rejected; see
  [Daemon mount with identity tokens](../reference/mcp.md#daemon-mount-with-identity-tokens)).
  It skips the browser-listener `Origin` requirement unless the request carries
  browser evidence (`Origin`, Fetch Metadata, session headers, or session
  cookies), and leaves media-type checks to the MCP SDK. `Host` validation still
  applies. Outside identity mode, its REST self-calls use the bootstrap token or
  owner-local socket, so an all-project mount is daemon-wide authority and must
  be opted into with `all_projects = true`; the mount never registers token,
  team, or storage tools. An unmounted `/mcp` is an ordinary browser route.
- **Plain HTTP is local or explicit private-network trust.** Loopback browser
  origins may use HTTP. A non-loopback HTTP public origin requires
  `[auth].trust_private_network = true` and is intended only for an
  operator-trusted overlay; otherwise terminate HTTPS. Configured-remote UI
  login applies the same bearer-target validation before opening a page that can
  submit a daemon token, requiring private-network trust or `allow_insecure` for
  plaintext non-loopback targets.
- **Proxy authority is configured, never inferred.** `web.public_origin` is the
  exact canonical browser origin with default HTTP/HTTPS ports removed to match
  browser `Host` and `Origin` serialization. Forwarded headers never change it,
  and path-prefixed standalone origins are unsupported (embedded Go hosts mount
  below a path prefix through [`Service.HandlerAt`](../development/embedding.md#mount-below-a-url-path)).
  Proxies must preserve that origin, streaming, authenticated-response cache
  policy, and root-relative SPA/API routes. When the browser listener itself is
  in `trusted_proxy_listeners`, its asserted actor is exchanged for a tab-scoped
  browser session; Kata must not advertise token login unless a daemon token can
  satisfy it.
- **Anonymous mode is strictly read-only.** `--insecure-readonly` may serve the
  shell and read snapshots without a browser session, but must never mint
  writable authority, accept mutations, or expose session/token administration.
  `kata ui` opens that validated origin directly. Cookie-only ambient state is
  ignored; a session header still opts into split cookie-plus-header auth.
- **CSP keeps code strict while allowing required layout state.** Production
  scripts stay same-origin-only, with `script-src 'self' 'wasm-unsafe-eval'` for
  Shiki's regex engine; JavaScript `eval` and inline scripts stay blocked.
  Dynamic positioning and CSS custom properties use the narrow
  `style-src-attr 'unsafe-inline'` allowance—never extend that exception to
  scripts.
- **Snapshot consistency and post-commit event delivery.** Matching snapshot
  ETags perform no projection reads, and a built snapshot captures its cursor
  inside the same consistent backend read. SQLite and PostgreSQL must preserve
  identical scoping, filtering, and project isolation. A `sync.reset_required`
  frame latches unconditional refresh until a `200` snapshot succeeds; failed
  resets retry and cannot fall through to ETag `304` acceptance or writable
  stale authority. Every visible mutation, including project merge, durably
  advances the cursor. Project catalog mutations (including config-reconciled
  federation replica creation, host-service project creation, and recurrence
  CRUD) return their exact transaction event, broadcast it to live clients, and
  enqueue it for mutation hooks without post-commit rediscovery—delivering it
  immediately after commit before response-only reads or credential persistence
  can fail. If project initialization fails after commit, it still delivers the
  retained event; successful orphan cleanup instead broadcasts the reset cursor
  reserved by that cleanup transaction. Recurrence deletion requires `If-Match`
  and checks the visible revision atomically in the deletion transaction.
  User-initiated project events retain the attributed actor (`system` is
  reserved for internal project creation, rename, and merge). Project and
  recurrence events remain hook-eligible for both exact and `*` subscriptions,
  and relationship and link projections exclude endpoints in archived projects.

## Actor attribution

Every mutation records an actor string. Local precedence is
`--as` > `$KATA_AUTHOR` > `$USER` > `git config user.name` > `anonymous`. `$USER`
ranks above `git config user.name` on purpose: login names such as `wesm` read
more cleanly as event actors and owner tokens than display names with spaces such
as `Wes McKinney`. In shared identity mode the daemon derives the actor from the
bearer token and ignores any body-supplied actor.

Actors are free-form snapshots stored on each event, not foreign keys into a user
table. kata has no global user registry; nodes in a federated deployment are
disambiguated by their instance UID. Storing snapshots keeps historical audit
readable after a person is renamed or a token is revoked.

## Closure is an explicit act, never inferred from git

kata does not scan commit messages, branches, or pull requests to decide that an
issue is done. Inferring closure from git history recreates what the design notes
call the "beads gravity well": commit-message conventions, orphan checks, branch
heuristics, and workflow linting that drift out of sync with reality.

Instead, closing is an explicit API mutation. CI or merge automation that knows
which issues a change resolves calls the close endpoint directly and can attach
source metadata (provider, repository, pull request, commit) in the event
payload. This supports merge-driven closure without turning kata into a git
workflow engine. Because closing asserts completion, it carries more than a
status flip (a reason, a substantive message, and typed evidence) so a reviewer
can later verify the claim. The user-facing rules are in
[close discipline](../guide/concepts.md#close-discipline).

## Hooks: local automation with a hard boundary

Hooks run local commands in response to subscribed issue, project, recurrence,
and cron events. They are deliberately constrained:

- They fire **after** the database commit, asynchronously, on a bounded worker
  pool. A hook can never block or roll back a state change.
- They are invoked with `exec.Command(cmd, args...)`: **no shell**, and no
  environment-variable expansion of arguments. Event data reaches a hook as JSON
  on stdin and a small set of `KATA_*` scalar environment variables.
- This avoids the obvious shell-injection surface, but a hook is **not a
  sandbox**. It runs with the daemon's OS user and inherits no kata internals
  beyond the documented variables. Operators who need OS-level isolation should
  write hooks that re-exec under their own sandbox (a container, `firejail`,
  `bwrap`, and so on).

In a shared deployment, hooks are server configuration: they run on the server
with the server's OS user. A developer's committed `.kata.toml` must never be
able to cause server-side code execution, which is why workspace-local hook
configuration is excluded and `.kata.toml` carries only the project binding.
Hooks are configured globally on the daemon host, not per workspace.

## `kata doctor` checks the system, not the workflow

`kata doctor` is read-only and reports on system health only: daemon
reachability, database integrity, schema drift, stale runtime files, config parse
errors, and skill-install drift. It never lints the workflow (no "stale open
issues," no "dangling owners," no commit-reference orphans) and it never mutates
state. Its recommendations are limited to system-repair commands such as
reloading the daemon or reinstalling skills. Keeping diagnostics free of workflow
opinions is what makes the command safe to run anywhere and trustworthy when it
does flag something.

## Deliberately out of scope

Some exclusions are permanent design choices rather than unbuilt features:
workspace-local behavior overrides, per-issue SSE subscriptions, bulk mutation
endpoints, a `(kata-#N)` commit-message convention, and the workflow lints
noted above. Outbound webhooks are out of scope except for MCP Events. There
the daemon, not the MCP process, stores subscriptions and sends signed
callbacks to a verified HTTPS endpoint. It sends them for `kata.inbox.changed`
only, with no general webhook surface. See
[MCP Events](../operations/mcp-events.md).

The list of non-goals is itself a design tool: it keeps the surface small enough
that an agent can learn the whole system and a human can audit it. Features that
later earned their place, such as federation, a constrained priority field, and
token authentication, were added narrowly and only after real use justified
them, not speculatively.

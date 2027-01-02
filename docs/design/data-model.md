---
last_edited: 2027-01-02
---

# Data model and durability

This note explains the parts of kata's data model that are easy to get wrong and
hard to reconstruct from the schema alone: how identity works, why the audit log
is the spine of the system, and the cursor invariant that lets a client miss a
purge without missing data. It complements the
[architecture principles](architecture.md) and the
[federation design notes](federation.md), which build on the event model
described here.

## Two identities per issue

Every issue (and project) has a stable ULID `uid` that never changes. The
`uid` is the authoritative identity: it survives schema cutovers, it is unique
across instances, and it is what event payloads and links reference. Agents and
humans, however, work with a `short_id`, derived from the lowercased suffix of
the ULID and extended only as far as needed to stay unique within the project.
The short ID is a display label, not the identity; legacy numeric references no
longer resolve. See [issue identity](../guide/concepts.md#issue-identity) for the
reference forms.

Keeping the two separate is what makes the rest of the model portable. Links
store both endpoint UIDs and the integer foreign keys used for hot-path joins,
and database triggers reject any drift between them, so the UID view and the
local-id view can never disagree. When an issue is purged, its `short_id` is
retained in a tombstone so external references stay meaningful and a future issue
whose ULID suffix would collide is steered to a different short ID.

## The event log is the spine

State changes are not just stored; they are recorded. Three rules follow:

- The **events** table is append-only and is the authoritative record of every
  state change. Each event carries the actor, a stable event `uid`, the
  originating instance UID, and a payload with the field-level diff.
- The **comments** table stores current comment bodies plus optional teammate
  attribution under the accountable author. Comment bodies can be edited in
  place for redaction while preserving UID, author, teammate, and creation
  time; there is no comment delete short of issue purge.
- Issues themselves are mutable current-state rows, but every mutation emits an
  event, so the current row is always reconstructable from history.

This is what makes kata auditable by construction, and it is the foundation the
[federation fold engine](federation.md) later relies on to converge replicas.

### The destructive ladder

Removal is staged so that the reversible and irreversible steps are clearly
separated:

1. **Close**: the issue is closed but fully visible.
2. **Delete** (`--force`): sets `deleted_at`; the issue is hidden but
   recoverable. Emits `issue.soft_deleted`.
3. **Restore**: clears `deleted_at`. Emits `issue.restored`.
4. **Purge** (`--force --confirm`): irreversible. In one transaction it
   cascade-deletes the issue's comments, links, labels, and events, then writes a
   `purge_log` row that is intentionally **outside** the cascade so the audit of
   the deletion survives the data it describes.

The `purge_log` row keeps the purged issue's title. Purging a whole project
writes one row per issue too, so references from other projects still resolve
as removed, but leaves the titles empty.

Both destructive verbs require an exact confirmation string (or an interactive
prompt with a TTY), so neither can fire by accident or from a careless script.

## The purge cursor reservation invariant

Events are broadcast over SSE only after the database commit, and each event's
monotonic id doubles as the stream cursor. Purge complicates this: deleting
events leaves a hole in the id sequence, and a client reconnecting with an old
cursor must not silently skip the fact that history changed underneath it.

kata solves this by reserving a synthetic cursor at purge time. In the same
transaction that deletes events, the daemon advances the events table's
autoincrement sequence by one **without inserting a row**, and stores that
reserved value as `purge_log.purge_reset_after_event_id`. The reserved value is
therefore strictly greater than every real event id that existed at the moment of
the purge, and the next genuine event continues from `reserved + 1`, so the
synthetic cursor is unique and can never be assigned to a real event.

On reconnect (over SSE or polling), the daemon computes the maximum
`purge_reset_after_event_id` greater than the client's cursor. If one exists, the
client's cursor predates a purge: the daemon sends a single `sync.reset_required`
control signal carrying that maximum value and the client drops its cache,
refetches state, and adopts the reserved id as its new cursor. Using the maximum
collapses any number of accumulated purge gaps into one reset.

Two details make this correct rather than merely plausible:

- **Strict `>` is exactly right.** Because the reserved value is strictly greater
  than every event id that existed at purge time, even a client sitting at the
  maximum real id when the purge happened is still below the reserved value and is
  correctly reset. There is no off-by-one and no need for `>=`.
- **Resets are scoped per project.** A per-project stream adds the project
  predicate when searching for reset boundaries, so a purge in one project cannot
  invalidate a client following another. The cross-project stream omits the
  predicate and sees every boundary. The exception is a purge that takes a
  parent, blocker, or related link away from an issue in another project:
  clients of that project get the same reset cursor, because their cached
  relationships are stale. This reset is kept apart from the ones federation
  reads, so losing a link never makes a spoke re-bootstrap or a hub write a new
  baseline. A spoke still resets when the purge deletes events from its project.

Saving daemon settings with a timezone also sends `sync.reset_required` to active
streams, including project-filtered streams, so clients refresh dates computed
with the default timezone. The frame keeps each stream's last cursor and closes
the stream. This notification is transient: it creates no purge boundary and is
neither replayed on reconnect nor returned by polling.

An SSE stream whose cursor sits past the daemon's current event and reset-cursor
head sends `sync.reset_required` carrying that head and closes, so a client
reconnecting after a daemon reset or restore drops stale state and resumes from
the current head.

## Polling and streaming stay in parity

The non-streaming event endpoints apply the identical purge-invalidation rule.
A polling response sets `reset_required: true` with the new baseline `after_id`
when the caller's cursor has fallen inside a purged range, and an empty event
list. An agent that polls therefore cannot silently miss events any more than a
TUI tailing the SSE stream can: both paths honor the same reset boundary, so the
choice between polling and streaming is a performance decision, never a
correctness one.

A poll whose cursor sits past the daemon's current event and reset-cursor head,
as after a restore, also sets `reset_required: true`, with that head as the new
cursor. History filtered to one issue is the exception and never requires a
reset.

## Idempotency and duplicate avoidance

Two independent mechanisms keep agents from creating duplicate issues.

**Idempotency keys.** A create request may carry an idempotency key. kata stores
a fingerprint alongside it that covers every creation-affecting field: title,
body, owner, labels, and initial links, each canonicalized so cosmetic
whitespace differences do not matter. Replaying the same key with the same
fingerprint returns the existing issue and emits no new event; replaying the same
key with a *different* fingerprint is an error rather than a silent reuse, because
the inputs materially disagree. This means a retried request is safe but a
mistaken reuse is caught.

**Look-alike soft-block.** Independently, `create` runs a full-text and
similarity search and refuses when an existing issue is too close, returning the
candidates so the caller can comment instead. An issue is too close when its
title is the same as the new title, as the reference linked below defines it,
or when its weighted title and body overlap reaches 0.7. A title is compared
without its body in the first case because clients that create issues in code
write the same fixed body into each one, which makes body overlap say nothing
about the work. A closed issue needs the overlap as well, because recurring work
reuses the titles of finished issues. One word alone is too weak a signal, so a
title with one word needs body overlap unless the caller sends
`lookalike_body: "ignore"` and scores titles alone. This check
is bypassable with `force_new`, and a caller that wants the issue and the
candidates sends `lookalikes: "report"`. If fewer than 20 candidates qualify, an
exact-title fallback checks up to 20 issues, shortest bodies first, when
full-text search fills its page or the title lacks searchable terms. Non-ASCII
title text also keeps the fallback because store tokenizers may differ. See
[issue lifecycle](../reference/cli.md#issue-lifecycle) for what counts as a
word, the matching rules, client options, candidate fields, and limits.

Where the two interact, **idempotency wins**: an idempotent reuse never emits a
duplicate even when `force_new` is set. The retry-safety guarantee takes
precedence over the force-new escape hatch.

## MCP Events subscriptions

The daemon stores each MCP Events subscription in the `mcp_event_subscriptions`
table. There is no separate delivery journal: the `events` table is the ordered
durable log, and the delivery worker reads it once for every subscription. A row
holds:

- **Identity:** the `sub_` ID, which hashes the owner, event name, canonical
  arguments, and callback URL. The owner is stored as an authority and a subject.
- **Endpoint:** the callback URL, the AES-256-GCM sealed signing secret, the
  previous secret during the 60-second rotation window, and the time the endpoint
  was verified.
- **Lifecycle:** state (`active` or `ended`), an end reason, and an optional
  expiry. A null expiry means no expiry.
- **Fences:** a random `incarnation` set when the row is created, and a
  `generation` that rises on unsubscribe, end, and reactivation.
- **Change flag:** `dirty`, set when an archive change may have changed the
  recipient's inbox and cleared when a ping is queued for it.
- **Visible projects:** `catalog_version`, a fingerprint of the selected
  projects the owner could see when the subscription was activated or last
  rechecked. After an access, team, or project creation, archive, restore or
  merge event, the worker recomputes it and marks the row dirty only if it changed,
  so a loss of access wakes the receiver and an unrelated owner hears
  nothing. A worker stores fingerprints only if no such event or purge
  followed the archive head it scanned to. Otherwise another worker may have
  stored newer ones, and the later scan that reads the change recomputes them.
  When visibility may have changed unseen, the value becomes `unknown`, which
  matches no fingerprint, so the next recomputation marks the row. That
  happens when the owner's authority cannot be checked during a refresh, and
  when such a change committed while a subscription was being activated.
- **Delivery:** one pending item (a ping or a terminated notice) with its exact
  body, its stable message ID, attempt count, next attempt time, and claim token
  and deadline.
- **Diagnostics:** failure aging, dead-letter count, and a failure category.

The `meta` row `mcp_events_scan_position` is the daemon-wide `events.id` the
worker has matched up to. The worker reads events after it, marks the
subscriptions each one concerns dirty, and advances it with a conditional
update, so daemons that share a database never move it backwards. Marking is
idempotent, so a range scanned twice costs at most an extra ping. Because the
position is stored, events committed while no daemon runs are matched at the
next start.

A federation pull commits remote events before it applies them, so the worker
can match a pulled event against projections the pull has not updated. The
transaction that applies the pull writes the `meta` row `mcp_events_rematch`:
the lowest and highest events applied since a worker last matched them, and a
fresh token. Events replayed after a federation reset count too, even when
they originated on this daemon. A worker on any daemon matches the part of
that range up to the published scan position again. Another worker may still
hold later events it read before the pull applied them, so the worker then
moves the start of the range past what it matched, or deletes the row once
it matched all of it. Either change happens only if the token is unchanged,
so a pull applied meanwhile is not lost.

One global `events.id` order is safe as a scan position because event ids
become visible in id order. PostgreSQL inserts hold an advisory lock from
before the insert until commit, and SQLite has a single writer. The position
starts at the archive head, which includes the reserved purge-reset positions,
so it never rediscovers a purge that has already passed. A purge or project
stream reset after it removed events the worker can no longer read, so it marks
the subscriptions whose owners can see that project dirty.

Several daemon processes can serve one PostgreSQL database, so delivery is
claimed in the database with a conditional update. Every settlement is
conditional on the incarnation, generation, message ID, and claim token. Fencing
protects stored state, not bytes already on the network, so delivery is at least
once.

The `meta` row `mcp_events_key_check` holds an HMAC of a fixed string under the
Events key. It proves which key sealed the rows without revealing it. The Events
key itself lives in a file outside the database.

Subscriptions are JSONL kind `mcp_event_subscription`. Full-database export,
backup, and the SQLite cutover carry them and the key-check row, but never the
scan position. A restored database therefore starts a new position and marks
every active subscription dirty once, because a restore can roll an inbox back
without any new event. Project
exports, merges, and `--as-standalone` normalization exclude both, and no
partial import writes or replaces the destination's key check. See
[MCP Events](../operations/mcp-events.md) for operator behavior.

## Schema evolution

SQLite upgrades that only advance the version, add or drop indexes, add an
empty table, or run bounded in-place table updates register a complete version
chain in `inPlaceUpgrades` in `internal/db/sqlitestore/schema_upgrade.go`.
Startup applies the canonical tables and indexes, drops retired indexes, runs
registered in-place steps, and stamps the schema version in one transaction
under the cutover lock. Schemas 41 and later reach the current schema this way.
The 49 to 50 step adds the empty `mcp_event_subscriptions` table and its
indexes. The 50 to 51 step drops `idx_events_resolved_issue_uid` and adds
`idx_events_issue_uid_id`; an upgrade that starts before schema 43 skips
creating the index it would drop. The 52 to 53 step adds
`idx_events_project_moves`. Schemas 54 through 56 advance only the schema
version in place on SQLite, without changing tables or indexes. Schema 57 adds
`accepted_upstream` to `pending_claim_requests`, schema 58 sets aside pending
claims at upgrade, and schema 59 rebuilds `cron_runs` without its status check
constraint and adds `idx_cron_runs_project_skipped`. Schema 60 adds the
partial indexes `idx_events_cron_summary_v2` and `idx_cron_runs_summary_v2`,
schema 61 adds the empty `cron_access_policies` and `cron_access_teams` tables,
schema 62 adds the partial index `idx_events_close_idempotency`, schema 63
adds the partial index `idx_events_claim_violated`, and schema 64 adds `access`
to `api_tokens`, defaulting to `write`. An unrestricted write token keeps the
plain SHA-256 of its plaintext as `token_hash`; a restricted token (currently
`read`) stores a domain-separated v1 digest (`kata:api-token:restricted:v1\0`
plus the plaintext), so a daemon from before schema 64 cannot authenticate it
and future token restrictions can share the same two-branch lookup. Schema 65
adds `idx_issue_claims_issue` and `idx_pending_claim_requests_issue`.
Schema 68 splits PostgreSQL search text at ASCII punctuation and rebuilds
issue and comment search data. SQLite needs only the version change.

Schema 69 adds the independent FTS5 index `close_messages_fts` for close
messages. SQLite creates the index and its insert and delete triggers, then
backfills it from existing `issue.closed` events in the same transaction. The
index keys each message by event ID, so earlier close messages stay searchable
after a reopen.

Schema 70 adds `idx_events_link_history` to SQLite for federation link replay.

Schema 71 rebuilds `issue_sync_bindings` in place to allow different
providers on a project while preserving binding IDs and status rows.

SQLite and PostgreSQL share one schema version. Schema 72 adds the optional
PostgreSQL comment vector tables and advances only the version in the main
SQLite database. Older binaries refuse to open that database after the
upgrade. The SQLite vector sidecar adds its comment tables in place.

Schema 74 indexes folded text in SQLite so `kata search`, the browser's board
search, and task pickers ignore the same
[case and accent differences](../reference/cli.md#case-and-accents). SQLite
recreates its three full-text tables and their triggers and refills the tables
in one transaction on first start. The triggers call `kata_fold`, a function
Kata registers on its own connections, so another SQLite client can't add or
delete issues, comments, or close events, or edit issue or comment text.
PostgreSQL adds `kata_fold(text)` and stores folded titles, bodies, and comments
for board search and task pickers while keeping its `unaccent` full-text search.

Schema 75 adds the first event to the unique index on active federation
quarantines, so a direct spoke can hold several refused groups at once.

Schema 76 adds the partial index `idx_events_issue_status` to both backends. It
covers only the events that can change an issue's status, so showing a closed
issue doesn't read its other edits.

Schema 77 changes only PostgreSQL's search function, which now indexes the
beginning of a text that exceeds PostgreSQL's limit on search data. SQLite
records the new version.

Schema 78 adds `idx_events_project_events` for `project.%` lookups and indexes
link-bearing event endpoints (`event_link_refs` in SQLite; `kata_event_link_uids`
and `idx_events_link_uids` in PostgreSQL) so scoped federation apply scales with
the batch instead of project or binding-group history.

Schema 79 adds `federation_reset_import_mappings` (and its
`idx_federation_reset_import_mappings_owner` index) plus
`federation_bindings.replay_generation` so a spoke preserves external import
mappings across hub purge resets.

Schema 80 adds `idx_events_project_created` on `(project_id, created_at)` and
`idx_events_project_type_id` on `(project_id, type, id)` (with
`text_pattern_ops` on PostgreSQL) so project time-window digests and type-filtered
event queries seek matching rows instead of scanning the project's full event log.

Other changes to existing tables, triggers, or FTS indexes generally use JSONL cutover. Kata exports the current
database to JSONL exactly as stored, imports that JSONL
into a fresh database at the binary's current schema, applies deterministic fill
rules for anything an older export version lacked, validates, and atomically
swaps the database files into place.

This choice does several jobs at once. The JSONL export is git-friendly and
doubles as the supported [backup and restore](../operations/backup-restore.md)
format. Importing into a fresh database sidesteps the fragility of rewriting live
tables. And the fill rules are deterministic (backfilled identifiers are derived
from a stable seed rather than generated randomly), so the same legacy record
produces the same UID on every machine and every re-run, which is precisely what
lets independently upgraded instances later federate without identity conflicts.

A single `instance_uid` written at first initialization identifies the
installation, and every event and purge-log row carries its own `uid` plus the
`origin_instance_uid` that produced it. That provenance is recorded from day one,
in single-user installs that may never federate, so the audit log is sync-ready
without a later disruptive migration.

## Storage backends

The durable domain contract lives in `internal/db` as `db.Storage`: domain
types, parameter/result structs, sentinel errors, and backend-neutral helpers.
Concrete SQL implementations live beside it (`internal/db/sqlitestore`,
`internal/db/pgstore`), and production entry points select a backend through
`internal/db/storeopen` from the resolved DSN.

This boundary is intentionally narrow in production code: daemon and CLI paths
should hold `db.Storage` after opening. Concrete store types are appropriate
inside backend packages, SQLite-specific JSONL cutover code, and tests that
assert SQL details.

SQLite bootstraps a fresh database from its canonical `schema.sql` and upgrades
older files through the upgrade paths described above. Postgres also
installs fresh databases from a canonical current `schema.sql`. Because no
Postgres backend predates its first public release, development-only versions
are not represented as compatibility migrations. The first released Postgres
schema is the migration floor. Later releases add immutable forward migration
assets from released versions; each asset names its exact source and target
versions, and its version stamp is written in the same transaction as its SQL.

Schema 27 adds nullable `comments.teammate` on both backends. Existing rows
remain unattributed. JSONL and federation payloads carry the optional field;
author canonicalization continues to rewrite the accountable actor while
retaining teammate attribution. Upgrade every hub and spoke on a federation
path before relying on preservation because an older daemon can omit the field
while materializing and re-exporting comment state.

Postgres never uses the ambient `public` schema. A standalone open defaults to
the dedicated `kata` schema; configured opens accept one restricted lowercase
identifier and replace any DSN-provided `search_path` with that single quoted
schema. Bootstrap mode creates an empty target schema, installs the canonical
schema or applies registered forward migrations, and holds a
transaction-scoped advisory lock. Schema creation, schema SQL, and the version
stamp therefore become visible together, even when several processes start
concurrently. A pre-existing non-empty schema without migration metadata is
treated as a conflict rather than adopted.

Validation mode performs no DDL and requires the exact binary schema version.
It is the runtime-role path after a separate migration role runs `kata storage
postgres migrate`. Older versions require a complete registered migration
chain; newer versions fail closed until a matching binary is used. This keeps
schema ownership with kata without requiring the serving credential to hold
schema-creation privileges. The production ceremony and grants are documented
in [PostgreSQL operations](../operations/postgres.md).

Postgres transport treats the database as a separate high-trust system, not as
an extension of federation's explicitly enrolled peer trust. Every remote
primary or fallback connection therefore requires TLS with server identity
verification before dialing. Unix sockets and exact loopback hosts may use
plaintext. A separate explicit insecure-storage opt-in exists for isolated
labs; it is never inferred from a private address or federation setting.

Postgres mutation helpers retry the complete transaction only for serialization
failure, deadlock, or explicit lock-unavailable SQLSTATEs. Connection failures
are not retried because their commit outcome may be ambiguous. Serializable and
repeatable-read helpers always roll back a failed attempt before retrying, and
identity-sequence reservations discover Postgres's owned sequence rather than
assuming a generated name. Constraint classification maps only query-owned
constraint names to `db.Storage` sentinels; other server errors retain SQLSTATE
and constraint diagnostics while omitting row values, hints, and query text.

SQLite has one writer at a time. Within one store handle, write transactions
take turns through a first-in, first-out write queue. Each one joins when it
begins, so the snapshot it reads is still current when it writes. The queue
hands the writer to the next waiter as soon as the current one commits or rolls
back. Without it, SQLite's busy handler leaves blocked writers sleeping and
polling, so a long transaction that restarts immediately, such as federation
materialization, can starve paced local writes, and the reverse.

- Read-only transactions, export snapshots and autocommit reads use a separate
  read-only pool so queued writers cannot take every connection a reader needs.
- HTTP requests that change state look things up through a second read-only
  pool, so slow searches, digests and exports cannot hold up a write.
- Connections open on demand and are retained for reuse: up to eight for
  ordinary reads, and up to four each for writes and for the lookups of
  requests that change state.
- Queued writers keep their FIFO position until admitted or their context ends;
  the in-process queue has no timer. Callers that need a bounded wait must
  provide a context deadline.
- Separate processes contend through SQLite's configurable `busy_timeout`; see
  [SQLite writer waiting](../reference/configuration.md#sqlite-writer-waiting).
- Federation push preparation is the one optimistic exception. It reads before
  joining the queue and retries when another write commits first; see
  [Push Replication](federation.md#push-replication).
- Other processes that open the same file still contend through SQLite's
  `busy_timeout`.

Backend parity is measured behaviorally rather than inferred from interface
satisfaction or schema shape. `internal/db/dbtest` runs the same observable
storage scenarios against fresh SQLite and Postgres stores. The Postgres
expected-failure manifest is empty: all `db.Storage` methods are implemented
and covered by shared conformance scenarios. The pgstore generator still parses
every `Storage` method and classifies it as implemented or sentinel-backed, so
future interface growth cannot silently bypass the inventory. Every method
classified as implemented must also be named by a shared conformance scenario.
New storage behavior belongs in the shared suite when it is backend-neutral;
backend-package tests remain appropriate for SQL-specific details.

JSONL replay is an atomic whole-database replacement on both backends, not a
merge. SQLite imports into a temporary file set before swapping it into place;
Postgres truncates every kata-owned table except `meta` inside the same
locked replay transaction, restores the snapshot, rebuilds derived token state,
and reconciles identity sequences before commit. This lets `kata import
--target postgres://...` create a fresh `kata` schema or replace an initialized
one with `--force` without exposing partial restored state.

`kata import --as-standalone` uses the same replay transaction for an independent
copy. JSONL normalization removes federation bindings, sync status, quarantine,
enrollments, root pins, signed provenance, root-key transition metadata, relay
delivery and reset metadata, pending attribution state, federation write leases,
pending lease requests, and `token.created` / `token.revoked` events before replay.
Issue records retain their `owner` and `assignment_expires_on` fields. The copy keeps
the fresh target's instance identity, preserves content and historical event
identities, and requires a fresh target even when called through the library.
Removing token events prevents a later ordinary restore of the copy from
recreating source authority. Ordinary restore and `--new-instance` keep their
existing authority behavior. This operation changes no schema and does not
copy configuration or credential files.

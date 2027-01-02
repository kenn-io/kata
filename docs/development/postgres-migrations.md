# PostgreSQL migrations

Kata installs a new PostgreSQL database from the current canonical schema. The
first release with PostgreSQL support is the migration floor, so the initial
release contains no historical migration SQL. A forward migration is required
only after a released schema must be upgraded in place.

## Schema version markers

Each schema version has a marker in `internal/db/testdata/schema-contracts` named `NNNNNN-<digest>.txt`. Its contents are a one-line summary. Run `make api-breaking BASE_REF=origin/main` to check the database layouts and migration history against the base branch.

If the schema check names a replacement for your draft marker, replace that file and keep the version. If the marker already exists on the base branch, preserve it and use the next schema version and the marker named by the check.

## Adding a migration

1. Add one forward-only SQL asset under
   `internal/db/pgstore/migrations/`, named
   `NNNNNN_description.up.sql`. The six-digit prefix is the target schema
   version. Keep at most one new migration per pull request and amend it in
   place until it merges.
2. Register the embedded asset in `internal/db/pgstore/migrations.go` with its
   exact source and target versions. The registry must form one complete,
   unambiguous chain from every supported released version to the current
   version.
3. Update the canonical `internal/db/pgstore/schema.sql` so a fresh install and
   a migrated install have the same physical schema.
4. Add a real PostgreSQL upgrade test that starts at the released source
   schema, runs the production migration path, and verifies both the resulting
   schema version and affected behavior.
5. Update the operator documentation with compatibility, downtime, role, and
   rollback requirements.

Kata does not run down migrations. Rollback uses a pre-upgrade backup and the
matching older binary. Do not add no-op version markers, conditional repair
DDL for impossible schema/version combinations, or a second transaction that
can separate physical schema changes from the recorded version.

## Immutable history

Once a migration reaches `main`, never edit, rename, replace, or delete it.
Correct a released migration with a new numbered forward migration. Each
target version identifies exactly one migration name.

The `migration-history` pre-commit hook compares staged migration SQL with
`origin/main` and validates target versions across the complete Git index, not
only the current commit's additions. It therefore rejects duplicate versions
accumulated across several feature-branch commits as well as changes to SQL
already on main, down migrations, and filenames outside the
`NNNNNN_description.up.sql` convention. Fetch `origin/main` before committing;
the check fails closed when the comparison ref is unavailable.

Use `KATA_MIGRATION_BASE_REF` only when the canonical base has another local
ref name, such as in an isolated test repository. `KATA_MIGRATION_DIR` exists
for checker tests and should not relocate production assets.

## Runtime guarantees

`kata storage postgres migrate` runs as the schema-owner role. It holds a
transaction-scoped PostgreSQL advisory lock and commits the migration SQL and
schema-version stamp together. Runtime credentials use validation-only startup
and cannot migrate. Preserve those properties in every future migration.

See [PostgreSQL operations](../operations/postgres.md) for the production
upgrade ceremony and role grants.

## Schema 30: issue status fields

The 29→30 migration adds four nullable TEXT columns to `import_mappings`:
`observed_status`, `observed_status_at`, `pending_event_uid`, and
`remote_locator`. Existing mappings keep their identities and receive NULL in
all four, so upgrading creates no outbound status intent. The migration adds no
table, index, trigger, function, or extension.

Stop the daemon and use schema-owner credentials for `kata storage postgres
migrate`, then start the matching binary. Adding the columns takes a brief
exclusive lock on `import_mappings`; schedule the operation while imports are
stopped. Existing table grants cover the new columns. Validation-only runtime
credentials cannot perform this upgrade. Schema 29 binaries cannot reopen
schema 30; rollback requires the pre-upgrade backup and matching older binary.

## Schema 31: shared cron definitions and run evidence

The 30→31 migration adds the `cron_jobs`, `cron_workflows`, and `cron_runs`
tables, each with an identity primary key, and four indexes on them:
`idx_cron_jobs_project_name`, `idx_cron_workflows_project_name`,
`idx_cron_runs_project_time`, and `idx_cron_runs_job_time`. It also adds the
partial index `idx_events_project_cron` on `events`, which lets federation
check for a project's cron history without scanning its whole event log.
Building that index reads every `events` row and blocks event writes while it
runs; the stopped-daemon requirement below covers this.

Run `created_at` values are UTC text with exactly nine fractional digits,
enforced by a CHECK constraint, so run history pages read the project and job
time indexes in order. Definitions and attributed run evidence have bounded
versioned JSON. Distinct run UIDs may share an occurrence key or issue. An
upgraded database starts with all three tables empty. Existing native issue
due notifications remain unchanged.

Stop serving daemons and imports, back up the database, and run the migration
with schema-owner credentials. New tables and the version stamp are committed
atomically under the existing migration lock. Reapply the runtime role grants
in [PostgreSQL operations](../operations/postgres.md) for the new tables and
sequences. Validation-only credentials cannot migrate. Fresh installations and
30→31 upgrades must have the same physical schema; startup validates it.
Versions 25–30 use the existing immutable chain followed by migration 31.

Use the matching schema 31 binary. Older binaries cannot open schema 31.
Rollback requires a pre-upgrade backup and matching older binary; there is no
down migration. Ordinary JSONL restore preserves shared definitions and run
evidence. SQLite upgrades through its normal JSONL 30→31 cutover with its
backup and swap protections.

## Schema 32: comment replies and edit times

The 31→32 migration adds nullable `reply_to_uid`, `reply_kind`, and `edited_at`
columns to `comments`. Existing comments keep their identities and receive
NULL in all three columns. The migration adds no constraints or indexes. Kata
validates reply fields before it writes them: the fields are paired, the target
is a 26-character comment UID, and the kind is `reply`, `confirm`, `refute`, or
`supersede`. `reply` is a general response; `confirm` asserts verification or
reproduction. There is no target foreign key, so a reply can arrive before its
target and survive target purge.

Upgrade federated hubs before spokes. A schema-31 hub refuses a push that
contains a reply as schema skew; the spoke keeps it pending, without
quarantine, and pushes it again after the hub upgrades.
A spoke that still runs a schema-31 binary stores pulled replies but shows
them as plain comments. Stop the daemon and run `kata storage postgres migrate`
with schema-owner credentials before starting the matching binary. Adding the
columns takes a brief exclusive lock on `comments`. Existing table grants cover
the new columns. Validation-only runtime credentials cannot migrate. Schema-31
binaries cannot reopen schema 32; rollback requires the pre-upgrade backup and
its matching older binary.

## Schema 33: project hub relay

The 32→33 migration adds the tables behind team access policies, signed root
attribution, project relay transport, and portable embedding artifacts:

- `teams`, `team_memberships`, `project_access_policies`, and
  `project_access_teams`, plus the `project_access_revision` metadata key.
  Membership belongs to a canonical actor, so rotating or revoking an
  individual token does not remove it. Existing projects default to `all`
  visibility for authenticated users. A `teams` policy with no remaining teams
  stays restricted.
- `federation_root_keys`, `federation_event_provenance`, and
  `federation_entity_provenance`. Public-key pins identify each project's root
  authority. Receipts and issue/comment creation references survive event
  compaction. Existing rows stay legacy; the migration does not manufacture
  attribution for historical authors. Private signing keys are not stored.
- A wider `api_tokens` scope constraint, so an expiring relay parent token can
  have no issue-subtree scope. `relay_config` on `federation_bindings`, and
  `relay_binding_uid`, `relay_protocol_version`, `parent_token_id`,
  `relay_reset_epoch`, and `relay_serve_downstream` on
  `federation_enrollments`. `federation_relay_outbox`,
  `federation_relay_inbox`, and `federation_relay_cursors`, with indexes for
  pending relay work.
- No new CHECK constraints. The row shapes these tables and columns need
  (identifier and digest lengths, enumerations, positive epochs and
  sequences, cursor ordering, relay enrollment shape and artifact size bounds)
  are validated in Go for native writes, JSONL import and federation ingest;
  the widened `api_tokens` scope constraint rewrites a pre-existing one.
- `federation_embedding_artifacts`, which retains original little-endian
  float32 vectors and their chunk manifests independently of the local vector
  index. Pre-content staging is limited to 32 artifacts and 32 MiB per project
  for 24 hours and is excluded from durable presence. The table starts empty;
  upgrading does not request embeddings or convert a lossy index into original
  vectors.

Stop the daemon and run `kata storage postgres migrate` as the schema owner.
The migration and the version stamp commit under the existing schema advisory
lock. Refresh runtime grants for the eleven new tables using the procedure in
[PostgreSQL operations](../operations/postgres.md), then start the matching
binary. Validation-only runtime credentials cannot perform this upgrade. Schema
32 binaries cannot reopen schema 33; rollback requires a pre-upgrade backup and
the matching older binary. Whole-database backups retain policies, team
memberships, receipts, relay state, and artifacts; project exports exclude the
hub-local administrative objects and relay delivery state.

## Schema 34: comment reply lookup index

The 33→34 migration adds the partial `idx_comments_reply_to` index on
`comments(reply_to_uid)` for rows with a reply target. It supports finding
replies across issues. Existing comments, reply links, and edit timestamps are
unchanged; the migration adds no columns or constraints. Fresh PostgreSQL and
SQLite databases include the same index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Creating the
index scans `comments` and blocks writes while it runs; allow an offline window
that fits the comment table's size. Existing table grants remain sufficient.
Validation-only runtime credentials cannot migrate. Versions 25–32 follow the
existing immutable migration chain before applying schema 34. SQLite uses its
normal JSONL cutover with backup and swap protections.

Start the matching schema 34 binary after migration. Older binaries cannot open
schema 34. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 35: move history lookup index

The 34→35 migration adds the partial `idx_events_moved_from` index on `events`
for `issue.moved` rows, keyed by the payload's `from_project_uid` and
`from_short_id`. Kata uses it to resolve an issue's former project-qualified
short ID and to keep that ID reserved when it assigns new short IDs, without
scanning issues or events. Existing events and issues are unchanged; the
migration adds no columns or constraints. Fresh PostgreSQL and SQLite databases
include the same index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Creating the
index reads every `events` row and blocks event writes while it runs; allow an
offline window that fits the event table's size. Existing table grants remain
sufficient. Validation-only runtime credentials cannot migrate. Versions 25–34
follow the existing immutable migration chain before applying schema 35. SQLite
uses its normal JSONL cutover with backup and swap protections.

Start the matching schema 35 binary after migration. Older binaries cannot open
schema 35. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 38: comment reply target index

The 35→38 migration adds the partial `idx_events_reply_to` index on `events`,
keyed by the payload's `reply_to_uid` for `issue.commented` rows with a reply
target. Kata uses it to distinguish purged targets from comments that have yet
to sync, without scanning event history for each missing target. Existing events
are unchanged; the migration adds no columns or constraints. Fresh PostgreSQL
and SQLite databases include the same index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Creating the
index reads every `events` row and blocks event writes while it runs; allow an
offline window that fits the event table's size. Existing table grants remain
sufficient. Validation-only runtime credentials cannot migrate. Versions 25–35
follow the existing immutable migration chain before applying schema 38. SQLite
uses its normal JSONL cutover with backup and swap protections.

Start the matching schema 38 binary after migration. Older binaries cannot open
schema 38. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 39: comment handle lookup index

Showing one issue now looks up comment handle collisions by suffix. The 38→39
migration adds `idx_comments_uid_handle` on `comments(lower(substr(uid, 21)))`.
It then runs `ANALYZE comments` so suffix lookups can use the index immediately.
Fresh PostgreSQL and SQLite databases include the same index. Existing handles,
comments, columns, and constraints stay unchanged.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Creating the
index scans `comments` and blocks comment writes while it runs; allow an offline
window that fits the comment table's size. Existing table grants remain
sufficient. Validation-only runtime credentials cannot migrate. Versions 25–38
follow the existing immutable migration chain before applying schema 39. SQLite
uses its normal JSONL cutover with backup and swap protections.

Start the matching schema 39 binary after migration. Older binaries cannot open
schema 39. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 41: separate comment search documents

Comment writes and issue title or body edits now index only the changed
document. The 39→41 migration builds a GIN expression index on comment bodies,
removes the aggregate comment triggers, and rebuilds `issues_search` from titles
and bodies alone. It then analyzes comments and issue search rows. Fresh installs
use the same schema.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Allow an offline
window for reading and indexing all comment bodies and rebuilding the issue
vectors. Existing runtime table grants remain sufficient.
Validation-only runtime credentials cannot migrate. SQLite upgrades through its
existing JSONL cutover, which rebuilds both search indexes.

Search terms can match across the issue and separate comments. Scores combine
each word's best document rank, so result order can change.
Comment search cost follows the number of matching comments.
On SQLite, a phrase must fit within one document; words split between two
comments no longer form a phrase. Older binaries cannot open schema 41.
Rollback requires the pre-upgrade backup and its matching binary.

## Schema 42: issue creation-order indexes

Creation-order issue pages can read indexes within one project or across all
projects. The 41→42 migration adds `idx_issues_project_created` on
`issues(project_id, created_at, id)` and `idx_issues_created` on
`issues(created_at, id)`, both restricted to rows where `deleted_at IS NULL`.
It then runs `ANALYZE issues`. Fresh PostgreSQL and SQLite databases include
these indexes; SQLite indexes normalized creation instants.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
indexes reads `issues` and blocks issue writes; allow an offline window that
fits the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. Versions 25–41 follow the existing
immutable migration chain first. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Start the matching schema 42 binary after migration. Older binaries cannot open
schema 42. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 43: resolved issue history index

Issue history can find federated events whose issue UID is stored only in the
payload without scanning unrelated history. The 42→43 migration adds
`idx_events_resolved_issue_uid` on the resolved issue UID and event ID, then runs
`ANALYZE events`. The identity uses a nonempty envelope `issue_uid` first, then
payload `issue_uid` or `uid` for `issue.*` events. Fresh PostgreSQL and SQLite
databases include the same index. Event contents and table columns stay intact.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; allow an offline window that fits
the event log's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. Versions 25–42 follow the existing immutable
migration chain first. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Start the matching schema 43 binary after migration. Older binaries cannot open
schema 43. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 44: reset reference lookup index

The 43→44 migration adds the partial `idx_events_reset_from` index on `events`
for `sync.reset_required` rows, keyed by the payload's `from_project_uid` and
`from_short_id`. It speeds up lookups of receiver-local former issue references.
Fresh PostgreSQL and SQLite databases include the index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; allow an offline window that fits
the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Start the matching schema 44 binary after migration. Older binaries cannot open
schema 44. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 45: issue UID prefix index

UID prefix lookups can seek matching issues without scanning unrelated issues.
The 44→45 migration adds `idx_issues_uid_prefix` on `issues(uid text_pattern_ops)`
and `idx_issues_project_uid_prefix` on `(project_id, uid text_pattern_ops)`,
then analyzes `issues`. Fresh PostgreSQL installs include the same indexes.
SQLite uses indexes on `(uid COLLATE NOCASE, uid)` and
`(project_id, uid COLLATE NOCASE, uid)` to seek global and project-scoped
prefixes. Matching stays case-insensitive. SQLite orders candidates by their
case-insensitive UID value, then original bytes. PostgreSQL matching stays
case-sensitive and candidates use byte order in every database locale. This
can change the order of mixed-case candidates on locale-based databases.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `issues` and blocks issue writes; allow an offline window that
fits the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Start the matching schema 45 binary after migration. Older binaries cannot open
schema 45. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 46: ready priority indexes

`kata next` and MCP `kata_next` can walk ready issues in priority order within
one project or across all projects. The 45→46 migration adds
`idx_issues_project_ready_priority` on
`issues(project_id, COALESCE(priority, 5), updated_at DESC, id DESC)` and
`idx_issues_ready_priority` without `project_id`. Both indexes contain only
open issues where `deleted_at IS NULL`. It then runs `ANALYZE issues`.
Unset priorities sort after P4. Fresh PostgreSQL and SQLite databases include
these indexes; SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
indexes reads `issues` and blocks issue writes; allow an offline window that
fits the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. Versions 25–44 follow the existing
immutable migration chain first.

Start the matching schema 46 binary after migration. Older binaries cannot open
schema 46. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 47: cross-project ready update-order index

Limited cross-project ready lists can read issues in update order without
sorting every open issue. The 46→47 migration adds `idx_issues_ready_updated`
on `issues(updated_at DESC, id DESC)` for open issues where
`deleted_at IS NULL`, then runs `ANALYZE issues`. It supports
`kata ready --all --limit N`, MCP `kata_ready`, and `GET /api/v1/ready`.
Fresh PostgreSQL and SQLite databases include the index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `issues` and blocks issue writes; allow an offline window that
fits the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. Earlier versions follow the existing
migration chain first. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Start the matching schema 47 binary after migration. Older binaries cannot open
schema 47. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 48: project departure cursor index

SQLite project event polling and streaming can seek past earlier departures
with `idx_events_moved_from_id`. The 47→48 PostgreSQL migration adds the same
partial index on `events`, keyed by the payload's `from_project_uid` and `id`
for `issue.moved` rows. PostgreSQL's event query stays unchanged. Fresh databases
include the index. SQLite stores at schema 41 or later upgrade [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; allow an offline window that fits
the table's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate.

Start the matching schema 48 binary after migration. Older binaries cannot open
schema 48. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 49: cron run history index

Cron replay looks up each incoming run's observation history by UID. The 48→49
migration adds `idx_events_cron_run_uid` on `events`, keyed by project, event
type, and the payload's run UID for `cron.%` events. Fresh databases include
the index. SQLite adds it in place, with an atomic schema-version update.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; reserve an offline window sized
for the table. Existing runtime grants remain sufficient. Validation-only
runtime credentials cannot migrate.

Start the matching schema 49 binary after migration. Older binaries cannot open
schema 49. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 50: MCP Events subscriptions

The 49→50 migration adds the `mcp_event_subscriptions` table, with a text
primary key `id`, and three indexes: `idx_mcp_event_subscriptions_due` on
`(state, next_attempt_at)`, `idx_mcp_event_subscriptions_principal_callback`
on `(principal_key, callback_url)`, and `idx_mcp_event_subscriptions_ended` on
`(state, ended_at)`. The table holds one row per daemon-owned MCP Events
subscription, including callback delivery and retry state. It has no CHECK
constraints; Go validates rows before they are stored or imported. An upgraded
database starts with the table empty. The delivery worker's scan position is a
`meta` row, `mcp_events_scan_position`, written when Events first starts.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. The migration
creates a new table and indexes without scanning existing data. Reapply the
runtime role grants in [PostgreSQL operations](../operations/postgres.md) so
the runtime role can read and write the new table. Validation-only credentials
cannot migrate. Versions 25–49 follow the existing immutable migration chain
before applying schema 50. SQLite adds the empty table and its indexes in
place, with an atomic schema-version update.

Start the matching schema 50 binary after migration. Older binaries cannot open
schema 50. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 51: issue history index on the event header

Every issue event now carries its issue UID in the `events.issue_uid` header
column, so issue history no longer needs an index built from the payload. The
50→51 migration drops `idx_events_resolved_issue_uid`, adds
`idx_events_issue_uid_id` on `events(issue_uid, id)` for rows where `issue_uid`
is set, then runs `ANALYZE events`. Per-issue history and federation reads seek
the header UID and read events in ID order. Fresh PostgreSQL and SQLite
databases include the same index. Event contents and table columns stay intact,
and `idx_events_issue_uid` is unchanged.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; allow an offline window that fits
the event log's size. Existing table grants remain sufficient. Validation-only
runtime credentials cannot migrate. Versions 25–50 follow the existing
immutable migration chain first. SQLite stores at schema 41 or later upgrade
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup):
schemas 43 through 50 drop the old index, and schemas 41 and 42 never create it.

Start the matching schema 51 binary after migration. Older binaries cannot open
schema 51. Rollback requires the pre-upgrade backup and matching older binary;
there is no down migration.

## Schema 52: shared vector catalog

The 51→52 migration converts the optional PostgreSQL vector catalog to Kit's
layout in place. Stored vectors, revisions, and generation keys stay intact;
no re-embedding is needed. Databases without the optional tables advance too.
The conversion rewrites every chunk and may need space for roughly another copy
of the chunk data, plus index and WAL space. Ordinary `VACUUM` makes dead-row
space reusable but usually does not shrink files.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Allow a stopped
window for converting the vector rows and rebuilding their index. Existing
runtime table and sequence grants remain sufficient, and runtime credentials
cannot migrate. Start the matching schema 52 binary after migration. Older
binaries cannot open schema 52; rollback requires the pre-upgrade backup and
matching older binary.

## Schema 53: move events by destination project

Every federation poll checks whether an issue ever moved into the polled
project, because a peer without move support cannot read that project. Without
an index, that check read through all of the project's events whenever the
project had no incoming move. The 52→53 migration adds
`idx_events_project_moves` on `events(project_id, id)` for `issue.moved` rows,
then runs `ANALYZE events`. The check becomes one index lookup. Fresh
PostgreSQL and SQLite databases include the same index, and event contents and
table columns stay intact.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes; allow an offline window that fits
the event log's size. Existing table grants remain sufficient, and runtime
credentials cannot migrate. SQLite stores at schema 41 or later upgrade
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
Start the matching schema 53 binary after migration. Older binaries
cannot open schema 53; rollback requires the pre-upgrade backup and matching
older binary.

## Schema 54: held federation cursors

Schema 54 changes the recorded version without changing tables or indexes.
The version prevents older binaries from deleting held federation edits during a reset.

## Schema 55: local federation event fence

Schema 55 changes only the recorded version. It prevents older binaries from
deleting local-only federation events during a reset. Run `kata storage postgres migrate`
with schema-owner credentials before starting the new binary. SQLite upgrades in place.

## Schema 56: issue metadata index

A metadata key filter, such as `kata list --all --meta work.attention`, read
every issue's metadata, so its cost grew with the whole issue table. The
55→56 migration adds `idx_issues_metadata`, a GIN index on
`issues(metadata::jsonb)`, then runs `ANALYZE issues`. Key filters now find
matching issues through the index. On 100,000 issues in 50 projects, with 200
carrying the key, the filtered list took about 6 ms instead of 27 ms; on
1,000,000 issues, about 43 ms instead of 121 ms. The index was about 2.5% of
the issue table's size. Filters on a key and value (`--meta key=value`) are
unchanged. Fresh PostgreSQL databases include the same index; SQLite has no
equivalent index and only records the new version.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `issues` and blocks issue writes; it took about half a second for
1,000,000 issues, so allow an offline window that fits the table's size.
Existing table grants remain sufficient, and runtime credentials cannot
migrate. SQLite upgrades in place. Start the matching schema 56 binary after
migration. Older binaries cannot open schema 56; rollback requires the
pre-upgrade backup and matching older binary.

## Schema 57: accepted federation claims

Schema 57 records accepted claims separately and prevents older binaries from
overwriting their acceptance. Stop daemons and imports, back up the database,
and run `kata storage postgres migrate` with schema-owner credentials. Adding
the column takes a brief table lock. SQLite upgrades in place. Rollback requires
a pre-upgrade backup and its matching binary.

## Schema 58: set aside queued claims

Schema 58 sets aside requests pending at upgrade so a request whose earlier
relay wait was unrecorded cannot create a late grant. Active requesters can ask
again. Run `kata storage postgres migrate` with schema-owner credentials.

## Schema 59: unchecked cron run status

Cron runs gain a `skipped` status. The 58→59 migration drops the
`cron_runs_status_check` constraint, which listed the five earlier statuses.
Kata validates the status in Go for native writes, JSONL import and federation
ingest, so the migration adds no replacement constraint. Existing runs are
unchanged. Fresh PostgreSQL and SQLite databases have no status constraint.

The migration also adds the partial index `idx_cron_runs_project_skipped` on
`cron_runs(project_id) WHERE status='skipped'`. It stays small because skipped
runs are rare, and it lets the federation feature probe find out whether a
project holds a skipped run without scanning that project's runs.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Dropping the
constraint takes a brief exclusive lock on `cron_runs`, and creating the
partial index reads `cron_runs` and blocks writes while it runs. Existing table
grants remain sufficient, and runtime credentials cannot
migrate. SQLite upgrades in place: it rebuilds `cron_runs` without the
constraint, keeping every row, the id sequence and both indexes, in the
transaction that stamps the version, then adds the skipped-run index. The
rebuild refuses to run, and leaves the database at schema 58, when another
table's foreign key, a trigger or a view references `cron_runs`, or when its
columns are not the expected ones.

SQLite users must stop every running daemon of the older version before they
start the schema 59 binary. The in-place upgrade cannot stop processes that
already have the database open, and an older process keeps writing to the old
table layout.

A federated project that holds a skipped run requires the
`cron_run_skipped_v1` event feature; peers without it refuse that project.
Upgrade every peer before skipped runs are recorded. Start the matching schema
59 binary after migration. Older binaries cannot open schema 59; rollback
requires the pre-upgrade backup and matching older binary.

## Schema 60: cron run summary indexes

Federation reads and ingest check whether a cron project holds structured run
evidence. That check read every retained run event and current run row in the
table, so it slowed down as run history grew. The 59→60 migration adds two partial
indexes, `idx_events_cron_summary_v2` on `events(project_id)` and
`idx_cron_runs_summary_v2` on `cron_runs(project_id)`. They contain only rows
whose summary has a structured member, then the migration runs `ANALYZE` on
both tables. Fresh PostgreSQL and SQLite databases include the same indexes.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
indexes reads `events` and `cron_runs` once and blocks writes to both tables
while it runs, so allow an offline window that fits their size. Existing table
grants remain sufficient, and runtime credentials cannot migrate. SQLite
upgrades in place. Start the matching schema 60 binary after migration. Older
binaries cannot open schema 60; rollback requires the pre-upgrade backup and
matching older binary.

## Schema 61: cron access policy tables

Separate cron `define` and `observe` grants are stored in two daemon-local
tables mirroring `project_access_policies` and `project_access_teams`. The
60→61 migration adds `cron_access_policies(project_uid, define_mode,
observe_mode, revision)` with `REFERENCES projects(uid) ON DELETE CASCADE`,
`cron_access_teams(project_uid, grant_kind, team_uid)` with foreign keys to
`cron_access_policies` and `teams` (`ON DELETE CASCADE`), and
`idx_cron_access_teams_team` on `(team_uid, project_uid, grant_kind)`. No
`CHECK` constraints are added; modes and grant kinds are validated in Go. Both
tables start empty, so existing projects default to `any` for both grants until
the owner configures a policy.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Reapply runtime
role grants for `cron_access_policies` and `cron_access_teams` using
[PostgreSQL operations](../operations/postgres.md), then start the matching
schema 61 binary. Validation-only runtime credentials cannot migrate. SQLite
upgrades in place by adding the two empty tables and index. Older binaries
cannot open schema 61; rollback requires the pre-upgrade backup and matching
older binary.

## Schema 62: close idempotency index

A close with an idempotency key first checks whether another close in the
project already used the key. Only `issue.created` had a partial index on keyed
events, so for `issue.closed` that check read every event in the project. On a
SQLite store of 2.6 GB with 260,000 events in one project, the check took about
0.2 s on a laptop with the file cached and outlasted the client's 5 s response
timeout on a small server that could not cache it. The 61→62 migration adds
`idx_events_close_idempotency` on `events(project_id, left(payload::jsonb ->>
'idempotency_key', 256), created_at)` for keyed `issue.closed` events, then
runs `ANALYZE events`. The index holds the key's first 256 characters because
keys have no length limit and a long key would not fit in a PostgreSQL B-tree
entry; the lookup still compares the full key. A digest such as `md5` was not
used because FIPS builds can disable it. Receipt lookups now write the event
type into the statement instead of binding it, so cached generic plans can use
the partial index too. SQLite indexes the key itself, since it moves long index
keys onto overflow pages. On that
SQLite store the index is 440 KiB, the check takes about 1 ms, and a keyed close
returns in 0.02 s instead of 0.4 to 0.7 s. Fresh PostgreSQL and SQLite
databases include the index.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` once and blocks writes to it while it runs, so allow an
offline window that fits the table's size. Existing table grants remain
sufficient, and runtime credentials cannot migrate. SQLite upgrades in place by
building the index. Start the matching schema 62 binary after migration. Older
binaries cannot open schema 62; rollback requires the pre-upgrade backup and
matching older binary.

## Schema 63: claim violation lookup index

Federation status counts and lists unresolved claim violations per project.
The 62→63 migration adds the partial `idx_events_claim_violated` index on
`events(project_id, id)` for `claim.violated` events, then analyzes `events`.
Fresh PostgreSQL and SQLite databases include the same index; SQLite upgrades
in place. Event data and violation resolution remain unchanged.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index reads `events` and blocks event writes, so allow an offline window sized
for the event log. Existing runtime grants remain sufficient; runtime
credentials cannot migrate. Start the matching schema 63 binary after
migration. Older binaries cannot open schema 63; rollback requires a
pre-upgrade backup and matching older binary.

## Schema 64: token access level

Identity tokens gain an access level, so an administrator can mint
[read-only tokens](../reference/http-api.md#read-only-tokens). The 63→64
migration adds `api_tokens.access`, defaulting to `write`, so every existing
token keeps its current access. Stop daemons and imports, back up the database,
and run `kata storage postgres migrate` with schema-owner credentials. Adding
the column takes a brief table lock. SQLite upgrades in place. Start the
matching schema 64 binary after migration. Older binaries cannot open schema
64; rollback requires the pre-upgrade backup and matching older binary. A
read-only token is stored under the v1 restricted-token digest that an older
daemon still running during the rollout does not look up, so that daemon
refuses it instead of granting write access.

## Schema 65: claim issue indexes

Deleting an issue checks `issue_claims` and `pending_claim_requests` for rows
that reference it. The 64→65 migration adds `idx_issue_claims_issue` and
`idx_pending_claim_requests_issue`, both on `issue_id`, so each check seeks
instead of scanning the table. Fresh PostgreSQL and SQLite databases include the
same indexes; SQLite upgrades in place. Claim data is unchanged.

Stop serving daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
indexes reads both tables once and blocks writes to them. Existing runtime
grants remain sufficient; runtime credentials cannot migrate. Start the
matching schema 65 binary after migration. Older binaries cannot open schema
65; rollback requires the pre-upgrade backup and matching older binary.

## Schema 66: GitHub issue snapshots

The 65→66 migration adds a nullable `source_snapshot` column to `import_mappings`.
The migration checks owner events and records the first assignee when GitHub last set the current owner and the assignment has no expiry. SQLite upgrades in place.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Adding the column locks
the table while the migration reads events and updates matching rows. Existing runtime grants suffice.
Restart with the schema 66 binary. To roll back, restore the backup and
restart the matching older binary.

## Schema 67: Import owner snapshots

The 66→67 migration records the current owner for non-GitHub issues when the last assignment came from the importer and no snapshot exists. It reads issue events and updates import mappings. No new grants are required.

Stop daemons and imports, back up the database, and run `kata storage postgres migrate` as the schema owner. Restart with the schema 67 binary. To roll back, restore the backup and the matching older binary.

## Schema 68: file name search

The 67→68 migration replaces ASCII punctuation with spaces when indexing
titles, bodies, and comments. It stores comment search data in a new `tsv`
column, which rewrites the comments table, rebuilds the comment index, and
updates every issue search document. Allow time for both scans and the index
build.

Back up the database, stop daemons and imports, and run
`kata storage postgres migrate` as the schema owner. No new grants are needed.
Restart with a schema 68 binary. To roll back, restore the backup and use
the matching older binary.

## Schema 69: close message search

`kata search` can find words that appear only in the message written when an
issue was closed. The 68→69 migration raises the planner cost of
`kata_search_vector`, builds the partial GIN index
`idx_events_close_message_search` on `issue.closed` events, and runs
`ANALYZE events`. Fresh installs get the same cost and index. The index covers
the complete words in each message's first 100,000 characters, to stay under
PostgreSQL's 1 MiB limit for one search document.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` with schema-owner credentials. Building the
index scans the event log and blocks event writes, so allow an offline window
that fits the table's size. Existing runtime grants remain sufficient; runtime
credentials cannot migrate. Start the matching schema 69 binary after
migration. Older binaries cannot open schema 69; rollback requires the
pre-upgrade backup and matching older binary. SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

## Schema 70: SQLite link history

Schema 70 advances the version without changing the PostgreSQL schema or data.

## Schema 71: issue sync binding identity

Schema 71 replaces the project-only uniqueness constraint on issue sync
bindings with two unique indexes. The index on project and provider lets a
project hold one binding for each provider. The index on project and source key
stops two bindings from sharing a source key, because import mappings name a
source by project and source key only. Existing data cannot break either index,
because earlier schemas allowed one binding per project.

Stop the daemon and back up the database. On PostgreSQL, run the forward
migration as the schema owner before starting the matching binary. The
migration locks the binding table while replacing the constraint and creating
the indexes. Existing grants suffice. SQLite rebuilds the binding table in one
transaction on first start. Older binaries cannot open schema 71. To roll back,
restore the backup and use the matching older binary.

## Schema 72: comment vectors

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Allow a stopped window
for creating four empty `comment_vector_*` tables, their indexes and the
generation sequence when the issue vector catalog exists. Existing issue
vectors stay intact. Without pgvector the migration advances the version
alone. Preparing the schema after installing pgvector creates both catalogs.

Apply the [runtime role grants](../operations/postgres.md) to the new tables
and sequence before restarting. Older binaries cannot open schema 72.
Rollback requires the pre-upgrade backup and matching older binary.

## Schema 74: search folding

Board search and task pickers ignore the same
[case and accent differences](../reference/cli.md#case-and-accents) on
PostgreSQL and SQLite. The 73→74 migration adds the function `kata_fold(text)`,
which removes those differences from text before it is stored or compared. The
function requires a database with `UTF8` encoding and a PostgreSQL build with
ICU support (PostgreSQL's default). The migration refuses a database with
another encoding, and operators
[convert it to UTF-8](../operations/postgres.md#convert-a-database-to-utf-8).

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Allow a stopped window
that grows with the amount of issue and comment text. The migration stores
folded titles, bodies, and comments in new columns and rewrites the `comments`
table. Full-text search (`kata search`) keeps using PostgreSQL's `unaccent`
configuration without rebuilding search vectors or the close message index.

No new grants are needed unless you revoked the default `EXECUTE` privilege on
functions. If you did, grant the runtime role `EXECUTE` on `kata_fold(text)`
before restarting. Older binaries cannot open schema 74. Rollback requires the
pre-upgrade backup and matching older binary.

SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

## Schema 75: several quarantines in one project

The 74→75 migration replaces the unique index
`uniq_federation_quarantine_active`. It now covers the project, the direction,
and the first event, so a direct spoke can hold each task the hub refused in its
own [quarantine](../operations/federation.md#quarantine). Existing rows satisfy
the new index, because earlier schemas allowed one active quarantine for each
project and direction. The migration changes no data.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Existing grants suffice.
Older binaries cannot open schema 75. Rollback requires the pre-upgrade backup
and matching older binary. SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
## Schema 76: issue status history index

The 75→76 migration adds the partial index `idx_events_issue_status` on
`events(issue_uid, id)`. It covers creates, closes, reopens, moves, snapshots,
and updates that set the status or closing time. Kata uses it to find the close
behind a closed issue without reading the issue's other edits.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner before starting the matching
binary. Building the index reads every `events` row once and blocks event writes
until it finishes. The migration adds no tables or columns, so existing grants
suffice. Older binaries cannot open schema 76. Rollback requires the pre-upgrade
backup and matching older binary.

SQLite builds the index
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup)
on first start.
## Schema 77: search data size

PostgreSQL refuses search data over 1 MiB for one text, which a list of about
10,500 links exceeds. The 76→77 migration replaces the function
`kata_search_vector(text)`. A text that is too long is now saved with the
separated words of its first 100,000 characters indexed, where the save used to
fail with SQLSTATE 54000. If even those exceed the limit, for example because
the server's `unaccent` rules expand the text, the text is saved without search
data.

The function returns the same result as before for every text already stored, so
the migration rewrites no rows and rebuilds no index. It finishes at once.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Existing grants suffice.
Older binaries cannot open schema 77. Rollback requires the pre-upgrade backup
and matching older binary. SQLite has no such limit and only records the new
version, [in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

## Schema 78: batch-scaled federation link and project event indexes

Scoped federation pushes, spoke pulls, and relay deliveries previously scanned
each project's event log for `project.%` records and replayed link-affecting
events across the entire binding group. The 77→78 migration adds the partial
index `idx_events_project_events` on `events(project_id, id)` for `project.%`
rows, the immutable SQL function `kata_event_link_uids(text, text, text)`, and
the partial GIN index `idx_events_link_uids` (`WITH (fastupdate = off)` so
pending-list writes do not stall zero-match probes) over link-bearing event
endpoints, then runs `ANALYZE events`. Events without links are excluded from
the GIN index. Fresh PostgreSQL databases include the same function and indexes.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Building both indexes
reads `events` and blocks event writes while it runs, so allow an offline
window sized for the event log. No new table grants are needed unless you
revoked the default `EXECUTE` privilege on functions; if you did, grant the
runtime role `EXECUTE` on `kata_event_link_uids(text, text, text)` before
restarting. Older binaries cannot open schema 78. Rollback requires the
pre-upgrade backup and matching older binary.

SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup):
it adds `idx_events_project_events`, the derived `event_link_refs` lookup table
and its triggers on `events`, and backfills existing link-bearing events in the
same transaction.

## Schema 79: federation reset import mappings

The 78→79 migration adds `federation_reset_import_mappings` (with
`idx_federation_reset_import_mappings_owner`) and
`federation_bindings.replay_generation` so a spoke keeps external import
mappings across a hub purge reset instead of losing them when the local
projection is cleared. The table starts empty and changes no existing data.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Apply the
[runtime role grants](../operations/postgres.md) to the new table if default
privileges did not cover it. Older binaries cannot open schema 79. Rollback
requires the pre-upgrade backup and matching older binary. SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup).

## Schema 80: event window and type indexes

Project digests previously scanned every event in a project to filter by time
window and read full event payloads into memory, and listing events by type
(`kata events --type`) walked the project's event log until it filled the page.
The 79→80 migration adds `idx_events_project_created` on
`events(project_id, created_at)` and `idx_events_project_type_id` on
`events(project_id, type text_pattern_ops, id)`, then runs `ANALYZE events`.
Fresh PostgreSQL databases include both indexes.

Stop daemons and imports, back up the database, and run
`kata storage postgres migrate` as the schema owner. Building both indexes
reads `events` and blocks event writes while it runs, so allow an offline
window sized for the event log. Existing grants suffice because the migration
adds no tables, sequences, or functions. Older binaries cannot open schema 80.
Rollback requires the pre-upgrade backup and matching older binary.

SQLite upgrades
[in place](../operations/backup-restore.md#slow-or-interrupted-upgrade-startup)
by creating `idx_events_project_created` on `events(project_id, created_at)`
and `idx_events_project_type_id` on `events(project_id, type, id)`.

---
title: PostgreSQL operations
description: Operate Kata on PostgreSQL with split migration and runtime roles, backups, upgrades, and health checks.
last_edited: 2027-01-02
---

# PostgreSQL operations

PostgreSQL is Kata's shared-daemon storage backend. In production, separate the
credential that owns and advances the schema from the credential the
long-running daemon uses. The daemon then validates the installed schema at
startup and never needs DDL privileges.

For a small, trusted deployment, the daemon can keep the default `bootstrap`
mode and use one role. For production, use the split-role setup below.

## Requirements

To run Kata on PostgreSQL, you need:

- PostgreSQL 17 or later.
- A database reserved for the service, or a database where you can isolate a
  dedicated Kata schema.
- The `unaccent` extension installed in the `public` schema.
- Optionally, pgvector 0.7 or later in `public` if you want PostgreSQL semantic
  search.
- Server-identity-verified TLS for every remote database endpoint.
- One schema-owner credential for `kata storage postgres migrate` and offline
  `kata import` restores.
- One runtime credential for the daemon.

Kata tables never use the ambient `public` schema. The default schema name is
`kata`, though you can choose another restricted lowercase identifier.

## Create the roles

Connect as a database administrator and create the two roles, replacing the
database and role names to match your setup:

```sql
CREATE ROLE kata_schema_owner LOGIN PASSWORD 'replace-me';
CREATE ROLE kata_runtime LOGIN PASSWORD 'replace-me';

GRANT CONNECT ON DATABASE kata TO kata_schema_owner, kata_runtime;
GRANT CREATE ON DATABASE kata TO kata_schema_owner;
```

The schema owner needs `CREATE` on the database because initial setup creates
the dedicated schema and installs `unaccent`. The serving role does not need
database-level `CREATE`.

Kata never installs pgvector automatically. If you want semantic search, have a
database administrator install pgvector before you prepare Kata:

```sql
CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;
-- Optional: omit this when semantic search is not needed.
CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;
```

If either installed extension lives in another schema, move it to `public` as
its owner before preparing Kata. A server that offers pgvector without having
installed it behaves the same as a server without pgvector: core task,
federation, and lexical-search features all remain available.

Keep using the same schema-owner role for later upgrades. PostgreSQL attaches
default privileges to the role that creates objects, so silently changing the
migration identity can leave new objects inaccessible to the runtime role.

## Prepare the schema

To keep credentials out of shell history and process listings, supply the DSN
through the environment or a PostgreSQL password file:

```sh
export KATA_DSN='postgres://kata_schema_owner@db.example/kata?sslmode=verify-full&sslrootcert=system'
export KATA_POSTGRES_SCHEMA='kata'
kata storage postgres migrate
```

`kata storage postgres migrate` takes a transaction-scoped advisory lock,
installs a fresh schema or applies every registered forward migration, records
the version in the same transaction, and writes the required installation
metadata. You can safely retry it after an interruption, and it never prints
the DSN.

Migration statements have no time limit, so an index build on a large table
finishes instead of rolling the upgrade back. Ordinary queries keep their
30-second limit. Stopping the command cancels the upgrade, and PostgreSQL rolls
back every migration in it.

PostgreSQL support first ships with one canonical current schema and no pretend
migrations for development-only schema versions that were never released. That
first released version is the migration floor, and later releases add immutable
forward migrations from released versions.

Schema 27 adds a nullable `comments.teammate` column. The registered 26 to 27
forward migration leaves existing comments unattributed and keeps the canonical
schema aligned for fresh installs. Run the normal offline upgrade before
submitting attributed comments. If your deployment federates projects, upgrade
every hub and spoke on that path first so an older participant cannot omit the
optional field during materialization and re-export.

Schema 28 adds issue-scoped token fields and expiration through the registered
27 to 28 migration, leaving existing tokens unscoped. Run the same offline
upgrade before creating scoped credentials. Rolling back requires the
pre-upgrade backup and its matching binary.

For schema 32 comment replies and edit times, upgrade hubs before spokes and
stop the daemon while the migration adds the comment columns. See the
[schema 32 migration requirements](../development/postgres-migrations.md#schema-32-comment-replies-and-edit-times)
for reply validation, grants, and rollback.

Schema 34 adds an index for reply lookups across issues. Stop daemons and
imports while the migration scans the comment table and builds the index, and
see the [schema 34 migration requirements](../development/postgres-migrations.md#schema-34-comment-reply-lookup-index)
for the offline window, grants, and rollback.

Schema 35 adds an index for resolving moved issues' former short IDs. Stop
daemons and imports while it scans the event table and builds the index. See
the [schema 35 migration requirements](../development/postgres-migrations.md#schema-35-move-history-lookup-index)
for the offline window, grants, and rollback.

Schema 38 indexes comment reply targets in event history. Stop daemons and
imports while it builds, and check the
[schema 38 migration requirements](../development/postgres-migrations.md#schema-38-comment-reply-target-index).

Schema 39 adds an index for comment handle collisions when showing one issue.
Stop daemons and imports while the migration scans the comment table and builds
the index. See the
[schema 39 migration requirements](../development/postgres-migrations.md#schema-39-comment-handle-lookup-index)
for the offline window, grants, and rollback.

Schema 41 indexes each comment separately so comment writes and issue edits do
not rebuild every comment on the issue. Stop daemons and imports for the index
build; existing runtime table grants remain sufficient. See the
[schema 41 migration requirements](../development/postgres-migrations.md#schema-41-separate-comment-search-documents)
for downtime and rollback. Because scores combine each word's best document
rank, result order can change. SQLite phrases must fit within one document, and
comment search cost follows the number of matching comments.

Schema 42 indexes creation-order issue pages within one project and across all
projects. Stop daemons and imports while the migration reads `issues` and
builds the indexes. See the
[schema 42 migration requirements](../development/postgres-migrations.md#schema-42-issue-creation-order-indexes)
for the offline window, grants, and rollback.

Schema 43 indexes federated issue history by resolved issue UID. Stop daemons
and imports while the migration reads `events` and builds the index, and see
the [schema 43 migration requirements](../development/postgres-migrations.md#schema-43-resolved-issue-history-index)
for the offline window, grants, and rollback.

Schema 44 indexes receiver-local reset references for former issue IDs. Stop
daemons and imports while the migration scans the event table and builds the
index. See the
[schema 44 migration requirements](../development/postgres-migrations.md#schema-44-reset-reference-lookup-index)
for the offline window, grants, and rollback.

Schema 45 indexes global and project-scoped issue UID prefixes. PostgreSQL
keeps case-sensitive matching and switches candidate sorting from the database
locale to UID byte order, which can change mixed-case suggestions. Stop daemons
and imports while the migration scans `issues` and builds the indexes; existing
runtime grants remain sufficient. See the
[schema 45 migration requirements](../development/postgres-migrations.md#schema-45-issue-uid-prefix-index)
for downtime and rollback. SQLite installs the global and project-scoped prefix
indexes in place; candidates sort by case-insensitive UID value, then original
bytes.

The schema 46 to 47 migration adds an update-order index for limited
cross-project ready lists. Stop daemons and imports while it scans `issues` and
builds the index. See the
[schema 47 migration requirements](../development/postgres-migrations.md#schema-47-cross-project-ready-update-order-index)
for the offline window, grants, and rollback. SQLite installs this index in
place.

The schema 47 to 48 migration adds a project departure cursor index to match
SQLite's event polling index, while PostgreSQL's event query stays unchanged.
Stop daemons and imports while the migration reads `events` and builds the
index. See the
[schema 48 migration requirements](../development/postgres-migrations.md#schema-48-project-departure-cursor-index)
for the offline window, grants, and rollback.

The schema 48 to 49 migration indexes cron event histories by project, type,
and run UID. Stop daemons and imports while it scans `events` and builds the
index. See the
[schema 49 migration requirements](../development/postgres-migrations.md#schema-49-cron-run-history-index)
for the offline window, grants, and rollback. SQLite installs this index in
place.

Schema 50 adds the `mcp_event_subscriptions` table for daemon-owned MCP Events
subscriptions. After the migration, re-run the `GRANT ... ON ALL TABLES`
statement below so the runtime role can use it. The table has no sequences. See
the [schema 50 migration requirements](../development/postgres-migrations.md#schema-50-mcp-events-subscriptions).

The schema 50 to 51 migration replaces the schema 43 issue history index with
one on the event header's issue UID and event ID. Stop daemons and imports
while it reads `events` and builds the index. See the
[schema 51 migration requirements](../development/postgres-migrations.md#schema-51-issue-history-index-on-the-event-header)
for the offline window, grants, and rollback. SQLite replaces the index in
place.

The schema 51 to 52 migration converts existing semantic-search vectors in
place. See the
[schema 52 migration requirements](../development/postgres-migrations.md#schema-52-shared-vector-catalog).

The schema 52 to 53 migration adds an index of move events by destination
project; see the
[schema 53 migration requirements](../development/postgres-migrations.md#schema-53-move-events-by-destination-project).

The schema 53 to 54 and schema 54 to 55 migrations advance only the recorded
version so older binaries cannot delete held or local-only federation events
during a reset. Existing runtime grants remain sufficient. See the
[schema 54 migration requirements](../development/postgres-migrations.md#schema-54-held-federation-cursors)
and [schema 55 migration requirements](../development/postgres-migrations.md#schema-55-local-federation-event-fence).

The schema 55 to 56 migration adds `idx_issues_metadata`, a GIN index on
`issues(metadata::jsonb)` for `--meta <key>` filters; see the
[schema 56 migration requirements](../development/postgres-migrations.md#schema-56-issue-metadata-index).
Schemas 57 and 58 add `accepted_upstream` to `pending_claim_requests` and set
aside queued claims still pending at upgrade; see the
[schema 57](../development/postgres-migrations.md#schema-57-accepted-federation-claims)
and [schema 58](../development/postgres-migrations.md#schema-58-set-aside-queued-claims)
migration requirements. Schema 59 drops `cron_runs_status_check` so cron runs
can record `skipped` and adds `idx_cron_runs_project_skipped`; see the
[schema 59 migration requirements](../development/postgres-migrations.md#schema-59-unchecked-cron-run-status).
Schema 60 adds the partial indexes `idx_events_cron_summary_v2` and
`idx_cron_runs_summary_v2` for structured cron run evidence; see the
[schema 60 migration requirements](../development/postgres-migrations.md#schema-60-cron-run-summary-indexes).
Schema 61 adds the `cron_access_policies` and `cron_access_teams` tables; see the
[schema 61 migration requirements](../development/postgres-migrations.md#schema-61-cron-access-policy-tables).
Schema 62 adds the partial index `idx_events_close_idempotency` so a keyed
close checks its key without reading the project's event history; see the
[schema 62 migration requirements](../development/postgres-migrations.md#schema-62-close-idempotency-index).
Schema 63 adds the partial index `idx_events_claim_violated` for project claim
violation lookups; see the
[schema 63 migration requirements](../development/postgres-migrations.md#schema-63-claim-violation-lookup-index).
Schema 64 adds the `access` column to `api_tokens`, defaulting to `write`, for
read-only tokens; see the
[schema 64 migration requirements](../development/postgres-migrations.md#schema-64-token-access-level).
Schema 65 indexes `issue_claims` and `pending_claim_requests` by `issue_id`, so
purging or pruning issues no longer scans both tables once per issue; see the
[schema 65 migration requirements](../development/postgres-migrations.md#schema-65-claim-issue-indexes).
Schema 66 records the last title, body, state, first assignee, and labels seen on GitHub. See the
[schema 66 migration requirements](../development/postgres-migrations.md#schema-66-github-issue-snapshots).
Schema 67 records owners assigned by other import sources. See the
[schema 67 migration requirements](../development/postgres-migrations.md#schema-67-import-owner-snapshots).
Schema 68 adds `kata_search_text(text)` and `kata_search_vector(text)` and rebuilds search data for all issues and comments. Comment search data moves to a new `tsv` column on `comments`, which rewrites that table. Plan for an
[offline migration](../development/postgres-migrations.md#schema-68-file-name-search).
If indexing path parts would exceed PostgreSQL’s search vector limit, Kata indexes that issue or comment as it did before schema 68. Search for the full path in those documents.
Schema 77 replaces `kata_search_vector(text)` so that a text too long for that limit is saved with only its beginning indexed. See the
[schema 77 migration requirements](../development/postgres-migrations.md#schema-77-search-data-size).
Schema 69 adds the partial index `idx_events_close_message_search` for close
message search; see the
[schema 69 migration requirements](../development/postgres-migrations.md#schema-69-close-message-search).
Schema 71 changes issue sync binding uniqueness. Apply the forward migration
before starting the matching binary. See the
[schema 71 migration requirements](../development/postgres-migrations.md#schema-71-issue-sync-binding-identity)
for locking, grants, SQLite upgrade, and rollback details.
An upgrade from schema 60 or earlier needs runtime role grants on the two
schema 61 tables; the default privileges below cover them if you set those
before migrating. Schemas 56 through 60, 62 through 67, 69 through 71, 73, 75 through 77, and 80 add no new tables,
sequences, or functions.

Schema 72 adds four optional comment vector tables and a sequence. Apply the
runtime grants below if default privileges did not cover the new objects.
See [schema 72 migration requirements](../development/postgres-migrations.md#schema-72-comment-vectors).

Schema 74 requires a PostgreSQL database with `UTF8` encoding and ICU support
(PostgreSQL's default build). It adds `kata_fold(text)` and stores folded
titles, bodies, and comments for board search and task pickers, which rewrites
the `comments` table. Plan for an offline migration. If the database uses
another encoding, [convert it to UTF-8](#convert-a-database-to-utf-8) instead of
running `migrate`. See
[schema 74 migration requirements](../development/postgres-migrations.md#schema-74-search-folding).
Schema 76 adds the partial index `idx_events_issue_status` for reading closed
issues; see the
[schema 76 migration requirements](../development/postgres-migrations.md#schema-76-issue-status-history-index).

Schema 79 adds `federation_reset_import_mappings` so external import mappings
survive federation resets. Apply the runtime grants below if default privileges
did not cover the new table. See
[schema 79 migration requirements](../development/postgres-migrations.md#schema-79-federation-reset-import-mappings).

Schema 80 adds `idx_events_project_created` and `idx_events_project_type_id`
for project digest time windows and type-filtered event queries; see the
[schema 80 migration requirements](../development/postgres-migrations.md#schema-80-event-window-and-type-indexes).

Once the schema is prepared, grant the runtime role DML access and set default
privileges for objects that future migrations create:

```sql
REVOKE ALL ON SCHEMA kata FROM PUBLIC;
GRANT USAGE ON SCHEMA kata TO kata_runtime;

GRANT SELECT, INSERT, UPDATE, DELETE
  ON ALL TABLES IN SCHEMA kata TO kata_runtime;
GRANT USAGE, SELECT, UPDATE
  ON ALL SEQUENCES IN SCHEMA kata TO kata_runtime;
GRANT EXECUTE
  ON FUNCTION kata.rewrite_project_uid_for_adoption(BIGINT, TEXT)
  TO kata_runtime;

ALTER DEFAULT PRIVILEGES FOR ROLE kata_schema_owner IN SCHEMA kata
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO kata_runtime;
ALTER DEFAULT PRIVILEGES FOR ROLE kata_schema_owner IN SCHEMA kata
  GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO kata_runtime;
```

If you configured a schema name other than `kata`, substitute its exact name
throughout. When auditing an existing deployment after an upgrade, re-run the
two `GRANT ... ON ALL ...` statements and the exact function grant. That
function grant is deliberately narrow: adopting an existing project into
federation needs to replace one otherwise immutable project UID, but the runtime
role never receives table DDL authority. Do not grant `CREATE` on the Kata schema
to the runtime role or any other non-owner role. Validation-only startup
rejects those grants because schema objects participate in PostgreSQL name
resolution. The default privileges cover newly created tables and sequences
only when migrations run as `kata_schema_owner`.

## Configure the runtime

Configure the service with the runtime credential and turn on validation-only
startup explicitly:

```toml
[storage]
dsn = "postgres://kata_runtime@db.example/kata?sslmode=verify-full&sslrootcert=system"

[storage.postgres]
schema = "kata"
mode = "validate"
schema_owner = "kata_schema_owner"
```

You can pass the same settings as environment variables:

```sh
export KATA_DSN='postgres://kata_runtime@db.example/kata?sslmode=verify-full&sslrootcert=system'
export KATA_POSTGRES_SCHEMA='kata'
export KATA_POSTGRES_SCHEMA_MODE='validate'
export KATA_POSTGRES_SCHEMA_OWNER='kata_schema_owner'
```

In `validate` mode, you must set `schema_owner`. Every direct storage open,
including daemon startup and offline export, checks that the namespace,
canonical relations, functions, operators, types, and text-search configuration
belong to that role before reading application tables, and rejects schema
`CREATE` grants to non-owner roles. A canonical catalog fingerprint checks
column types and nullability, constraint expressions, index definitions and
validity, trigger definitions and enabled state, and the text-search parser and
dictionary mappings. The same readiness contract fingerprints function bodies,
signatures, execution attributes, and captured settings, while excluding
PostgreSQL's version-specific catalog-only NOT NULL records from the
application constraint fingerprint. The schema must match the binary's exact
version, and validation runs no DDL. Missing, older, newer, unversioned,
differently owned, incomplete, or row-security-enabled schemas all fail closed.

Offline JSONL restore also requires the schema-owner role. Pass the
schema-owner DSN directly to `kata import --target`; import deliberately uses
bootstrap policy for that target even when your ambient daemon configuration
sets `mode = "validate"`. Because a forced restore truncates and replaces
Kata-owned tables, the runtime role's DML grants are intentionally
insufficient. Switch back to the runtime DSN and validation mode before you
restart the daemon. For the full ordering, see
[Backup and restore](backup-restore.md).

Budget up to 58 PostgreSQL connections per daemon process. Each daemon process
opens five pools: the primary query pool allows 25 connections, a separate
four-connection coordination pool serializes idempotent creates across replicas,
a separate 25-connection pool holds federation project locks, and a separate
two-connection pool reads the newest event clock after a writer holds the event
sequence lock, and a two-connection pool listens for and publishes federation
poll wakeups. Keeping coordination separate prevents a burst of distinct
idempotency keys from reserving every query connection while their mutations
wait for the same pool.
Multiply this budget by the maximum number of daemon replicas that can reach
one database.

When pgvector is installed and `[search.embeddings]` is configured, Kata stores
vectors in `halfvec` tables inside the selected Kata schema. Configuring
embeddings without pgvector fails with a feature-unavailable error, while core
storage and lexical search stay available. The runtime still needs only the
table and sequence grants above. Kata uses a bounded exact cosine scan over
shared `halfvec` rows and supports up to 16,000 dimensions. The 4,000-dimension
limit applies to `halfvec` HNSW indexes. Kata creates no such index, so model
changes require no runtime DDL.

Before starting the service, check the runtime credential:

```sh
kata storage postgres status
kata daemon start --foreground
```

`kata storage postgres status` opens the database read-only and checks the
exact schema version, reserved system project, canonical catalog fingerprints,
and the runtime role's required schema, table, sequence, and adoption-function
privileges. It exits nonzero if the deployment is not ready. For
machine-readable output, pass the global `--json` or `--agent` flag.

## Secure database transport

Remote PostgreSQL connections fail before dialing unless every primary and
fallback candidate uses TLS with server identity verification. Use
`sslmode=verify-full` and either `sslrootcert=system` or a trusted CA file.
The weaker libpq modes `allow`, `prefer`, `require`, and `verify-ca` either
allow plaintext fallback or skip hostname verification, and Kata rejects them
for remote hosts. Plaintext remains allowed for Unix sockets and
exact loopback hosts.

In an isolated lab, you can opt out explicitly:

```toml
[storage.postgres]
allow_insecure = true
```

You can also set `KATA_POSTGRES_ALLOW_INSECURE=1` in the environment. This
disables the check for every connection candidate and can expose credentials,
issue content, token hashes, and federation state to an attacker on the
network. Do not use it as a production private-network setup.

## Upgrade ceremony

When daemons share a database, upgrade all of them before writing dates with
saved zones. Older versions cannot read those dates, even when no schema
migration is needed.

Until a release explicitly documents an online migration, run every schema
upgrade offline:

1. Stop every daemon or scale all replicas to zero. The migration advisory lock
   serializes migrators, but it does not stop ordinary writes from an old
   binary.
2. Take a database-native snapshot and a JSONL export. Keep the native snapshot
   for exact rollback and the JSONL export for portable recovery.
3. Run `kata storage postgres migrate` from the new binary with the
   schema-owner credential.
4. Reapply or audit runtime grants.
5. Run `kata storage postgres status` from the new binary with the runtime
   credential and `KATA_POSTGRES_SCHEMA_MODE=validate`.
6. Start the new daemon version.

For example:

```sh
kata daemon stop
kata export --output "backup-$(date -u +%Y%m%dT%H%M%SZ).jsonl"
pg_dump --format=custom --schema=kata --file=kata-before-upgrade.dump "$KATA_DSN"

export KATA_DSN='postgres://kata_schema_owner@db.example/kata?sslmode=verify-full&sslrootcert=system'
kata storage postgres migrate

export KATA_DSN='postgres://kata_runtime@db.example/kata?sslmode=verify-full&sslrootcert=system'
export KATA_POSTGRES_SCHEMA_MODE=validate
export KATA_POSTGRES_SCHEMA_OWNER=kata_schema_owner
kata storage postgres status
kata daemon start --foreground
```

If the runtime role lacks access to an object, use a schema-owner DSN for
`pg_dump`. Prefer database-level managed snapshots when they are available.

## Convert a database to UTF-8

If an upgrade stops with `Kata needs a UTF8 database (got LATIN1)`, or names
another encoding, move Kata's data into a new `UTF8` database with these steps.
The refused upgrade changed nothing, and the previous Kata version still runs.

Do not convert with a plain `pg_dump` and restore. It can turn `Müller` into
`MÃ¼ller` without reporting an error.

These steps rename the old database and give its name to the new one, so the
daemon's DSN and key files stay valid, except for the DSN's `client_encoding`,
which you set to `UTF8` in step 7. If other applications use the database,
follow [Convert a shared database](#convert-a-shared-database) where it differs.

If your hub uses one role in `bootstrap` mode, use that role wherever the steps
name `kata_schema_owner` or `kata_runtime`, and skip step 6. In step 7, don't
export `KATA_POSTGRES_SCHEMA_MODE` or `KATA_POSTGRES_SCHEMA_OWNER`. Name your
role for the `status` command alone, then start the daemon as before:

```sh
KATA_POSTGRES_SCHEMA_OWNER=<your role> kata storage postgres status
```

1. Resolve any
   [pending issue publications](../reference/cli.md#recover-an-uncertain-result),
   because the export omits them.
2. Stop every daemon and import, then take a database-native snapshot.
3. With the **previous** Kata version, export using the same DSN and environment
   as the daemon. Find a title with an accent in the file and check that it reads
   correctly. If it is garbled or missing, stop here: don't rename the database,
   and restart the previous Kata version.

    ```sh
    kata export --output kata-before-utf8.jsonl
    grep 'Müller' kata-before-utf8.jsonl
    ```

4. In `psql`, connect to another database, such as `postgres`, as an
   administrator. Replace the database, then repeat the grants and extensions
   from [Create the roles](#create-the-roles):

    ```sql
    ALTER DATABASE kata RENAME TO kata_before_utf8;
    CREATE DATABASE kata ENCODING 'UTF8' TEMPLATE template0;
    GRANT CONNECT ON DATABASE kata TO kata_schema_owner, kata_runtime;
    GRANT CREATE ON DATABASE kata TO kata_schema_owner;
    \connect kata
    CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;
    -- Optional: omit this when semantic search is not needed.
    CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;
    ```

    If PostgreSQL reports that the encoding does not match the locale, add a
    UTF-8 locale the server has, such as `LOCALE 'C.UTF-8'`, to
    `CREATE DATABASE`.

    Reapply any database-level settings except `client_encoding`, and any
    `REVOKE`s the old database had, such as
    `REVOKE CONNECT ON DATABASE kata FROM PUBLIC`.
5. With the **new** Kata version, import as the schema owner. Keep
   `client_encoding=UTF8` in the DSN, because a role or server default of another
   encoding would garble the text. If you set `KATA_POSTGRES_SCHEMA`, keep it
   set, and change the schema name `kata` in the step 6 grants to match. The
   import installs the current schema, so you don't need to run `migrate`:

    ```sh
    kata import --input kata-before-utf8.jsonl \
      --target 'postgres://kata_schema_owner@db.example/kata?sslmode=verify-full&sslrootcert=system&client_encoding=UTF8'
    ```

6. Apply the runtime grants from [Prepare the schema](#prepare-the-schema).
7. Set `client_encoding=UTF8` in the daemon's DSN, replacing any other value, and
   keep it there. Check the database with that DSN and the daemon's environment,
   then start the daemon:

    ```sh
    export KATA_DSN='postgres://kata_runtime@db.example/kata?sslmode=verify-full&sslrootcert=system&client_encoding=UTF8'
    export KATA_POSTGRES_SCHEMA_MODE=validate
    export KATA_POSTGRES_SCHEMA_OWNER=kata_schema_owner
    kata storage postgres status
    kata daemon start --foreground
    ```

8. Turn issue sync back on with `kata sync <provider> enable` in each project
   that used it, with the options you used before, and resume each
   [external root](../reference/cli.md#external-root-bridges) with
   `kata bridge resume <issue>`. The import leaves both off. See
   [Restore](backup-restore.md#restore) for what else a restore changes,
   including [spokes of this hub](backup-restore.md#reconnect-spokes-after-restoring-a-hub).

To undo the conversion, stop the daemon, rename `kata` to another name, rename
`kata_before_utf8` back to `kata`, put the daemon's DSN back to its original
`client_encoding`, or remove the one you added, and start the previous Kata
version. The old database does not have changes made after the export.

Before you drop `kata_before_utf8`, run `kata search` for the title you checked
in step 3 and check that it still reads correctly.

### Convert a shared database

If other applications use the database, leave its name alone:

1. In step 4, skip the rename and create the new database under another name,
   such as `kata_utf8`. Use that name in the grants, `\connect`, and every later
   DSN.
2. Before you stop the daemon in step 2, run `kata daemon diagnose --json` using
   the same DSN and environment as the daemon, and note `storage_id`. Before you
   start the daemon in step 7, set its DSN to the new database and run the
   command again.
3. Copy `federation-root.key` and `mcp-events.key`, if you have them, from
   `<KATA_HOME>/runtime/<old storage_id>/` to
   `<KATA_HOME>/runtime/<new storage_id>/`. Create the new folder if it doesn't
   exist. Run `chmod 700` on the folder and `chmod 600` on the copied files.

To undo, stop the daemon, then restore its original DSN, with its original
`client_encoding` or none, and start the previous Kata version. The old
database does not have changes made after the export.

## Failure and rollback

Schema creation, forward migration SQL, and each version stamp run inside a
transaction. If `migrate` fails, fix the reported database condition and retry.
Do not edit `meta.schema_version` by hand. If the schema is newer than your
binary, switch to a newer binary instead of lowering the version stamp.

Kata does not run down-migrations. If an application problem appears after a
successful schema upgrade, roll back with these steps:

1. Stop all writers.
2. Restore the pre-upgrade database snapshot into a clean database.
3. Restore the matching roles and grants.
4. Run `status` with the old runtime binary and credential.
5. Restart the old binary only after that check succeeds.

A `pg_dump --schema=kata` archive does not include database roles or the
`public.unaccent` and `public.vector` extensions. Before running `pg_restore`,
install both extensions and recreate the roles, then reapply the grants above.
For the portable JSONL workflow, see [Backup and restore](backup-restore.md).

## NUL characters in an export

Older Kata versions saved a NUL character (U+0000) on SQLite. PostgreSQL can't
store it, so `kata import` stops and names the first record that holds it.
Editing the text in the source doesn't help, because its history keeps the old
text.

You can repair a comment or description in a project that isn't joined to a hub,
or on the hub itself: run `kata purge` on the named task in the source, then
export again. A purge removes the task and can't be undone.

Keep the data on SQLite in all other cases:

- The project is joined to a hub, because a joined computer can't purge.
- The task's title or author holds the character, because the purge record keeps
  both.
- Something that isn't a task holds it, such as project metadata.

## Common failures

| Error | Meaning | Operator action |
| --- | --- | --- |
| `schema ... is not installed` | Runtime validation reached an empty database. | Run `migrate` with the schema-owner credential. |
| `exists without migration metadata` | The chosen schema contains unknown tables. | Choose an empty schema or recover the intended database; do not adopt it by stamping a version. |
| `no postgres migration path` | The database version is older than the supported released floor or the binary lacks a required migration. | Use the matching release and documented upgrade path, or restore a supported backup. |
| `schema_version ... does not match` | Validation found an older or newer schema. | Run the correct new migrator for an older schema; use a matching newer binary for a newer schema. |
| `runtime role lacks ... privilege` | The serving credential is missing a required schema, table, sequence, or adoption-function grant. | Re-run the runtime-role grants from [Prepare the schema](#prepare-the-schema), then retry `status`. |
| `Kata needs a UTF8 database` | The database uses another encoding, such as `LATIN1`. The refused upgrade changed nothing. | [Convert the database to UTF-8](#convert-a-database-to-utf-8). |
| `contains a NUL character (U+0000)` during `kata import` | The export holds a character that PostgreSQL can't store. The import changed nothing. | See [NUL characters in an export](#nul-characters-in-an-export). |
| `permission denied` during `migrate` | The schema-owner role lacks database, schema, extension, or object ownership. | Repair ownership/privileges as an administrator, then retry. |
| `permission denied` during daemon startup or use | Runtime grants are incomplete. | Reapply the schema, table, sequence, and default grants. |

Keep credential-bearing DSNs out of tickets, logs, and command output. Kata
redacts PostgreSQL passwords from its own connection errors, but you must
configure database and service-manager logs independently.

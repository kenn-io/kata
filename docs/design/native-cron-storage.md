---
last_edited: 2026-12-07
---

# Dormant native cron storage

Schema 31 stores shared job and workflow definitions plus independently attributed
run observations. Saving a definition or logging a run emits ordinary audit
events. Scheduling, overlap policy, process launches and notification delivery
belong to the adapter running on each machine.

Jobs and workflows are whole version 1 documents identified by immutable ULIDs.
Updates, tombstones and restores compare the winning definition event UID and
retain its original HLC. Definitions are bounded to 256 KiB and use portable
checkout keys and secret reference names. Storage never resolves those names
into paths or credentials and never executes command or prompt text.

Each independent execution has its own retained run UID. Job/event and
workflow/event references identify historical definitions in the same project;
at least one complete pair is required. Occurrence keys and issue UIDs are
optional descriptive references, so multiple runs may share them. Identity
includes the attributed actor, optional teammate and executor label, and
server-created time. These fields remain immutable.

Reported status, bounded summary and start/end timestamps are mutable evidence.
Supported statuses are running, succeeded, failed, cancelled, skipped and unknown.
A skipped run is final: it is created fresh with revision 0, an existing run never
becomes skipped, and a skipped run never changes status.
An exact canonical same-UID retry returns the current row without another
revision or event, including with a stale expected revision. Changed evidence
uses ordinary revision CAS; changed identity conflicts. Summary version 1 allows
a message and nonnegative int64 token counts, bounded to 64 KiB. The complete
observation and event are bounded to 96 KiB.

The schema has three cron tables: jobs, workflows and runs. Ordinary project,
authentication, actor-token revocation and federation enrollment boundaries
apply to them. Running or unknown observations do not block restore, reset,
adoption, merge or purge; those operations retain their ordinary guards.

Federation publishes definitions and run observations through ordinary spoke
push. Run evidence folds by original observation HLC and event UID for each
run UID. Baselines retain original provenance, so duplicate and reordered
events cannot invent a new observation or reserve an occurrence. Adoption
rewrites only the project envelope while preserving exact JSON numbers and
historical run identity. Ordinary snapshot-author enrollment policy remains.

JSONL exports contain `cron_job`, `cron_workflow` and `cron_run` records,
including definition tombstones. Import decodes these records and cron event
payloads strictly and refuses unknown fields and cron event types without a
declared wire version before clearing a target. Cron events must match their
imported project identity. New-instance restore retains ordinary instance and
event origin semantics.

SQLite schema 30 upgrades through the existing protected JSONL rebuild/cutover;
PostgreSQL uses migration 31. Fresh and upgraded physical schemas must agree.

The ordinary issue planning-date projection reads identity, revision, metadata
and recurrence timezone consistently. It returns raw scheduled/deadline values,
resolved native timezone and UTC instant without evaluating a clock. Scheduled
dates use issue timezone, recurrence fallback, then daemon default and UTC;
deadlines omit recurrence fallback. Native civil-time and DST handling and the
existing readiness/sweeper behavior stay unchanged.

See [Cron](../reference/cron.md) for API/CLI documents,
[Backup and restore](../operations/backup-restore.md) for replacement protections,
and [PostgreSQL migrations](../development/postgres-migrations.md) for schema
history and startup validation.

## Literal argv workflow steps

The event feature `cron_workflow_argv_v1` gates literal `argv` workflow steps.
Each `argv` step carries a non-empty string array with a non-empty `argv[0]`,
no NUL bytes, and neither `command` nor `prompt`; `command` and `prompt` steps
cannot carry `argv`. Storage and API paths preserve each element verbatim
without shell parsing, while execution remains the adapter's responsibility.

Legacy kind-only `argv` steps (missing an `argv` array) and workflow definitions
with a null document, steps array, step, or step kind remain held and fail strict
decoding on reads, snapshots, resets, and remote admission. Owner backup and
restore retain historically decodable documents and their original event payloads.
Folding retains the winning document and its definition clock, including
tombstones. Any undecodable retained workflow event blocks materialization of its
owning project's cron state instead of allowing an older version to reappear.

SQLite schema 31 through 40 can upgrade with held legacy documents. Federation
reads, direct spoke push, relay delivery, reset checkpoints, adoption, and direct
rejoin negotiate `cron_workflow_argv_v1` before sending `argv` workflow history
to peers. Legacy and relay resets also refuse to replace a project or installed
checkpoint while held undecodable workflow history remains.
See [Workflow definitions](../reference/cron.md#workflow-definitions) and the
[recovery procedure](../reference/cron.md#held-legacy-workflows).

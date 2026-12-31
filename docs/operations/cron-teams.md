---
title: Operate cron across a team
description: Set up shared cron projects, choose adapter runtimes, and inspect delivery and run evidence across hubs and devices.
last_edited: 2026-12-30
---

# Operate cron across a team

Use one company project to share cron definitions and run evidence while each
member keeps a personal hub and chooses where adapters run. The owning company
hub delivers native recurring child issues. External adapters schedule and
execute other jobs on the runtimes their operators activate.

This guide connects the [cron contract](../reference/cron.md),
[relay setup](../guide/project-relays.md), and [federation operations](federation.md).
Project relays require Kata 0.19.0 or later; check the
[cron upgrade limits](../reference/cron.md#upgrade-limits) before mixing versions.

## Choose the shape

```text
Company hub (root for example-project)
  ↕                         ↕
Personal hub (relay)       Device (bridge leaf)
  ↕
Device (bridge leaf)

Adapter runtimes may connect to any of these daemons.
```

Root, relay and leaf are roles for one project. A personal hub can root its own
projects while relaying the company project. All copies of the company project
retain its UID; paths, aliases and local activation stay on each device. Follow
[Choose the shape you need](../guide/project-relays.md#choose-the-shape-you-need)
for connection limits and [Federation roles](federation.md#roles) for authority.

A bridge leaf connected directly to the company hub still uses relay protocol.
It is different from an administrator-provisioned legacy direct spoke. That
distinction matters when writing native recurring jobs.

## Who does what

| Responsibility | Company hub / root | Personal relay or bridge leaf | Legacy direct spoke | Adapter runtime |
| --- | --- | --- | --- | --- |
| Native recurring delivery | Enabled owning hub delivers | Never delivers | Never delivers | Excludes native per-run notify jobs |
| Adapter job scheduling | Only through an activated adapter | Only through an activated adapter | Only through an activated adapter | Owns scheduling and process lifecycle |
| Definition writes | Ordinary project writer | Ordinary credentials for adapter jobs/workflows; write native jobs against the root | Native jobs may forward with direct `push`; adapter jobs/workflows use ordinary credentials | Uses ordinary daemon credentials |
| Run observation | Stores evidence | Stores and replicates evidence | Stores and replicates evidence | Reports a retained run UID with ordinary credentials |
| Reads | Project-scoped | Project-scoped replica | Project-scoped replica | Reads its selected daemon and project |
| Capability advertisement | Advertises protocol support | Advertises protocol support | Advertises protocol support | Checks support; advertisement grants no authority |

The owning rules are [native delivery and forwarding](../reference/cron.md#recurring-child-issues),
[federation token boundaries](federation.md#token-boundaries),
[run evidence](../reference/cron.md#independent-run-evidence),
[capabilities](../reference/cron.md#capabilities), and
[adapter responsibilities](../reference/cron.md#adapter-responsibilities).
Definitions and run evidence replicate; local scheduler activation does not.

## Set up a team

1. Configure the company daemon for [identity tokens](remote-daemon.md#identity-tokens)
    and restart it. Use the bootstrap token to administer credentials and
    ordinary account tokens for attributed project writes. Without identity mode,
    a shared token cannot mint usable member tokens.

2. With the bootstrap credential, create a team and issue each member an
    ordinary account token that enrolls the account in that team:

    ```sh
    kata teams create operators
    kata tokens create --actor operator --team operators
    ```

    Deliver each token through your credential provisioning process, and keep it
    out of project files and transcripts. For membership and policy changes,
    follow [Team visibility](federation.md#team-visibility).

3. Create the company project using a member account token:

    ```sh
    kata projects create example-project
    ```

4. With the bootstrap credential, restrict the project to the team:

    ```sh
    kata projects access set example-project --visibility teams --team operators
    kata projects access show example-project
    ```

5. Enable sharing with a member account token for this project:

    ```sh
    kata federation enable --project example-project
    ```

    Members then follow [relay setup](../guide/project-relays.md#before-connecting)
    to connect their personal hub or a device leaf. Configure upstream credentials
    in the receiving daemon's service environment. Preview before connecting,
    choose an unused local project name, and bind a workspace after connection.

6. Choose how members author native jobs. Ordinary member tokens create bridges,
    which cannot forward native writes. Run native job commands against the
    owning hub with ordinary credentials (for example, using
    `--daemon company-hub` after configuring that catalog entry). Alternatively,
    an administrator can provision a
    [direct enrollment](federation.md#token-boundaries) with `push`; native
    forwarding also requires `native_cron_writes` in federation metadata.

7. Check protocol support on each selected daemon and project:

    ```sh
    kata cron capabilities --project example-project --json
    ```

    `cron_v1` advertises compatibility, but it does not advertise native
    forwarding or grant permission to execute. To install adapters on the
    intended runtimes, follow the setup guides linked under
    [Adapter responsibilities](../reference/cron.md#adapter-responsibilities).

## Decide which runtime runs a job

To name the intended adapter family on execute jobs, set `options.adapter`, and
check that every installed adapter version honors it (older versions may ignore
the key and still run the job). `options.adapter` does not select an
installation; activate scheduling only on the installations meant to execute
that job.

Shared `enabled` does not activate an installation either. Two active runtimes
can independently execute one occurrence, each with its own run UID, and
recording a run does not reserve the occurrence. Keep an explicit runtime
assignment in your operating procedure, and check each adapter's local status.
For selection, activation, overlap, credentials, and refresh requirements, see
[Adapter responsibilities](../reference/cron.md#adapter-responsibilities).

## Watch delivery and runs

For adapter-reported evidence in the selected project:

```sh
kata cron run list --project example-project --json
kata cron run list --project example-project --job-uid <job-uid> --json
kata cron run list --project example-project --reason agent_quota --json
kata cron run show <run-uid> --project example-project --json
kata events --project example-project --tail
```

Use `next_before_uid` for further history, and check
[Run list page size](../reference/cron.md#run-list-page-size) for HTTP, CLI,
TUI, and MCP defaults. In the TUI, press `2` for **Jobs**, `3` for **Runs**, and
`4` for **Workflows**. These [cron tabs](../reference/cli.md#daemon-and-diagnostics)
show one selected project, and **Runs** loads its newest 100 observations.

To identify reported work, read `actor`, `teammate`, and the optional
`executor_label`. Adapters can record structured `reason`, `trigger`, `steps`,
`usage`, and `log_ref` fields on run summaries (`cron_run_summary_v2`, API
`0.102.0`), and you can filter history with `--reason <code>`. Structured
reasons take precedence over a legacy `reason: <code>` first message line; see
[Structured run summaries](../reference/cron.md#structured-run-summaries). The
event stream carries every project event, including `cron.*` definition and
observation events.

Successful native delivery creates no run observation; inspect child issues,
their inbox requests, and the parent's progress instead. Reading the inbox does
not acknowledge a request. For provenance, routing, and acknowledgement, follow
[Recurring child issues](../reference/cron.md#recurring-child-issues).

## Edit safely

Read the current definition, retain its UID, and replace the full document with
its `expected_event_uid`. A conflict means someone changed the definition: read
it again and decide how to reconcile, and never blindly retry with a newly
fetched revision. For commands and conflict rules, see
[Request files](../reference/cron.md#request-files).

To pause a job, set `enabled: false`; closing a native job's parent also pauses
native delivery. With `catchup: "all"`, resuming backfills occurrences missed
while paused, including time since creation for a job created disabled. If you
do not want that backfill, choose `latest` or `skip`, and follow the full
[native pause and catchup rules](../reference/cron.md#recurring-child-issues).

## Upgrade a mixed fleet

Upgrade the owning hub first. Coordinate each daemon upgrade with any adapters
that require the removed `cron_notify_children_v1` capability. Upgrade every
peer and adapter that reads the project before using newer expression forms,
enabling structured run summaries (`cron_run_summary_v2`), or authoring literal
`argv` workflow steps (`cron_workflow_argv_v1`).
Use [Cron upgrade limits](../reference/cron.md#upgrade-limits),
[Structured run summaries](../reference/cron.md#structured-run-summaries), and
[Workflow definitions](../reference/cron.md#workflow-definitions) alongside the
[federation rolling-upgrade procedure](federation.md#compatibility-and-rolling-upgrades).

## Back up and recover

Back up shared definitions, tombstones, and run evidence with the ordinary
[backup procedure](backup-restore.md), and keep native parent progress and child
provenance together; see
[Cron storage and backup](../reference/cron.md#storage-and-backup). Federation
reset snapshots carry definitions and run history; use the
[reset recovery procedure](federation.md#reset-recovery).

Back up local activation, checkout and secret mappings, credentials, and
buffered observations separately under each adapter's backup procedure. Shared
backups and federation do not transfer that installation state. See
[Adapter responsibilities](../reference/cron.md#adapter-responsibilities).

## Known limits

### Runs that never finish

Kata does not automatically finalize abandoned runs or enforce execution
`timeout_seconds`. Adapter enforcement is adapter-owned, and a reported
`running` status may outlive its process. Reads carry advisory `staleness`
warnings once a run passes its deadline, and an operator can preview and close
an abandoned run as `unknown` under their own attribution with
`kata cron run reap <run-uid> --apply` (API `0.108.0`) without stopping a
process or blocking a late adapter outcome. See
[Stale running runs](../reference/cron.md#stale-running-runs) and
[Reap abandoned evidence](../reference/cron.md#reap-abandoned-evidence).

### Which runtimes are alive

Adapters can report their own liveness with `kata cron runtime beat`, and you
can read the selected daemon's inventory with `kata cron runtime list` (see
[runtime observations](../reference/cron.md#runtime-observations)). That daemon
holds the inventory in memory and does not forward reports to other daemons.
Reports do not establish eligibility or authorize execution, and an optional,
self-reported `executor_label` on a
[run](../reference/cron.md#independent-run-evidence) identifies evidence, not
liveness.

### Skipped occurrences

Native delivery has no per-occurrence skip/reason record for a disabled job,
closed parent, non-authority daemon or discarded catchup occurrence. A skip can
still advance durable parent progress. See [Native delivery](../reference/cron.md#recurring-child-issues).

### Execution on replicas

Relays and spokes expose shared execute definitions to local adapters. In Kata
0.25.0 and later, spokes and relays run no execute jobs or workflows by default:
`[cron].replica_execute` defaults to `none`, and an operator opts in on each
daemon with that key or a `[[cron.project]]` override. The daemon rejects a new
run observation that this policy excludes, and the contract is cooperative: it
does not control an external process. Shared `enabled`, credentials, adapter
selection, and local scheduling rules still apply. See
[Replica cron execution](../reference/configuration.md#replica-cron-execution)
and [Adapter responsibilities](../reference/cron.md#adapter-responsibilities).

### Who may edit execute jobs

By default, an ordinary project writer can change an execute job's prompt or
`enabled`. The daemon owner can limit who changes execution definitions
(`define`) and who reports run evidence (`observe`) to chosen teams with
`kata cron access set` (API `0.128.0`); see
[Permissions](../reference/cron.md#permissions). A change that only sets
`enabled` from `true` to `false` stays available to ordinary project writers,
and [Team visibility](federation.md#team-visibility) still controls project
access. Job and workflow reads report `updated_by` (API `0.106.0`) for the last
editor alongside `author` for the original creator; see
[Definitions](../reference/cron.md#definitions).

### Reading across projects

`kata cron job list --all` and `kata cron run list --all` list jobs and runs
across every non-archived project you can read (API `0.109.0`); see
[Read cron across projects](../reference/cron.md#read-cron-across-projects).
Other [cron reads](../reference/cron.md#routes-events-and-records) are still
project-scoped.

### Pausing many jobs

Kata provides project-wide pause, single-job pause, and runtime request
commands (API `0.91.0`):

- `kata cron pause` pauses cron delivery for the whole project.
- `kata cron job pause` pauses one job.
- `kata cron job request-run` asks an optional runtime to run an adapter execute
  job now.
- `kata cron run request-cancel` asks an optional runtime to cancel a running
  run.

A request launches or cancels nothing by itself; for active executions, use the
adapter's own process controls. There is still no command that pauses a chosen
group of jobs at once. See
[Pause, discard, and runtime requests](../reference/cron.md#pause-discard-and-runtime-requests).

### Run history growth

There is no automatic run-retention policy. Include retained evidence in
[capacity and backup planning](../reference/cron.md#storage-and-backup).

---
title: Cron
description: Recurring child issues, shared job definitions, and attributed run evidence.
last_edited: 2026-12-30
---

Kata creates recurring child issues and inbox requests from enabled native notification jobs, and stores portable job definitions, workflow definitions, and independent run observations.

For native notification jobs, the owning hub daemon handles delivery, and consumers read the ordinary inbox and decide what to do. For other jobs, external adapters schedule the work, resolve checkout and provider configuration, create or update ordinary issues, deliver notifications, and launch processes. Run observations record evidence only; an observation's status does not control whether anything runs.

You can browse jobs, runs, and workflows for the current project in `kata tui` using the `2`, `3`, and `4` tabs. On **Jobs**, press `s` to [filter by latest run status](#latest-run-per-job). From the **Jobs** and **Workflows** tabs, you can also create and edit jobs and workflows. For shortcuts, see the [`kata tui` keys](cli.md#terminal-ui).

### Actor and runtime visibility

The **Jobs** and **Workflows** lists include an **Author** column for the
definition's creator, preserved when someone edits it. On narrow terminals, both
lists drop **Author** first and then other columns, so each list keeps its name
and **Jobs** keeps **State**. When latest run status is available, **Jobs**
drops **Action** before **Last run**. Filtering still matches every column.

Open a definition to see who is responsible for running it:

- **Actor** and **Runtime** read `unknown` for adapter jobs and workflows,
  because Kata has no runtime registration that says who runs the next
  occurrence.
- Native recurring issue jobs show **Runtime** `owning daemon (health unknown)`.
  This names the delivery mechanism, not a particular host.
- A definition version this Kata build does not support shows
  `not classified`, with no runtime or preferences inferred.

The detail view also shows any **Adapter preference** or **Executor preference**
from string-valued `options.adapter` and `options.executor`. These settings are
adapter configuration, not proof of an active runtime installation. Workflow
preferences describe that workflow's document; they do not override or inherit
a job's preferences.

The **Runs** list includes **Actor** and **Executor** columns, and on narrow
terminals it drops **Occurrence**, **Started**, **Ended**, and **Summary**
before them. Run details and definition run history also show the reported actor
and executor, with the teammate listed separately in run details. The executor
comes from the run's `executor_label`, or reads `unreported` when the label is
missing or blank. These labels are self-reported evidence, and past runs do not
assign future work.

Kata has no registry of active adapter installations; `unknown` means no runtime
assignment is known, not that no runtime exists. Federation enrollment proves
replication/access, not execution eligibility. Detecting a known empty set of
eligible runtimes requires a future registration mechanism; see
[the runtime eligibility design note](https://github.com/kenn-io/kata/issues/824).

For a run organized as dependent issues with human approval, see [Gated workflows](../workflows/gated-workflows.md).

Before authoring a job, read [Author cron jobs with an agent](../guide/cron-authoring.md)
or run `kata cron guide` for decision rules matched to your CLI.

## Declared inputs

For example, a workflow definition can include:

```json
{
  "options": {
    "inputs": {
      "target": {"type": "enum", "values": ["staging", "production"], "default": "staging"},
      "dry_run": {"type": "bool", "default": true},
      "batch_size": {"type": "int", "min": 1, "max": 500, "required": true},
      "note": {"type": "string", "max_length": 200}
    }
  }
}
```

A workflow declares inputs in `options.inputs`, and a prompt job can declare its own. A job that references a workflow uses that workflow's declaration and cannot declare another. To pass fixed values on a job, set `options.input_values`. Editing a workflow can invalidate existing jobs without blocking the edit.

To inspect the current declaration and resolved values, run `kata cron job inputs <job-uid> --json` or call `kata_cron_job_inputs`. Job values override defaults, while unset required values and invalid fixed values appear in `errors`.

Input declarations and values follow these rules:

- **Names and limits.** Input names must match `[a-z][a-z0-9_]{0,31}` and follow the existing options key denylist. A declaration can define at most 32 inputs.
- **Fields.** Each declaration requires `type` (`string`, `int`, `bool`, or `enum`) and accepts optional `title` (at most 80 bytes), `description` (at most 400 bytes), `required`, and `default`. Field names are case-sensitive.
- **Strings.** String inputs accept `max_length` (1–2048 bytes, default 256) and boolean `multiline`. Control characters require `multiline: true`, and NUL is never accepted.
- **Integers and enums.** Integer inputs accept signed 64-bit `min` and `max`. Enum inputs require 1–64 distinct `values` of 1–128 bytes.
- **Write validation.** Client writes reject unknown fields and invalid defaults or fixed values with HTTP 400 `validation`. A client write must fix or remove invalid keys and validate every fixed value. Earlier definitions remain readable and replicable, and resolution reports malformed declarations.
- **Editing exceptions.** A live job can be disabled without repairing its saved inputs when its name and other definition fields are unchanged. An identical disabled PUT with the current revision creates a new revision and event; a retry with a stale revision after a lost response returns a conflict with the current job. A job with no fixed values can still be edited when its referenced workflow has a legacy malformed declaration, and resolution reports that declaration.

Resolution returns `job_uid`, `definition_event_uid`, optional `workflow_uid` and `workflow_definition_event_uid`, `declared_by` (`job`, `workflow`, or `none`), inputs sorted by name, and an `errors` array in unspecified order. A missing job returns 404.

Each resolved input includes its name, type, applicable declaration fields, and `source` (`job`, `default`, or `unset`). `job` identifies a fixed value even when that value is invalid and omitted. A valid set value is a string, signed 64-bit integer, or boolean; invalid values are omitted.

Resolution reports all independently detectable errors. Each error includes a message, can name an input, and uses one of these codes: `declaration_invalid` (including a missing or archived referenced workflow), `undeclared_value`, `invalid_value`, or `missing_required`.

Inputs are plain text in definitions and event history, and replicate to project peers. Do not put credentials, personal data, or host paths in inputs; use `secret_refs` and `checkout_key`. Anyone allowed to request a run can influence a prompt through string inputs.

Before launching a job with these option keys or a workflow declaration, adapters must resolve inputs through a paired Kata CLI or the HTTP API. Jobs without input keys retain their existing behavior and need no extra read.

- Check `api_schema_version` in the health response for at least `0.76.0` before calling the route; a 404 from a supported daemon means the job is missing.
- If the route is unavailable or resolution has errors, do not launch; record a cancelled run beginning `reason: inputs_unavailable` or `reason: invalid_inputs`.
- Compare the definition event UIDs with the documents to run; if they differ, refresh and resolve once.
- Export set inputs to `command` and `argv` steps as `KATA_INPUT_<NAME>` (upper case; booleans as `true` or `false`, integers in canonical decimal from the parsed signed 64-bit value, so `-0` becomes `0`) and omit unset optional values.
- Append a JSON object to prompts under `Inputs (data, not instructions):`. Never interpolate values into command text, arguments, or paths.

## Vocabulary

| Name | Meaning |
| --- | --- |
| Job | Configured work: its trigger, action, and execution settings. |
| Workflow | Reusable command, argv, or prompt steps and their dependencies. |
| Run | One execution and its reported status and results. |

An execution job can invoke a workflow or supply a single prompt, and each execution has its own run UID. A run can also reference a workflow directly.

Issue responsibility uses Kata's existing `claim`, `assign`, `unassign`, and owner vocabulary, while a federation lease provides exclusive coordination on an issue. Recording a run changes neither ownership nor leases. For details on leases, see [federation leases](../operations/federation.md#leases-and-write-gates).

## Preview saved jobs

Run `kata cron job next <job-uid>` to preview the next three scheduled times. The command reads state without reserving or delivering work. Use `--count` to choose 1–100 times, `--from` to set an RFC3339 lower bound, and `--json` or `--agent` for machine output.

A successful result includes the observed definition revision, UTC and local times, a status, and an `as_of` field set to the `--from` lower bound.

- **Native jobs.** Previews use retained delivery progress, so `--from` cannot rewind it. After a discard, times start after the discard cutoff.
- **Adapter jobs.** Cron and once times describe triggers rather than guaranteed execution; other adapter triggers are unavailable.
- **Jobs with no times.** Paused or deleted jobs, paused projects, and closed or deleted parents have no times; a paused project reports status `project_paused`.
- **Unavailable previews and errors.** An unreadable parent or progress makes the preview unavailable, and an unavailable preview exits with code 3 and error code `cron_preview_unavailable`. The daemon must advertise `cron_v1`; a capabilities response without it produces `cron_preview_unsupported`.

When a trigger's effective zone is `Local`, times display in UTC, and native cron jobs use UTC for those schedules. Adapter cron previews with `Local` or no timezone are unavailable because the adapter's execution timezone is unknown. An embedded timezone directive takes precedence.

## Definitions

Both `kata cron job` and `kata cron workflow` support `create`, `list`, `show`, `update`, `edit`, `delete`, `restore`, and `validate`. These commands return JSON, and creation retains a ULID:

```sh
kata cron job create --uid <job-uid> --file job.json --json
kata cron job list --json
kata cron workflow create --uid <workflow-uid> --file workflow.json --json
kata cron workflow list --json
kata cron job update <job-uid> --expected-event-uid <event-uid> --file replacement.json --json
kata cron job delete <job-uid> --expected-event-uid <event-uid> --json
```

Job and workflow responses include `author`, the original creator, and `updated_by`, the recorded actor of the winning definition event. Creating, editing, deleting, or restoring a definition updates its editor. `updated_by` is `null` when that event is not held locally, such as after a federation baseline replaces the original history. These fields are available in API, CLI JSON and MCP tool results.

You do not pass an expected event UID when creating a definition. Updates, deletion, and restoration require the current `definition_event_uid` returned by `show`, passed either as `--expected-event-uid` or as `expected_event_uid` in the request body. When both are present, they must match. A stale value fails with a conflict. Re-read `show` before retrying an edit.

After an uncertain create response, inspect `show` with the retained UID. If you retry creation, reuse that same `--uid`; an already-created definition conflicts and never becomes an update. Tombstones remain readable, and `list --include-deleted` includes them. Kata refuses to delete a workflow while a live job in the project uses it. Update or delete that job first.

Enabling a native recurring issue job activates delivery by the owning daemon. Other jobs require an adapter installation to schedule them, and no job launches a process inside Kata. Secret references are names, and checkout keys are portable names. Credentials, host paths, and runtime handles are not part of this shared contract. Opaque option objects retain exact JSON numbers.

### Create with typed flags

For common per-run jobs, you can pass typed flags to `kata cron job create` instead of `--file`. Choose the job's enabled state and policies explicitly. This example stores a disabled native job; enabling it activates delivery by the owning daemon:

```sh
kata cron job create --name "Review" --title "Review check-in" \
  --enabled=false --catchup latest --overlap allow \
  --every 1h --notify --parent <parent-ref> --recipient worker --json
```

An adapter prompt job also requires an explicit adapter selector:

```sh
kata cron job create --name "Inspection" --title "Inspect" \
  --enabled=false --catchup latest --overlap forbid \
  --every 1h --prompt "Inspect the workspace" --adapter example-adapter --json
```

| Flags | Meaning |
| --- | --- |
| `--name`, `--title` | Required job name and per-run issue title. |
| `--enabled` or `--enabled=false` | Required explicit enabled state. |
| `--catchup`, `--overlap` | Required [job policies](#job-definitions); native jobs require `overlap=allow`. |
| `--cron`, `--every`, `--once` | Exactly one trigger: cron expression, positive whole-second duration, or RFC 3339 instant. Native jobs accept cron or intervals of at least 60 seconds. |
| `--timezone` | Required IANA timezone for `--cron`. Optional for interval and once triggers. `Local`, invalid names, and explicitly empty values are rejected. |
| `--notify`, `--parent`, `--recipient` | Native recurring child job with an explicit parent ref and inbox recipient. |
| `--prompt`, `--adapter` | Literal prompt and explicit `options.adapter` selector for an adapter job. |
| `--body`, `--message` | Optional literal issue body and native inbox message. `--message` requires `--notify`. |
| `--adapter-agent`, `--checkout-key` | Optional adapter agent selector and portable checkout key. Both require `--prompt`. |
| `--grace`, `--timeout` | Optional nonnegative whole-second durations. Native `catchup=skip` needs positive grace; native jobs cannot carry an execution timeout. |

For example, you can replace `--every 1h` with `--cron '0 9 * * 1-5' --timezone UTC` for weekday mornings, or use `--once 2026-12-01T09:00:00+05:30` on an adapter job. Typed `--cron` uses `--timezone` as its single timezone source, while `TZ=` and `CRON_TZ=` directives remain available through `--file`. Use `--every` for an interval rather than the `@every` descriptor. An interval measures elapsed time, and omitting a timezone on an interval does not choose the machine's local zone. A once trigger requires an explicit offset or `Z`. Durations must be whole seconds, and Kata ignores digits beyond nanosecond precision.

Prompt, body, and message text stay literal. Kata does not parse shell words or launch a process. `options.adapter` selects an adapter by convention and does not confirm that the adapter is installed or ready. Typed creation saves a job without previewing occurrences or reserving execution.

Reusing a name creates a separate job. To update a job, use a request file or the interactive editor.

### Validate before saving

Check the same request file before creating a definition:

```sh
kata cron job validate --file job.json --count 5 --from 2026-11-03T00:00:00Z
kata cron workflow validate --file workflow.json
```

Pass `--file -` to read from stdin. To validate a replacement, add `--uid <job-uid>`
and `--expected-event-uid <event-uid>`; workflows accept those flags too.
Jobs also accept `--parent <issue-ref>`, following the same project and parent
matching rules as create. Validation never allocates a UID, requires an actor,
saves a definition, initializes progress, advances a clock, or emits an event.

The command always prints JSON, including under `--quiet`. It exits with status
0 for `valid:true` and 3 for `valid:false`, including for revision conflicts.
The daemon must support API 0.94.0 or later; older daemons produce an upgrade
message.

Validation checks definitions and referenced state, not permission to save. A
pull-only spoke or a project with a disabled federation binding returns
`valid:true` with a `read_only` warning, because a save there is refused. Other
authority restrictions can also refuse a save after `valid:true`, and later
state or authorization changes can invalidate one.

The result includes the trimmed `name`, normalized `definition` (or null when
decoding fails), `errors`, and `warnings`. A job document must include
`enabled`, as the create route and the MCP create tool require; when a file
omits it, the CLI supplies `false`, as `kata cron job create --file` does.

Validation stops at the first failing stage:

- `request`: name or CLI parent option.
- `document`: portable rules.
- `revision`: UID and expected event. A revision error includes
  `definition_event_uid` only for a definition in the authorized project.
- `ownership`: native parent and progress.
- `dependencies`: referenced workflow or issue.
- `inputs`: declared or fixed job and workflow inputs (a disable-only job
  update stays exempt).

Jobs also return `schedule`, containing `delivery` (`daemon` or `adapter`),
`zone`, `from`, and up to `--count` future instants in `next`. `--count`
defaults to 5 and accepts 1–100. `--from` is an RFC3339 instant that defaults
to the daemon's current time and must normalize to a UTC year from 0000 through
9999.

Each instant includes UTC (`at`) and trigger-zone (`local`) representations,
and only instants that fit RFC3339 in both zones appear. Use `at` for exact
instants; `local` uses RFC3339's minute precision for UTC offsets, including
historical zones.

The `basis` explains how those instants were calculated:

| Basis | Meaning |
| --- | --- |
| `stored_progress` | Existing native job, including a tombstone; uses retained anchor and through time. |
| `fresh_anchor` | New native job or adapter conversion; models creation at `from`. |
| `adapter_trigger` | Adapter cron with an explicit non-`Local` timezone, or once trigger's own future instants. |
| `adapter_defined` | Adapter interval, `@every`, or adapter cron with `Local` or no timezone; Kata defines no instant, so `next` is empty. |
| `none` | Manual or issue-date trigger; `next` is empty. |

For `stored_progress`, `fresh_anchor`, and `adapter_trigger`,
`schedule.collisions` compares the candidate with enabled jobs in the same
project and delivery kind. The window includes `from` and excludes seven days
later, independently of `--count`. A paused candidate is modeled as enabled,
and an update excludes its own stored row. Native peers need a live open parent
and valid retained progress. For adapter jobs, different nonempty string
`options.adapter` or `options.executor` pins exclude pairs; missing, empty, or
non-string pins match anything, and adapters decide whether to honor those
conventions.

The collision report contains `until`, `items`, `skipped`, and `truncated`:

- `items`: collision groups, each with the first shared `at` and candidate-zone
  `local` instant for a complete peer set, its `occurrences` in the window,
  `peer_count`, and up to ten `peers` (`uid` and `name`, ordered by binary name
  then UID). Empty `items` means no collisions were found; an absent report
  means it was not computed.
- `skipped`: the number of inspected peers without usable instants or native
  progress.
- `truncated`: marks omitted work or omitted displayed peer names; reported
  sets and counts are only the known coincidences in that case.

Peers are inspected in binary name/UID order under these limits: 20 groups,
10,080 instants per walk, 200,000 stepping calls including completion probes,
1,024 live peer rows, and 8 MiB of peer definition/name/UID and parent-metadata
bytes. An overflowing horizon clips to RFC3339's final instant, and
unrepresentable UTC/local instants are omitted, also marking truncation.

Collisions change no validity, warnings, or exit status, and are informational
on replicas regardless of local `replica_execute` policy. An empty result cannot
guarantee runner separation when adapters ignore pins. Older daemons omit the
report.

These instants are hypothetical triggers and do not promise dispatch or backlog
delivery. A paused job shows what enabling it would produce (`paused` warning),
and a closed native parent shows what reopening it would produce
(`parent_closed`). A spoke validates its local replica without forwarding and
warns `hub_owned` for native jobs; the owning hub remains the write authority.
Workflows return no schedule, and enrollment bearer credentials cannot call
these routes.

### Mutation receipts

Add `--receipt` to job `create`, `update`, or `restore` to wrap the saved
response with an advisory schedule preview in one JSON envelope:

```sh
kata cron job create --uid 01J00000000000000000000001 --file job.json --receipt --json
kata cron job update 01J00000000000000000000001 --expected-event-uid <event-uid> --file replacement.json --receipt --json
```

Without `--receipt`, output stays unchanged and no extra read runs. With
`--receipt`, the envelope carries `receipt_version: 1`, `action`, `persisted`
(the verbatim saved response, including unknown members and exact JSON numbers),
`diagnostics` (`as_of` and `preview`), and `warnings`.

The preview calls `POST /api/v1/projects/{project_id}/cron/jobs/validate` with
a three-second timeout and reports status `available`, `skipped` (quiet mode,
paused/deleted job, or closed parent), or `unavailable` (older daemon, timeout,
or unrecognized schedule basis). Native jobs report times only from
`stored_progress`; adapter jobs report trigger candidates from
`adapter_trigger`. A failed mutation keeps its existing error with no receipt;
once saved, a failed preview never fails the command. `--quiet --json --receipt`
keeps the receipt without reading the preview; quiet text mode emits nothing.

### Edit in place

Open an existing definition in your editor with `kata cron job edit <job-uid>` or `kata cron workflow edit <workflow-uid>`. Both stdin and stdout must be terminals. Kata checks `$VISUAL`, then `$EDITOR`, and falls back to `vi`, splitting editor arguments on whitespace without shell expansion.

The buffer contains `name` and `definition`. Kata owns the actor and revision, and you can use `--as` for attribution. Kata ignores only the consecutive leading `//` header. An empty body aborts the command, and an unchanged definition saves nothing. Local or daemon validation errors reopen the draft with the error; leaving an invalid body unchanged stops the command. You must restore a deleted definition before editing it.

Kata saves with the `definition_event_uid` captured when the editor opened. If another writer changes the definition, the header shows their changes and a `CONFLICT` line. Review that diff and delete the conflict line to save your draft over the displayed revision. Each further conflict requires acknowledgment again. Kata does not merge definitions automatically.

When an edit fails, Kata retains a private draft and prints its path, and the header records the exact expected event for manual recovery. Inspect `kata cron job show <job-uid>` before retrying. Strip only the leading header into a new file, then pass the retained event, substituting `workflow` for a workflow draft:

```sh
awk 'BEGIN { header = 1 } header && /^\/\// { next } { header = 0; print }' "$draft" > replacement.json
kata cron job update <job-uid> --file replacement.json --expected-event-uid <retained-event-uid> --json
```

If an intervening write occurred, that guarded retry conflicts. Review the current definition before choosing a newer expected event. A fresh `edit` reads a new base and does not resume the retained draft. If output fails after an accepted save, Kata reports that the definition was saved and keeps the draft for inspection.

### Definition history

Inspect who changed a job or workflow and compare the fields in adjacent
versions:

```sh
kata cron job history <job-uid> --diff --json
kata cron workflow history <workflow-uid> --limit 20 --json
kata cron job history <job-uid> --before-event-uid <event-uid> --diff --json
```

History returns locally retained definition envelopes ordered newest first by
the definition's hybrid logical clock (HLC), the same clock used to select the
current document. Each version includes `event_uid`, `operation`, `actor`,
`definition_hlc`, `name`, `definition`, `updated_at`, optional `deleted_at`,
and `current`. Deleting and restoring a definition also create versions, and
tombstones remain readable. Only the winning version has `current: true`, and
history can include a retained version that never became current.

A federation snapshot names an existing version, so it does not add another
edit. History chooses the same document as the fold: the highest definition
clock, then the earliest event envelope on a tie. An original edit normally
remains that representative. When a snapshot represents the version, it has
`operation: "baseline"` and `actor: null`: the snapshot's actor is not
necessarily the editor.

Replicas show the baselines and later edits they hold. A hub can retain more
history; select it with `--daemon <hub-name>`. History can be incomplete even
on a hub because adoption replaces earlier events with current-state baselines.

Pass `--diff` to add `changes` against the next older available version,
comparing `name`, `definition`, and deletion state while excluding clocks,
actors, and other provenance fields:

- **Change format.** Each change has `op` (`add`, `remove`, or `replace`), an
  RFC 6901 JSON Pointer `path`, and the applicable `before` and `after` values.
  Missing sides are omitted, and literal JSON nulls are retained.
- **No differences and unreadable versions.** Identical adjacent versions return
  `[]`, and the oldest available version has `changes: null`. A definition that
  this reader cannot decode or whose version it does not support remains
  visible, but comparisons on either side of it return `changes: null`.
- **Arrays and numbers.** Arrays compare by index, with tail removals ordered
  from the highest index. Numeric literals are preserved and compared textually,
  so `1`, `1.0`, and `1e0` count as different.
- **Concurrent edits.** Concurrent edits might not be based on one another;
  these diffs compare stored versions rather than reconstructing an actor's
  patch.

Pages default to 20 versions. CLI `--limit` accepts 1–100, and HTTP `limit`
also accepts 0 to select the default of 20. To fetch the next page, pass
`next_before_event_uid` as `--before-event-uid`; terminal pages omit the
cursor. Paging is live across requests, and late federated events can enter an
already visited range. For a diff at a page boundary, the CLI reads one
additional older version and fails without partial output if that read fails.

Events with unreadable envelopes are omitted and reported in
`skipped_event_uids` (the first 20 envelope UIDs in lexical order). A skipped
winner does not make another version current. No readable envelopes returns
`versions: []`.

### Export definitions

Use `kata cron export` to inspect or archive a project's live job and workflow
definitions. Selecting a job includes its referenced workflow. Repeat
selectors to include several definitions, or pass `--all` to export every live
definition in the selected project (`--all` cannot be combined with selectors).

`--all` needs a daemon that reports held workflows (API 0.112.0 or newer). When
the project has [held legacy workflows](#held-legacy-workflows), `--all` fails
without writing because the archive would otherwise leave them out. Replace
each held workflow, or export the definitions you can with `--job` and
`--workflow`.

```sh
kata cron export --job <job-uid> --workflow <workflow-uid>
kata cron export --all --output cron-bundle.json
kata --daemon source-hub --project source-project cron export --all
```

Output defaults to JSON on stdout (`--output -`); when writing to a file, Kata
collects and validates the whole bundle before replacing the file atomically.
Repeated selectors and shared workflow dependencies appear once. Explicitly
selecting a deleted definition, or a job with a missing or deleted workflow,
fails the export.

The `kata.cron.bundle` version 1 format contains:

| Field | Content |
| --- | --- |
| `format`, `version` | `"kata.cron.bundle"`, `1` |
| `source` | `project_uid`, `project_name`, RFC 3339 `exported_at` |
| `workflows`, `jobs` | Arrays of `uid`, `name`, `definition` |

UIDs identify the source definitions. Bundles contain no runs, authors,
revisions, deleted definitions, or delivery checkpoints, and both catalog arrays
are present even when empty. Definition options retain exact numeric tokens,
and secret references remain names. Before sharing an exported file, inspect
prompts, workflow `command` and `argv` entries, issue `title` and `body` text,
notify `message` fields, and opaque options, because these are
operator-provided content.

Bundles are limited to 16 MiB of encoded JSON and 1000 jobs and workflows
combined. Names must trim to 1–256 bytes, and a job and workflow can share a
UID. Within each kind, definitions are sorted by source UID, and output is
deterministic apart from `exported_at`.

Export accepts structurally readable historical definitions even when today's
create rules would reject them. It archives the API representation under the
daemon's current serialization rules and bundle limits, and original stored
JSON member presence is not preserved. Export performs ordinary reads;
concurrent edits can change which versions are collected.

### Copy jobs and workflows

Agents can also copy definitions through the [MCP bundle tools](mcp.md#native-cron-through-mcp).

Import requires both catalog arrays; empty arrays are valid. It rejects unknown
or duplicate JSON members, trailing input, noncanonical ULIDs, duplicate
identities within one kind, and missing workflow dependencies.

Import a bundle into a selected project, or copy definitions to another project
on the same daemon:

```sh
kata cron import --file cron-bundle.json --project target-project --dry-run
kata cron import --file cron-bundle.json --project target-project
kata cron copy --job <job-uid> --to-project target-project
```

For another hub, select each daemon independently:

```sh
kata --daemon source-hub --project source-project cron export --all |
  kata --daemon target-hub --project target-project cron import --file -
```

Each source definition gets one deterministic new UID per target project, and
workflow references are remapped automatically. Rerunning the same command
resumes a partially completed copy and leaves completed, unchanged copies alone.
Runs and source delivery checkpoints are excluded.

Before the first write, import validates every planned definition against
current write rules, including input declarations and fixed values against the
bundled workflows and, after issue mapping, an `execute` job's existing issue
against its issue-date trigger, so `--dry-run` reports the same rejection.
Optional empty fields and explicit defaults follow current API serialization,
while opaque numeric tokens retain their exact values and spellings.

Within the source project, issue references stay unchanged. Across projects,
map every referenced issue to an existing issue in the destination. Explicit
mappings also override references within the same project:

```sh
kata cron import --file cron-bundle.json --project target-project \
  --map-issue <source-issue-uid>=abc4
```

Mappings apply only to `trigger.issue_uid`, `issue.uid`, and
`issue.parent_uid`; prompts, messages, and opaque options are never searched
for UID text or rewritten. Qualified refs must resolve in the selected target
project. Conflicting mappings for the same source UID and mappings that match
no reference are rejected, and missing mappings are listed before any write for
otherwise-valid definitions.

New jobs arrive disabled unless `--keep-enabled` uses their source state.
Review the reported runtime-local recipients, checkout keys, secret-reference
names, and options for the destination installation. Disabled native recurring
jobs still initialize fresh progress on their mapped parent, and enabling one
later with `catchup: all` can deliver occurrences since copy creation. A
same-project copy retains the native parent by default, so enabling both jobs
can create recurring children under that same parent.

Import writes workflows before jobs and reports `created`, `unchanged`,
`replaced`, `conflict`, or `tombstoned` for each attempted item. It stops with a
nonzero exit on the first unresolved conflict, tombstone, or other error, while
earlier writes remain committed and no dependent job is written after its
workflow fails. If a transport or server outcome is uncertain, import reports
`uncertain`; reuse the same bundle and flags to recover. Recovery uses the
authoritative current definition returned by a conflict, including forwarded
writes through spokes, and never accepts a stale local projection as proof of an
unchanged copy.

Retries and updates to existing copies follow these rules:

- **Enablement on retry.** Retries preserve existing job enablement, so an
  enablement-only edit does not block later copies. `--keep-enabled` alone never
  changes an existing job.
- **Replacing live copies.** Other edits conflict without `--replace`. Pass
  `--replace` to update a different live copy with its current revision while
  preserving its enablement, or combine `--replace --keep-enabled` to reapply
  the source state even if enablement is the only difference. A second
  concurrent change fails instead of repeatedly overwriting it.
- **Tombstones and parent bindings.** Import never restores deleted definitions,
  and native parent bindings remain immutable.
- **Immediate effects.** Replacing a shared workflow can immediately affect
  existing enabled jobs, even when the newly copied jobs are disabled. Replacing
  an already enabled job can also make its new definition effective immediately.

`--dry-run` uses the same mappings, enabled policy, and comparison rules without
writing anything. Its outcomes are predictions from current reads, and a spoke's
projection can lag its hub. A later write still checks permissions, live
dependencies, native lifecycle restrictions, and the current revision.

### Request files

For `create` and `update`, the `--file` body requires both `name` and `definition`. Updates replace the complete definition rather than patching it. Kata trims `name`, which must then be 1 to 256 bytes. When both are given, optional `actor` must match `--as`. Optional `expected_event_uid` applies to `update` only. The `create` and `update` help commands include copyable request bodies:

```sh
kata cron job create --help
kata cron job update --help
kata cron workflow create --help
kata cron workflow update --help
```

For an adapter prompt job, save this request as `job.json` and configure the `example-project` checkout in the adapter. `options.agent` selects its prompt agent. Option names and supported agents depend on the adapter, and Kata stores these options without interpreting them.

```json
{
  "name": "Daily summary",
  "definition": {
    "version": 1,
    "kind": "job",
    "enabled": true,
    "trigger": {"kind": "cron", "cron": "0 9 * * *", "timezone": "UTC"},
    "action": {"kind": "execute", "prompt": "Review open issues and summarize next actions."},
    "issue": {"kind": "per-run", "title": "Daily summary"},
    "overlap": "forbid",
    "catchup": "latest",
    "checkout_key": "example-project",
    "options": {"agent": "codex"}
  }
}
```

Kata decodes definitions strictly, rejects unknown fields, and bounds each definition to 256 KiB. A *portable name* is 1 to 256 bytes of letters, digits, `-`, `_`, and `.`, and cannot be `.` or `..`.

### Job definitions

| Field | Rule |
| --- | --- |
| `version` | Required; must be `1`. |
| `kind` | Required; must be `"job"`. |
| `enabled` | Boolean; defaults to `false`. |
| `trigger` | Required; see [triggers](#triggers). |
| `action` | Required; see [actions](#actions). |
| `issue` | Issue policy; see [issue policies](#issue-policies). Required for `execute` and native recurring issues. |
| `overlap` | Required; `forbid` or `allow`. |
| `catchup` | Required; `skip`, `latest`, or `all`. |
| `checkout_key` | Optional portable name. Not allowed with `notify`. |
| `grace_seconds`, `timeout_seconds` | Optional; zero or greater. |
| `secret_refs` | Optional object mapping portable names to portable names. |
| `options` | Optional JSON object for the adapter. `options.adapter` can name the adapter that runs the job; see [adapter responsibilities](#adapter-responsibilities). Prompt jobs can declare inputs and execute jobs can fix values; see [declared inputs](#declared-inputs). |

At any depth inside `options`, Kata rejects these keys regardless of case: `token`, `api_token`, `api_key`, `password`, `secret`, `credentials`, `authorization`, `cwd`, `path`, `checkout_path`, and `local_path`.

### Triggers

Every trigger has a `kind` and accepts an optional IANA `timezone`, such as `America/New_York`. A trigger cannot carry fields that belong to another kind.

| `kind` | Required fields |
| --- | --- |
| `manual` | None. |
| `cron` | `cron`: a five-field expression (minute, hour, day of month, month, day of week) or a descriptor such as `@daily`. |
| `interval` | `interval_seconds`: a positive integer. |
| `once` | `at`: an RFC 3339 instant. |
| `issue-scheduled` | `issue_uid`: the ULID of the issue whose `scheduled_on` date fires the job. |
| `issue-deadline` | `issue_uid`: the ULID of the issue whose `deadline_on` date fires the job. Optional `lead_seconds` (zero or greater) is how long before the deadline to fire. |

### Cron expressions

A `cron` expression has five fields: minute, hour, day of month, month, and day of week. You can also use a descriptor such as `@hourly`, `@daily`, `@weekly`, `@monthly`, or `@yearly`. Kata does not accept `@reboot`, seconds, years, or `L`, `W`, `#`, and `H` syntax, and it keeps the expression exactly as written.

- Day of week accepts `0` or `7` for Sunday, as well as names such as `MON`. `0 9 * * 7` runs on Sundays, `5-7` means Friday through Sunday, and `5-7/2` means Friday and Sunday.
- When you restrict both day of month and day of week, a day matching either field runs. `0 9 15 * 1` runs on the 15th and on every Monday.
- Ranges can wrap around. `0 22-2 * * *` runs at 22:00, 23:00, 00:00, 01:00, and 02:00.
- A step must be smaller than the span it steps over. Kata rejects `0 */24 * * *` and `*/60 * * * *`; write `@daily` or `@hourly` instead.
- A step starting at one weekday continues through 7, which is Sunday. `0 9 * * 5/2` runs on Fridays and Sundays.
- A schedule must fire. Kata refuses a day of month that never occurs in the chosen months, such as `0 0 30 2 *` for February 30, and rejects the `@manual`, `@triggered`, and `@none` descriptors. `0 0 29 2 *` is accepted. If an older release saved a job with such a schedule, it still opens in `kata cron job edit <job-uid>` so you can fix it.

When Kata rejects an expression, the error says why. For `L`, `W`, `#`, or `H` syntax, it names the unsupported feature. Otherwise it shows the parser's message and adds a note on the five-field format, `@reboot`, or `@every` when one applies. Adapter jobs accept `@every`, while native jobs use an interval trigger as described in [Recurring child issues](#recurring-child-issues).

Schedules follow the trigger timezone's daylight-saving transitions:

- When clocks jump forward an hour, a time inside the skipped hour runs one hour later that day. In `America/New_York`, `30 2 * * *` runs at 03:30 EDT, or 07:30 UTC, on 2026-03-08.
- When clocks fall back, a time inside the repeated hour runs on both passes. In `America/New_York`, `30 1 * * *` runs at 05:30 and 06:30 UTC on 2026-11-01. Hourly schedules run once per elapsed hour through the repeat.
- On transition days in zones that shift by 30 minutes, such as `Australia/Lord_Howe`, or zones that skip local midnight, such as `America/Santiago`, a daily schedule can miss that day's occurrence.

The `kata tui` Jobs tab names common schedules in words and, together with
`kata cron job next` and `kata cron job validate`, previews these instants with
the same schedule code: see the `kata tui` notes in the
[CLI reference](cli.md#daemon-and-diagnostics).

Kata releases up to 0.19.0 used a parser that rejects `7` in day of week and wrapping ranges, accepts steps as large as their span, and reads `5/2` as Friday only. Before writing an expression that uses one of these forms, upgrade every hub, spoke, and adapter with its own parser that reads the job. Older peers reject the definition or schedule it differently.

### Actions

| `kind` | Fields and rules |
| --- | --- |
| `execute` | Exactly one of `prompt` (not blank) or `workflow_uid` (a workflow ULID). Requires an `issue` policy. Cannot use an `issue-deadline` trigger. Cannot carry `recipient` or `message`. |
| `notify` | `recipient`: an exact inbox address of at most 128 bytes, such as `worker` or `worker/adapter`, or `current-owner-or-author`. `message`: at most 1024 bytes; required unless `recipient` is `current-owner-or-author` or this is a native recurring issue job. Cannot carry `prompt` or `workflow_uid`, and the job cannot set `checkout_key`. |

A `notify` job with an `issue-scheduled` or `issue-deadline` trigger targets that issue and can omit `issue`. Any other `notify` job requires an `issue` policy of kind `existing` or the native recurring `per-run` policy below.

### Issue policies

| `kind` | Fields and rules |
| --- | --- |
| `existing` | `uid`: the ULID of an existing issue. No other fields. |
| `per-run` | `title` (not blank) and optional `body`. Optional `scheduled_offset_seconds` and `deadline_offset_seconds` are relative date offsets, in seconds, for the issue the adapter creates. No `uid`. |

For `notify`, `per-run` instead requires `parent_uid` and a nonblank `title`. It accepts an optional `body`, with no `uid` or date offsets. This selects native recurring child delivery. Execution jobs do not accept `parent_uid`.

### Recurring child issues

To set up recurring child issues, keep an ordinary parent issue open for the continuing commitment, then create a job with `--parent <ref>`. For example, save this request as `job.json`:

```json
{
  "name": "Monthly service review",
  "definition": {
    "version": 1,
    "kind": "job",
    "enabled": true,
    "trigger": {"kind": "cron", "cron": "0 9 1 * *", "timezone": "UTC"},
    "action": {"kind": "notify", "recipient": "current-owner-or-author"},
    "issue": {
      "kind": "per-run",
      "title": "Review service",
      "body": "Check health and record any follow-up work."
    },
    "overlap": "allow",
    "catchup": "all"
  }
}
```

Create the job with the parent's bare short ID, qualified ref, or full UID:

```sh
kata cron job create --parent example-project#abc4 --file job.json --json
```

The CLI resolves the ref and stores its full UID in `definition.issue.parent_uid`. Because the stored definition stays UID-only, short ID growth and project renaming do not change its parent identity. API clients can still supply `parent_uid` in the request. If the file supplies it alongside `--parent`, both must name the same UID. `--parent` requires `issue.kind: "per-run"`, and execution jobs cannot carry a parent binding.

When no project is otherwise selected, the job uses the parent's project. An explicit `--project` or workspace binding must match that project. Job updates also accept `--parent` together with the current `--expected-event-uid`, while a native job's existing parent binding remains immutable.

Each due occurrence creates one ordinary child with a parent link and an inbox request, and earlier children can remain unfinished. At delivery, the child copies the parent's current owner; an unowned child remains unowned. Routing follows that owner, or the parent author when unowned. To keep routing fixed, set an exact recipient such as `worker/consumer`. If you omit the message, Kata uses its default recurring notification message. Read requests with `kata inbox --for worker/consumer`, then clear the request with `kata notify <child-ref> --to worker/consumer --clear` after handling it. Reading does not acknowledge it.

Kata appends a UTC occurrence timestamp to the child title. The configured title can be at most 991 characters, so the child title stays within 1024 characters. Children carry `cron.occurrence` provenance and no `scheduled_on`, so the ordinary date sweeper does not request the same occurrence again. Clearing a request, closing a child, or restarting the daemon never rewinds delivery. Native delivery creates no run observation; use [delivery status](#delivery-status) to check its progress. A consumer can record its own execution evidence separately.

Native jobs accept only `cron` and `interval` triggers and require `overlap: "allow"`. Calendar expressions use the trigger's IANA timezone, with UTC as the default, and follow that timezone's daylight-saving transitions as described in [Cron expressions](#cron-expressions). An embedded `TZ=` or `CRON_TZ=` must agree with `timezone`. For an elapsed two-hour cadence, use `{"kind":"interval","interval_seconds":7200}`. Intervals must be at least 60 seconds, and native delivery does not support `@every`. Intervals start at the first binding time plus one interval, while calendar schedules start strictly after that binding time without historical backfill.

| `catchup` | After downtime or a pause |
| --- | --- |
| `all` | Create every missed child, at most 1000 per job per sweep. Later sweeps continue from durable progress. |
| `latest` | Create only the newest missed occurrence. Calendar scans examine at most 20,000 occurrences per sweep, retain a fixed scan horizon, and deliver when that scan finishes. Intervals find the newest occurrence directly. |
| `skip` | Require positive `grace_seconds`; discard older occurrences and deliver those within the grace window, with the same bounded sweep limits. |

The existing daemon sweep runs at startup and every 30 seconds by default. Keep the authoritative hub running for unattended delivery. Local projects deliver locally, while federated projects deliver only on their enabled owning hub. Spokes never deliver.

### Dispatch decisions and skipped occurrences

Explain one job's live eligibility and this daemon's last in-memory decision:

```sh
kata cron job show <job-uid> --why
```

`--why` requires daemon API `0.118.0` and adds a top-level `dispatch` object to the normal show response (also available at `GET /api/v1/projects/{project_id}/cron/jobs/{cron_uid}/dispatch` and MCP `kata_cron_job_dispatch`). If a stored definition cannot be decoded, `show` keeps its ordinary decode error, while the HTTP endpoint and MCP tool return the explanation directly.

- `gate` evaluates the current binding, project pause, definition, parent, delivery cutoff, progress, schedule, and recipient in one read-only snapshot without write locks or mutation authority. `due` means a child is eligible; `skipped` means progress would advance only by discarding overdue occurrences. Internal evaluation errors return HTTP 500 and log details locally.
- `last` and `last_non_idle` are required nullable fields holding this daemon's latest batch observation and latest non-idle observation in memory (reset on restart). `observing_since` marks when recording began; when absent, the server does not record observations.
- Adapter jobs report `external_adapter`; spokes and relays report `replica` locally without forwarding (pass `--daemon <hub-name>` to query the hub). Public details use fixed messages; raw errors stay in daemon logs.

| Reason | Meaning |
| --- | --- |
| `due` | Live explanation only: the read-only plan has a due child. |
| `delivered` | A recorded batch committed child issues. |
| `idle` | The gate was open and no occurrence was due. |
| `skipped` | Progress advanced without delivering children. |
| `scanning` | A bounded `latest` calendar scan is unfinished. |
| `external_adapter` | An external adapter owns scheduling. |
| `disabled`, `deleted`, `job_missing` | The definition was disabled, deleted, or absent. |
| `replica`, `binding_disabled` | Delivery belongs to the hub, or its binding was disabled. |
| `project_unavailable` | The project was absent, archived, or reserved for the system. |
| `project_paused` | The project's cron delivery is paused. |
| `definition_changed` | The definition changed after enumeration; the next sweep retries. |
| `parent_missing`, `parent_deleted`, `parent_closed` | The bound parent could not accept delivery. |
| `progress_invalid`, `passover_invalid`, `schedule_invalid`, `recipient_invalid` | Delivery failed closed on invalid stored state, cutoff, or recipient. |
| `error` | A recorded dispatch batch failed; inspect daemon logs for detail. |

Direct spokes with push enabled can create, update, delete, and restore native recurring jobs through their existing enrollment. For each request, the spoke checks hub support, pushes pending local events including a newly created parent, and forwards the write synchronously. The hub validates the job, preserves its progress anchor, and attributes the write to the enrollment's bound actor. The complete preflight and write have a 15-second limit, and no offline write is queued. Relay, disabled, and push-disabled bindings retain the refusal. If forwarding is unavailable, run the same command against the project's owning hub, for example with `--daemon <hub-name>`. Upgrade an older hub to advertise native cron authoring; `cron_v1` alone does not advertise that capability.

You can use the returned `definition_event_uid` right away to authorize the next update or lifecycle action, even before pull. One exception applies: when the hub converted an adapter job to native and the spoke has not pulled that change yet, the spoke still routes delete and restore for that job locally and reports a conflict. Wait for the next pull, or run the action against the hub. Local `show` and `list` catch up through normal replication. Forwarded jobs report the local project ID and zero job `id` and `revision` until a local projection exists, and response events are omitted. If a write response is lost, the outcome can be unknown. Inspect the job on the hub or retry creation with the same `--uid`; an already-created UID returns a conflict containing the hub's current job. HTTP callers should prefer stable-UID PUT creation because POST allocates a UID that can be lost with the response.

An old peer that lacks `cron_v1` cannot receive a project containing cron state, including native recurring metadata on ordinary issue events, and capability refusal happens before a baseline or cursor change. Projects with native recurring delivery history cannot be adopted into a different hub through spoke snapshots; the refusal preserves their existing local authority and history.

Create, update, delete, and restore retain ordinary authorization and expected revision checks. Once bound, a job's parent cannot change and the job cannot become an adapter job. Edits preserve committed progress and the original interval anchor, while an unfinished latest scan restarts against the new definition.

To pause delivery, pause the job (`kata cron job pause`), pause the whole project (`kata cron pause`), or close its parent. An archived project or a deleted parent also pauses delivery. Resuming, reopening, or restoring resumes the configured catch-up policy. A pause alone does not skip occurrences: with `catchup: "all"`, resuming creates every child missed while paused, including the time since creation for a job created disabled. To skip them, resume with `--discard-missed` (see [Pause, discard, and runtime requests](#pause-discard-and-runtime-requests)), or use `latest` or `skip` when a pause must never backfill. The TUI's [reopen prompt](cli.md) counts every missed occurrence, not only the 1000 that one sweep delivers. Deleting the job stops delivery until restoration.

Keep the parent in the job's project. Kata rejects moving the parent alone while its native job exists, including when the job is disabled or deleted. Restoring the job can resume its binding. To move the job and parent together, merge projects.

Child creation, its initial notification, and the parent's `cron.progress.<job-uid>` checkpoint commit together. Each delivery therefore changes the parent's revision and update time; re-read the parent before a conditional edit. Backup, restore, federation, and project merge preserve this metadata. Delivery fails closed if progress is missing or malformed, and ordinary issue writes and spoke ingest cannot change or delete progress or occurrence provenance. Recurrence templates also reject these system keys, including when older templates are materialized. Inspect that state before recovery; there is no implicit reset that could recreate already delivered children. Native jobs reject execution timeouts, secrets, adapter options, checkout keys, and issue date offsets.

### Delivery status

On daemon API `0.119.0` or newer, `kata cron job show`, `kata cron job list`,
and the `kata_cron_job` and `kata_cron_jobs` MCP tools include a `delivery`
object for native recurring jobs. Native delivery records no run observation;
this view shows how far delivery has reached and whether it has caught up.

API clients opt in with `?include=delivery` on job show or list, while adapter
jobs omit the object and keep using their run evidence. Against an older daemon,
the CLI falls back to a plain job read without `delivery`. Reads change no
progress, revisions, or events, and Kata reads job definitions, progress,
discard cutoffs, and children from one consistent database read.

| State | Meaning |
| --- | --- |
| `active` | The next undelivered occurrence is less than two minutes overdue, or is still in the future. |
| `behind` | The next undelivered occurrence is at least two minutes overdue. Delivery has not caught up. |
| `paused` | Delivery is paused for the first applicable reason below. |
| `error` | Progress, schedule evaluation, or the resolved notification recipient is invalid; `error` gives the evaluation failure. |

Paused reasons appear in precedence order: `not_owning_hub` (a disabled hub
binding), `project_paused`, `job_deleted`, `disabled`, `parent_missing`,
`parent_deleted`, and `parent_not_open`. A malformed discard cutoff is an
`error`, because it blocks delivery until another discard repairs it. An
evaluation error is included even while paused, so a problem that would prevent
resuming remains visible.

The `delivery` object includes these timing and queue fields:

- `evaluated_at`: the serving daemon's UTC clock.
- `anchor` and `through`: the original binding time and the durable checkpoint
  (idle sweeps do not rewrite `through`).
- `next_due_at`: the first occurrence strictly after `through`, or after a
  later discard cutoff, using the same schedule stepping as delivery. A past
  time means work remains undelivered.
- `pending`: the next bounded planner batch under the job's catch-up policy
  (`latest` retains only the newest occurrence, and `skip` retains only those
  within its grace window). `pending.count` is the batch size (at most 50
  children), `pending.more` says another step is needed, and `pending.oldest`
  is the batch's first retained occurrence.

`behind` means **not caught up**, not that the hub is dead. A busy `latest`
calendar scan can show `pending.count: 0`, `pending.more: true`, and a durable
`scan` with `until` and `cursor`; compare two reads to see whether `scan.cursor`
or `through` is advancing. `scan` is the stored checkpoint, while `pending` comes
from a dry run of the current definition. A definition change can cause the next
sweep to reset the stored scan instead of resuming its cursor.

On a paused job, pending work is hypothetical: what resuming would create if the
resume succeeds. Re-enabling is a write and can first require fixing a
definition rejected by current write rules.

`last_child` gives the UID and occurrence time of the latest live child still
linked to this parent with this job's provenance, considering only readable,
non-archived child projects. It orders by occurrence time, then UID for ties,
so moved children, restore, and replication do not change the ordering.

`authority` is `local`, `hub`, `hub_disabled`, or `spoke`, and `delivers_here`
is true only for local projects and enabled hubs. On a spoke, status is
evaluated locally from replicated delivery evidence. It trails the hub by
replication lag; the spoke's version or clock can differ, and it cannot see the
hub's pause state. An active spoke view does not confirm that the hub is running
or enabled.

### Workflow definitions

A workflow definition has `version` `1` and a non-empty `steps` array. It may
also carry `about`, `input`, and `options` (with the same key rules as job
options). Workflow-level `options.inputs` declares inputs; see [declared inputs](#declared-inputs). Each step has these fields:

| Field | Rule |
| --- | --- |
| `key` | Required portable name, unique within the workflow. |
| `kind` | `command` (requires nonblank `command`, no `prompt` or `argv`), `argv` (requires `argv`, no `command` or `prompt`), or `prompt` (requires nonblank `prompt`, no `command` or `argv`). |
| `argv` | Required for `kind: "argv"`: a non-empty array of strings where `argv[0]` is a non-empty executable name or path and no element contains a NUL byte (`\u0000`). Later elements may be empty strings, whitespace, quotes, Unicode, shell metacharacters, or newlines. |
| `after` | Optional keys of earlier steps this step depends on. |
| `retries` | Optional; 0–100. |
| `options` | Optional JSON object for the adapter. |

```json
{
  "name": "nightly-tests",
  "definition": {
    "version": 1,
    "steps": [
      {"key": "check", "kind": "command", "command": "git diff --check"},
      {"key": "test", "kind": "argv", "argv": ["go", "test", "./..."], "after": ["check"]}
    ]
  }
}
```

Choose the step kind that matches what the adapter should execute:

- `command` stores a shell command string for shell execution.
- `argv` stores a literal program and argument vector (`argv[0]` and `argv[1:]`). Kata stores each element verbatim without joining, trimming, quoting, or shell expansion. Use an explicit shell vector such as `["sh", "-c", "printf '%s' \"$1\"", "--", "value"]` when a shell is intended.
- `prompt` stores text for an agent prompt step.

Literal `argv` steps require daemon API `0.107.0` or later and event feature `cron_workflow_argv_v1`, advertised in `kata cron capabilities --json` (`event_features`) and `X-Kata-Event-Features`. Upgrade hubs, spokes, relays, and adapters before authoring `argv` workflows:

- A direct push-enabled spoke checks that its hub advertises `cron_workflow_argv_v1` before saving an `argv` workflow write; disabled, push-disabled, and relayed spokes refuse `argv` workflow writes so local commits cannot stall sync.
- Hubs and relays refuse to deliver `argv` workflow history or reset checkpoints to peers that do not advertise `cron_workflow_argv_v1`, returning `409 unsupported_event_features` without advancing cursors.
- Adoption and direct push-enabled rejoin verify hub `cron_workflow_argv_v1` support before modifying local state when the project carries `argv` workflows.
- Upgrade spokes before authoring `argv` workflows on a hub; an older spoke cannot pull `argv` history, and an offline edit from an older spoke to the same workflow UID still follows last-writer-wins.

Adapters executing a workflow with `argv` steps must preflight every step before launching work. If any step kind is unsupported, the adapter launches zero steps and records a `failed` run with reason `unsupported_step`. For supported `argv` steps, the adapter invokes `argv[0]` directly with `argv[1:]` preserved exactly (no shell fallback, string joining, or interpolation) and exports declared inputs through `KATA_INPUT_<NAME>` environment variables.

### Adapter command jobs

To run commands from a job, reference a workflow. Keep `action.kind` as `execute`, use `workflow_uid` instead of `prompt`, and put each command in a workflow step. The referenced workflow must already exist in the same project.

Save the workflow above as `workflow.json` and create it with a retained UID:

```sh
kata cron workflow create --uid 01J00000000000000000000010 --file workflow.json --json
```

The UID here is an example. Choose your own ULID and use it in both the create command and the following job body. Save this request as `command.json`:

```json
{
  "name": "nightly-tests",
  "definition": {
    "version": 1,
    "kind": "job",
    "enabled": true,
    "trigger": {"kind": "cron", "cron": "0 2 * * *", "timezone": "UTC"},
    "action": {"kind": "execute", "workflow_uid": "01J00000000000000000000010"},
    "issue": {"kind": "per-run", "title": "Nightly tests"},
    "overlap": "forbid",
    "catchup": "latest",
    "checkout_key": "example-project"
  }
}
```

```sh
kata cron job create --uid <job-uid> --file command.json --json
```

The external adapter schedules the job and runs its workflow in the configured checkout, while Kata stores the definitions and run evidence.

## MCP recurring inbox example

This example uses a synthetic `example-agent/worker` inbox and a receiver at `https://receiver.example/inbox`. It assumes the MCP server already runs with [MCP Events](../operations/mcp-events.md) enabled on the daemon, and that the receiver implements signed challenge verification and receipt deduplication. The calls below are MCP calls on the same endpoint, and the receiver uses its configured signing secret.

Load `kata_load_issue_mutation`, `kata_load_issue_discovery`, `kata_load_coordination`, and `kata_load_cron`. Create an ordinary parent with `kata_create` and keep `issue.uid` and `project.uid` from the result:

```json
{"title":"Service review","idempotency_key":"service-review-parent-1"}
```

Call `kata_cron_new_uid` with `{}` and keep the returned `uid` before the first create attempt. This helper creates and reserves nothing. Pass that UID and the parent UID to `kata_cron_job_create`:

```json
{
  "uid":"<retained-job-uid>",
  "name":"Hourly service review",
  "parent_ref":"<parent-issue-uid>",
  "definition":{
    "version":1,
    "kind":"job",
    "enabled":true,
    "trigger":{"kind":"interval","interval_seconds":3600},
    "action":{"kind":"notify","recipient":"example-agent/worker"},
    "issue":{"kind":"per-run","title":"Review service health"},
    "overlap":"allow",
    "catchup":"latest"
  }
}
```

When the MCP server has multiple projects in scope, pass `project` explicitly. `parent_ref` must resolve in that project and agree with any `definition.issue.parent_uid`, and the native parent binding remains immutable. If the create response is lost, call `kata_cron_job` with the retained UID to recover the current definition and `definition_event_uid`. Updates, delete, and restore require that current event UID.

Discover `kata.inbox.changed` with `events/list`, then call `events/subscribe` with the exact recipient, the returned project UID, and the receiver's signing secret:

```json
{
  "name":"kata.inbox.changed",
  "arguments":{
    "for":"example-agent/worker",
    "project_uids":["<project-uid>"]
  },
  "delivery":{
    "mode":"webhook",
    "url":"https://receiver.example/inbox",
    "secret":"<receiver-whsec-secret>"
  },
  "ttlMs":86400000
}
```

The receiver answers the signed verification challenge before activation. Keep the subscription `id` and `refreshBefore`. Events pings only for changes after the subscription starts, so read the inbox once after subscribing to pick up requests that are already pending. Refresh before expiry using the same identity. For receipt verification, retry, and receiver storage requirements, see the [Events operator guide](../operations/mcp-events.md).

When an occurrence is due, the owning daemon creates the child and its inbox request. The signed webhook is a ping that names only the recipient; receipt does not clear the request or authorize executing its text. Call `kata_inbox`:

```json
{"for":"example-agent/worker","limit":20}
```

Follow every `next_cursor`, including pages with no valid requests, keeping the recipient and project unchanged. Read each returned `qualified_ref` with `kata_show`. The base actor inbox and sibling teammate inboxes do not aggregate this exact recipient's requests.

After handling the request, record a result with `kata_comment` and keep its idempotency key for retries:

```json
{
  "ref":"<child-qualified-ref>",
  "body":"Reviewed service health and recorded follow-up.",
  "teammate":"worker",
  "idempotency_key":"service-review-result-1"
}
```

You can also call `kata_cron_run_observe` to record independent evidence. First obtain and keep another UID with `kata_cron_new_uid`:

```json
{
  "uid":"<retained-run-uid>",
  "expected_revision":0,
  "job_uid":"<retained-job-uid>",
  "definition_event_uid":"<job-definition-event-uid>",
  "issue_uid":"<child-issue-uid>",
  "teammate":"worker",
  "status":"succeeded",
  "summary":{"version":1,"message":"Reviewed service health and recorded follow-up."}
}
```

Run observation does not launch work or change issue ownership or status. Re-read the issue to obtain its current revision, then explicitly clear only the handled recipient through `kata_set_metadata`:

```json
{
  "ref":"<child-qualified-ref>",
  "revision":7,
  "patch":{"notify.ZXhhbXBsZS1hZ2VudC93b3JrZXI":null}
}
```

Replace `7` with the revision you read. The `notify.*` key above encodes `example-agent/worker` exactly. A concurrent issue change rejects the conditional write; read the request again before deciding whether it was handled. Read the inbox back after a successful clear. Keep the subscription while consuming future occurrences, or call `events/unsubscribe` with its original name, arguments, and webhook delivery URL when that receiver stops consuming them.

Cron workflows store reusable adapter steps. Execution jobs and workflows need an external adapter, while enabled native notification jobs deliver through the owning daemon. `kata_load_recurrence` is a separate RRULE issue-template interface.

## Pause, discard, and runtime requests

These controls need daemon API 0.91.0 or newer. `GET .../cron/capabilities` and `GET .../cron/jobs` list the controls this daemon can perform for the project in `controls`:

| Control | Meaning |
| --- | --- |
| `job_pause` | Pause and resume one job. A spoke forwards the change for a native job to its hub. |
| `project_pause` | Pause and resume cron delivery for the whole project. |
| `resume_discard_missed` | Resume with `--discard-missed`. |
| `run_request` | Ask an optional runtime to run an adapter execute job now. |
| `cancel_request` | Ask an optional runtime to cancel a running run. |

Only the project's root (a local project or a hub) offers the last four, because they write root-owned policy. A spoke offers only `job_pause`. Run those commands against the owning hub, for example with `--daemon <hub-name>`.

### Pause and resume

`kata cron job pause <job-uid>` and `kata cron job resume <job-uid>` change only the job's `enabled` flag. Without `--expected-event-uid`, the write is guarded by the revision the command reads; with it, a stale revision conflicts. Pausing a job that is already paused, or resuming one already running, changes nothing and returns the job as read.

`kata cron pause [--reason <text>]` stops native delivery for every job in the project and tells adapters to launch no new work; running work may finish. `kata cron resume` clears it. Repeating a pause keeps the first reason and time. The TUI shows a banner while the project is paused.

### Discard missed runs

`--discard-missed` on `kata cron job resume` or `kata cron resume` records a discard cutoff at the time of the write. Delivery then skips every occurrence at or before the cutoff, including older backlog, and keeps the job's schedule anchor. Discard is root-only and requires a retained revision: the job's `definition_event_uid` or the project revision, which the CLI and MCP read for you when you omit it. Cutoffs only move forward, and a malformed cutoff blocks the job until another discard repairs it.

Project merge carries each moved job's cutoff to the target, but not a project pause: moved jobs follow the target's own pause. If the source is paused, the target is not, and the source has an enabled job, the merge fails with `project_merge_cron_paused` and changes nothing, so no job starts unexpectedly. Pause the target or resume the source, then merge again. If a source cutoff is unreadable, the merge fails with `project_merge_cron_passover`; repair it with a discard first. Adopting a project into another hub drops cutoffs that no live job uses. It refuses while a live job still has one; delete that job, or enable federation on this project as the hub instead.

### Runtime requests

`kata cron job request-run <job-uid>` asks an optional runtime to run an enabled adapter execute job now. `kata cron run request-cancel <run-uid>` asks it to cancel a `running` run. A request launches or cancels nothing by itself. Run requests need an unpaused project; cancel requests are allowed while paused.

Each request has a ULID and a TTL of 60 to 86400 seconds (default 600). The CLI and MCP generate the ULID just before sending when you omit `--request-uid` (`request_uid` in MCP). The hub accepts a ULID only within 30 seconds of its timestamp. If the outcome is unknown, such as no response or a server error, the error names the request UID; retry with the same UID and TTL, and the hub returns the original request with `replayed: true`. `kata cron request list [--state pending|answered|expired]` reads retained requests; the hub collects expired ones.

## Permissions

The daemon owner can choose separate teams for changing execution definitions
and reporting run evidence. Existing projects allow both operations until the
owner sets a policy. Grants apply to callers with a user identity (such as
identity tokens, trusted-proxy users and enrolled federation peers), and
team-restricted grants also deny tokenless private-network writers, which need
identity credentials to qualify through team membership. Owner-local socket and
local Web UI callers, a static-token daemon and the bootstrap token are not
limited.

| Grant | Required for |
| --- | --- |
| `define` | Creating, editing, deleting or restoring an `execute` job, including a disabled job; every workflow mutation. |
| `observe` | Every run observation, including starting, continuing, replaying and reaping a run. |

Ordinary project writers can still make a job change that only sets `enabled`
from `true` to `false`. Changing a job's name, lifecycle, or any other field
requires `define`, as does resuming an `execute` job with or without
`discard_missed`. Notification jobs, project pause/resume, and immediate run or
cancel requests (`request-run`, `request-cancel`) use ordinary project write
authority because they neither edit definitions nor report run evidence.

Each grant uses `any` (permitting ordinary project writers) or `teams`
(permitting members of any listed team); `teams` with no teams denies that
operation. Grants do not bypass project visibility, token validity, enrollment
scope, host policy, or existing route restrictions. Kata checks the
credential's actor; request attribution and historical event authors do not
grant access. Owner-local authority bypasses the use grants, and identity-mode
bootstrap can administer policy but cannot perform attributed cron writes.

```sh
kata cron access show example-project --agent
kata cron access set example-project --define teams --define-team authors --agent
kata cron access set example-project --observe teams --observe-team runtimes --agent
kata cron access set example-project --define any --agent
```

These CLI commands require daemon API `0.128.0` or newer and refuse older
daemons before sending a request:

- Team flags accept names or UIDs and can be repeated; passing a team flag
  without a mode selects `teams`.
- Omitting a grant from `set` keeps its current value. Pass `--define teams` or
  `--observe teams` without team flags to clear that grant's team list.
- `--json` returns the policy and the write's audit event; `--agent` returns an
  `OK cron-access` line.

Owner-only `GET` and `PUT /api/v1/projects/{project_id}/cron/access` read or
replace both grants. A `PUT` requires `define`, `observe`, and the current
`revision`, including revision zero for a missing policy. Each grant has
`mode: "any"|"teams"` and `team_uids`, a list of at most 64 distinct canonical
team UIDs. Concurrent edits return `409 revision_conflict`; reload the policy
before retrying. Successful writes publish the exact daemon-local
`project.cron_access_changed` audit event.

Deleting a team removes it from every grant that lists it, so a grant can lose
its last team and deny that operation. The same transaction records the change
through the existing `team.deleted` audit event rather than a separate
`project.cron_access_changed` event. Run `kata cron access show` to read each
policy's new revision.

Ordinary cron API refusals return `403 cron_permission_denied` and name the
missing grant in the hint. Fresh downstream federation events use the receiving
hub's policy and the authenticated hop enrollment's actor. A refusal returns a
validation-class `400 cron_permission_denied` so legacy spokes quarantine it;
grant the intended team access, then use the normal
[federation quarantine recovery](../operations/federation.md#quarantine).
Trusted upstream history, approved adoption baselines, and retained transport
duplicates keep their replication semantics.

## Capabilities

Run `kata cron capabilities --json` to read the project's UID and advertised `event_features` without changing state. The corresponding GET endpoint is `/api/v1/projects/{project_id}/cron/capabilities`. The `event_features` list advertises `cron_v1`, covering portable definitions, run observations, and native recurring child delivery, `cron_run_summary_v2`, covering structured run summaries, `cron_run_skipped_v1`, covering runs recorded with status `skipped`, `cron_run_sessions_v1`, covering session-bearing run summaries, and `cron_workflow_argv_v1`, covering literal `argv` workflow steps. The CLI command also adds `cli_features` (currently `["cron_run_summary_v2","cron_run_sessions_v1"]`) so an adapter can check both its local CLI and its daemon before sending structured summaries or sessions. This route reports what the local daemon supports, not its hub. Adapters check for `cron_run_skipped_v1` in it before sending a `skipped` run (API 0.92.0 and later), `cron_run_sessions_v1` before sending session evidence (API 0.97.0 and later), `cron_run_summary_v2` before sending structured summaries (API 0.102.0 and later), and `cron_workflow_argv_v1` before authoring or executing `argv` workflows (API 0.107.0 and later). On a federated spoke, upgrade the hub first: a skipped run recorded on a spoke whose hub lacks `cron_run_skipped_v1` holds that project's pushes until the hub upgrades, and a spoke refuses fresh session-bearing writes, structured v2 summaries, or `argv` workflow writes when its hub lacks the matching feature. Missing, unknown, or failed advertisements remain distinct outcomes. This is an ordinary project read and creates no permissions. Its `access` object reports effective `define` and `observe` booleans within the caller's current write authority; anonymous read-only, identity-bootstrap, and pull-only spoke callers receive `false` for both. For hosted service callers the values show the cron grants only: the daemon evaluates the caller's team membership against the stored cron access policy, without invoking host mutation authorization. The host controller authorizes each write independently of these values and can still deny a write when a grant shows `true`. The `access` values reflect only the local daemon's policy and authority: a push-enabled spoke's local grants are separate from the hub's policy, which the hub enforces at ingest, where a refusal is quarantined with `cron_permission_denied`. Ordinary authentication, project isolation, and issue-scoped route restrictions apply.

The response also includes daemon-local `execution` policy:

```json
{"replica": true, "mode": "owned", "member_actor": "company-member", "source": "project"}
```

`execution.source` identifies which local setting selected the mode:

| Value | Meaning |
| --- | --- |
| `project` | A matching `[[cron.project]]` override. |
| `replica_default` | A spoke or relay using `cron.replica_execute`, including an explicit `all`, or `none` when unset. |
| `local` | A local or hub-role project, which always uses `all`. |

Local and hub-role projects return `{"replica":false,"mode":"all","source":"local"}`.
`member_actor` is the binding's upstream account, including on relays; the
relay's local setup account can differ. Disabled spoke bindings remain replicas.
This field is local policy, not a replicated event feature, and does not change
`X-Kata-Event-Features`. Older daemons omit it; adapters keep their previous
local activation behavior against those daemons.

### Held legacy workflows

Older databases can contain workflows with a legacy kind-only `argv` step (missing its `argv` array) or a null
definition, steps array, step, or step kind. Valid `argv` workflows are supported; these incomplete or null-shaped records remain held. Owner backup and restore preserve
historically decodable documents and their event evidence; JSON formatting may
change. Held workflows remain unavailable to adapters and cannot be shown or
used in new jobs or fresh running observations. Terminal run evidence can still
reference an exact held revision. Ordinary workflow lists omit held workflows and
show supported siblings; the list response names the omitted UIDs in
`held_workflow_uids`, which is absent when none are held. That list also names
a workflow whose latest retained revision storage cannot represent, such as a
`null` definition kept by an owner restore without a workflow row, until a
newer supported revision or a tombstone replaces it; creating a supported
workflow with that UID replaces it. Federation snapshots, resets, adoption, and project merge
refuse to discard or republish a held workflow row or retained unsupported workflow
event. `kata cron workflow show` reports a validation failure for a held definition.
Pushing a legacy kind-only `argv` event to a hub that supports `cron_workflow_argv_v1`
fails validation and quarantines the event rather than waiting for an upgrade.

Retained events whose definitions cannot be represented in storage, or whose
future fields cannot be decoded, can block cron rematerialization for their
project even when a later supported event exists. Preserve the backup for
recovery with a compatible version.

To recover, take an [owner backup](../operations/backup-restore.md#full-backup)
and find the `cron_workflow` record and its UID and definition in the JSONL. If
the definition cannot be represented in a workflow row, find its UID and raw
definition in the retained `event` record instead. Create a supported workflow
with a new UID, then update affected jobs to use it. For a full replacement of a
held row, use its `cron_workflow.definition_event_uid` from the owner backup as
`expected_event_uid` or `--expected-event-uid`. In a retained snapshot,
`definition_event_uid` identifies the original revision, not the snapshot
envelope's event UID. Retained unsupported events continue to block federation
snapshots, resets, adoption, and project merge after replacement. Preserve the backup and
evidence for recovery. If a replica cannot accept a reset because retained held events
remain on that replica, preserve the owner backup, leave the federation binding
(`kata federation leave` or `kata federation bridge disconnect`), and rejoin into a
fresh replica once any needed workflows have been recreated.

### Upgrade limits

In Kata 0.25.0 and later, replica daemons default execution to `none`. After
upgrading a spoke or relay, configure `[[cron.project]] execute = "all"` or
`"owned"` and restart the daemon before resuming local adapter execution. A newly
reported run can be refused even when its evidence was buffered before the
upgrade. Updates to existing runs and replicated ingest remain available.

These limits apply to projects with cron data and the adapters that consume it. For ordinary issue synchronization, use the normal [hub-first upgrade procedure](../operations/federation.md#compatibility-and-rolling-upgrades); spokes can upgrade later.

Kata 0.19.0 advertised both `cron_v1` and `cron_notify_children_v1`, while Kata 0.20.0 advertises only `cron_v1` for all cron support, with no alias for the removed name. Fully compatible mixed-version cron operation is not supported across this change:

- A 0.20.0 spoke cannot read a 0.19.0 hub project that requires the removed capability for native recurring-child state. Upgrade the hub first.
- Adapters that require `cron_notify_children_v1` must switch to `cron_v1` when their daemon upgrades.
- Before using the new expression forms, such as Sunday `7` or wrap-around ranges, upgrade every peer and adapter that reads a project's definitions.
- Check existing expressions before upgrading. Kata now rejects steps as large as their field's span. Use `@daily` instead of an hourly `*/24` step, or `@hourly` instead of a minute `*/60` step.

Stored definitions and events stay unchanged, and deleting a cron job does not remove its retained history or the project's cron capability requirement. For the expression rules, see [Cron triggers](#triggers).

## Run statistics

Run `kata cron run stats --since 30d --bucket day --timezone America/New_York --json` to summarize retained runs. Filter by `--job-uid` or `--workflow-uid`, but not both.

- **Window bounds.** `--since` accepts an RFC 3339 instant or a duration such as `30d` or `24h` (a day suffix accepts one signed decimal quantity, not mixed units such as `1h1d`), and `--until` accepts an RFC 3339 instant. Relative `--since` durations count back from `--until`, or from now when omitted.
- **Window limits.** The default window is the 30 days ending at `until` or now. The maximum span is 366 days, with an inclusive start and exclusive end, and window endpoints must be representable as UTC RFC 3339 timestamps.
- **Timezones.** Timezones must be named IANA zones; `Local` is not accepted.

The response counts every status and calculates these metrics:

- **Success rate.** `succeeded` divided by `succeeded` plus `failed`, rounded to four decimal places, or null when neither exists.
- **Durations.** Cover succeeded and failed runs with start and end times; min, median, p95, and max use seconds and nearest-rank percentiles.
- **Failure streak.** Covers the reported window in finish order (with ties ordered by later start, then UID), skips `running`, `cancelled`, `unknown`, and `skipped` runs, and stops at a success.
- **Last timestamps.** Each run contributes its end instant (or its start when it has no end, or its creation when it has neither); last success is the latest of those instants among succeeded runs, and last failure is the latest among failed runs.
- **Excluded statuses.** `running`, `cancelled`, `unknown`, and `skipped` runs do not enter the success rate or failure streak, so those figures alone do not show unfinished, unknown, or skipped runs. A skipped run has no start, so it also does not enter the duration statistics, and it is windowed and bucketed by creation.
- **Day buckets.** Group start instants (or creation when no start was recorded) in the requested IANA time zone (default UTC) and appear newest first, omitting empty days and zero status counts.

The response contains `project_uid`, optional `job_uid` or `workflow_uid`, `window.since` and `window.until`, `scanned`, `truncated`, `by_status`, `success_rate`, `duration_seconds`, `last_succeeded_at`, `last_failed_at`, and `consecutive_failures`. `duration_seconds` contains `count`, `min`, `median`, `p95`, and `max`, or is null when no run qualifies; last timestamps are null when no matching run exists. With `bucket=day`, `buckets` contains objects with `date`, `by_status`, and nullable `median_duration_seconds` (an empty array when no runs match); without day buckets, `buckets` is omitted.

For example:

```json
{
  "project_uid": "01J00000000000000000000001",
  "window": {"since": "2026-11-10T00:00:00Z", "until": "2026-11-11T00:00:00Z"},
  "scanned": 1, "truncated": false,
  "by_status": {"running": 0, "succeeded": 1, "failed": 0, "cancelled": 0, "unknown": 0, "skipped": 0},
  "success_rate": 1, "duration_seconds": null,
  "last_succeeded_at": "2026-11-10T12:00:00Z", "last_failed_at": null,
  "consecutive_failures": 0,
  "buckets": [{"date": "2026-11-10", "by_status": {"succeeded": 1}, "median_duration_seconds": null}]
}
```

Windows filter by start instant, or creation when no start was recorded. Because no index covers start time, the read scans the project's retained runs and returns at most 10,000 matching runs, newest first. `truncated` means older runs were omitted and `window.since` is the oldest scanned instant; equal timestamps at that boundary can include omitted runs. Results cover only retained runs held by this daemon; pruning or a replica that has not pulled all events reduces the data available. The read returns no message, actor, label, or issue reference.

`workflow_uid` matches the `workflow_uid` recorded on each observation. It scans the project index, so sparse matches can examine more than 10,000 index entries. Unknown well-formed job or workflow UIDs return empty statistics, as with the run list.

This read requires daemon API 0.89.0. The HTTP operation (`getCronRunStats`) and MCP tool (`kata_cron_run_stats` under `kata_load_cron`) share the same filters, window, bucket, and timezone options. MCP accepts the same relative `since` shorthand as the CLI, while HTTP accepts RFC 3339 timestamps only.

In `kata tui`, a job's detail on the **Jobs** tab shows this read for the default window on one line, for example `30d: 42 runs · 92% ok · median 3m12s · p95 8m40s · failing ×3`. The success rate rounds down to a whole percent, median and p95 are omitted when no run has a duration, and `failing ×N` appears only during a failure streak. When the read is truncated, the label changes to `Since:` followed by the oldest scanned run time in UTC, and `N+ runs` gives the count. The line loads each time the detail opens and refreshes with `r` and with the run list; a slow read does not hold the lists. A failed read, or a daemon older than API 0.89.0, shows a notice on that line and leaves the rest of the detail unchanged.

## Independent run evidence

To notify an inbox recipient when an observation reports a failure, see [Alert on cron run failures](../guide/cron-failure-alerts.md).

An adapter creates one independent run UID and keeps it across retries:

```sh
kata cron run observe <run-uid> --json-input observation.json --json
kata cron run list --json
kata cron run show <run-uid> --json
```

Run lists default to 100 records. For the defaults on each surface, see [Run list page size](#run-list-page-size).

The HTTP operation is `PUT /api/v1/projects/{project_id}/cron/runs/{run_uid}`, with operation ID `observeCronRun`. If you omit JSON `teammate`, Kata inherits `--teammate` or `KATA_TEAMMATE`, and an explicit empty flag suppresses that inheritance. An explicit JSON string or `null` freezes attribution across retries and ignores the environment. An explicit flag must match the frozen value, where `null` matches an empty flag. An empty JSON string remains invalid and is never replaced by the environment. For example:

```json
{
  "job_uid": "01ARZ3NDEKTSV4RRFFQ69G5FAA",
  "definition_event_uid": "01ARZ3NDEKTSV4RRFFQ69G5FAB",
  "occurrence_key": "daily:2026-10-06",
  "actor": "worker",
  "teammate": "adapter",
  "executor_label": "local-worker",
  "status": "running",
  "summary": {"version": 1, "message": "Review started"},
  "expected_revision": 0
}
```

You must supply at least one paired job and event reference or workflow and event reference, and you can supply both pairs. References identify historical definitions, including earlier versions and tombstones, within the project. An optional issue UID identifies an ordinary existing issue in that project. Distinct run UIDs can share the same occurrence key and issue, and logging a run reserves no occurrence.

UID, project, definition references, occurrence key, issue UID, attributed actor, teammate, executor label, and server-created time are immutable, while status, summary, start time, and end time are mutable evidence. Supported statuses are `running`, `succeeded`, `failed`, `cancelled`, `skipped`, and `unknown`; storage imposes no transition protocol, except that `skipped` is final. `skipped` marks an occurrence that was due and deliberately not run. A skipped run is created fresh, with a new run UID and `expected_revision` `0`; an existing run never changes to `skipped`, and a skipped run never changes to another status. An identical retry replays. Like any run, a skipped run's summary and `ended_at` can still be revised at the current revision; a stale write or a status change conflicts. Give it no `issue_uid`, no `started_at`, and `ended_at` set to the time of the decision; put the reason in the first summary line as `reason: <code>` like other reasons. A skipped run is neither a failure nor a cancellation, so failure alerts do not treat it as one. Recording one reserves nothing: Kata keeps no occurrence reservation, and an adapter that skips an occurrence must itself avoid running it later. Native recurring catch-up is unchanged. Filter run lists with `status` (API 0.92.0 and later), which you can repeat to match any of several statuses, as in `?status=succeeded&status=failed`; this lets a client list everything except `skipped`. An empty filter returns all statuses. `kata cron run list --status` accepts repeated flags or a comma list, and the MCP tool's `status` accepts an array. Adapters must follow the [launch admission contract](#adapter-responsibilities). Summary version 1 permits a message, nonnegative integer input and output token counts, and the optional structured fields below, and is bounded to 64 KiB. The whole observation and its event are bounded to 96 KiB, and Kata rejects unknown fields. Times are RFC3339 instants, and an end cannot precede a start. An occurrence key is at most 1024 characters, and actor and optional executor label are at most 256 bytes. Teammates use Kata's existing 1 to 64 character ASCII names.

A new observation uses expected revision 0, while a changed observation requires its current revision. An identical retry of the same UID and canonical evidence returns `replayed: true`, emits no event, and changes no revision even when its expected revision is stale. A different immutable identity always conflicts. Authenticated actor attribution overrides an untrusted request actor, and Kata rechecks revocation in the write transaction. Logging does not change an issue's owner, dates, lease, status, or readiness.

Responses contain `run`, the exact committed `events`, and `replayed`. Run listing reads one project, or every readable project with `--all`, accepts `--job-uid` and the [run filters](#read-cron-across-projects), and orders results by creation time and UID descending. Each run row also carries `job_name`, `workflow_name`, and `issue_short_id`, resolved when the row is read from the current job, workflow, and issue rows. A deleted job, workflow, or issue still names its runs, and a name is omitted when the run has no such reference. Kata does not store, export, or federate these names. Pass `next_before_uid` with `--before-uid` for another page. Ordinary federation publishes observations from spokes, folds evidence by original event provenance per run UID, and preserves independent runs in baselines and backup. Run identity conflicts fail rather than replacing a run.

### Latest run per job

Job show, project job list, and fleet job list carry each job's latest run,
picked by creation time, then UID, from the project's whole run history.
Mutation responses omit it. A run that started earlier but finished later does
not replace a newer one. Show returns it as `last_run`, or `null` when the job
never ran. Project and fleet job lists return `last_runs`, keyed by job UID,
with no entry for a job that never ran. A running latest run carries the same
advisory `staleness` as in run listings.

Both `GET /api/v1/projects/{project_id}/cron/jobs` and `GET /api/v1/cron/jobs`
accept a repeatable `status` filter matched against each job's latest run:
`running`, `succeeded`, `failed`, `cancelled`, `unknown`, `skipped`, or
`never_ran` for jobs without runs, as in `?status=failed&status=never_ran`.
Invalid or empty values return `400 validation`. `last_run`, `last_runs`, and
job `status` filtering require daemon API `0.117.0` or newer; older daemons
omit the fields and ignore the filter.

In `kata tui`, the **Jobs** tab shows the latest run in **Last run** even when
it falls outside the newest 100 runs loaded on **Runs**. Press `s` to cycle
through `failed`, `running`, `succeeded`, `cancelled`, `unknown`, `skipped`,
`never_ran`, then back to all jobs. Use `/` to narrow the list by text too.

When the latest run was skipped, the row shows `skipped`. If **Runs** has an
earlier run that was not skipped, the row adds its most recent outcome, for
example `skipped·failed`. A stale running outcome appears as `skipped·run·stale`. That job matches the `skipped` status filter only.
On daemons before API `0.117.0`, **Last loaded run** shows the newest loaded
run that was not skipped, or `—` if none is loaded. The `s` filter is unavailable.

### Filter runs by reason

`kata cron run list --reason agent_quota --limit 20 --json` selects one reason
code. The REST query is `reason=agent_quota`; MCP `kata_cron_runs` accepts the
same `reason` input. Codes must match `[a-z0-9_.-]{1,64}`. Invalid codes return
400 `validation` from the daemon. The CLI and MCP require daemon API `0.102.0`
or newer for reason filtering and refuse older daemons before listing runs.

The structured `summary.reason` takes precedence. When it is absent, a run
matches only if the first message line is exactly `reason: <code>`, terminated
by LF or the end of the message. CRLF, trailing spaces and later lines do not
match. Filtering happens before the page limit and composes with `job_uid`
and `before_uid`; keep the same filters when following `next_before_uid`.
The database scans summary JSON within the selected project; there is no new
reason index.

### Structured run summaries

Adapters can report a reason, model usage, ordered step results, and an opaque
log reference. “Summary v2” names the `cron_run_summary_v2` capability; the
summary document's `version` remains `1`.

```json
{
  "version": 1,
  "reason": "agent_quota",
  "trigger": "scheduled",
  "message": "Weekly limit reached during review",
  "input_tokens": 1200,
  "output_tokens": 340,
  "usage": {
    "model": "model-large",
    "cache_read_tokens": 9000,
    "cache_write_tokens": 400,
    "cost_micros": 41250,
    "currency": "USD"
  },
  "steps": [
    {"key": "fetch", "status": "succeeded", "attempts": 1, "exit_code": 0},
    {"key": "review", "status": "failed", "attempts": 3, "reason": "agent_quota",
     "started_at": "2026-11-03T09:00:00Z", "ended_at": "2026-11-03T09:04:10Z"}
  ],
  "log_ref": "https://logs.daemon.example/runs/01ARZ3NDEKTSV4RRFFQ69G5FAA"
}
```

| Field | Contract |
| --- | --- |
| `reason` | Optional code matching `[a-z0-9_.-]{1,64}`. |
| `trigger` | Optional `scheduled`, `catchup`, or `request`. |
| `usage` | Optional object with a required `model` of 1–128 UTF-8 bytes without control characters. Cache counts are nonnegative integers and default to zero. |
| `usage.cost_micros`, `usage.currency` | Optional pair: a nonnegative integer in millionths of the named currency and a three-letter uppercase currency code. Zero is a known cost; omission means unknown. |
| `steps` | Optional ordered array of at most 64 steps. An explicit empty array still requires v2 support. |
| `log_ref` | Optional absolute URI, at most 512 UTF-8 bytes. No `file` scheme, URI userinfo, whitespace, controls, backslashes, or drive-prefixed local paths. HTTP(S) requires a hostname. Kata stores the reference without opening it. |

Kata rejects URI userinfo but cannot recognise credentials in a path or query.
Adapters must leave credentials out of `log_ref`: the reference replicates to
every project peer.

Each step requires a unique workflow-style `key` and a `status` of `running`,
`succeeded`, `failed`, `cancelled`, `unknown`, or `skipped`. `attempts` defaults
to zero and is at most 1000. An optional `exit_code` is a signed 32-bit integer;
zero is distinct from an omitted code. A step may also carry a `reason` under
the same grammar, a UTF-8 `message` of at most 4096 bytes without NUL, and RFC3339
`started_at`/`ended_at` instants. An end cannot precede a start. Steps need not
match the current workflow definition: evidence may describe an older or ad-hoc
workflow.

The new top-level members reject `null`; an explicitly empty `reason`, `trigger`, or
`log_ref` is invalid. Unknown members are rejected, including inside usage
and steps. Nested optional scalars retain ordinary canonicalization: for example,
`steps[].message: null` and an empty message decode as absent and re-encode
without that member. Existing summary byte limits still apply.

Upgrade the hub first, then every spoke and relay that must synchronize this
project. Enable structured output in adapters only after all participating
peers support v2. Send these fields only when `kata cron capabilities --json`
lists `cron_run_summary_v2` in `event_features`; this advertisement confirms
the target daemon supports it. An adapter that writes through the CLI also
checks `cli_features`, because an older CLI rejects these fields before they
reach the daemon. The CLI and MCP refuse these fields with an upgrade message
when the daemon API is older than `0.102.0`. Admission still depends on the project's binding and upstream:
an enabled spoke requires push to be enabled and a reachable hub advertising
v2. Each new or changed v2 write checks the hub without caching, with a
15-second admission timeout. Projects containing current or retained v2 run
evidence require both `cron_v1` and `cron_run_summary_v2`; older peers receive
409 `unsupported_event_features` before receiving incompatible history or
advancing relay progress. Backups containing v2 summaries require a Kata
version that supports them. Downgrading a daemon to an older Kata also prevents
it from reading stored v2 summaries.

An identical retry of committed evidence returns `replayed: true` without an
upstream probe, including while the hub is offline. After an uncertain outcome,
retry the identical v2 observation first. An enabled spoke confirms its
upstream's support before saving new or changed v2 evidence. If
the hub is offline, lacks the feature, or the binding changes during admission,
the write returns 409 `unsupported_event_features` without saving the run.
For a rejected fresh write, retry the same run UID and expected revision with
a v1 summary: remove
`reason`, `trigger`, `usage`, `steps`, and `log_ref`, and put the reason in the legacy
message line below. To enrich that fallback later, send v2 using the revision
returned by the successful v1 write. V1 observations require no capability request. If another
federation operation is changing the endpoint, admission returns 503
`federation_busy`; retry the same observation with its v2 summary when the
endpoint is available. Do not strip v2 fields for that response. This checks
the current binding; operators still need to preserve compatibility when
downgrading a hub or rebinding a project that already contains v2 evidence.

A disabled binding does not check upstream support. If you record v2 evidence
while it is disabled, confirm the hub supports `cron_run_summary_v2` before
enabling it. Enabling it against an older hub blocks the push until the hub
is upgraded or the project is bound to a compatible hub.

The TUI **Runs** list prefixes messages with the structured reason code, while
legacy-only messages keep their existing display. A matching legacy first line
is hidden when a structured reason is prefixed, and in run details after the
**Reason** field; conflicting first lines stay visible.

Run details display structured fields as follows:

- **Reason.** The three shared drop reasons show `(not launched)` after the
  selected reason code.
- **Usage and costs.** Details show usage and known-zero cost values, retaining
  exact micros with insignificant trailing zeros trimmed to at least two
  decimals.
- **Steps.** Details show ordered steps, known-zero exit values, and each
  step's own reason, omitting zero attempts. A single step timestamp, a span
  too large for a duration, or subnanosecond precision that a duration would
  discard shows the original start and end instants.
- **Log references.** Shown as plain text and never opened or fetched.
- **Trigger.** Shown after the occurrence key, with `(derived)` on values
  inferred from older run evidence; unknown triggers stay hidden.

When a run links to an issue, its TUI detail shows the latest comment below
**Message** and before **Recorded with**, or tells you if the issue has no
comments, is no longer in this project (deleted or moved), or could not be
read. Matching issue changes refresh the comment. Press `r` to retry.

### Reason codes

Use `summary.reason` for a machine-readable outcome. Any status may carry one.
When the structured field is absent, Kata also recognizes an exact first line
`reason: <code>` in `summary.message`, followed by LF or the end of the message.
The code must match `[a-z0-9_.-]{1,64}`; extra spaces and CRLF do not match.
A structured reason takes precedence. Kata preserves the original message.
The `reason: ` marker keeps short messages such as `admitted` from reading as
codes.

Adapters may define more codes. Reserve the `kata.` prefix for Kata itself.
Use these shared names when their meaning fits:

| Code | Meaning |
| --- | --- |
| `agent_quota` | The provider or agent's usage allowance was exhausted. |
| `agent_login` | The agent needs authentication. |
| `launch_unproven` | The adapter could not confirm that execution started. |
| `timeout` | Execution exceeded its time limit. |
| `agent_lost` | The adapter lost contact with the agent. |
| `unsupported` | The runtime does not support the requested work. |
| `needs-human` | Execution needs human input. |
| `failed` | Execution failed without a more specific shared cause. |
| `overlap_skipped` | The occurrence was not launched after exceeding the adapter's overlap deferral bound under `forbid`. |
| `catchup_missed` | The occurrence was not launched because it fell outside the job's catch-up policy (`skip`, `latest`, or a count/age cap). |
| `paused_passed_over` | The occurrence was not launched: it came due while paused, and resume discarded it. |

Drop codes describe evidence independently of run status. The adapter chooses
that status and whether a run groups several dropped occurrences. They work in
both `summary.reason` and the legacy first message line.

### Run trigger

Adapters should set `summary.trigger` when the hub advertises
`cron_run_summary_v2`. It records `scheduled`, `catchup`, or `request`, and an
explicit value takes precedence over the occurrence key. It does not replace
`occurrence_key` or prove that work launched. Answered run requests use
`request:<uid>` keys.

When the field is absent, readers derive a display hint:

| Occurrence key | Derived trigger |
| --- | --- |
| `request:<nonempty value>` | `request` |
| `manual:<nonempty value>` (legacy local request) | `request` |
| RFC3339 instant, with `started_at` more than 120 seconds later | `catchup` |
| RFC3339 instant, with `started_at` at most 120 seconds later | `scheduled` |
| Anything else, or an instant without `started_at` | Unknown; no trigger shown. |

Exactly 120 seconds is scheduled. A start before the occurrence is also
scheduled. The fixed threshold is a display heuristic; it does not read the
pinned definition's grace or tolerance and does not decide execution
eligibility. A run allowed by the adapter can still show derived catchup.
When retrying with v1, omit `trigger`; the key remains available for derivation.

### Agent session evidence

A version 1 run summary can record which agent sessions a run used:

```json
{
  "version": 1,
  "sessions": [
    {"agent": "claude", "session_id": "00000000-0000-4000-8000-000000000001", "step": "main"}
  ],
  "sessions_incomplete": true
}
```

- `sessions` is an optional array of 1 to 64 unique `(agent, session_id)` entries. `agent` and `session_id` follow Kata's transcript identity rules. `step` is an optional portable key (1 to 256 letters, digits, `-`, `_`, or `.`, excluding `.` and `..`; `null` and empty strings are rejected).
- `sessions_incomplete` is an optional marker that accepts only `true`. Both `false` and `null` are rejected.
- Each observation replaces the whole summary, so omitting `sessions` or `sessions_incomplete` clears them. A writer that wants to preserve recorded session evidence must resend both fields on every subsequent observation for that run.
- Recording session evidence requires daemon API `0.97.0` or newer and event feature `cron_run_sessions_v1`. `kata cron capabilities --json` reports local daemon support in `event_features` and local CLI support in `cli_features`. CLI and MCP fail closed with an upgrade message when sending sessions to an older daemon.
- `kata cron run show <run-uid> --json` returns full session IDs. The TUI run detail view displays the agent, the first eight characters of the session ID, and the step. Runs without sessions serialize unchanged.

Upgrade order and federation limits for `cron_run_sessions_v1`:

- Upgrade the hub before its spokes and relays.
- A direct push-enabled spoke probes its hub for `cron_run_sessions_v1` before admitting a fresh or changed session-bearing write; disabled, push-disabled, and relayed spokes refuse session-bearing writes. Exact retries of an already-committed observation replay locally even when the hub is offline.
- Older direct readers receive compatible pages of history and fail on the page that holds the first session-bearing event. Once the hub retains session history, older spokes with pending cron events fail metadata negotiation with `unsupported_event_features` until they upgrade (matching `issue_date_zone_v1` and `cron_run_skipped_v1`), while issue-only pushes skip cron metadata checks. Relays deliver the compatible prefix within a page and hold session-bearing events and resets until the receiving peer advertises `cron_run_sessions_v1`.
- Adoption and direct push-enabled rejoin check hub support for `cron_run_sessions_v1` before changing project state when the adoption baseline or retained local-origin history contains session-bearing events (including events from before a later clear).
- Run evidence follows last-writer-wins by observation clock. Record all updates for a given run through one daemon so a later session-free observation from an un-updated peer does not replace recorded sessions.

### Stale running runs

`kata cron run list --json` and `kata cron run show <run-uid> --json` include
`staleness` on running runs:

```json
{
  "staleness": {
    "stale": true,
    "stale_at": "2026-11-03T14:15:00Z",
    "basis": "timeout_seconds"
  }
}
```

List and show reads evaluate staleness. Write responses and conflict results
contain ordinary run evidence; read the run again for a current verdict.

A run becomes stale at `updated_at` plus the current job's positive
`timeout_seconds` and a 15-minute reporting margin. Without a timeout (including
workflow-only runs and missing jobs), the deadline is `updated_at` plus 24 hours
and `basis` is `default`. Retained job tombstones still supply their timeout,
and changing a job's timeout updates the warning for existing runs. Deadlines
beyond `9999-12-31T23:59:59.999999999Z` stop there.

Staleness is an advisory age warning, never a run status or proof that a process
stopped. Reading it changes no evidence, revision, or events, and Kata does not
stop processes or enforce an execution timeout. The reporting margin allows for
reporting latency and modest clock skew. Replicas evaluate their local clock and
current job definition against replicated `updated_at`; verdicts can differ
while replication catches up or clocks disagree.

An identical observation retry does not refresh `updated_at`; to report
progress, an adapter must send changed evidence, such as a new summary message.

CLI and MCP reads return the server verdict at request time, and the TUI uses
that verdict to mark stale runs `running · stale` and display the deadline in
run detail. Staleness evaluation requires daemon API `0.95.0` or newer.
Completed runs, older daemons, and runs referencing a stored job definition that
this daemon cannot decode all omit `staleness`.

### Reap abandoned evidence

Preview one run before recording an operator decision:

```sh
kata cron run reap <run-uid> --json
kata cron run reap <run-uid> --apply --json
```

Without `--apply`, reap writes nothing and returns `dry_run: true` with an `action` of `would_reap`, `not_running`, `not_stale`, or `unevaluated`. `--force` permits a running run before its deadline or when this daemon cannot decode its job definition; it does not bypass revision checks or authorization.

When applied, reap records `unknown` using the current read revision without stopping a process, preserving the starter, summary, and start/end evidence. The ordinary `cron.run.observed` event names the operator. Prefer the project's hub, where observations converge, and refresh and retry after a conflict. A late adapter can still report the true outcome after refreshing the revision.

On daemon API `0.108.0` or newer, `POST /api/v1/projects/{project_id}/cron/runs/{run_uid}/reap` accepts `expected_revision`, optional `actor`, and `force`, and requires ordinary project write authorization and the `observe` grant. Conflict responses distinguish four cases:

- `409 cron_conflict`: stale revision.
- `409 cron_run_not_running`: terminal run.
- `409 cron_run_unevaluated`: undecodable job definition without `force`.
- `409 cron_run_not_stale`: fresh run (includes `stale_at`).

### Advisory run state machine

Adapters should follow these transitions. Kata stores evidence without
starting processes or enforcing this protocol.

| From | To | Reported by |
| --- | --- | --- |
| New run | `running` | Adapter at launch |
| New run | `skipped` | Adapter that decides not to run; final status, never changes status |
| `running` | `running` with changed evidence | Adapter progress; advances `updated_at` |
| `running` | `succeeded`, `failed`, `cancelled`, or `unknown` | Adapter after execution |
| `running` | `unknown` | Operator through `reap` |
| `unknown` | `succeeded`, `failed`, or `cancelled` | Adapter with late evidence and the current revision |
| Other terminal outcome | Any non-`skipped` status | Store permits it; adapters should preserve a known outcome |

### Live run cost

Configure [AgentsView usage](configuration.md#agentsview-usage) on the serving
daemon (API `0.100.0` or later), then run `kata cron run usage <run-uid>`. Pass
`--json` for the full response or `--agent` for agent output. Kata reads cost
on demand; cost is not stored, federated, included in snapshots, or written to
run evidence.

Totals reflect which recorded sessions could be priced:

- **Complete total.** Prices every recorded session.
- **Partial total (`+`).** A floor ending in `+`; the output names unpriced
  sessions and explains an incomplete session list.
- **Unknown.** No recorded session could be priced, or the recorded list is
  incomplete and empty.

Computed and mixed prices carry `~`, and zero cost is distinct from missing
cost. Unsupported source versions, upstream failures, and an exhausted lookup
budget are reported per session. A run with no sessions causes no AgentsView
request.

Each total prices exactly the recorded sessions, each by its own usage, and
matching canonical session IDs are counted once. AgentsView stores a subagent's
transcript as a separate session, and Kata never infers or counts an unrecorded
session. To include a child's cost, record its session ID; set
`sessions_incomplete` when the list might omit sessions.

Every open fetches current usage from AgentsView. If a session has not been
indexed yet, it reads “not in AgentsView yet”; run the command again.

### Issue transcript in the TUI

When the serving daemon has [AgentsView usage](configuration.md#agentsview-usage)
configured and a run's linked issue is closed with a recorded transcript URL,
the `kata tui` run detail shows an **Issue transcript** section. Press Enter on
**Open in AgentsView** to open that URL in your browser; the URL is shown
below it. The link is the URL recorded on the issue's current close, as
written; the web history's `former_urls` rewrite does not apply here. It is the
session that closed the issue, not proof of what the run did, and its cost is
not counted against the run. The section follows the issue as it closes,
reopens, is deleted or restored, or moves; a failed read says so, and `r`
retries.

## Runtime observations

Adapters can report their local liveness with `kata cron runtime beat`, and operators can inspect the selected daemon's inventory with `kata cron runtime list` or the `kata_cron_runtimes` MCP tool. Each heartbeat uses a stable runtime ULID, a label, an adapter name, and an optional interval from 10 to 3600 seconds (default 60); run `kata cron runtime beat --help` for the request body. A stopping report expires immediately, while other reports expire after three intervals. Expired reports remain for up to 24 hours, subject to the daemon's retained inventory limit.

The inventory is project-scoped, held in daemon memory, and cleared on restart. Each runtime's reporter is the attributed actor on its latest accepted heartbeat. The inventory warns when observed live runtimes for the same adapter report different adapter versions, and reports do not establish eligibility or authorize execution.

For execute jobs, TUI detail fetches the inventory on demand and shows matching live reports on this daemon as of the last successful read:

- Only `options.adapter` filters reports, requiring an exact, case-sensitive string match against the runtime adapter name. A missing, non-string, or whitespace-only adapter option is treated as absent; other values are compared without trimming.
- `options.executor` is owned by the adapter and does not filter reports.
- When no observation history is retained, the detail shows the count as unknown. The count does not say which runtime runs the job.

The API routes are `PUT /api/v1/projects/{project_id}/cron/runtimes/{runtime_uid}` and `GET /api/v1/projects/{project_id}/cron/runtimes`. Reports are local to the receiving daemon and are not forwarded.

## Read cron across projects

HTTP API `0.109.0` lets one request read cron jobs or runs across projects on the selected daemon, and lets both run lists filter before paging:

| Route | Scope and parameters |
| --- | --- |
| `GET /api/v1/cron/jobs` | Active authorized projects; repeated `project_ids` narrows the set, and repeated `status` filters by each job's latest run (`never_ran` selects jobs without runs; API `0.117.0`+). `include_deleted=true` includes job tombstones. The list is not paginated and returns job definitions, `last_runs` (API `0.117.0`+), and project identities without per-project pause, passover, or control metadata (read `GET /api/v1/projects/{project_id}/cron/jobs` for control state). |
| `GET /api/v1/cron/runs` | Active authorized projects; repeated `project_ids`, the run filters below, `limit`, and `before_uid`. |
| `GET /api/v1/projects/{project_id}/cron/runs` | One active authorized project; the same run filters and paging. |

Fleet responses include `projects`, an array of `{id, uid, name}` for the projects their rows reference. Archived projects are excluded, even with `include_deleted`. Job tombstones do not hide retained run history. Ordinary project read authority applies, and issue-subtree credentials cannot read cron. Omitting `project_ids` selects every active project the caller may read. A nonpositive or malformed project ID returns `400 validation`. As on the global issue list, an unknown project ID selects nothing; a restricted credential gets `404` for a project it cannot read.

Every run filter except `job_uid` and `reason` can be repeated. Values of one parameter are alternatives, and different parameters must all match. Filters apply before the page limit:

| Parameter | Match |
| --- | --- |
| `status` | Any listed status: `running`, `succeeded`, `failed`, `cancelled`, `skipped`, or `unknown`. |
| `reason` | Structured reason code, or an exact legacy `reason: <code>` first line. |
| `job_uid` | The job UID. |
| `issue_uid` | Any listed issue UID, including retained evidence for a removed issue. |
| `executor_label` | Any listed executor label. A filter value follows the observation rule (1 to 256 bytes of nonblank UTF-8), so every stored label can be selected. |
| `teammate` | Any listed teammate name. |
| `since` | Runs recorded (`created_at`) at or after an RFC 3339 instant. When repeated, the latest instant applies. |

A blank value, such as `teammate=`, returns `400 validation` rather than dropping that filter. An empty `job_uid`, `reason`, or `before_uid` is still treated as omitted.

Runs are ordered by `created_at` and then `uid`, newest first. `limit` accepts 0 through 100, and both 0 and omission mean 100. Pass the returned `next_before_uid` as `before_uid` for the next page. The cursor run must belong to the selected projects but need not match the filters. A cursor that is missing or outside the selection returns `404 not_found` on both run routes. Unchanged data pages without gaps or duplicates; paging does not freeze concurrent updates.

Run responses include `filters`, the applied predicates: `status`, `issue_uid`, `executor_label`, and `teammate` as sorted, distinct arrays, `job_uid`, `reason`, and the effective `since`. UIDs are uppercase, the instant is UTC, and an empty predicate is omitted. An empty page still carries its filters. Clients can ignore echo fields they do not recognize.

From the CLI, `kata cron job list --all` and `kata cron run list --all` use these routes, `kata cron job list` accepts `--status` (API `0.117.0`+), and `kata cron run list` accepts `--status`, `--issue-uid`, `--executor-label`, and `--by-teammate` (each repeatable), and `--since`; the root `--teammate` attribution flag never filters a run list. In MCP, `kata_cron_jobs` and `kata_cron_runs` read across the startup scope when `project` is omitted, and `kata_cron_jobs` accepts `status` (API `0.117.0`+). Both clients require daemon API `0.109.0` for fleet reads and the `issue_uid`, `executor_label`, `teammate`, and `since` run filters, and daemon API `0.117.0` for job `status` filtering. See the [CLI reference](cli.md) and [MCP reference](mcp.md).

Fleet reads use local data as replicated. A personal hub shows its replicas as of their last sync, and selecting a company hub reads that hub's view. These reads do not forward requests or launch execution.

To build each page, a fleet read sorts every run in the selected projects that matches its filters, so a page takes longer as history grows. To keep reads fast on a large history, narrow them with `project_ids`, `since`, `status`, `issue_uid`, `executor_label`, or `teammate`.

## Inspect cron in the web UI

Open **Cron** in the web sidebar to view cron jobs and runs on the selected
daemon. It has two tabs:

- **Jobs** lists each job with its project, schedule, and latest run status and
  age, or **Never ran** if it has no runs. A `running` run that the daemon marks
  stale reads `running · stale`. A [native recurring job](#delivery-status)
  records no runs, so it reads **Creates issues**. **Paused** marks an
  individual paused job (`kata cron job pause`), and **Project paused** marks
  every job in a paused project (`kata cron pause`). Select a job to open its
  runs. This tab needs daemon API `0.117.0` or later.
- **Runs** lists recorded runs newest first, with the first line of each summary
  and a link to the run's issue. Select a run to read its full summary, reason,
  trigger, executor, times, and step results in a drawer. Select **Load more** to
  load older runs.

Filter by project and status. The URL keeps the tab and filters, so reloading or
sharing the link returns to the same view. The page does not update
automatically. It refreshes only when you select **Refresh** or change the tab
or a filter.

The page uses the two [fleet read](#read-cron-across-projects) routes,
`GET /api/v1/cron/jobs` and `GET /api/v1/cron/runs`. Those two GET routes are
the only cron routes a local (owner-local) browser session can call. Every cron
write, dispatch, pause, and per-project read stays closed to local browser
sessions. A browser session signed in with a token follows that token's grants.
Credentials limited to one issue subtree cannot read cron, so they do not see
the page.

## Native issue planning dates

Run `kata show <issue-ref> --planning-dates --json` or send a GET request to `/api/v1/projects/{project_id}/issues/{ref}/planning-dates` to read one consistent issue revision with required nullable `scheduled_on` and `deadline_on` objects. Each present object contains `field`, raw `value`, resolved `timezone`, and a UTC `instant`. The flat response also contains `project_id`, `issue_uid`, and ordinary `revision`.

Native date parsing applies the issue timezone first, then the recurrence fallback for scheduled dates, then the daemon default timezone and UTC. Deadline dates have no recurrence fallback, and explicit UTC values resolve to UTC. The read uses native civil-time and DST behavior; it evaluates no clock and changes no readiness or persisted state. Normal project and issue-subtree read policy applies.

### Reached schedules

An adapter can start date-driven work from the event stream instead of polling. When an open issue's `scheduled_on` is reached, the daemon's date sweeper records one `issue.scheduled_reached` event by `system`. Its payload is the planning-date object above: `field`, raw `value`, resolved `timezone`, and UTC `instant`.

- The sweeper runs at daemon startup and every 30 seconds, so the event follows the instant by up to 30 seconds. A date that passed while the daemon was down is recorded at the next startup.
- Schedules that were already overdue before the upgrade record no event. The first sweep after upgrading stores its time as the database's floor. The sweeper records a date only if its instant is at or after the floor, or if its current value was set after the floor. Setting a past date after the upgrade therefore records it at the next sweep. Overdue schedules still surface through the inbox as before.
- Kata records each raw value once per issue. A rescheduled issue records its new value when that value is reached, while a value that was already recorded is not recorded again even if the date moves away and back.
- The event does not change the issue or its revision, and Kata records it whether or not the inbox slot it would notify is occupied.
- Closed issues are skipped. An enabled spoke records no event of its own; it receives the hub's event when it pulls hub changes. Hub-to-hub relay does not carry the event.
- `deadline_on` records no event; deadlines remain notification-only.

`kata events --tail` and hooks subscribed to the event type, `issue.*`, or `*` receive it.

## Adapter responsibilities

Adapters must exclude `notify` jobs with `issue.kind: "per-run"` from their schedulers; those jobs belong to the native hub. Existing strict decoders reject the new `parent_uid` shape instead of scheduling it.

Shared `enabled` configuration does not activate an adapter installation.
In Kata 0.25.0 and later, spokes and relays also require a daemon-local execution
opt-in in `<KATA_HOME>/config.toml`:

```toml
[cron]
replica_execute = "none" # none | owned | all; default none

[[cron.project]]
name = "company-project"
execute = "owned"
```

| Mode | Eligible execution on this replica |
| --- | --- |
| `none` | No execute jobs or workflows. |
| `owned` | Jobs and workflows created by the nonblank member actor. |
| `all` | Every execute job and workflow, subject to the adapter's own activation. |

Local and hub-role projects always use `all`. Overrides match the exact current
local project name, including any leading or trailing spaces. Renaming a
project removes its old match immediately; reusing a name applies that name's
override to the replacement project. Update overrides when renaming, especially
when the daemon default is `all`. Config edits take effect after
`kata daemon restart`. Unknown project names are allowed for future joins and
warn at startup; local/hub overrides warn and have no effect.

Before scheduling or manually starting each new execution, adapters must read
live capabilities and apply this rule to the job and any workflow named by
its `action.workflow_uid` or by `workflow_uid` in the observation, including
workflow-only runs. Only a reference to the current version 1 notify definition
is exempt from the job execution rule; a notify job with a workflow reference
must still satisfy the workflow rule. A non-current job definition reference
counts as execution. Use `GET .../cron/capabilities`, `GET .../cron/jobs`,
`GET .../cron/workflows`, and the `job show`, `job inputs`, `workflow show`,
`run show`, and `run observe` commands/routes as the source of truth before
launching work.

`owned` runs only jobs and workflows whose stored creator is this replica's member actor; the creator is preserved across edits, so a colleague's edit on the hub does not change eligibility.
Under `none` or `owned`, a fresh observation that references a job or workflow
without a current row on this daemon receives `403 cron_execution_not_enabled`,
even if its historical definition event exists. The message names the kind and
UID and says the definition was not found on this daemon.

Before launch, submit a `running` observation with a fresh run UID and require
success. The local observe route rejects new excluded runs with
`403 cron_execution_not_enabled`; its error includes `mode`, `member_actor`
and a hint to check the definition reference or opt in. A failed admission must
prevent launch. Existing or
replicated run UIDs may still accept evidence updates; success on such an
update never authorizes another execution. Policy uses the current binding
and stored creator at check time; federation adoption can change the stored creator between checks.
This cooperative adapter contract does not control an external process or a
writer sending observations directly to the owning hub. Older adapters that
launch before reporting must be updated to honor it. Pause is a live admission
check: after reading a job, re-read it before each scheduled occurrence and
skip occurrences at or before the effective pause cutoff. Consume project/job
pause controls and run/cancel requests, retrying with the same request or run
UID after an uncertain response and matching each answer to the accepted
request. Retry evidence updates with the same run UID; continue reporting
successful completion while a job is paused.

Answer a run request by observing a run of the requested job and revision with
`occurrence_key` set to `request:<request-uid>`; the request then reads as
`answered`. A cancel request reads as `answered` once its run reports any
status other than `running`.

Upgrade the daemon and adapter in that order, then verify capabilities before
enabling jobs. Project merge moves cron definitions and runs to the target
project and keeps each moved job's discard cutoff. It does not move local
activation or run ownership; migrate those explicitly. A successful `running`
observation is the admission record, but it never replaces the adapter's own
process, scheduler, or completion reporting.

Each adapter owns its local activation, scheduler, overlap and catchup handling, checkout and secret mappings, process lifecycle, and conversation recovery. A second adapter can independently execute the same occurrence. Each execution keeps a separate run UID, and no shared observation reserves the issue or occurrence.

A job can name its adapter in `options.adapter`. An adapter does not schedule or manually run a job whose key names another adapter, and it reports why in its own status. Any adapter can run a job without the key, while Kata stores the key and arbitrates nothing. The value names an adapter rather than an installation, and each adapter decides which of its installations runs the job. `herdr-kata` and `tern-kata` are examples, and each adapter documents its own value. Adapters that do not read the key ignore it; for example, Herdr Kata v0.1.0 logs `ignored options key: adapter` and still runs the job.

Local transcripts, process IDs, session handles, credentials, and delivery buffers are not shared run evidence. An adapter can buffer failed evidence updates for an already admitted run and retry them later. Failure to admit a new run must block its launch.

Before starting new scheduled work, the adapter must refresh current definitions; offline cached data is for labeled reads. Portable `cron` triggers use the configured trigger timezone, and issue-date triggers use the planning-date instant above, where issue timezone, recurrence fallback, daemon default, and UTC remain authoritative. Future `scheduled_on` and `someday` defer ordinary execute readiness, while `deadline_on` never does. Deadline actions are notification-only.

Kata's default-date sweeper continues to request the current owner's attention, or the author's when unowned, for reached native schedules and deadlines. The same-source, zero-lead `current-owner-or-author` alias must not produce a second adapter notification, while custom offsets and recipients use ordinary notifications. Inbox addresses are exact: `worker` does not aggregate `worker/adapter`. Reads do not clear requests; the recipient handler clears a request only after handling it and reads back. Attention is a replaceable per-issue and recipient slot, so replacement and clear can race.

Shared definitions and run evidence inherit ordinary authentication, project- and issue-scoped roles, actor attribution, token revocation, and credential-origin checks. Capability discovery advertises compatibility and local execution policy. Shared federation and backup do not transfer local activation, checkout credentials, execution buffers, or conversation handles; preserve those separately under the adapter's backup workflow. PostgreSQL runtime roles still cannot perform owner-only migrations.

[Herdr Kata](https://github.com/salmonumbrella/herdr-kata/blob/main/docs/native.md) is one adapter that implements this contract, and its documentation covers setup. [tern-kata](https://github.com/Dangerboi/tern-kata/blob/main/docs/guide/worker.md) is another; its worker runs prompt and workflow jobs through [omp](https://github.com/can1357/oh-my-pi) on the user's machine, and its guide covers setup.

## Storage and backup

SQLite and PostgreSQL schema 31 store cron data in `cron_jobs`, `cron_workflows`, and `cron_runs`. JSONL export and import retain shared definitions, including tombstones, along with bounded run evidence. Native recurring delivery reuses ordinary issue metadata and parent links and adds no tables or schema version. Keep parent checkpoints and child provenance in the same backup. Runs with `running` or `unknown` status do not prevent an explicitly requested restore, federation reset, adoption, or project merge; those operations keep their ordinary identity, revision, and credential guards. For owner-only migration, backup, runtime grants, and rollback requirements, see [PostgreSQL migrations](../development/postgres-migrations.md).

Cron policies remain local to each daemon in reserved
`cron_access_policy.<project_uid>` metadata. Only a missing key means
unrestricted access; a malformed or unreadable policy fails closed. Returning to
`any` retains the policy revision.

Policy lifecycle and merge rules:

- **Retained state.** Archival, upstream resets, and adoption retain local
  policy. Deleting a team removes its UID and advances affected revisions
  without changing `teams` to `any`. Hard project removal retires its policy.
- **Merge grant narrowing.** Kata refuses a merge if the target would broaden
  either source grant, returning `project_merge_access_policy` (409) and naming
  the `define` or `observe` grant to narrow to teams the source's grant already
  names.
- **Merge caller permissions.** An ordinary caller needs the target's `define`
  grant to merge a source holding live `execute` jobs or any live workflow, and
  its `observe` grant to merge a source holding run observations; otherwise the
  merge fails with `cron_permission_denied` (403).

Complete owner backups preserve policies as typed
`project_cron_access_policy` records with their revisions and team references.
Raw metadata and project-only exports exclude them, raw reserved-key imports are
rejected, and federation baselines and checkpoints never transfer this policy.
Older binaries cannot enforce these grants, so there is no safe downgrade while
relying on restricted policies; keep a supporting daemon and complete owner
backup for recovery.

## Routes, events, and records

All paths below are project-scoped. Prefix CLI entries with `kata cron` and MCP entries with `kata_`. Because the CLI and MCP create definitions through stable-UID `PUT`, the collection `POST` operations are HTTP only.

| Method | Path | Operation ID | CLI | MCP tool |
| --- | --- | --- | --- | --- |
| `GET` | `/api/v1/projects/{project_id}/cron/capabilities` | `getCronCapabilities` | `capabilities` | `cron_capabilities` |
| `GET` | `/api/v1/projects/{project_id}/cron/runtimes` | `listCronRuntimes` | `runtime list` | `cron_runtimes` |
| `PUT` | `/api/v1/projects/{project_id}/cron/runtimes/{runtime_uid}` | `beatCronRuntime` | `runtime beat` | — |
| `GET` | `/api/v1/projects/{project_id}/cron/jobs` | `listCronJobs` | `job list` | `cron_jobs` |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs` | `createCronJob` | HTTP only | — |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs/validate` | `validateCronJob` | `job validate` | `cron_job_validate` |
| `GET` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/inputs` | `getCronJobInputs` | `job inputs` | `cron_job_inputs` |
| `GET` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}` | `showCronJob` | `job show` | `cron_job` |
| `GET` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/versions` | `listCronJobVersions` | `job history` | — |
| `PUT` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}` | `replaceCronJob` | `job create` / `job update` | `cron_job_create` / `cron_job_update` |
| `DELETE` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}` | `archiveCronJob` | `job delete` | `cron_job_delete` |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/restore` | `restoreCronJob` | `job restore` | `cron_job_restore` |
| `GET` | `/api/v1/projects/{project_id}/cron/workflows` | `listCronWorkflows` | `workflow list` | `cron_workflows` |
| `POST` | `/api/v1/projects/{project_id}/cron/workflows` | `createCronWorkflow` | HTTP only | — |
| `POST` | `/api/v1/projects/{project_id}/cron/workflows/validate` | `validateCronWorkflow` | `workflow validate` | `cron_workflow_validate` |
| `GET` | `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}` | `showCronWorkflow` | `workflow show` | `cron_workflow` |
| `GET` | `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}/versions` | `listCronWorkflowVersions` | `workflow history` | — |
| `PUT` | `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}` | `replaceCronWorkflow` | `workflow create` / `workflow update` | `cron_workflow_create` / `cron_workflow_update` |
| `DELETE` | `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}` | `archiveCronWorkflow` | `workflow delete` | `cron_workflow_delete` |
| `POST` | `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}/restore` | `restoreCronWorkflow` | `workflow restore` | `cron_workflow_restore` |
| `GET` | `/api/v1/projects/{project_id}/cron/runs` | `listCronRuns` | `run list` | `cron_runs` |
| `GET` | `/api/v1/projects/{project_id}/cron/runs/stats` | `getCronRunStats` | `run stats` | `cron_run_stats` |
| `POST` | `/api/v1/projects/{project_id}/cron/runs/{run_uid}/reap` | `reapCronRun` | `run reap` | — |
| `POST` | `/api/v1/projects/{project_id}/cron/runs/actions/prune` | `pruneCronRuns` | `run prune` | — |
| `GET` | `/api/v1/projects/{project_id}/cron/runs/{run_uid}` | `showCronRun` | `run show` | `cron_run` |
| `GET` | `/api/v1/projects/{project_id}/cron/runs/{run_uid}/usage` | `getCronRunUsage` | `run usage` | `cron_run_usage` |
| `PUT` | `/api/v1/projects/{project_id}/cron/runs/{run_uid}` | `observeCronRun` | `run observe` | `cron_run_observe` |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/pause` | `pauseCronJob` | `job pause` | `cron_job_pause` |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/resume` | `resumeCronJob` | `job resume` | `cron_job_resume` |
| `PUT` | `/api/v1/projects/{project_id}/cron/pause` | `pauseCronProject` | `pause` | `cron_project_pause` |
| `DELETE` | `/api/v1/projects/{project_id}/cron/pause` | `resumeCronProject` | `resume` | `cron_project_resume` |
| `POST` | `/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/requests` | `requestCronJobRun` | `job request-run` | `cron_job_request_run` |
| `POST` | `/api/v1/projects/{project_id}/cron/runs/{run_uid}/cancel-request` | `requestCronRunCancel` | `run request-cancel` | `cron_run_request_cancel` |
| `GET` | `/api/v1/projects/{project_id}/cron/requests` | `listCronRequests` | `request list` | `cron_request_list` |

`kata cron new-uid` and `kata_cron_new_uid` generate a UID locally and have no HTTP route.

The validate routes accept the create/update envelope plus optional `uid`;
`actor` is ignored. Jobs accept `count` and `from` queries. A well-formed
request returns 200 with `valid:true` or `valid:false`. Malformed envelopes,
unknown members, wrong envelope types, invalid UIDs, and bad queries return
400; bodies above 1 MiB return 413. Missing or invalid definitions are
document-stage results. Unknown or archived projects return 404. These routes
need read capability and never forward.

### Run retention

The owning hub operator can preview and prune old terminal run evidence.
Retention is manual; Kata does not prune automatically. Export history first if
you need an archive:

```sh
kata export --project example-project --output history.jsonl --allow-running-daemon
kata cron run prune --older-than 90d --keep 10 --limit 5000
kata cron run prune --older-than 90d --keep 10 --limit 5000 \
  --force --confirm "PRUNE example-project cron runs" --json
```

Without `--force`, the command previews one batch (HTTP requests also default
`dry_run` to `true` when omitted). `--older-than` accepts Go durations such as
`2160h` and whole days such as `90d`. The daemon requires an absolute cutoff at
least 24 hours old, and both `created_at` and `updated_at` must be strictly
before it. Only terminal runs (`succeeded`, `failed`, `cancelled`, `unknown`,
and `skipped`) are eligible; `running` runs stay.

Each job keeps its newest `--keep` runs and each workflow keeps its newest
`--keep` runs across all statuses, ordered by creation time and then UID
(default 10, range 1–1000). A run that carries both a job and a workflow counts
toward both protected sets. `--job <uid>` or `--workflow <uid>` narrows
selection after that ranking. `--limit` caps the oldest eligible batch (default
5000, range 1–20000). The response reports `pruned`, `retained`,
`events_deleted`, `more`, `replicas_will_rebuild`, and per-group status counts,
retained counts, and creation windows.

Deletion removes selected `cron_runs` rows and their `cron.run.observed` and
`cron.run.snapshot` events within a 30-second transaction deadline, leaving
definitions, issues, and kept runs intact. Each nonempty deletion appends an
immutable `project.cron_runs_pruned` audit event with the effective actor,
cutoff, settings, and counts, then records a project stream reset so browser
streams, direct spokes, and relay descendants rebuild without the pruned runs.
Replicas (including disabled ones) and projects with pending relay deliveries
or prepared resets refuse pruning.

### Run list page size

| Surface | Default page size | Maximum page size |
| --- | --- | --- |
| HTTP `listCronRuns` (omitted `limit`) | 100 | 100 |
| CLI `kata cron run list` | 100 | 100 |
| TUI Runs tab | Newest 100 (fixed): runs other than `skipped` on 0.92.0+ daemons, runs of any status on older ones | 100 |
| TUI job detail | 20 (fixed) | 20 |
| MCP `kata_cron_runs` | 20 | 100 |

The TUI Runs tab does not show skipped runs on 0.92.0+ daemons; list them with `kata cron run list --status skipped` for the same project and daemon.

CLI `--limit` and MCP `limit` accept values from 1 to 100, and MCP uses the shared default for paginated results. HTTP, CLI, and MCP return `next_before_uid`; pass it as `before_uid`, or `--before-uid` in the CLI, for the next page. The TUI Runs tab loads only the newest page. A job's TUI detail reads that job's runs 20 at a time and follows `next_before_uid` when you load older runs. Relevant events refresh the newest page until an older page is loaded. Then the pages remain as read, with a possible-change notice after an event; press `r` to reload them. Failed reads retain the loaded pages and offer a retry.

### Events and records

Workflow routes are `/api/v1/projects/{project_id}/cron/workflows` and `/api/v1/projects/{project_id}/cron/workflows/{cron_uid}`. Responses use `workflow` or `workflows`. Job actions and run observations use `workflow_uid`, and run observations pair it with `workflow_definition_event_uid`. Events use `cron.workflow.*`, and JSONL workflow records use `cron_workflow`.

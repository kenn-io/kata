---
title: Migrating from Beads
description: Compare Kata with Beads and migrate Beads projects while preserving supported issue data.
last_edited: 2026-12-24
---

# Migrating from Beads

You can import an existing [Beads](https://github.com/gastownhall/beads)
project into Kata while preserving supported issues, comments, labels, and
dependency links.

## How kata compares to Beads

Beads and Kata solve the same problem: a durable task ledger that humans and
coding agents can both operate. They make different architectural choices.

Current Beads releases keep issue state in a project-local `.beads/` Dolt
database with native history, branching, merging, and push/pull. Releases
before the Dolt transition used a project-local SQLite database. Kata keeps
issue state in a user-local SQLite database behind a daemon and commits only a
small `.kata.toml` binding to the repository.

| Design choice | Beads | Kata |
| --- | --- | --- |
| Storage boundary | Project-local `.beads/` Dolt database | User-local `KATA_HOME` SQLite database behind a daemon |
| Repository footprint | Owns issue state near the repo; syncs through Dolt remotes | Repo stores only the `.kata.toml` binding |
| Collaboration | Dolt push/pull, Dolt server mode, MCP tooling | Local daemon, private-network remote daemon, opt-in federation |
| IDs | Hash-based by default | Short IDs derived from each issue's ULID (`kata#abc4`) |
| Workflow shape | Graph tasks with dependencies, priorities, messages | Issue ledger: status, comments, labels, owner, links, events |
| Git relationship | Optional but first-class | Git can identify a workspace; Kata never infers state from commits |

Kata stays smaller on purpose. If you depend on Dolt branching, merge
semantics, or MCP integration, weigh that before you migrate.

## Before you start

The importer drives the Beads CLI directly, so make sure you have:

- the `bd` binary on your `PATH`
- a Beads project (a `.beads/` database) in the workspace you import from
- Kata installed (see [Install](../get-started/install.md))

Kata supports Beads v0.9.11 and later, including SQLite-era workspaces, when
the matching `bd` binary remains installed. It asks `bd` to read the workspace
and never opens a historical Beads database directly. Beads v0.9.1 through
v0.9.10 predate the `bd comments` command required to preserve comments and are
not supported.

Kata reads Beads through `bd export` and `bd comments`. It runs
`bd export --no-memories` when available and retries plain `bd export` for
older versions that do not recognize that flag (those versions predate Beads
memories). You do not need to export anything by hand.

## Migrate

Run the import from the directory that holds the Beads project:

```sh
cd your-repo            # the workspace with the .beads database
kata init              # bind a kata project, if you have not already
kata import --source-format beads
```

`kata import --source-format beads` takes no `--input` or `--target`. It reads
the live Beads project and merges issues into the current Kata project,
starting the daemon if needed. To set the author for issues that have no Beads
author, pass `--as <actor>`.

In an agent or scripted session (`--agent`, `--json`, or `--quiet`), the
importer does not prompt. Run `kata init` first, or it exits and asks for it.

A successful run reports counts:

```text
imported beads: created 128, updated 0, unchanged 0, comments 342, links 57
```

The data is live right away, with no restart. Inspect it with `kata list` and
`kata show <short_id>`.

## What the importer does

For each Beads issue, the importer runs `bd comments <id> --json` to pull
comments, then upserts the issue, its comments, labels, and dependency links
into the current project in one all-or-nothing transaction. Large migrations
are supported: the daemon accepts import bodies up to 64 MiB, roughly 25k
issues. On SQLite, the import holds other writes until it commits, so run a
large migration when nothing else is writing.

Every imported issue gets a fresh Kata ULID and short ID. The Beads ID survives
in three places so you can trace an issue back: a `beads-id:<id>` label, an
internal import mapping, and a footer appended to the issue body.

## Field mapping

| Beads | Kata | Notes |
| --- | --- | --- |
| `id` | new kata ULID + `short_id` | Beads ID kept as a `beads-id:<id>` label and a body footer. |
| `title` | title | Required. An issue with no title aborts the import. |
| `description` | body | A footer with Beads metadata is appended. |
| `status` | `open` or `closed` | Kata has no in-progress state. See below. |
| `priority` | priority (`0`–`4`) | Pass-through when `0`–`4`; values outside that range are dropped. |
| `labels` | labels | Lowercased and normalized. `source:beads` and `beads-id:<id>` are always added. |
| `assignee` | owner | Missing or blank values leave the issue unowned. |
| `owner` | not imported | Names who created the issue, by git email, not who works on it. |
| `created_by` | author | Falls back to `--as` / `$KATA_AUTHOR` when empty. |
| `created_at` / `updated_at` | same | Preserved. A closed issue with no `closed_at` uses `updated_at`. |
| `close_reason` | close reason | `done`, `wontfix`, `duplicate` are kept; any other reason becomes `done`. |
| `dependencies` | `blocks`, `parent`, or `related` links | Depends on the dependency type. See below. |
| comments | comments | Pulled with `bd comments`; legacy numeric comment IDs are preserved as decimal strings. |

### Status mapping

Kata issues are either open or closed. The importer maps Beads statuses such as
`in_progress`, `blocked`, `ready`, `triage`, and `todo` (and any unknown
status) to **open**, and `done`, `merged`, `wontfix`, `duplicate`, and
`resolved` to **closed**. When the raw status is not literally `open` or
`closed`, Kata keeps it as a `beads-status:<raw>` label, so an `in_progress`
issue becomes an open issue tagged `beads-status:in_progress`.

### Dependency mapping

When Beads issue A depends on B, the dependency type decides the Kata link:

| Beads type | Kata link |
| --- | --- |
| `blocks`, `conditional-blocks`, `waits-for`, or no type | `B blocks A` |
| `parent-child` | B is the parent of A |
| any other type, such as `related` or `discovered-from` | A and B are `related` |

In Beads, a blocked parent also blocks its subtasks. In Kata, subtasks
can be ready even when their parent is blocked.

A Kata issue has at most one parent. If A already has a different parent in
Kata, the importer keeps it and skips the Beads one. It also skips a parent
link that would form a cycle, and the import output names the issue and the
parent it left out.

## What does not carry over

- **Dolt history, branches, and merges.** The importer reads one current
  snapshot.
- **Beads memories.** Excluded with `--no-memories`; versions without that flag
  predate memories.
- **External dependencies.** Every import summary counts all
  `external:` links skipped on this run. Kata adds a `beads_external_dependency`
  footer line per target only when it creates the issue or updates it from
  a newer Beads version. A missing local target still stops the import.
- **Exact dependency types.** Kata keeps only the link in the table above. For
  example, `conditional-blocks` becomes a plain `blocks` link.
- **In-progress states.** Kept as `beads-status:` labels, not as a Kata status.
- **Out-of-range priorities.** Dropped; the original priority is not preserved
  in the body footer.
- **Non-standard close reasons.** Normalized as above, with the original close
  reason preserved in the body footer.

The footer on each issue records the Beads ID, type, original labels,
timestamps, raw close reason, and comment count, so you can recover most
normalized metadata by reading the issue.

## Re-running is safe

The import is idempotent. Because it keys each issue on its Beads ID, a second
run updates issues whose Beads copy changed since the last import and leaves
the content of the rest alone. You can run a staged migration: import, keep
working in Beads, and re-import to catch up.

When the Beads copy has changed, a title, status, owner, priority, or label you
changed only in Kata keeps your value. If both sides changed the same field,
Beads wins, except that a reopen in Kata made after the Beads close keeps the
issue open. Comments and labels you added in Kata stay and don't block the
update.

Any newer Beads version replaces the body, including your Kata edits to it,
because the footer records the Beads update time. Put notes you want to keep in
comments.

After upgrading to schema 67, re-importing an unchanged Beads issue protects your
other local edits from its next Beads update. If the first import already has a
newer version, it can replace them.

Links you add or remove in Kata stay that way when the Beads issues haven't
changed.

A blocking link you remove in Kata stays removed even when the issues change in
Beads. It returns only if an import sees the dependency gone from Beads and a
later one sees it added again.

Always import from an up-to-date copy of the Beads project. An import from an
outdated copy can bring back a dependency you dropped in Beads or a blocking
link you removed in Kata, or delay a new dependency until you import a current
copy.

A re-import adds a new blocking dependency even if nothing else changed. It can
miss other dependency changes, because Beads doesn't update an issue's timestamp
for them. To apply one, edit an issue's description in Beads and import again:

- **You removed a blocker or moved to another one:** edit the old blocking
  issue. Until then Kata keeps the old link.
- **You changed a dependency of another type:** edit the issue that has the
  dependency.

If you imported the project with a Kata version that didn't record dependencies
(0.28.0 or earlier), the first import after you upgrade records them. That run
adds a blocking dependency between two issues you already imported only if the
blocking issue changed in Beads. Later runs don't add the ones it skipped. Add
those with `kata edit <waiting> --blocked-by <blocker>`.

Earlier versions of Kata imported every dependency as a `blocks` link, so an
epic could block its own children. To correct a project imported that way,
upgrade Kata, including the daemon, and run the import again from the same Beads
workspace. It replaces the wrong `blocks` links with `parent` or `related` links.

Issues imported by an earlier Kata version may have the Beads creator as owner
instead of the assignee. After v0.28.0 or older, the first import with a newer
version corrects only issues that changed in Beads and have an assignee. Others
stay wrong until their assignee changes in Beads, so check owners and fix them
with `kata assign <issue-ref> <owner>` or `kata unassign <issue-ref>`. Before
importing again, note links you removed, owners you set, and claims in Kata, and
redo them afterwards. The import can undo them on issues that changed in Beads,
or on unchanged ones last imported by a development build made after v0.28.0.

## Not the same as a kata backup

`kata import --source-format beads` is a migration path. The plain
`kata import --input <file> --target <db>` command is unrelated: it rebuilds a
Kata database from a Kata JSONL export, covered in
[Backup and restore](../operations/backup-restore.md).

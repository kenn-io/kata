---
title: Apple Reminders sync
description: Mirror one macOS Apple Reminders list into Kata with optional non-recurring completion, reopen, and publication recovery.
last_edited: 2026-12-19
---

# Apple Reminders sync

Apple Reminders sync mirrors one selected Reminders list into one Kata project.
It is a Mac-local integration: the Kata daemon invokes a small EventKit helper
on the same logged-in Mac, so no Apple credential, network account, or hosted
connector is involved. The daemon polls every five minutes by default.

By default, status flows from Reminders into Kata. With
`--status-sync=two-way`, an explicit close or reopen of an imported,
non-recurring Kata issue is sent to the matching Reminders item and verified by
reading that item back. Titles, notes, dates, and priority remain
Reminders-owned and flow inward only.

## Install the Mac helper

Reminders sync requires macOS 14 or newer and a daemon running in the logged-in
user's macOS session. Kata release binaries do not include the Swift helper;
build and install it from a repository checkout on that Mac:

```sh
cd native/apple-reminders
make test
make install
```

`make install` installs the signed app bundle at
`~/.local/lib/kata/KataReminders.app` and its command entry point at
`~/.local/bin/kata-reminders`. The daemon must invoke that exact command path,
written as a fully expanded absolute path, rather than relying on an arbitrary
`PATH` entry:

Authorize the installed helper and discover the list IDs before configuring a
binding:

```sh
make authorize
make discover
```

Approve Reminders access for the helper in macOS System Settings when prompted.
`make discover` prints list names and opaque IDs; keep the ID for the intended
list. The helper never chooses a list by title during polling or writes.

Then configure the daemon with the helper path and the fail-closed allow-list:

```toml
[reminders_sync]
helper_path = "/Users/you/.local/bin/kata-reminders"
# Required: only these opaque EventKit list IDs may be bound.
allowed_list_ids = ["LIST_ID"]
```

Restart the daemon after changing its configuration. The helper requests
Reminders access only when you explicitly authorize it. Put the intended IDs in
`allowed_list_ids` before enabling sync, and only restart after saving that
configuration.

Return to the bound Kata workspace before running the sync commands below:

```sh
cd /path/to/your/bound-kata-workspace
```

If the permission was denied or revoked, open System Settings → Privacy &
Security → Reminders, allow the installed helper, and run `make authorize`
again. Do not copy Apple credentials into Kata configuration or the shell.

## Enable and operate

From a workspace bound to the Kata project, select a list by its opaque ID or
by an exact, case-sensitive name:

```sh
kata sync reminders enable --reminders-list LIST_ID
# Or, when the name is unique:
kata sync reminders enable --list-name 'Work'

kata sync reminders once
kata sync reminders status
kata --agent sync reminders status
kata --json sync reminders status
kata sync reminders disable
```

The first enable needs exactly one locator. `--reminders-list` is the durable
identity and is preferred; `--list-name` is a setup convenience. The daemon
resolves a name only when selecting the source, rejects no-match and ambiguous
names, and stores the resulting opaque ID. A later enable may omit the locator;
the saved list identity cannot be changed by re-enabling. Use a different Kata
project for a different Reminders list.

| Enable option | Behavior |
| --- | --- |
| `--reminders-list ID` | Opaque EventKit list ID; immutable after the first enable. |
| `--list-name NAME` | Exact, case-sensitive list name for initial discovery; rejected with `--reminders-list`. |
| `--status-sync one-way\|two-way` | Status direction; new bindings default to one-way and omission preserves the saved mode. |
| `--title-prefix=false` | Keep the Reminders title and add the source-managed `reminders` label instead of `[Reminders] `. |
| `--since DATE-OR-TIMESTAMP` | Import reminders updated after a UTC date or whole-second RFC3339 timestamp; pass an empty value to clear it. |
| `--interval DURATION-OR-SECONDS` | Poll interval of at least one second; the initial default is five minutes. |

Re-enabling keeps every option you omit, including the list identity, cutoff,
title presentation, status mode, and interval. A changed or cleared cutoff
resets content discovery; it never deletes already imported issues. `once`
requires an enabled binding and shares the daemon's durable claim with the
scheduled worker. Disable pauses polling and keeps mappings and pending status
intent for a later re-enable.

## Imported fields and ownership

Each reminder keeps its opaque native ID under the selected list source. The
import includes:

| Reminders value | Kata issue |
| --- | --- |
| Title | `[Reminders] Original title`, or the original title with prefixing disabled. |
| Notes | Imported body text, with source attribution and available dates/priority. |
| Due and start dates | Displayed in the imported body; Kata does not create a local schedule. |
| Priority | Preserved in the imported body and mapped to the closest Kata priority where supported. |
| Completed | Open or closed with reason `done`. |

The next complete, valid snapshot can refresh source-owned content. Local edits
to fields that Reminders does not provide remain local. Native IDs, not titles,
anchor mappings: renaming a reminder in Apple Reminders updates the existing
Kata issue's source-owned title on the next complete snapshot; it does not
create a second issue. A failed, denied, or partial snapshot is an error, never
an empty collection: Kata does not delete, close, or recreate local issues
because a list could not be read. If an item disappears or cannot be read, its
existing issue and mapping remain untouched for manual resolution.

## Two-way status

Opt in explicitly:

```sh
kata sync reminders enable --status-sync=two-way
```

Only explicit local close and reopen actions accepted while two-way mode is
active are sent to Reminders; enabling the mode does not bulk-write existing
local states. Each write targets the saved list and reminder ID, checks that
the list is still writable, and reads the exact item back before acknowledging
the event. Imported status changes do not echo back to Reminders.

Recurring reminders are readable but never receive a completion or reopen
write, because completing an occurrence can advance or create another
occurrence. Complete recurring reminders in Apple Reminders. Read-only lists,
missing items, revoked permission, and ambiguous helper results keep local
intent pending and appear in `kata sync reminders status`; they never trigger a
blind retry or a destructive fallback. Switching back to one-way cancels
pending outbound status writes.

## Publish and recover a native reminder

With an enabled writable binding, publish one open native Kata issue into the
selected list:

```sh
kata sync reminders publish abc4
kata sync reminders status
```

Publication sends only the initial title and body and then attaches the native
reminder's opaque ID to the original Kata issue. Subsequent sync imports the
same item; it does not create a second binding or make arbitrary local edits
into outbound field updates. The helper verifies the created reminder by
reading it back. Publication does not support recurring reminders, deletion,
or a second list.

If a create response is uncertain, do not retry the create immediately. Run
`kata sync reminders status` and let an in-flight `dispatching` request and its
retained claim finish first; recovery can be blocked for up to 30 minutes while
that claim is held. Once no claim is pending, inspect the selected list locally
before choosing adoption or resolution.

To find the exact native ID without writing a snapshot to disk or exposing
notes, send one bounded snapshot request to the installed helper and print only
ID, title, and completion state. This is a local macOS command; do not paste
the raw response into an issue, log, or chat:

```zsh
read -r 'LIST_ID?Selected list ID: '
jq -n --arg list_id "$LIST_ID" \
  '{version:1,action:"snapshot",list_id:$list_id}' |
  /Users/you/.local/bin/kata-reminders |
  jq -r '
    if (.ok != true or .complete != true) then
      error("snapshot failed or was incomplete")
    else
      .reminders[] | [.id, .title, .completed] | @tsv
    end'
unset LIST_ID
```

Match the title locally and use the corresponding opaque ID. If more than one
row matches, do not guess; inspect the selected list in Apple Reminders and
choose an unambiguous item. Attach a confirmed reminder without creating
another object with:

```sh
kata sync reminders publish abc4 --adopt REMINDER_ID
```

If inspection confirms no object was created, resolve the exact pending attempt:

```sh
kata sync reminders publish abc4 \
  --resolve-not-created --attempt ATTEMPT_UID \
  --message 'Inspected the selected list; no reminder was created.'
```

`--adopt` never creates a reminder and must identify an item in the selected
list. Adoption and resolution are mutually exclusive. The recovery commands
can run while the binding is disabled; see the [publication recovery
reference](../reference/cli.md#recover-an-uncertain-result) for the shared
attempt rules.

## Recovery and limits

Start with:

```sh
kata sync reminders status
kata sync reminders once
```

For `permission_denied`, restore the helper's Reminders permission in System
Settings and run `make authorize`. For `unavailable`, confirm that the daemon
is running in the logged-in Mac session, that `helper_path` points to the
installed helper, and that the helper bundle was not moved without reinstalling
it. For `list_not_found`, use `make discover`, compare the opaque ID, and
re-enable the binding only after confirming that the intended list was not
recreated under a new ID. If the allow-list blocks the selected list, add the
exact ID to `allowed_list_ids` and restart the daemon before enabling it.

Kata fails closed on malformed or incomplete helper responses, duplicate or
invalid IDs, oversized text, partial scans, and read/write timeouts. It keeps
the last successful checkpoint and imported issues while recording a sanitized
error. Resolve the underlying permission, list, or helper problem and rerun
`once`; do not delete the binding to force a retry. A JSONL restore disables the
binding and clears private native observations, so install and authorize the
helper, verify the selected list, and re-enable locally after restoring.

Reminders sync is local to the Mac daemon. A Linux daemon, a federation spoke,
and a remote hub cannot invoke the helper; configure the binding on the Mac
daemon that owns the project and let ordinary federation replicate the imported
Kata issues. Do not pass Apple data or credentials to a remote daemon.

The repository and CLI tests use synthetic EventKit/helper fixtures only. They
never read a personal Reminders database or run the helper against a real
account. Keep a disposable list for any manual macOS authorization smoke test.

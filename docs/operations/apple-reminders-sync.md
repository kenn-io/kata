---
title: Apple Reminders sync
description: Mirror one macOS Apple Reminders list into Kata with optional non-recurring completion, reopen, and publication recovery.
last_edited: 2026-12-24
---

# Apple Reminders sync

Apple Reminders sync mirrors one selected list into one Kata project through
direct EventKit calls. The daemon requires macOS 14 or newer and a build with
`CGO_ENABLED=1`. From a Kata source checkout, `make homebrew` builds a compatible
binary. See [Building packages](../development/packaging.md#building-packages).

## Get started on a Mac

Start the cgo-enabled daemon locally. From an existing Kata project, run

```sh
kata sync apple-reminders enable --list-name "Work"
```

Only a local owner enabling sync can trigger the standard macOS Reminders
permission request; background sync never prompts. If denied or revoked, go to
System Settings > Privacy & Security > Reminders, turn on the app macOS lists
as requesting access (for example, Kata or the terminal), and retry.

When the daemon requires token identity, use an unscoped user token with write
access from the local Mac. The bootstrap token cannot perform attributed writes.

Run the first enable from Terminal in the logged-in macOS session and the local
daemon from that same session. macOS may list the launching app under Privacy &
Security > Reminders; host or background-service launches are not guaranteed to
prompt.

No extra installation or credential is required. Names are exact and
case-sensitive; use `--list-id LIST_ID` for a known ID. Kata saves it and
will not retarget the binding later.

## Optional list scope

The daemon configuration can restrict which opaque list IDs a binding may use:

```toml
[apple_reminders_sync]
allowed_list_ids = ["LIST_ID"]
```

`allowed_list_ids` is optional. An omitted key (nil) leaves list access
unrestricted; an explicit empty array (`[]`) denies every list; a non-empty
array permits only its listed IDs. This is the only Reminders setting and it
contains no credentials.

## Operate and recover

```sh
kata sync apple-reminders once
kata sync apple-reminders status
kata sync apple-reminders publish abc4
kata sync apple-reminders publish abc4 --adopt REMINDER_ID
kata sync apple-reminders publish abc4 --resolve-not-created --attempt ATTEMPT_UID \
  --message 'Inspected the selected list; no reminder was created.'
kata sync apple-reminders disable
```

One-way import is the default. `--status-sync=two-way` sends only explicit
close or reopen events for mapped, non-recurring reminders and verifies the
result. Titles, notes, dates, and priority remain incoming-only; recurring
reminders are readable but never receive completion writes. Publication sends
only the initial title and body, and `--adopt` recovers an already-created item
after an uncertain result.

## Repeating reminders

Complete repeating items in Apple Reminders. [EventKit exposes the first
incomplete occurrence](https://developer.apple.com/documentation/eventkit/creating-a-recurring-event).
Kata shows the repeat interval for simple rules and marks more complex
schedules as custom. Apple decides when the next occurrence is due. Kata
doesn't create a second schedule with cron or `kata schedule --repeat`.

For example, if you finish Monday's task on your phone and Apple returns
Tuesday's open task under the same ID, Kata updates the existing issue.
A changed due date (or start date when there's no due date) counts as a new
observation even if both polls saw an open reminder. Rescheduling can have
the same effect. A different Apple ID gets its own issue. If Apple exposes a
completed copy with a new ID and no repeat rule, it appears as a separate
closed issue and follows normal non-repeating status rules. Kata never infers
completion from a missing item or joins two reminders by title.

In two-way mode, closing or reopening a repeating item in Kata leaves Apple
unchanged. The next successful status read restores Apple's state in Kata.
In one-way mode, a local status change stays until Apple reports a change
in completion or occurrence.

## Recovery

Kata fails closed on denied permission, incomplete scans, invalid or duplicate
IDs, timeouts, missing items, and read-only lists. It keeps the last successful
checkpoint and existing mappings; it never treats a failed scan as empty or
deletes local issues. Start recovery with `status` and `once`, then fix the
permission or list and retry. A recreated list has a new source identity and
must be enabled in a different Kata project. For uncertain publication, inspect
the list locally before choosing `--adopt` or `--resolve-not-created`; see the
[publication recovery reference](../reference/cli.md#recover-an-uncertain-result).

The daemon must run on the Mac that owns the project. A Linux daemon,
federation spoke, or remote hub cannot access Apple Reminders; only the
imported Kata issues can be replicated. Background failures are reported in
binding status rather than prompting for OS access.

Optional disposable-list smoke check: run first enable from Terminal, accept
any prompt, restart the daemon in that session, then run `once` and `status`.

## Tests and privacy

Repository and CLI tests use fake EventKit sessions only; they never read a
personal database, contact Apple, or request real access. Use a disposable list
for any manual macOS permission smoke test.

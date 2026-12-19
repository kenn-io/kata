# Kata Apple Reminders helper

This directory builds the macOS 14+ native process that gives Kata access to
Apple Reminders through EventKit. It is deliberately a small, stdin/stdout
JSON process: Kata owns polling, bindings and retries, while this process owns
TCC authorization and exact EventKit list/item checks.

## Build and install

From this directory on macOS 14 or newer:

```sh
make test
make install
```

The install target creates and ad-hoc signs
`~/.local/lib/kata/KataReminders.app`, then places the command-line entry point
at `~/.local/bin/kata-reminders`. The app bundle contains
`NSRemindersUsageDescription`, so the first explicit authorization request can
show the macOS Reminders permission prompt. The Go daemon should invoke the
installed command path, not a binary from an arbitrary `PATH` entry.

This slice is source-build only: it does not add the helper to Kata's Go
release archive or Homebrew formula. Build and install it from a checkout on
the Mac that runs the daemon. To verify the install layout without invoking
EventKit or touching Reminders, run `make verify-install`; it uses a temporary
installation directory and checks the bundle, usage description, symlink, and
signature.

Run authorization and list discovery during local setup:

```sh
make authorize
make discover
```

Those are the only operations that should be used to choose a list. Polling
and writes use the opaque list ID returned by `discover`; the helper never
selects a list by its title.

## Protocol

Each invocation reads one JSON object from stdin and writes one JSON object to
stdout. It exits non-zero with the same structured error on failure. Error
messages are fixed and do not include reminder titles, notes, or EventKit
diagnostics.

Local setup actions:

```json
{"version":1,"action":"authorize"}
{"version":1,"action":"lists"}
```

Runtime actions:

```json
{"version":1,"action":"snapshot","list_id":"LIST_ID"}
{"version":1,"action":"get","list_id":"LIST_ID","reminder_id":"REMINDER_ID"}
{"version":1,"action":"set_completed","list_id":"LIST_ID","reminder_id":"REMINDER_ID","completed":true}
{"version":1,"action":"create","list_id":"LIST_ID","title":"Title","notes":"Body"}
```

Snapshots and `get` return `list`, `complete:true`, and a `reminders` array;
`get`, `set_completed`, and `create` return an array containing the exact
verified item. Completion writes reject recurring reminders, require the
selected list to still allow modifications, and read the item back by its
opaque ID before reporting success. The native tests use only synthetic
fixtures; they never query a real account or display a permission prompt.

---
title: GitLab sync
description: Mirror GitLab issues, notes, and task parents into Kata, with optional two-way close and reopen, host-scoped credentials, and recovery.
last_edited: 2026-12-24
---

# GitLab sync

GitLab sync mirrors one GitLab project's issues, user notes, and task parent
links into native Kata issues, comments, and parent links. Status syncs one way
from GitLab by default. If you opt into two-way status, Kata sends your explicit
local close and reopen actions back to GitLab. Titles, descriptions, notes,
labels, and relationships still flow inward only, and Kata never creates GitLab
issues.

GitLab sync runs on the same shared issue sync runner, storage, cursor, and
status machinery as [GitHub sync](github-sync.md). The commands, presentation
options, cutoff, and two-way rules match.

## Requirements

The daemon makes every GitLab request and resolves credentials on the daemon
host. It trusts `gitlab.com` by default. For a self-managed instance, list each
exact host, with an optional port, in `KATA_GITLAB_SYNC_ALLOWED_HOSTS` on the
daemon host. The allow-list gates remote inference, API requests, and
credential egress:

```sh
export KATA_GITLAB_SYNC_ALLOWED_HOSTS=gitlab.example
```

Kata uses the API at `https://<host>/api/v4` and `https://<host>/api/graphql`.
It does not support GitLab instances served under a relative URL path.

Credentials resolve per binding host, in this order:

1. The explicit environment token. Kata reads `KATA_GITLAB_TOKEN` by default,
   and only for the host named by `[gitlab_sync].token_host`, which defaults to
   `gitlab.com`. The token never reaches any other host.
2. The `glab` credential stored for the exact binding host. Kata runs
   `glab config get token --host <host> -g` from an empty temporary directory,
   so repository-local glab configuration cannot apply. glab gets only the
   environment it needs to find its global config and reach the network:
   `PATH`, home and config directories, `GLAB_CONFIG_DIR`, `GITLAB_CLIENT_ID`,
   proxy and CA settings, and locale. Kata drops every other variable,
   including `GITLAB_TOKEN`, which glab returns for every host, and
   `GITLAB_API_HOST`, which redirects glab's API calls.
   For an OAuth login, Kata first runs `glab auth status --hostname <host>`,
   which refreshes an expiring token at `https://<host>/oauth/token` and then
   calls glab's configured API endpoint with it. Kata runs that probe only when
   glab's `api_host` for the host is unset or the host itself and its
   `api_protocol` is `https`. Otherwise credential resolution fails and names
   the setting. Use the environment token for such a host, or fix its glab
   config.

```toml
[gitlab_sync]
token_env = "EXAMPLE_GITLAB_TOKEN"
token_host = "gitlab.example"
```

One-way sync needs `read_api`. Two-way status needs `api`, because GitLab has
no narrower write scope for issues. Kata sends tokens as
`Authorization: Bearer`, never follows redirects, and refuses any request
outside the bound project's API paths before the token is attached. Errors
from REST, GraphQL, and the transport remove the exact credential, including
OAuth tokens with no recognizable prefix, before Kata returns or stores them.

Binding config never holds credentials. A remote client can run `kata sync
gitlab enable`, but validation and polling succeed only when the daemon host has
a credential for the binding host.

## Enable sync

From a workspace bound to your Kata project, enable sync with a project path:

```sh
kata sync gitlab enable --repo example-group/example-project --interval 5m
```

Nested groups work as written:

```sh
kata sync gitlab enable \
  --host gitlab.example \
  --repo example-group/sub-group/example-project
```

If you omit `--repo` on re-enable, Kata keeps the saved project, even when a
git alias still names an old path. At first enable, Kata infers the project
from the workspace's single GitLab git alias. The daemon resolves the path to
GitLab's numeric project ID and binds to that ID. Later requests address the
project by ID, so a rename or transfer keeps working: Kata refreshes the
displayed path on the next run. The source key is
`gitlab:<host>:<project-id>`, and it cannot change. To sync a different
project, use another Kata project.

Re-enable keeps every option you omit: status mode, title prefix, cutoff, and
interval. Pass `--since=` to clear a cutoff.

### Presentation

By default, imported titles carry the GitLab issue number:

```text
[GitLab #123] Original issue title
```

Pass `--title-prefix=false` to keep exact GitLab titles and add the plain
`gitlab` label instead. Changing the setting refreshes source-owned titles and
the source tag under the same ownership rules as GitHub sync.

### Limit imported history

```sh
kata sync gitlab enable --repo example-group/example-project --since 2026-01-01
```

`--since` accepts `YYYY-MM-DD` (midnight UTC) or a whole-second RFC3339 time.
Kata imports issues whose GitLab `updated_at` is strictly after the cutoff. The
request uses the later of the cutoff and the cursor minus a two-minute overlap.
Changing or clearing the cutoff resets the cursor and fetches eligible history
again. Narrowing it never deletes imported issues.

### Two-way status

```sh
kata sync gitlab enable --repo example-group/example-project --status-sync=two-way
```

Two-way status sends your explicit Kata close and reopen actions as GitLab
`state_event=close` or `reopen`, then verifies the result with a fresh read.
Enabling it does not push historical local closures. Pending local intent wins
until Kata verifies delivery or you record a newer local action. A delivery
acknowledgement keeps Kata's close reason and evidence. GitLab has no close
reason, so an upstream closure imports as `done`.

Each run reads up to 100 mapped issues in one `iids[]` request, and falls back
to single reads for anything the batch did not return. Status reads need a
verified issue locator, the project iid. Kata records it from every content
fetch and backfills it with a bounded scan of 100 issues per run. A write whose
outcome is unknown, such as a 5xx after the request was sent, is never retried
blindly. The binding stays claimed until the stale-claim timeout, and the next
pass re-reads GitLab before deciding to send again.

`disable` pauses imports and status writes and keeps pending intent. Switching
to `--status-sync=one-way` cancels pending intent, and switching back does not
replay historical actions.

## Run and inspect

```sh
kata sync gitlab once
kata sync gitlab status
kata sync gitlab disable
```

`once` requires an enabled binding and shares the in-flight guard with polling.
`status` shows the host, project path, project ID, interval, cutoff, status
mode, pending status count, timestamps, and the last successful run's totals.
While a run is active, status reports live progress through the `project`,
`issues`, `parents`, `comments`, `importing`, and `finalizing` phases.

A second `once` with no upstream change creates and updates nothing. It counts
as unchanged only the issues inside the two-minute cursor overlap, or every
eligible issue during a parent rescan.

## What GitLab sync imports

- Every issue-type work item the Issues API lists, including tasks and
  incidents, except confidential issues;
- title, description, open or closed state, labels (scoped labels keep `::`),
  first assignee as owner, author, timestamps, and close time;
- user notes on changed issues, in creation order;
- parent links for children whose GitLab hierarchy parent is in the same
  project, such as a task under an issue.

It does not import:

- confidential issues or internal notes;
- system notes, such as label, assignee, or state activity;
- epics or any parent outside the bound project, such as an epic parent or a
  cross-project parent. Kata keeps an existing parent link instead of deleting
  it;
- edited or deleted notes after their first import, deleted or moved issues, or
  merge requests. If an issue is moved to another GitLab project after it was
  already imported, Kata leaves the task open instead of closing it as done,
  posts a comment noting the move, and stops syncing its status to GitLab;
- any Kata title, body, comment, label, or relationship write back to GitLab.

Only the first assignee maps to the Kata owner.

Labels with non-English letters get a short code, as described in
[Todoist sync](todoist-sync.md#field-ownership-and-completion).

## Ownership and hierarchy

GitLab owns the title, description, labels, owner, imported notes, and
GitLab-sourced parent links. Local edits to those fields stay local. A GitLab
parent never overwrites a local parent you set outside sync.

If a GitLab parent would form a cycle with parents already in Kata, sync skips
that link and imports everything else. The daemon log names the issue and the
skipped parent, and so does `kata sync gitlab once` when its run reads that
parent. After you remove the conflicting parent in Kata, the next parent rescan
adds the GitLab one.

Kata compares the title, description, labels, first assignee, and one-way status with the last values it saw in GitLab. A field you changed only in Kata keeps your value. A local comment or label doesn't block a GitLab edit or close. If both sides change the same field, GitLab wins, except that a reopen in Kata made after GitLab closed the issue keeps the issue open. GitLab sync sends no priority, so a priority you set in Kata stays.

After upgrading to schema 67, one sync that finds an issue unchanged saves GitLab's current values, so the next GitLab update keeps your edits to fields it didn't change. If the first sync already finds a newer version, that version supplies the title, description, labels, first assignee, and one-way status, and can replace local edits to them. The rescan that runs every 24 hours covers issues that haven't changed recently.

Kata reads parents through GraphQL `workItems(iids:)` and its hierarchy widget,
in batches of at most 100 issues. GitLab does not advance a child's
`updated_at` when only its parent changes, so an incremental run cannot see that
change. Kata therefore runs a full parent rescan on the first run and then once
every 24 hours. The rescan lists every eligible issue and reads its parent. It
fetches notes for issues changed since the cursor, and for any issue newer than
the version Kata last imported. That recovers notes an incremental run missed
when GitLab pagination shifted. The rescan never resets the content cursor. A parent-only change can take up to 24 hours to appear, or
sooner if either issue changes for another reason. A failed rescan retries on
the next run.

On an older self-managed instance without the work item hierarchy, Kata logs a
warning, keeps existing parent links, and continues.

## Federation and restore

Run GitLab sync on a federation hub, not on a spoke. Kata rejects direct sync on
an enabled spoke. JSONL restore imports bindings disabled; configure the new
daemon host's credentials before you re-enable.

## Disposable validation run

Test against a real project without touching your daemon database:

```sh
(
  validation_home="$(mktemp -d)"
  validation_ws="$(mktemp -d)"
  export KATA_HOME="$validation_home"
  unset KATA_SERVER KATA_DB KATA_DSN

  cd "$validation_ws"
  kata init --project gitlab-sync-validation
  kata sync gitlab enable --repo example-group/example-project --interval 24h
  kata sync gitlab once
  kata sync gitlab once
  kata sync gitlab status --json
  kata list --status all --limit 20
)
```

The second `once` should report `created=0 updated=0`. Duplicates or updates
there point at an identity or cursor problem.

## Troubleshooting

If enable or sync reports missing credentials, check the chain on the daemon
host:

```sh
test -n "$KATA_GITLAB_TOKEN"
glab auth status --hostname gitlab.com
```

For a self-managed host, confirm the host is in
`KATA_GITLAB_SYNC_ALLOWED_HOSTS` and that `[gitlab_sync].token_host` matches it
exactly, or run `glab auth login --hostname <host>`. The default
`KATA_GITLAB_TOKEN` is scoped to `gitlab.com` on purpose.

An error containing `redirect refused` means the API answered with a redirect,
which usually points at the wrong host or a relative URL root. Kata does not
follow redirects with credentials.

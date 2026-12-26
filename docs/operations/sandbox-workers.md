---
title: Give sandbox workers access
description: Choose what a temporary worker can reach, then issue, check, replace and revoke its credential.
last_edited: 2026-12-26
---

# Give sandbox workers access

Use this guide when temporary workers, such as test VMs, need Kata.

## Choose before enrolling

| The worker needs | Give it | What it can reach | What remains afterward |
| --- | --- | --- | --- |
| One assignment, online | An issue-scoped token | One issue and its current descendants | Any team membership you added, and copied data |
| Ordinary work across a project, online | An account token | Every project its actor can see | The actor's team memberships, and copied data |
| A copy that works offline | A separate federation enrollment | The whole project | The enrollment until you revoke it, and the copy until you erase it |

`--project` selects a project; it does not restrict what a token can reach.

For 500 VMs with one failing case each, create one issue per case and one
issue-scoped token per VM. A token for the batch's parent would show every VM
all 500.

## Issue one assignment

Run these steps on the hub that owns the project, in
[identity mode](https://katatracker.com/docs/operations/remote-daemon/#identity-tokens),
with its bootstrap token.

1. Pick the worker's own case as the root. Read its descendants, comments and
   attachments first, because the worker can read them too.
2. Record the root's `issue.uid` and `issue.project_uid`:

    ```sh
    kata show example-project#abc4 --json
    ```

3. Issue the token. Give each case one actor and keep it when replacing the VM,
   so the replacement still owns the case's claim. Use a new name and file for
   each generation (such as `g1` below):

    ```sh
    install -d -m 700 /run/user/1000/kata-workers
    kata tokens create --actor case-a --name case-a-g1 \
      --issue example-project#abc4 --expires-in 4h \
      --token-file /run/user/1000/kata-workers/case-a-g1.token --json
    ```

4. Before delivery, compare `token.actor`, `token.scope.root_issue_uid`,
   `token.scope.project_uid`, and `token.expires_at` with what you intended. If
   any differ, revoke `token.id` and do not deliver the file.

If the project is restricted to teams, add `--team <team>` with a team that can
see the project. Without team membership, the worker gets `not_found` for its
own case. All of the actor's tokens share that membership, and it stays after
the tokens expire or are revoked, so remove it only when no other or replacement
token for that actor needs it.

The token follows current parent links: an issue moved under the root becomes
visible, and one moved out disappears. The worker can edit issues in that
subtree and create children with `--parent`. A lapsed claim or closed issue does
not end access.

The token does not limit the hub's Docbank vault: a worker that can edit its
issue can link and read files there. Use a hub whose vault holds only
[files the workers may see](https://katatracker.com/docs/guide/attachments/#configure-the-daemon).

The token does not limit the hub's
[file evidence folders](https://katatracker.com/docs/reference/configuration/#file-evidence)
either. A worker that can close an issue can cite any file under a folder in
`[file_evidence.sources]` and read its contents. Configure only folders that
every worker may read, or none.

## Deliver the token

Send the VM only its own token file. Have its launcher set `KATA_SERVER` to the
hub's exact address and give the file's contents to the Kata process alone:

```sh
token="$(tr -d '[:space:]' < /run/kata/token)" &&
  KATA_SERVER=https://daemon.example KATA_AUTH_TOKEN="${token:?}" \
  kata show example-project#abc4 --project example-project --json
```

Pass `--project example-project` on the worker's commands, or `create --parent`
fails in an unbound directory. The flag does not widen access.

Keep the token out of prompts, command arguments, logs, and VM images. If
startup fails, stop the worker and revoke its token; never fall back to another
token.

## Prove the boundary

Before starting the fleet, create two test cases, A and B, under one parent.
Issue a token for each and run these checks from the workers:

| Check | Expected result |
| --- | --- |
| Each worker shows its own root and creates a child under it | Both succeed, and the child's author is the worker's actor |
| Worker A shows B by ref | `issue_not_found` |
| Worker A searches for a word found only in B (confirm worker B finds it first) | Empty `results` |
| Worker A runs `kata tokens list` | `scoped_operation_forbidden` |
| You revoke A's token, then both workers repeat their first read | A gets `token_invalid`; B succeeds |
| A third token with a short `--expires-in` reads its root, then repeats the read after expiry | `token_invalid` |

A connection error, such as `daemon_unavailable`, proves nothing about access.

## Track, replace and tear down

Keep a fleet ledger with each token's ID, actor, name, root and project UIDs,
expiry, delivery and revocation status. Never record the token itself.

**Lost response.** Repeating `kata tokens create` can issue a second live token.
List the tokens and find each ID matching the name and actor:

```sh
kata tokens list --json
kata tokens revoke <token-id>
```

Revoke every match whose delivery you cannot confirm. Even if none matched, issue
a new generation with the same actor and a new name and file.

**Rotation.** Issue and check the next generation, deliver it, confirm that the
worker can read its root, then revoke the old token.

**Teardown.** Revoke the token even if the VM is already gone. Then remove its
staged files, mounts, disks, and snapshots. If you added a team and none of the
actor's other tokens still need it, run
`kata teams members remove <team> --actor <actor>`.

## Give ordinary project access

An account token reaches every project its actor can see, including each project
whose visibility is `all`. Check every project on the hub, then issue the token:

```sh
kata projects list --json
kata projects access show example-project --json
kata teams show reviewers --json
kata tokens create --actor reviewer-a --name reviewer-a --expires-in 4h --json
```

The `plaintext` field in the output is the secret. Keep it out of logs and
deliver it as above. Run `kata projects list --json` with that token to see its
reach, and revoke `token.id` at teardown.

Remove [team membership](https://katatracker.com/docs/operations/federation/#team-visibility)
separately, as in **Teardown** above, once none of the actor's tokens need it.

## Keep an offline copy

An enrollment copies the whole project, so it cannot isolate one case. First run
`kata federation enable example-project` on the hub with an account token; the
bootstrap token cannot enable federation. The `--actor` needs its own account
token and, on a team-restricted project, membership in a team that can see the
project.

1. From the coordinator, issue a read-only enrollment for the instance UID that
   `kata federation identity` prints on the VM. The default capabilities are
   `pull,push,lease`, so pass `pull` explicitly:

    ```sh
    kata federation enroll example-project --spoke-instance <instance-uid> \
      --hub-url https://daemon.example --hub-token-env HUB_ADMIN_TOKEN \
      --actor sandbox-reader --capabilities pull
    ```

    In identity mode, `HUB_ADMIN_TOKEN` holds the hub's bootstrap token.

2. Deliver the printed `kata federation join` command like a token. Because the
   join token is passed as a command argument, it can appear in process lists and
   shell history, so run the command on the VM with shell history off before its
   work starts.
3. Before going offline, make sure the project's issues have arrived. Changes are
   copied in order, so add a comment to one of the project's issues on the hub
   and wait until `kata show <issue>` on the VM lists it. The comment doesn't
   show that attached files have arrived, so download the ones the worker needs.
   `last_successful_sync_at` in `kata federation status --json` is not enough,
   because Kata sets it after every batch.

The enrollment outlives the account's tokens. On the hub, revoke the ID listed
for the VM's instance UID and project. That only stops sync, so erase the
VM's disks and snapshots.

```sh
kata federation enrollments list
kata federation revoke <enrollment-id>
```

When the hub account token of a
[two-way bridge](https://katatracker.com/docs/guide/project-relays/) expires,
sync stops, but the VM can still read and write its copy. Before replacing that
VM, [renew the credential and sync](https://katatracker.com/docs/guide/project-relays/#recover-or-disconnect).

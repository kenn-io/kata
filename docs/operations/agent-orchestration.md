---
title: Agent orchestration
description: Coordinate agent work through Kata issues, attention metadata, branches, and fan-out/join workflows.
last_edited: 2026-12-30
---

# Agent orchestration

Kata is a tracker, not an orchestrator. It does not create worktrees, launch
coding agents, or supervise processes. Instead, it gives you a durable board and
a small metadata convention that external tools use to coordinate agents around
a shared issue.

That boundary is intentional. Kata stores issue state, metadata, relationships,
and events, while launchers own worktrees, terminals, process supervision, and
branch lifecycle. If a dashboard needs mechanical lifecycle state such as
running, orphaned, or done, read it from the launcher or harness rather than
Kata metadata. If you want a delegated issue tree, model it with ordinary issue
relationships such as `--parent`, since there is no separate delegated-link
type.

Coordination uses the `work.*` metadata convention documented in the
[Metadata reference](../reference/metadata.md#orchestration-conventions-work-keys):

- `work.branch`: the git branch doing the work.
- `work.pr_url`: the issue's PR URL, still valid after close.
- `work.pr_state`: the last reported PR state,
  `open | merged | closed`.
- `work.attention`: `ok | needs-human | stuck`, the live signal about whether a
  human is wanted.
- `work.attention_msg`: a one-line current-state message.

All names in this guide are neutral placeholders: `spoke-project` is the Kata
project, `agent-a` is an actor, and `hub.example` and `daemon.example` are
daemon hosts.

Contract injection and attention tracking handle separate jobs.
`kata agent-contract-hook` emits the canonical Codex context directly, and you
can pass `--source ./agent-prompt.txt` to replace it with a local UTF-8 prompt
file. Relative paths must stay inside the current directory, so `..` paths and
symlink targets that escape it fail, while absolute paths use the specified
file. A missing file falls back to the default, and an empty file supplies an
empty prompt. The native multi-harness contract form accepts the same option. By
contrast, `kata attention-hook start|end` only tracks lifecycle metadata and has
no prompt-source option. Daemon event hooks in `hooks.toml` are independent of
both.

## Roles

**Launcher.** The tool that starts a coding-agent session. It owns
`work.branch`, creates the tracking issue, stamps `work.branch` with the branch
it checked out for the session, and installs the harness hooks that keep
attention truthful. Commands: `kata create --meta work.branch=...`,
`kata meta set <ref> work.branch ...`.

**Working agent.** The coding agent running in the worktree. It signals its own
live state on the issue by writing the attention pair for mid-session events,
raising `stuck` when it cannot proceed, `needs-human` when it wants review, and
clearing back to `ok`. Commands: `kata meta set <ref> work.attention ...`.

**Coordinator.** A delegating agent or a human dashboard that follows one or
more tracking issues and reacts when they need attention or close. It reads
`work.*` and never writes it. Commands: `kata wait`,
`kata list --meta work.attention=...`, `kata events --tail`.

**Merge automation.** The pipeline that verifies finished work and closes the
tracking issue with evidence. It reads `work.branch` to know what to merge and
closes the issue without resetting `work.*`. Commands: `kata show <ref>`,
`kata close <ref> --done --commit <sha>`.

## Launch: create the tracking issue

Have your launcher create one tracking issue per agent session and bind the
branch at creation. Include an idempotency key so a retried launch does not
create a duplicate issue:

```sh
kata create "implement widget export" \
  --meta work.branch=agent/widget-export \
  --idempotency-key launch-agent-a-widget-export
```

`--meta` takes string values only, which is all `work.branch` needs. Capture the
returned issue ref (for example `example-project#abc4`) and launch `agent-a` on the
`agent/widget-export` branch. If the launcher creates the issue before checking
out the branch, run `kata meta set abc4 work.branch agent/widget-export`
afterward; it is equivalent and safe to retry.

## Keep attention truthful with hooks

To load the contract in every session, run
[`kata agent-hook install --all`](../workflows/agents.md#contract-in-every-session).
The [agent-hook reference](../reference/cli.md#agent-hook) covers user contract
hooks and attention bundles in user or project scope. The installer adds the
available attention hooks by default (use `--contract-only` or
`--attention=false` for contracts only, or `--contract=false` for
attention-only hooks when another tool supplies the contract), and the launcher
must provide the tracked issue in `KATA_REF`.

Do not rely on the agent remembering to update attention on its own. Agents
forget to clear or raise it, and an issue stuck at a stale `ok` is worse than no
signal. Instead, have the launcher install harness hooks so the attention pair
reflects reality even when the agent says nothing.

Wire two launcher-installed generic shell hooks around the session, a session-start hook and a
stop/idle hook. Any coding-agent harness that can run a command at those points
works.

Use the session-start hook to mark the issue in progress and healthy:

```sh
# runs when the agent session starts
kata meta set "$KATA_REF" work.attention ok
```

Use the stop/idle hook to raise `needs-human` if the session ends and the agent
never cleared to a terminal state, so the issue does not silently go quiet:

```sh
# runs when the agent session stops or goes idle
current=$(kata meta get "$KATA_REF" work.attention --json | jq -r '.value')
if [ "$current" = "ok" ]; then
  kata meta set "$KATA_REF" work.attention needs-human
  kata meta set "$KATA_REF" work.attention_msg "session ended without hand-off"
fi
```

Here `$KATA_REF` is the tracking issue ref that the launcher passes into the
hook environment.

On top of that default wiring, the agent writes mid-session signals that hooks
cannot see, because it knows it is stuck long before the session stops:

```sh
kata meta set abc4 work.attention stuck
kata meta set abc4 work.attention_msg "auth library has no async API; need a decision"
```

Hooks and self-assertion complement each other. Hooks provide the floor that
guarantees a truthful terminal signal, while self-assertion adds the
finer-grained live signal. Both write the same two keys, and because attention
is last-write-wins by design, coordinators see whichever ran most recently.

For Claude Code workspaces, `kata init --with-hooks` additively installs two
command hooks in `.claude/settings.json`. `SessionStart` runs
`kata attention-hook start` for new, resumed, and cleared sessions (not context
compaction), and `SessionEnd` runs `kata attention-hook end` only for terminal
exits rather than clear or resume transitions. Both use the launcher-provided
`KATA_REF` and intentionally do nothing when it is absent. Because the hook
logic lives in the installed `kata` binary, the approved command does not
delegate to a repository script whose contents can change independently.
Re-running the command is a no-op, and Kata refuses symlinked `.claude` or
`settings.json` paths. Kit's shared agent-hook manager owns the additive config
mutation and preserves unrelated hook entries.

For Codex CLI workspaces, `kata init --with-codex-hooks` installs attention
hooks and, when needed, contract `SessionStart` hooks in `.codex/hooks.json`.
The contract hook injects the canonical marker-free agent briefing through
`kata agent-contract-hook` on startup, resume, clear, fork, and context compaction.
The attention hook runs `kata attention-hook start` on startup, resume, clear,
and fork, but not compaction, using the same launcher-provided `KATA_REF` and
command as the Claude Code wiring. Codex prompts you to trust project-layer
hooks the first time it loads them, so expect one interactive confirmation on
first run. Re-running the command is a no-op, and Kata refuses symlinked
`.codex` or `hooks.json` paths. If `.codex/config.toml` already defines a
`[hooks]` table, the command prints a non-fatal warning that Codex loads both
files' hooks together.

When a user contract hook already supplies the briefing, `kata init` skips the
workspace contract and removes an untracked duplicate. Tracked workspace hook
files keep both hooks for teammates without a user hook. The normal attention
entry keeps its trust key, and `kata init` warns when removing a duplicate
shifts surviving hooks and requires re-trust through `/hooks`. If you remove the
user hook, re-run `kata init --with-codex-hooks` to restore workspace contract injection. See the
[init reference](../reference/cli.md#workspace-initialization) for ownership,
config selection, and the tracked-file exception.

The Codex init flag now installs `kata attention-hook end` on genuine native
SessionEnd, while existing start commands retain their trust identities. For
session-aware ownership fencing, run
`kata agent-hook install codex --scope project --attention` or
`kata init --with-agent-hooks codex`.

Older runtimes and targets without native terminal events need launcher cleanup.
Use one tracked session per issue with the compatible bare-hook wrapper, run
cleanup synchronously in an `EXIT` trap, and propagate the agent's exit status.
Native hook failures stay silent, and abrupt launcher death cannot execute a
trap. Amp, OpenCode, ZCode, and Antigravity can supply their native start half.
Antigravity also needs launcher start when resuming with `--conversation`,
because `SessionStart` does not fire on resume. For example:
```sh
export KATA_REF=abc4
kata attention-hook start
trap 'status=$?; kata attention-hook end; exit "$status"' EXIT
codex ...
```

## Coordinate: wait and dashboards

A delegating coordinator joins on sub-tasks with `kata wait`. For example, you
can launch two sub-tasks and then block until either needs attention:

```sh
# fan out (--json output carries the new ref at .issue.short_id)
a=$(kata create "port the parser"  --meta work.branch=agent/parser \
      --idempotency-key sub-parser  --json | jq -r '.issue.short_id')
b=$(kata create "port the emitter" --meta work.branch=agent/emitter \
      --idempotency-key sub-emitter --json | jq -r '.issue.short_id')
# ... launch agents on those branches ...

# join: return as soon as either sub-task needs a human or closes
kata wait "$a" "$b" --until attention --any
```

`--until attention` matches either `needs-human` or `stuck`, and in attention
modes a close also completes the wait. Because the reported reason distinguishes
a close from an attention change, the coordinator can branch on it. By default,
`--until closed` with `--all` blocks until Kata has seen every named issue
closed, even if one has since reopened. Before starting work that depends on
all of them, such as a release, use `kata wait "$a" "$b" --recheck`. It rereads
closed issues on every poll and succeeds only when one pass finds them all
closed. See [Coordination and wait](../reference/cli.md#coordination-and-wait).

Pass `--timeout <dur>` to exit with a dedicated nonzero code so a wrapper can tell a
timeout from a satisfied wait. That timeout is the wall-clock budget for the
whole command, including project and ref resolution and polling. `kata wait`
performs read-only state polling (default `--poll-interval 2s`).

For a human dashboard, poll the same convention with `kata list` or follow the
event stream:

```sh
kata list --meta work.attention=needs-human
kata list --meta work.attention=stuck
kata events --tail
```

`kata list --meta` is scoped to the selected project by default; add `--all` to
filter across every active project, for example
`kata list --meta work.attention=stuck --all`. A dashboard that spans projects
can use `--all`, poll each project separately, or follow the event stream and
maintain its own cross-project view.

The `issue.metadata_updated` events carry per-key before and after diffs, so a
dashboard sees exactly when an attention level changes.

## Record and check PR state

Have one writer that already has forge credentials report the PR state. This
can be a CI step, a daemon hook, a cron job, or the launcher. When opening a PR,
record `open` alongside its URL, including for drafts and PRs in a merge queue.
After verifying a merge, record `merged`; use `closed` for a PR closed without
merging. The designated writer can refresh
`work.pr_state` even after the issue closes. Find linked PRs to refresh with
`kata list --status all --meta work.pr_url --limit 0`. This includes PRs with
no recorded state and closed PRs that may have reopened. Agents otherwise treat
`work.*` as read-only on closed issues.

Replace `work.pr_url` and `work.pr_state` in one metadata patch.

```sh
kata meta set abc4 --meta work.pr_url=https://example.com/pull/2 --meta work.pr_state=open
```

With separate commands, clear the state before replacing the URL so a failed
update cannot leave the previous PR's state on the new link.

Find closed issues whose PR was last reported open, or open issues whose PR
merged or closed without merging. Each `--meta` filter matches one value, so
run one command per state.

```sh
kata list --status closed --meta work.pr_state=open
kata list --status open --meta work.pr_state=merged
kata list --status open --meta work.pr_state=closed
```

Check for stale values before acting. Kata never polls the forge or closes
an issue based on PR state.

## Merge: verify and close

Merge automation reads `work.branch` to know what to integrate, verifies the
work, and closes the tracking issue with typed evidence:

```sh
meta=$(kata meta get abc4 work.branch --json) || exit
branch=$(printf '%s\n' "$meta" | jq -r '.value | select(. != null)')   # "agent/widget-export"
[ -n "$branch" ] || { echo "abc4 has no work.branch" >&2; exit 1; }
# ... merge and verify the branch ...
kata meta set abc4 work.pr_state merged || exit
kata close abc4 --done \
  --message "Merged widget export; export round-trips and unit tests pass." \
  --pr <url>
```

Closing an issue does not reset metadata, so a closed issue may still carry
`work.attention=needs-human` from before the merge. On closed issues, ignore
`work.*` except `work.pr_url` and `work.pr_state`.

## Failure modes

**Agent dies without clearing attention.** If an agent crashes or the session is
killed mid-task, it never writes a terminal signal. The launcher-installed
stop/idle hook covers this: it fires on session end and raises `needs-human`, so
the issue surfaces on the dashboard instead of sitting at a stale `ok`. This is
the main reason hooks are the recommended default rather than agent
self-assertion alone.

**Stale `work.branch` after force-push or rebase.** Kata never validates
`work.branch` against a repository, so a rewritten or deleted branch leaves the
value pointing at history that no longer exists. This key is informational only,
and Kata cannot detect drift. Have merge automation treat `work.branch` as a
hint and verify that the branch still resolves before acting on it.

**Two agents on one tracking issue.** The ownership convention is one
working-agent side per issue. If two agents write `work.attention` on the same
issue, their last-write-wins updates trample each other and the signal becomes
meaningless. Kata does not prevent this, but you can detect it from the event
stream: `issue.metadata_updated` events name the actor, so two distinct actors
writing `work.attention` on one issue is the tell. Fix the launcher wiring so
each session gets its own tracking issue.

## Adopting in your repo

The fastest way to adopt the `work.*` convention is to paste a short contract
into your repository's `AGENTS.md` or `CLAUDE.md`, so every agent touching the
board follows the same protocol. You can also use the same snippet ad hoc by
dropping it into a session prompt when a repo has not adopted it yet, and the
agent honors the convention for that session. Paste the draft below essentially
intact:

```markdown
## Kata `work.*` conventions (agent orchestration)

This repo's kata board uses the `work.*` metadata contract; see kata's
<https://katatracker.com/docs/operations/agent-orchestration/> for the full
recipe.

**When you work a kata-tracked issue:**

- Claim with `kata claim <ref> --if-unowned --ttl 2h`. Renew before expiry by
  claiming again with `--ttl`, without `--if-unowned`.
- When you claim or start a kata issue, immediately mark it actively tracked:
  `kata meta set <ref> work.attention ok`. This makes in-flight work visible
  to coordinators and dashboards from the moment it is grabbed.
- If the work happens on a dedicated branch, stamp it once:
  `kata meta set <ref> work.branch <branch>` (or bind at creation:
  `kata create ... --meta work.branch=<branch> --idempotency-key <key>`).
- When you open a PR, record it with `kata meta set <ref> work.pr_url <url>`.
  Change the URL and `work.pr_state` in one patch or clear the state first.
  When closing completed work with a PR, attach it with `--pr <url>`.
- Keep your live state truthful on the issue:
  `kata meta set <ref> work.attention stuck|needs-human|ok`, with a one-line
  `kata meta set <ref> work.attention_msg "<why>"`. Raise `stuck` when you
  cannot proceed, `needs-human` when you want input or review (you may keep
  working), and clear back to `ok` when unblocked.
- Never end a session with the signal stale: before stopping, either close
  the issue or set the attention pair to reflect the hand-off.

**When you delegate work as separate kata issues (fan-out/join):**

- Create each sub-issue with `--meta work.branch=...` and an idempotency key;
  capture refs from `--json` (`.issue.short_id`).
- Pass `kata brief <ref> --agent` to the worker as issue data. It includes
  the parent specification and linked work even when the worker starts with
  no conversation history.
- Join with `kata wait <refs> --until attention --any` (matches `needs-human`
  or `stuck`; a close also completes the wait, and the reported reason
  distinguishes which). Use `--timeout` so a wrapper can tell timeout from
  satisfaction. As coordinator you read `work.*`; you never write it on
  issues you delegated.

**Always:** Use one writer per key. As an agent, treat `work.*` as read-only
on closed issues and ignore all except `work.pr_url` and `work.pr_state`.
Leave PR state refreshes after close to the designated tool with forge access.
```

Prompt instructions produce tendency, not contract, and an agent may still
forget to raise `needs-human` or clear a stale `ok`. Pair the snippet with the
launcher-installed hooks described earlier in this guide so the terminal
attention signal stays truthful even when the agent says nothing.

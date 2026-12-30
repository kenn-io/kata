// Package agentguide holds canonical agent guidance shared by the CLI and MCP server.
package agentguide

import (
	"strings"
	"sync"
)

// Contract is the marker-free agent workflow contract: the short core every
// coding agent sees. Coordination detail lives in the quickstart fragments.
const Contract = `Use kata for changes, not questions, explanations, or no-change reviews.

Search before a change; every word must match:

    kata search "<one or two distinctive words>" --agent

Reuse an open issue or create one:

    kata create "<title>" --body "<what and why>" --idempotency-key <key> --agent

Use --priority, not p0-p4 or priority: labels.

Reuse look-alikes unless the work differs (--force-new).
Link related work with --related <ref> or its parent with --parent <ref>.

` + ClaimRules + `Asked only to record something? Create the issue and stop.

` + CommentRules + `
` + CloseRules + `
Run kata delete or purge only if the user asks for that exact action.

For subagents, inboxes, attention, scheduling and links, run kata quickstart.
`

// CloseRules describes the evidence needed to close verified work.
const CloseRules = `Close verified work with a message of 40+ characters and evidence.
For work without a PR:

    kata close <ref> --done --message "<what changed and how you verified it>" --test "<command>" --agent
`

// ClaimRules says what to read before claiming, and how to claim and renew. A
// timed claim lets Kata flag the issue for a human when an agent stops without
// handing it off.
const ClaimRules = `Picking up an issue without its conversation history or brief? First run
kata brief <ref> --agent.

Claim before you work:

    kata claim <ref> --if-unowned --ttl 2h --agent

Renew before expiry by claiming again with --ttl, without --if-unowned.
`

// CommentRules says what a comment is for and how to pass its text. Its
// heredoc uses <<- so the tab-indented body and terminator stay copyable at
// the indentation of the surrounding command blocks.
const CommentRules = `Comment only with findings a later reader needs. Use a quoted heredoc;
replies such as --reply c:<id> take --body-stdin too:

    kata comment <ref> --body-stdin --agent <<-'EOF'
	<finding>
	EOF

Correct your own comment with kata comment edit <ref> <comment-uid>. Keep
live status in work.attention_msg and an open PR's URL in work.pr_url:

    kata meta set <ref> work.attention_msg "<what remains>"
    kata meta set <ref> work.pr_url <url>

Before replacing the URL, clear work.pr_state. The tool with forge access
records open (including draft and queued PRs), merged, or closed.

` + HandoffRules

// HandoffRules keeps incomplete work visible to the next agent.
const HandoffRules = `A PR that is open and not merged is unfinished. If you stop before finishing,
leave the issue open, update work.attention and work.attention_msg, and run
kata label add <ref> needs-review.

Close done work: --pr <url> if it has a PR, else --commit <sha> or --test "<command>".
`

var quickstartOnce = sync.OnceValue(joinFragments)

// Quickstart returns the full CLI agent briefing: every fragment, in order.
func Quickstart() string {
	return quickstartOnce()
}

func joinFragments() string {
	var b strings.Builder
	for _, f := range Fragments {
		b.WriteString(f.Text)
	}
	return b.String()
}

// Fragment is one named, verbatim part of Quickstart.
type Fragment struct{ ID, Text string }

// Fragments lists the quickstart fragments in presentation order.
var Fragments = []Fragment{
	{"intro", fragIntro},
	{"closing", fragClosing},
	{"comments", CommentRules + "\n"},
	{"output-flags", fragOutputFlags},
	{"real-work", fragRealWork},
	{"search-create-update", fragSearchCreateUpdate},
	{"claiming", fragClaiming},
	{"scheduling", fragScheduling},
	{"relationships", fragRelationships},
	{"teammates", fragTeammates},
	{"coordination", fragCoordination},
	{"mutation-comments", fragMutationComments},
	{"destructive", fragDestructive},
	{"events", fragEvents},
	{"daemon-recovery", fragDaemonRecovery},
	{"remote-daemon", fragRemoteDaemon},
}

const fragIntro = `# kata agent quickstart

Use kata as the shared issue ledger for this workspace.

1. Find the right command by describing the task:

      kata cli search "<task>"

   Run from the workspace (--workspace overrides; --project picks
   another). Author = $KATA_AUTHOR > $USER > git user.name.
   No bound workspace: use <project>#<id> refs or --project <project>.
   Issue refs are short_ids derived from each issue's ULID (e.g. abc4).
   Cross-project: kata#abc4. Full 26-char ULIDs also resolve. Legacy
   numeric refs (12, kata#12) no longer work.

`

const fragClosing = `2. Closing an issue asserts that the work is complete. If the work is
   not done, DO NOT close; hand it off as the comment rules below say.

   When done, use a message of 40+ characters and typed --evidence:

      kata close abc4 --done \
        --message "Fixed Safari callback double-submit; verified tests pass." \
        --commit <sha>

   Typed --evidence accepts commit:<sha>, pr:<url>, test:<cmd>,
   reviewed-paths:<path>, or external:<account>. Shortcuts are --commit,
   --pr, --test, and --reviewed.

   Close each issue as soon as its work is verified, not in a batch or a
   single "close everything" pass at the end. By default the daemon permits
   sibling close bursts when each close has valid evidence and a substantive
   message. Operators can enable stricter burst/prose throttling via
   [close.throttle] enabled = true in <KATA_HOME>/config.toml.

   Other close forms (duplicate/superseded: 20+ characters;
   wontfix: 60+ characters):

      kata close abc4 --duplicate-of d4ex  --message "Same Safari race condition."
      kata close abc4 --superseded-by d4ex --message "Replaced by broader scope."
      kata close abc4 --wontfix --message "<>=60 chars of rationale>"
      kata close abc4 --audit-no-change \
                      --message "Reviewed schema and queries; no change needed." \
                      --evidence "no-change-audit:schema unchanged after review" \
                      --reviewed internal/db/schema.sql

   Closing the last open child hints at its open parent. The
   daemon refuses parent-close while open children remain. Reviewers
   can replay activity with kata audit closes and undo a specific lazy
   close with kata reopen <ref>.

`

const fragOutputFlags = `   Default to --agent for ordinary kata reads and mutations in agent logs.
   Use --json only when your script needs complete structured data, for
   example when piping into jq.

`

const fragRealWork = `   Track real work only, in a repository or not.
   In a folder that is not a repository, use the project Kata resolves for it.
   If none resolves, ask which project to use.
   Do not create practice, tutorial, example, or scratchpad issues unless the user explicitly asks for them.
   If the work belongs to another repository or project, use that project.

`

const fragSearchCreateUpdate = `3. Search before creating:

   kata search "login race" --agent
   kata search --project foo "login race" --agent

   If create refuses a look-alike, reuse the match. Pass --force-new only
   if the work truly differs.

   A hit that is related but not the same work still matters: create the
   new issue and link every such hit, --parent <ref> when the new work is a
   slice of it, --related <ref> for context.

4. If no existing issue fits, create with an idempotency key:

   kata create "fix login race" \
     --body "Observed double-submit in Safari callback." \
     --idempotency-key "login-race-2026-05-02" \
     --agent

   kata create --project foo "fix login race" \
     --body "Observed double-submit in Safari callback." \
     --idempotency-key "foo-login-race-2026-05-02" \
     --agent

5. Prefer updating existing issues over creating duplicates:

   kata show abc4 --agent
   kata show --project foo abc4 --agent
   kata comment abc4 --body-stdin --agent <<-'EOF'
	Found another reproduction path.
	EOF
   kata label add abc4 safari --agent
   kata edit abc4 --blocks d4ex --agent

   Use kata checklist for small steps in one issue. For an owner, claim or
   close evidence, use a child issue.

   kata checklist add abc4 "Review logs"
   kata show abc4 --agent
   kata checklist done abc4 <item-id>

   Answer a specific comment with a typed reply, using the handle shown
   by kata show. --confirm and --refute take evidence in the body. Use
   --reply, --confirm, --refute, or --supersede the same way:

   kata comment abc4 --confirm c:xbzxrq --body-stdin --agent <<-'EOF'
	Reproduced with the documented retry steps.
	EOF

`

const fragClaiming = `6. Find and claim available work (multi-agent environments):

   # Choose one unclaimed issue
   kata next --unowned --agent

   # Inspect the filtered queue
   kata ready --unowned --label bug --no-label blocked --agent

   # Picking up an issue without its conversation history or brief? Read this first.
   kata brief <ref> --agent

   # Claim it with a time limit (fails if already assigned to another actor).
   # Renew before it expires by claiming again with --ttl, without --if-unowned.
   kata claim <ref> --if-unowned --ttl 2h

   # Or choose and claim in one step, so no other agent can take it first.
   # Use a new key for each issue you want. If the reply is lost, run the same
   # command again. Start work only if the output says held=true.
   kata next --claim --ttl 2h --idempotency-key <key> --agent

   # Release ownership only if you still own it
   kata unassign <ref> --expect-owner <your-actor>

   A bare unassign clears the current owner, whoever that is.
   Check kata status <ref> for the current owner and your effective actor;
   the "[open] by <name>" line in kata show names the author, not the owner.

`

const fragScheduling = `7. Use native planning dates deliberately:

   # Park until a date or time; a future value excludes the issue from ready/next.
   # This is the first-class form of setting or clearing scheduled_on.
   kata schedule <ref> <date-or-time>
   kata schedule <ref> -

   # Set or clear deadline_on. A deadline does not park the issue.
   kata deadline <ref> <date-or-time>
   kata deadline <ref> -

   # Park a new follow-up with no date as you create it.
   kata create <title> --someday

   # Park an existing issue with no date. Remove the marker to return; do not store false.
   kata meta set <ref> someday true --json-value
   kata meta unset <ref> someday

   # Waiting on a person: keep yourself as owner, label, ask, and schedule together.
   kata label add <ref> waiting
   kata notify <ref> --to alex --message "Please decide" --follow-up <date-or-time>
   kata list --all --label waiting
   kata inbox --for alex --all
   kata ready --no-label waiting
   # Delivered: clear the request, label, and shared date separately. If another
   # ask is still outstanding, clear only this request; move the shared date to
   # the next wait with --follow-up instead of removing the label and date.
   kata notify <ref> --to alex --clear
   kata label rm <ref> waiting
   kata schedule <ref> -

   Outside handles are supported Kata inbox addresses, not email delivery.
   Follow-up replaces the issue's shared schedule; clearing an ask keeps the date.
   The current owner (author when unowned) gets the due reminder, after any
   occupied inbox request is cleared. Do not park waits behind a permanent blocker.
   Full recipe: https://katatracker.com/docs/workflows/agents/#waiting-on-a-person

   Date and time values accept YYYY-MM-DD, local YYYY-MM-DDTHH:MM[:SS],
   optionally followed by [IANA/Zone], or an RFC 3339 UTC instant ending in Z.
   Without a zone, Kata uses the issue timezone, daemon timezone, or UTC when resolving it.

   Reached schedules and deadlines use notify.* to surface in the current
   owner's inbox, or the author's inbox when unowned. They wait behind an
   existing request for that recipient and do not introduce a reminder type.

`

const fragRelationships = `8. Use relationships deliberately. They live as flags on create + edit and
   are framed from the operating issue's POV — no argument-order traps:

   parent      = this issue is a sub-task of a larger issue
   blocks      = this issue must be resolved before the target can proceed
   blocked_by  = the target must be resolved before this issue can proceed
   related     = useful context, but not ordering

   kata create "fix auth flow" --parent abc4 --blocked-by d4ex --related j7m2 --agent
   kata edit abc4 --remove-blocks d4ex --related j7m2 --agent

   --remove-parent <ref> is strict: it must equal the current parent or
   fail loudly. Read parent before asserting a removal. The other
   --remove-* flags are idempotent (no-op when the link is already gone).

`

const fragTeammates = `9. Attribute swarm contributions and request attention without changing the
   accountable actor or issue owner. The launcher supplies these variables to
   this child process, not globally to sibling teammates:

   export KATA_TEAMMATE=teammate-1
   export KATA_INBOX_USER=coordinator/teammate-1
   kata comment abc4 --body-stdin <<-'EOF'
	The retry path reuses the original export ID.
	EOF
   kata create "Check retry behavior" --parent abc4 --idempotency-key retry-teammate-1
   kata --teammate=teammate-2 comment abc4 --body-stdin <<-'EOF'
	A retry after a timeout creates a second export.
	EOF
   kata --teammate='' comment abc4 --body-stdin <<-'EOF'
	Both retry findings trace to the missing export ID check.
	EOF
   kata notify abc4 --to coordinator --message "Please decide"
   kata notify abc4 --to coordinator/teammate-1 --message "Please check the update"
   kata inbox --for coordinator/teammate-1
   kata notify abc4 --to coordinator/teammate-1 --clear

   For CLI writes from Claude Code or Codex, issue history can show
   alice / claude or alice / codex. If one runs inside the other, it shows
   alice alone; set KATA_TEAMMATE to name the inner agent.
   Set KATA_TEAMMATE= to opt out. Inference
   never changes the accountable actor, reply routing or inbox address.
   That name is not an inbox: send requests to alice, not alice/codex.

   Comment creation stores the teammate in its dedicated field. New issue
   creation stores metadata.teammate. The author remains the accountable
   actor. --teammate overrides KATA_TEAMMATE, including an explicit empty
   value that suppresses the inherited default. KATA_INBOX_USER only selects
   an inbox; it does not set comment or create attribution.

   Inbox reads cover open issues in the selected project by default.
   For cross-project work, use kata inbox --for coordinator/teammate-1 --all
   without --project or --workspace. This reads the selected daemon's active
   projects and returns qualified issue refs. It requires daemon API 0.9.0 or
   newer and daemon-wide read authority.
   Closing an issue hides its requests; reopening restores uncleared requests.
   The recipient remains explicit: use --for or KATA_INBOX_USER. An external harness must map each
   exact actor/teammate address to the runtime it launched and poll or watch
   while that runtime is idle. It wakes an available idle runtime, coalesces a
   request for one already running, and retains an unavailable teammate's
   request for the accountable actor. Reading or scheduling work does not clear
   the request; clear it after handling and read it back. Running quickstart
   does not install that wakeup integration.

   Requests are replaceable attention signals, not a lossless queue. One issue
   has one request per exact recipient, and a concurrent replacement and clear
   can race. A parent harness watches the actor address and each exact child
   address it allocated; inbox --for coordinator does not aggregate
   coordinator/*. Shared MCP processes use the per-call teammate on
   kata_comment and kata_create when siblings cannot have separate environments.

   If a comment-sized task needs ownership or tracked completion, make it a
   child issue and claim it:

      kata create "fix retry handling" --parent <ref> --idempotency-key retry-child
      kata claim <child> --if-unowned --ttl 2h

   Comments record findings; child issues track owned work.

`

const fragCoordination = `   Coordinate tracked work through work.* metadata when a coordinator or
   dashboard watches it. Each agent writes only its own work.* keys, and
   never on closed issues:

   kata meta set <ref> work.attention ok           # actively working
   kata meta set <ref> work.attention stuck        # blocked
   kata meta set <ref> work.attention needs-human  # wants input or review
   kata meta set <ref> work.attention_msg "<why>"
   kata meta set <ref> work.branch <branch>        # once, for branch work
   kata meta set <ref> work.pr_url <url>           # the open PR
   kata meta set <ref> work.pr_state open         # including draft and queued PRs
   kata meta set <ref> work.pr_state merged       # after verifying the merge

   The designated tool with forge access records the PR state. Change work.pr_url
   and work.pr_state in one patch or clear the state before replacing the URL.
   On closed issues, ignore work.* except
   work.pr_url and work.pr_state. Only the designated tool with forge access
   should refresh the state after close. Kata never infers issue closure.

   Before stopping on watched work, close it or update both
   work.attention and work.attention_msg for the hand-off.

   A coordinator creates delegated children with --parent <ref>,
   --meta work.branch=<branch>, and an idempotency key. It reads their
   work.* but never writes it, and joins with:

   kata wait <refs> --until attention --any --timeout 30m

   needs-human or stuck completes the wait; so does a close, and the
   reported reason says which.

`

const fragMutationComments = `10. To leave context alongside a mutation, pass --comment TEXT on
   close, reopen, edit, assign, unassign, or label add/rm. The
   mutation lands first; the comment is appended in a follow-up call.
   If the comment call fails, the error names the issue so you can
   retry with a quoted heredoc:

   kata comment <ref> --body-stdin <<-'EOF'
	<text>
	EOF

`

const fragDestructive = `11. Do not run delete or purge unless the user explicitly asks for that exact
   destructive action and issue ref. Never run kata cron run prune --force
   without explicit user authorization for the project.

`

const fragEvents = `For long-running agents, poll events:

   kata events --after 0 --limit 100 --agent

Remember the returned cursor and resume from it. When --after predates a
purge or scope reset, the response sets reset_required with no events;
reload current state and resume with --after <reset_after_id>.

For live streams:

   kata events --tail --agent

The agent tail stream emits one OK event line per event. Use --json only
when a consumer expects newline-delimited JSON.

`

const fragDaemonRecovery = `# Selected daemon recovery

Never remove a workspace override to repair a stopped daemon. Start
with kata daemon diagnose --json. A registered local profile uses
[server].daemon in .kata.local.toml and pins an existing home/instance_uid.
For stopped_local_profile, follow next_action. If it names
kata daemon recover, optionally add --expect-project-uid <uid>.
Recovery never initializes storage or projects.
Explicit server URLs stay pinned; restore their server or tunnel.
Daemon start/stop/restart/reload/logs administer the current KATA_HOME and
reject --daemon. Set KATA_HOME explicitly for those operations.

`

const fragRemoteDaemon = `# Remote daemon (optional)

When the kata daemon runs on a different host, point clients at it with
KATA_SERVER:

   export KATA_SERVER=http://100.64.0.5:7777

Or commit-free per-workspace:

   # .kata.local.toml (gitignored by 'kata init')
   version = 1

   [server]
   url = "http://100.64.0.5:7777"

KATA_SERVER wins over the file when both are set unless a command passes
--daemon <name>. If none of those are set, clients next honor active_daemon
in <KATA_HOME>/config.toml; otherwise they use the local daemon: Unix socket
on Unix platforms, loopback TCP on Windows. A configured-but-down remote
returns exit 7 (kata server not responding) — no silent fallback to spawning
a local daemon.
`

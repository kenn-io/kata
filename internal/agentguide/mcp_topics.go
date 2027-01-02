package agentguide

const mcpScope = "The connection fixes actor and project scope. Read its server instructions for the actual identity and allowed projects. In multi-project scope, use project#ref for existing issues; create defaults to the linked repository on a local stdio connection when it is in scope, and otherwise requires project. Pass project only when the tool schema permits it. Use listed tools; if a needed tool is absent, call its section loader and refresh the tool list. Examples use placeholder projects and refs; replace them with returned values.\n\n" + MCPCommentRules

// MCPCronSteps follows the shared cron authoring page in the MCP cron guide.
// It maps that page's CLI steps to native tools; the page owns the advice.
const MCPCronSteps = "## Follow these steps through MCP\n\n" + mcpScope + `
Call kata_load_cron first. Use these tools for the commands above:

- kata cron capabilities: ` + "`kata_cron_capabilities`" + `.
- kata cron job list, show: ` + "`kata_cron_jobs`, `kata_cron_job`" + `.
- kata cron job create: call ` + "`kata_cron_new_uid`" + ` once, retain the uid,
  then ` + "`kata_cron_job_create`" + ` with the full definition. Resolve the parent
  issue to its full UID in definition.issue.parent_uid. The typed creation
  flags are CLI only.
- kata cron job validate: ` + "`kata_cron_job_validate`" + ` before create or update.
- kata cron job update, delete, restore: ` + "`kata_cron_job_update`, `kata_cron_job_delete`, `kata_cron_job_restore`" + `
  with the current expected_event_uid.
- kata cron job pause, resume: ` + "`kata_cron_job_pause`, `kata_cron_job_resume`" + `.
- kata cron workflow list, show, create: ` + "`kata_cron_workflows`, `kata_cron_workflow`, `kata_cron_workflow_create`" + `.
- kata cron run list, show: ` + "`kata_cron_runs`, `kata_cron_run`" + `; job_uid filters runs.
- kata search, kata show, kata inbox: ` + "`kata_search`, `kata_show`, `kata_inbox`" + `
  after their section loaders.
- kata cron job next has no MCP tool, and validation previews only hypothetical
  times; report the next occurrence as unavailable unless the user can run
  kata cron job next.
`

// MCPSandboxSteps follows the shared sandbox worker page in the MCP sandbox
// guide. It maps that page's CLI steps to native tools; the page owns the advice.
const MCPSandboxSteps = "## Follow these steps through MCP\n\n" + mcpScope + `

Token tools exist only when the coordinator's server runs as
kata mcp serve --all --enable-token-admin. Call ` + "`kata_load_tokens`" + ` first. If it is
absent or returns available: false, stop and ask the operator to issue the
tokens; do not share your own credential. Otherwise use these tools:

- kata tokens create: ` + "`kata_token_create`" + ` with the fields shown below for an
  issue-scoped token. Keep one token_actor per case, and use a new name and
  token_file for each VM generation. token_file is a path on the MCP server's
  host, in an existing owner-only directory. For --team, pass team_uids. The
  tool cannot set an expiry on an account token, so create those with the CLI.
- kata tokens list, revoke: ` + "`kata_tokens`, `kata_token_revoke`" + `.
- kata projects list: ` + "`kata_projects` after `kata_load_projects`" + `. To see a new
  account token's reach, run the CLI with that token instead.
- kata projects access show, kata teams show: ` + "`kata_project_access_show`, `kata_team_show`" + `
  after ` + "`kata_load_teams`" + `. ` + "`kata_teams`" + ` lists team UIDs.
- kata teams members remove: ` + "`kata_team_member_set`" + ` with team_uid,
  member_actor, and present: false.
- kata federation enrollments list, revoke: ` + "`kata_federation_status`, `kata_federation_enrollment_revoke`" + `
  after ` + "`kata_load_federation`" + `.

` + "```json\n" + `{"tool":"kata_token_create","arguments":{"token_actor":"case-a","name":"case-a-g1","issue":"example-project#abc4","expires_in_seconds":14400,"token_file":"/run/user/1000/kata-workers/case-a-g1.token"}}
` + "```" + `

In the returned record, compare id, actor, scope.project_uid,
scope.root_issue_uid, and expires_at with what you intended.

Run the worker checks, and the offline copy's kata federation status check, from
the VM with its own credential, not through this connection. kata
federation enable, identity, enroll and join are CLI only.
`

// MCPGuide returns fixed, native tool guidance. It is independent of local
// files and the server's actor/project binding; that authority stays on the
// connection and is never copied into persistent instructions.
func MCPGuide(name string) (string, bool) {
	call := func(tool, args string) string {
		return "\n```json\n{\"tool\":\"" + tool + "\",\"arguments\":" + args + "}\n```\n"
	}
	const scope = mcpScope
	const refresh = "\nRefresh the tool list before calling the newly loaded tools.\n"
	switch name {
	case "workflow":
		return "# Kata agent workflow\n\n" + MCPContract, true
	case "setup":
		block, _ := ManagedBlock("mcp")
		return `# Set up MCP-only repository instructions

No files were read or written. The managed_block structured field is the exact
text to install with your own local file editor. This server cannot edit files
on your machine. If you lack a file tool, present the text as pending setup.
This installs instructions only; it does not bind or initialize a Kata project.
The connection must already authorize the intended project.

1. Inspect local AGENTS.md and CLAUDE.md metadata without following symlinks.
   Refuse a symlinked AGENTS.md; skip a symlinked CLAUDE.md. Refuse non-regular
   files. If AGENTS.md exists, update it. If regular CLAUDE.md exists, update it
   too. If neither exists, create AGENTS.md.
2. Read each selected regular file and retain its preimage and permissions.
   With no Kata markers, append a blank-line separator and the managed block.
   With exactly one begin marker followed by one end marker, replace only that
   inclusive span. Preserve all unrelated bytes, including the final newline.
   Refuse a file with orphaned, reversed, duplicate or malformed markers; do not
   guess. Continue with the other selected file and report the refusal.
   Both instruction modes use these same markers, so switching replaces one span.
3. If a complete Beads block exists, leave the original untouched. Beads writes
   two kinds, and a file can have either or both:
   - The integration block starts with <!-- BEGIN BEADS INTEGRATION and ends with
     <!-- END BEADS INTEGRATION -->.
   - The Codex setup block starts with <!-- BEGIN BEADS CODEX SETUP and ends with
     <!-- END BEADS CODEX SETUP -->.
   Propose a sibling <filename>.kata-proposed with every complete Beads block
   removed and Kata's block installed. Tell the user which lines of the proposal
   still mention bd. Never overwrite an existing sidecar. If a block's boundaries
   are unclear, stop and ask the user to resolve the conflict.
4. Before writing, compare file content and metadata with the preimage; stop if
   either changed. Recheck symlink status. Use an atomic replacement preserving
   permissions, or an exclusive create for a new file/sidecar. Skip identical
   content. If your file tool cannot enforce these rules, return a proposal.
5. Verify the readback and unchanged outside text. Report which files you
   actually wrote, which were unchanged and which remain pending. Never claim
   installation merely because this server returned content.

Exact managed text (the historical markers are identifiers, not commands):

` + block + "\n", true
	case "quickstart":
		return "# Kata MCP quickstart\n\n" + scope + `
Use Kata for real changes the user requested. Fetch the workflow guide at session
start and the setup guide when you need managed repository instructions. Other
guides cover issues, claiming, closing, teammates, scheduling and events.

Search before creating; every query word must match. Start with one or two
distinctive words. Reuse matching open work; create only when no issue covers it.
If kata_search, kata_brief, kata_create, or kata_claim are absent, call kata_load_issue_discovery and kata_load_issue_mutation and refresh.
` + call("kata_search", `{"query":"example task","project":"spoke-project"}`) + `
If creation is needed, use a stable key for this operation. Retry with the same
key and arguments. A look-alike refusal means inspect/reuse the returned match;
force_new is only for genuinely different work. Capture the returned issue ref
and web_url. Replace spoke-project#abc4 below with that actual qualified ref.
` + call("kata_create", `{"project":"spoke-project","title":"Complete example task","body":"Make the requested change and review the result.","idempotency_key":"example-task-create-1"}`) + `
Inspect an existing issue before claiming. ` + MCPBriefRule +
			call("kata_claim", `{"ref":"spoke-project#abc4","if_unowned":true,"ttl_seconds":7200}`) +
			call("kata_set_metadata", `{"ref":"spoke-project#abc4","patch":{"work.attention":"ok","work.attention_msg":"Implementing the requested change."}}`) + "\n" + MCPClaimRules + `Do the requested work. Record findings useful to the next reader with a new
stable comment key; keep your own attention fields current. Read delegated
work.* without writing it. Stamp work.branch once when using a dedicated branch.
` + call("kata_comment", `{"ref":"spoke-project#abc4","body":"The requested change also affects the settings page; review it there.","idempotency_key":"example-task-finding-1"}`) +
			call("kata_show", `{"ref":"spoke-project#abc4"}`) + `
If kata_close is absent, load its section:
` + call("kata_load_issue_lifecycle", `{}`) + refresh + `
Close only after verification, with a message of at least 40 characters and
typed evidence describing actual completed work. The example's external account
must be replaced with your own evidence. Open children prevent parent closure.
For work without a PR:
` + call("kata_close", `{"ref":"spoke-project#abc4","reason":"done","message":"Completed the example task and reviewed the resulting changes.","evidence":[{"type":"external","account":"Checked the fixture issue and its comment through the MCP client."}]}`) + `
If unfinished, leave it open, update work.attention, put what remains in
work.attention_msg and set needs-review with kata_set_label. Never delete or
purge without the user's explicit authorization for that exact action and issue.
`, true
	case "issues":
		return "# Find, create and update issues\n\n" + scope + `
If needed, load kata_load_issue_discovery for search/show or
kata_load_issue_mutation for create/edit/comment/labels/metadata.
Search matches every word; use fewer words after an empty result. Reuse matching
open work. Create only real requested changes with a stable idempotency_key.
` + call("kata_search", `{"query":"export","project":"spoke-project"}`) +
			call("kata_create", `{"project":"spoke-project","title":"Fix export retry","body":"Retry the requested export safely.","idempotency_key":"export-retry-create-1"}`) + `
Use kata_checklist for small steps in one issue. For an owner, claim or
close evidence, use a child issue.
` + call("kata_checklist", `{"ref":"spoke-project#abc4","action":"add","text":"Review logs"}`) + `
Use the returned item_id or read issue.metadata.checklist with kata_show.

Link related work with add_related; use parent for grouped work. Blocks and
blocked_by are readiness prerequisites, not grouping. Remove parent strictly
with its current ref; relationship removals otherwise are idempotent.
` + call("kata_edit", `{"ref":"spoke-project#abc4","add_related":["spoke-project#d4ex"]}`) +
			call("kata_comment", `{"ref":"spoke-project#abc4","body":"The retry path preserves the original export identity.","idempotency_key":"export-retry-finding-1"}`) + `
Use reply_to and kind (reply, confirm, refute, supersede) for threaded responses.
Confirm asserts verification; confirm/refute require at least 40 evidence
characters. Field/relationship edits and metadata patches are separate calls.
Use returned web_url values for links rather than constructing URLs.
`, true
	case "claiming":
		return "# Pick up and own work\n\n" + scope + `
To pick and claim the highest-priority unowned issue in one step (so two agents
cannot choose the same one), call kata_claim_next with ttl_seconds and an
idempotency_key. Start work only when held is true, then call kata_brief on the
claimed issue before editing code.
` + call("kata_claim_next", `{"project":"spoke-project","ttl_seconds":7200,"idempotency_key":"next-work-1"}`) + `
When claiming a specific known issue, inspect it first. ` + MCPBriefRule + `If needed, load kata_load_issue_discovery for
next/ready/show/brief and kata_load_issue_mutation for claim and claim_next.
` + call("kata_next", `{"project":"spoke-project","unowned":true}`) +
			call("kata_claim", `{"ref":"spoke-project#abc4","if_unowned":true,"ttl_seconds":7200}`) + `
A current owner conflict is not permission to force takeover. if_unowned is an
atomic claim guard. ttl_seconds may bound a claim from 60 to 86400 seconds.
` + MCPClaimRules + `If kata_unassign is absent, load kata_load_coordination and refresh to release only the expected owner.
` + call("kata_unassign", `{"ref":"spoke-project#abc4","expected_owner":"example-agent"}`) + `
Maintain your own work.attention (ok, stuck, needs-human) and work.attention_msg.
Read sibling work.* without writing it. On closed issues, ignore work.* except
work.pr_url and work.pr_state (open, merged, closed). Leave any
refresh after close to the designated tool with forge access.
`, true
	case "closing":
		return "# Close with evidence\n\n" + scope + `
If kata_close is absent, load kata_load_issue_lifecycle and refresh. done requires a substantive message
of at least 40 characters and typed evidence. Use actual commit SHA, PR URL,
executed test command, reviewed paths or an external completion account.
For work without a PR:
` + call("kata_close", `{"ref":"spoke-project#abc4","reason":"done","message":"Implemented the export retry and reviewed the completed changes.","evidence":[{"type":"reviewed-paths","paths":["export.go"]}]}`) + `
Never close unfinished work. Update
work.attention and work.attention_msg and set the needs-review label:
` + call("kata_set_label", `{"ref":"spoke-project#abc4","label":"needs-review","present":true}`) + `
Open children prevent parent close.
duplicate/superseded require at least 20 message characters and exactly one
matching duplicate-of/superseded-by evidence with issue_ref. wontfix requires
60 message characters and no evidence. audit-no-change needs a 40-character
message plus no-change-audit rationale; reviewed-paths may supplement it.
kata_reopen reverses an incorrect close. Deletion and purge require explicit
user authorization for that exact issue and action, plus exact confirmation.
`, true
	case "teammates":
		return "# Teammates, inbox and attention\n\n" + scope + `
The actor comes from server startup. A startup teammate is the default; create
and comment accept teammate overrides when agents share a connection. Empty
teammate suppresses the default. Keep the actor and assign distinct teammates.
Use kata_comment and kata_set_metadata for attributed comments and attention.
` + call("kata_comment", `{"ref":"spoke-project#abc4","teammate":"worker-1","body":"The export fixture omits the retry case, so it cannot catch a duplicate export.","idempotency_key":"worker-1-finding-1"}`) +
			call("kata_set_metadata", `{"ref":"spoke-project#abc4","patch":{"work.attention":"needs-human","work.attention_msg":"Ready for the assigned reviewer."}}`) + `
Only write your own work.* keys. Delegated issues may have a parent and branch
metadata; use real blocking relationships only for prerequisites.
If kata_inbox is absent, load kata_load_coordination and refresh to read pending notify.* requests:
` + call("kata_inbox", `{"for":"example-agent/worker-1","project":"spoke-project"}`) + `
Inbox requests are separate from work.attention. Omitting project aggregates
within the server's startup scope. Send or clear requests with kata_notify.
Use no_replace on direct sends to preserve a held request. When clearing, use
if_from with the exact sender actor: take from_address and remove the trailing
/teammate when teammate is present. The displayed from may be shortened.
Use kata_wait with until=attention to wait for closure or attention. Report
timeout distinctly. Read delegated attention; never overwrite it.
`, true
	case "scheduling":
		return "# Park, schedule and set deadlines\n\n" + scope + `
Schedule gates readiness; a deadline
does not. Date-only/local values use the issue's timezone metadata first, then
the daemon timezone, then UTC. Explicit UTC instants end in Z.
` + call("kata_set_schedule", `{"ref":"spoke-project#abc4","schedule":"2027-01-10"}`) +
			call("kata_set_deadline", `{"ref":"spoke-project#abc4","deadline":"2027-01-15"}`) +
			call("kata_set_metadata", `{"ref":"spoke-project#abc4","patch":{"someday":true}}`) + `
Use someday=true when the start date is unknown; remove it with JSON null.
Clear dates with clear_schedule or clear_deadline, not an invented date string.
` + call("kata_set_schedule", `{"ref":"spoke-project#abc4","clear_schedule":true}`) + `
Reached schedules/deadlines generate notify.* requests for the current owner,
or author when unowned. Read them through kata_inbox and clear them with
kata_notify.
`, true
	case "events":
		return "# Follow activity with events\n\n" + scope + `
If kata_events is absent, load kata_load_activity and refresh. Poll from a cursor or request a bounded
wait. Resume with after set to next_after_id from the last successful response.
` + call("kata_events", `{"after":0,"limit":50}`) + `
If reset_required is true, rebuild your view through fresh scoped reads before
resuming. Do not treat an incomplete/reset stream as proof that nothing changed.
Event reads and waits do not grant authority beyond the connection's scope.
`, true
	default:
		return "", false
	}
}

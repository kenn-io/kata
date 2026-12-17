package agentguide

// MCPCommentRules is CommentRules in tool terms.
const MCPCommentRules = `Comment with kata_comment and a stable idempotency_key only for findings a
later reader needs; keep live status in work.attention_msg. Correct your own
comment with kata_edit_comment. Record an open PR's URL in work.pr_url with
kata_set_metadata and attach it as pr evidence when closing. When replacing the
URL, clear work.pr_state first or update both in one patch. The tool with forge
access records the state: open (including drafts and queued PRs), merged, or
closed. A PR that is open
and not merged is unfinished work. Leave the issue open,
update work.attention and work.attention_msg, and set the needs-review label.
`

// MCPClaimRules is ClaimRules in tool terms.
const MCPClaimRules = `Claim with kata_claim and ttl_seconds; renew before expiry using ttl_seconds,
without if_unowned.
`

// MCPContract is the compact bootstrap for clients that have tools and a file
// editor, but no shell. Richer guidance is fetched from kata_skills on demand.
const MCPContract = `Track real changes through Kata MCP, not questions, explanations or no-change
reviews.

Start with kata_skills {"name":"workflow"}; use
kata_skills {"name":"quickstart"} for examples and topic guides.
Read the connection's actor and project scope.
Use project#ref for existing issues in multi-project scope. Supply project only
where the schema allows it; never guess another connection's scope.

Use listed tools. If absent, call the kata_load_* section loader and refresh.
Search with kata_search before creating; reuse matching open work, or call
kata_create with a stable idempotency_key. Link related work or a parent.
Reuse look-alikes; force_new is for different requested work.
Create only requested work.
Never add p0-p4 or priority: labels; set priority.

` + MCPClaimRules + `Keep work.attention and work.attention_msg current with
kata_set_metadata. Stamp a dedicated work.branch once. Write only your work.*
on open issues. Ignore closed issues' work.* except work.pr_url and work.pr_state.
Never take over a sibling's issue or metadata. If blocked, say what you need.

` + MCPCommentRules + `

Close only verified work with kata_close: reason "done", a substantive message
of at least 40 characters, and typed evidence. An open child prevents parent
closure. Before stopping, close completed work or update both attention fields.
Never call kata_delete or kata_purge without explicit user authorization for
that exact action and issue. Use returned web_url values when linking issues.
`

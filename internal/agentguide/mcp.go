package agentguide

// MCPCommentRules is CommentRules in tool terms.
const MCPCommentRules = `Use kata_comment with a stable idempotency_key for lasting findings;
keep live status in work.attention_msg. Correct your comments with kata_edit_comment.
Record an open PR's URL in work.pr_url with kata_set_metadata and attach it as
pr evidence on close. When replacing the URL, clear work.pr_state first or update
both in one patch. The tool with forge access records open (including drafts and
queued PRs), merged, or closed. An open, unmerged PR is unfinished: leave the
issue open, update both attention fields, and set the needs-review label.
`

// MCPBriefRule says what to read before claiming. It is separate from
// MCPClaimRules because the guides put it before their example claim calls.
const MCPBriefRule = `No issue history or brief? Call kata_brief first.
`

// MCPClaimRules says how to claim and renew in tool terms.
const MCPClaimRules = `Claim with kata_claim and ttl_seconds; renew before expiry using ttl_seconds,
without if_unowned.
`

// MCPContract is the compact bootstrap for clients that have tools and a file
// editor, but no shell. Richer guidance is fetched from kata_skills on demand.
const MCPContract = `Track changes through Kata MCP, not questions, explanations or no-change reviews.

Start with kata_skills {"name":"workflow"}; use {"name":"quickstart"} for examples.
Read the connection's actor and project scope. In multi-project
scope use project#ref for existing issues. Supply project only where allowed;
never guess another connection's scope.

Use listed tools; if absent, call the kata_load_* section loader and refresh.
Search with kata_search; reuse open work or call kata_create with a stable
idempotency_key. Link related work or a parent. Reuse look-alikes; use force_new
for different work. Create only requested work.
Use priority, not p0-p4 or priority: labels.

` + MCPBriefRule + MCPClaimRules + `Keep work.attention and work.attention_msg current with
kata_set_metadata. Set a dedicated work.branch once. Write only your work.* on
open issues. Ignore closed issues' work.* except work.pr_url and work.pr_state.
Don't take over sibling issues or metadata. If blocked, say what you need.

` + MCPCommentRules + `

` + MCPCloseRules + `Call kata_delete or kata_purge only if the user asks for that exact action and
issue. Link issues by returned web_url.
`

// MCPCloseRules gives the completion rules in tool terms.
const MCPCloseRules = `Close verified work with kata_close: reason "done", a message of 40+ characters,
and typed evidence. An open child prevents parent closure. Before stopping, close
completed work or update both attention fields.
`

---
title: Agent output format
description: Reference Kata's compact, stable agent output format and its command-specific response contracts.
last_edited: 2027-01-02
---

# Agent output format

Agent mode (`--agent` or `--format agent`) gives coding agents a compact,
stable text contract. You can scan its short action acknowledgements by eye,
and an agent can pattern-match them without a JSON parser. It works alongside
`--json`, which remains the complete machine-readable API. For the high-level
picture, see [output modes](../guide/concepts.md#output-modes); for per-command
flags, see the [CLI reference](cli.md).

This page defines the agent format contract that your tooling can rely on.

## Selecting the mode

```sh
kata list --agent                 # agent text
kata list --json                  # full JSON envelope
kata list --format agent          # equivalent to --agent
kata list --format human          # default terminal output
```

- `--json` and `--agent` are aliases for `--format json` and `--format agent`.
- You can pass more than one output-mode flag if they resolve to the **same**
  mode (`--format agent --agent`). If they resolve to **different** modes, Kata
  exits with a usage error before running the command.
- `--quiet` controls suppression rather than output mode. In agent mode, it can
  suppress the `OK ...` success header on commands that already support quiet
  behavior, though it never suppresses an `ERR ...` line.
- `--format` is reserved globally for output mode. To pick a source format in
  `kata import`, use `--source-format <kata|beads>`.

## Stability contract

Agent output uses plain UTF-8 with no ANSI styling and follows a stable
structure:

- In non-quiet agent mode, the first token is always `OK` on success or `ERR`
  on failure. Success output goes to stdout, and failures go to stderr with a
  nonzero exit code.
- `kata daemon status` is an exception. It always writes its `OK daemon`
  report to stdout, and if the selected daemon is not ready, it also writes an
  `ERR status` line to stderr and exits nonzero. Check its exit code rather
  than its first token to tell whether the daemon is ready.
- `kata docbank attachments add` and `kata federation rebind --all` are also
  exceptions. If any item fails, they still write the per-item rows to stdout,
  but with no `OK` line. The `ERR` line goes to stderr with a nonzero exit code.
- The second token names the command or record kind, such as `create`,
  `comment`, `list`, `show`, or `event`. You see the literal `kata` only on a
  top-level parse error before a subcommand runs.
- The remaining first-line fields use stable positional slots where this page
  specifies them, and `key=value` pairs everywhere else. **Field order is part
  of the contract.**
- Future releases can append new fields to a line or block, while existing
  field names, first tokens, and their meanings stay unchanged unless the
  agent-format version bumps.
- List-valued fields are comma-separated with no spaces (`labels=bug,safari`).
- Nullable free-form fields are **omitted when absent**. Agent output never
  prints sentinel values such as `owner=null` or `owner=unowned`, because
  someone could legitimately choose those exact strings as an owner name.
- Values containing whitespace, quotes, or control characters use double quotes
  with Go/JSON-style escaping. Simple tokens stay unquoted.
- Terminal escape sequences, control characters, and invisible or
  direction-changing characters are removed. Titles, bodies, and messages keep
  U+200C and U+200D where they change how the text reads: in Persian and other
  Arabic-script words, next to an Indic virama, and inside joined emoji. Names
  and refs never keep them. Use `--json` for the exact text.

### Version

The current agent format version is `1`, and a breaking change bumps this
integer. To check the version without parsing JSON, run:

```text
$ kata version --agent
OK version version=0.0.0 agent_format=1
```

`kata version --json` reports the same value in `agent_format`. For the
complete JSON schema, see the [CLI reference](cli.md#daemon-and-diagnostics).
Ordinary command output leaves out the version to keep transcripts small.

## Errors

```text
ERR list not_found: no .kata.toml ancestor and no git ancestor
Hint: run "kata init --project <name>" in the workspace root, or pass --project <name>
```

- The first line has the form `ERR <command> <kind>: <message>`.
- Create idempotency and look-alike conflicts append the existing issues'
  qualified refs. A look-alike conflict adds each issue's status, or
  `closed: <reason>` for a closed issue, for example
  `ERR create conflict: 1 existing issue matches this title (example-project#abc4 (closed: done))`.
  Human-mode look-alike refusals include the same refs after the message,
  for example `kata: 1 existing issue matches this title (example-project#abc4 (open))`.
- `<kind>` uses the CLI error taxonomy: `usage`, `validation`, `not_found`,
  `conflict`, `confirm`, `daemon_unavailable`, `auth`, `checks_failed`,
  `internal`, `timeout`, or `canceled`.
  A `checks_failed` kind means `kata doctor` finished and found failed checks;
  read its findings for the setup problems and suggested fixes.
- When present, an optional second line, `Hint: <next step>`, suggests a
  command or flag that can resolve the error. It is always a single line.
- When open children block `kata close`, the hint lists up to 10 open child
  refs in shell-quoted `project#short_id` form. If more remain,
  the hint gives the remaining count and a `kata show` command for all child
  links. Scoped credentials receive only the general refusal.
- If a top-level parse error happens before any subcommand runs, the command
  token is `kata`, as in `ERR kata usage: unknown command "cretae"`.
- In `--format json`, errors include daemon-provided details in `error.data`
  and next-step guidance in `error.hint` when present, omitting an absent or
  empty hint. Human errors print that guidance on a second `hint:` line, while
  agent errors use a separate `Hint:` line.

## Success shapes

### Mutations

A mutation starts with a header line naming the action and the affected issue,
with `changed=` and `reused=` flags where they apply, followed by block lines:

```text
OK create example-project#abc4
Issue: example-project#abc4 "Fix login race"
Status: open
```

A create sent with `--lookalikes report` adds one `Lookalike:` line for each
existing issue the look-alike check matched, in the format the refusal line
uses:

```text
OK create example-project#abc5
Issue: example-project#abc5 "Fix login race"
Status: open
Lookalike: example-project#abc4 (closed: done)
```

```text
OK close example-project#abc4
Issue: example-project#abc4 "Fix login race"
Status: closed
Reason: done
Evidence: commit:3a401a8
```

```text
OK delete example-project#abc4
Issue: example-project#abc4 "Fix login race"
Status: deleted
Deleted: true
Undo: kata restore example-project#abc4 --agent
```

An edit lists the fields it changed under `Changes:`, using `title`, `body`,
`owner`, `expiry`, `priority`, and `links`. A field set to its current value is
not listed. `expiry` means the edit kept the owner but made a timed claim
permanent:

```text
OK edit abc4 changed=true
Issue: abc4 "Fix login race"
Status: open
Changes: expiry
Owner: agent-a
Assignment-Expires-On: never
```

If the issue still has an owner, a `reopen`, or an edit that changes the owner or
clears its expiry, prints `Owner:` and `Assignment-Expires-On:`. The second line
is `never` for a permanent assignment. Removing the owner prints neither line.

Kata emits an `Undo:` line only when the follow-up command is factual and
mechanically correct. Generic `Next:` guidance is intentionally left out of the
format.

### Reads

A read starts with an `OK <command> count=<n>` header and follows with one row
per record:

```text
OK list count=3
- issue=abc4 status=open priority=2 owner=agent-a labels=bug,safari title="Fix login race" revision=4
- issue=def7 status=open labels=architecture title="Control channel" revision=1 blocked=true
- issue=j9k2 status=closed title="Old task" revision=3
```

In `kata list` and `kata search`, `blocked=true` marks an open issue with an open
blocker. Other rows omit it. In a project synced directly from a hub, semantic and
hybrid searches also return the hub's own results, which never have the marker.
There, a missing marker doesn't mean that the issue is ready.

When the daemon returns page metadata, list and search headers include
`complete=true|false`. A page you can continue adds `next_cursor=...`, and a
list requested with `--include-total` also adds `total=<n>`. Treat the cursor
as opaque and pass the same filters on the next request. See the
[CLI reference](cli.md) for the CLI flags and
[HTTP listing](http-api.md#listing-issues) for the scan contract.

A ranked search reports `complete=true` when every match it found fits in the
results, neither words nor meaning reached the 200-match limit, and the header
has no `degraded=`. It covers only what the meaning index already holds: issues
and comments that are new, recently edited, or skipped by the indexer may be
missing from meaning matches. In a project synced directly from a hub, that is
the hub's index, so changes the hub hasn't received or indexed may be missing
too.

A hybrid or semantic search with `--include-deleted` always reports
`complete=false`, because deleted issues match only by words.

When a search header says `complete=false`, check for a cursor:

- With `next_cursor=<cursor>`, more matches follow. Repeat the same query and
  filters with `--lexical --cursor <cursor>`.
- Without a cursor, the results are ranked, may omit matches, and have no next
  page. If `count` equals `--limit`, raise it to see more, up to 200 matches by
  words and 200 by meaning. To page through every issue in this project that has
  all the query words, use `--lexical`, which does not match by meaning.

When a read matches nothing, Kata emits the header with `count=0` and no rows:

```text
OK search count=0 query="login race"
```

`kata update --check --agent` appends package ownership fields after the
existing result fields in this order:

```text
OK update update_available=true current=v0.14.1 latest=v0.14.2 distribution=homebrew upgrade_hint="brew upgrade kata" package_release_may_lag=true
```

The fields appear in this order: `update_available`, `current`, `latest`,
`distribution`, optional `upgrade_hint`, and `package_release_may_lag`.
Ordinary archives emit `distribution="" package_release_may_lag=false` and omit
`upgrade_hint`. If you run an install-capable command on a package-managed
build, Kata returns the usual usage error shape with exit code 2:

```text
ERR update usage: Homebrew manages this installation; run 'brew upgrade kata' instead
```

Because the check reads Kata's GitHub release feed, a reported release can
appear before the owning package manager publishes it.

#### Federation quarantine discovery

`kata federation quarantine list --agent` prints one row per active quarantine:

```text
OK federation-quarantine-list count=1
- project=spoke-project project_id=7 quarantine_id=3 direction=push first_event=41 last_event=44 event_count=4 created_at=2026-07-10T12:00:00Z error="hub rejected batch"
```

Each row lists `project`, `project_id`, `quarantine_id`, `direction`,
`first_event`, `last_event`, `event_count`, `created_at`, and `error` in that
order. An empty list prints only `OK federation-quarantine-list count=0`.

`kata federation quarantine show <id> --agent` prints the owning project and
batch summary, then one row per quarantined event UID:

```text
OK federation-quarantine-show quarantine_id=3
- project=spoke-project project_id=7 direction=push first_event=41 last_event=44 event_count=4 created_at=2026-07-10T12:00:00Z error="hub rejected batch"
- event_uid=01HZNQ7VFPK1XGD8R5MABCD4EA
- event_uid=01HZNQ7VFPK1XGD8R5MABCD4EB
```

The event UID rows keep the exact order recorded for the quarantined batch. You
can inspect these read-only commands before running the separately confirmed
`quarantine retry` or `quarantine skip` mutation.

`kata search` adds a `mode=` field to its header (`lexical`, `hybrid`, or
`semantic`) to show which strategy actually ran. By default, if an embedding
endpoint is configured but can't serve a query, the search falls back to lexical
and adds `degraded=<reason>`. With `--hybrid` or `--semantic`, it returns an error
instead. `degraded=` also appears without a fallback, when filters or issues with
many matching passages leave the semantic results incomplete. Result rows carry
`matched=` listing the contributing FTS column names, and add `semantic` to that
list when the vector leg matched the row:

```text
OK search count=1 query="login safari" mode=hybrid complete=true
- issue=abc4 score=0.0328 status=open matched=semantic,title title="Login callback double-submits on Safari" owner=agent-a priority=1 revision=4 excerpt="The callback can submit twice after the auth redirect."
```

Hybrid and semantic scores have four decimals, because they often differ only in
the third or fourth. Compare them within one result page. A score is not the
probability of a match.

Search rows append owner, priority, revision, and a body excerpt when present.
The body `excerpt` is at most 160 characters and centers the first query match when
possible, folding case and diacritics the same way lexical search does.

When only comments match the words locally, even if the issue also matches by meaning, the row gives
the same comment handle as `kata show` and up to 160 characters of plain
text from the newest matching comment. The excerpt starts at the beginning
when it can’t locate the term. Terms spread across comments still give one row with the original body excerpt.

```text
OK search count=1 query=zephyr mode=lexical complete=true
- issue=abc4 score=1.20 status=open matched=comments title="Packing list" revision=2 excerpt="Order blue boxes" comment=c:7xk2qd comment_excerpt="Use amber crates for the zephyr batch"
```

`kata show <ref> --agent` remains the complete record and prints `Revision:`
after `Priority:`, while list rows append revision after title. Existing fields
keep their names, positions, and meanings, so `agent_format` stays `1`. A
daemon without `[search.embeddings]` reports `mode=lexical`, omits
`degraded=`, and includes the same added issue context.

#### Checklist items

`kata show --agent` and `kata next --full --agent` keep the raw
`key=checklist` row under `Metadata:`, including an empty array. When the
checklist has items, both commands also list them in order under `Checklist:`.

```text
Checklist:
- id=01ARZ3NDEKTSV4RRFFQ69G5FAV done=false text="Review logs"
```

`kata checklist <action> --agent` prints one `OK` line with `ref`, `item_id`,
`revision`, and `changed`.

#### Teams, project access, bridges and root keys

The team and project-access commands follow the standard mutation and read
shapes. `teams list` is a read with one row per team. `teams show` prints its
members as a comma-separated list and omits `members=` when the team is empty,
much like `projects access` omits `teams=` when `visibility=all`:

```text
OK teams count=1
- team=reviewers uid=01HZNQ7VFPK1XGD8R5MABCD4EA revision=2
OK teams-create team=reviewers uid=01HZNQ7VFPK1XGD8R5MABCD4EA
OK teams-show team=reviewers uid=01HZNQ7VFPK1XGD8R5MABCD4EA revision=2 members=alice,bob
OK teams-members-add team=01HZNQ7VFPK1XGD8R5MABCD4EA actor=alice
OK teams-members-remove team=01HZNQ7VFPK1XGD8R5MABCD4EA actor=alice
OK projects-access project=spoke-project visibility=teams revision=3 teams=01HZNQ7VFPK1XGD8R5MABCD4EA
```

The bridge and root-key commands each print one line. `warning=` appears only
when the daemon reports one, and `key_file=` appears only when the daemon has a
key file path:

```text
OK federation-bridge-connect project=spoke-project status=ready direction=bidirectional hub=example-hub upstream_account=member local_account=local-member
OK federation-bridge-status project=spoke-project state=connected direction=bidirectional credential_status=active hub=example-hub upstream_account=member local_account=local-member
OK federation-bridge-disconnect project=spoke-project status=disconnected warning="the hub grant was not revoked"
OK federation-root-key-repin project=hub-project status=ready method=unsigned_repin key_id=01HZ... previous_key_id=01HY... creates_key_file=true active_relay_enrollments=2 key_file=/srv/kata/federation-root.key
```

#### Single-result `next`

`kata next --agent` is an intentional exception to the usual read shape of a
`count=<n>` header followed by *n* rows. When a ready issue is selected, it
prints a single compact record:

```text
OK next issue=abc4 priority=1 owner=agent-a title="Fix callback race"
```

The fields appear in this order: `issue`, optional `priority`, optional
`owner`, and `title`. Absent priority and owner values are omitted instead of
rendered as sentinels. A cross-project selection uses a qualified value such as
`issue=example-project#abc4`.

An empty ready set is still a successful single record:

```text
OK next found=false
```

When you pass `--full`, the success header identifies the selected ref and is
followed by the same detail fields and sections as `kata show --agent`:

````text
OK next example-project#abc4
Issue: example-project#abc4 "Fix callback race"
Status: open
Owner: agent-a
Labels: bug
Priority: 1
Revision: 4
Content-Revision: 0
Body:
```text
The callback can submit twice after the auth redirect.
```
````

The `Body:` block is always included, even when the body is empty. The show
sections for labels, metadata, links, comments, and leases appear when present,
following their existing ordering and omission rules.

#### Compact issue status

`kata status <ref> --agent` puts the authenticated identity, assignment, and
lease state on one line while keeping them separate:

```text
OK status issue=example-project#abc4 project=example-project issue_status=open revision=4 actor=agent-a actor_source=daemon auth=db_token instance=01HZNQ7VFPK1XGD8R5MABCD4AB owner=agent-a assignment_expires_on=2026-09-02T12:30:00Z hold=assigned
```

The fixed field order is `issue`, `project`, `issue_status`, `revision`,
`actor`, `actor_source`, `auth`, `instance`, optional `timed_claim_actor`, optional
`owner`, optional `assignment_expires_on`, and `hold`. An active or expired lease appends
optional `holder`, `holder_instance`, `lease_kind`, and `expires_at`, and
pending leases append `pending_leases`. Hold state is one of `active`,
`expired`, `pending`, `assigned`, `unassigned`, or `closed`. An `assigned` hold
identifies an open issue with a live owner assignment and no live or pending
lease. After a successful temporary `kata claim`, you see `hold=assigned` and
`assignment_expires_on`; once the assignment expires, it switches to
`hold=expired` until cleanup records the expiry, then becomes `hold=unassigned`
until another hold applies. `actor_source` is `daemon` when the daemon
authenticated the actor, and otherwise matches the client-side source from
`kata whoami`, which also reports `source=daemon` and `auth` when the daemon
supplies the actor.

For a [timed claim](cli.md#issue-lifecycle), `timed_claim_actor` is the actor the hub assigns when it reports one. For example, `actor=bob` and `timed_claim_actor=alice` mean the hub assigns Alice. An absent field means status is not reporting one. The claim response's `Owner` line (`issue.owner` in JSON) gives the final owner.

For the body, comments, metadata, links, or lease violations, run
`kata show <ref> --agent`.

### Events

Non-tail reads print a header followed by rows, while tail mode is stream-safe
and prints exactly one line per event:

```text
OK events count=2 next_after_id=44
- id=42 type=issue.created issue=abc4 actor=agent-a
- id=43 type=issue.commented issue=abc4 actor=codex
```

When one-shot `--after` predates a purge or scope reset, or sits past the
daemon's current head, the response carries no events and appends the
follow-up command as `next=`:

```text
OK events reset_required=true reset_after_id=4 next="kata events --after 4 --agent"
```

```text
OK event id=42 type=issue.created issue=abc4 actor=agent-a
```

`kata events --tail --json` emits newline-delimited JSON.
`kata events --tail --agent` emits one agent line per event and never prints
multi-line blocks. When a live stream resets, it emits
`OK events reset_required=true reset_after_id=<id>` and reconnects on its own.

## Multiline text

Bodies and comments appear inside fenced `text` blocks:

````text
OK show example-project#abc4
Issue: example-project#abc4 "Fix login race"
Status: open
Revision: 4
Content-Revision: 0
Body:
```text
Safari can double-submit the callback.
```
````

- Silent truncation is not allowed. If Kata ever introduces truncation, the
  metadata fields immediately precede the field they describe and always appear
  as a pair, `<Field>-Truncated: true` and `<Field>-Bytes: <full-byte-count>`,
  never one without the other.
- Each fenced block uses at least three backticks and the `text` info string.
  If the content itself contains a triple-backtick sequence, Kata picks a
  longer fence so the block stays valid Markdown.

### Wrapped text

Some agent harnesses cut long output lines, so `kata show --agent`,
`kata next --full --agent` and `kata brief --agent` can wrap description and
comment text to a line width. In `kata brief --agent` the `Parent body:` block
is wrapped the same way and can carry `Body-Wrapped: true`. Wrapping is on under omp and off elsewhere unless you set it; see
[Agent output layout](configuration.md#agent-output-layout). Header fields and
`- key=value` rows are never wrapped.

A block whose text was wrapped has a `Body-Wrapped: true` line directly before
its fence:

````text
Body:
Body-Wrapped: true
```text
The callback can submit twice after the auth redirect when the session
cookie is refreshed in the same request.
```
````

- Paragraph lines, including those in list items and blockquotes, wrap at
  single spaces. A list item's continuation is indented to its text and a
  quote's repeats `> `, so the Markdown renders the same.
- A wrapped line never starts with text that would begin a new block (a list
  marker, `>`, `#`, a fence) and never ends in a backslash or a space. If the
  wrapped text would still render differently, Kata splits the long lines as
  below instead of wrapping them.
- Other lines that are too long (code, table rows, headings, HTML) and words
  longer than the width are split, and each piece ends with ` ⏎`. Joining the
  next line onto a line that ends in ` ⏎` restores it. A soft wrap never ends a
  line that way, but text that already ends a line in ` ⏎` is printed as it is.
- Use `kata show <ref> --json` for the exact stored text, for example before
  editing a description.

### Comment index

When the whole output would exceed the index threshold (16 KiB by default), a
`Comment-Index:` section follows the description and comes before `Comments:`.
For `kata brief --agent` the output includes the brief context that follows the
comments. `kata brief` has no `--comments` or `--comment` flag, and its index
hint still points to `kata show --comment …`.
It has one row per comment and ends with a hint whose command keeps the daemon,
project and workspace of the read that printed it and names the issue so the
command finds it from any directory:

```text
Comment-Index:
- handle=c:7k2m9q uid=01JCCCCCCCCCCCCCCCCCCCAAAA author=alice created_at=2026-12-14T10:00:00Z bytes=5222 excerpt="Repro: the callback fires twice"
- handle=c:x81bd4 uid=01JCCCCCCCCCCCCCCCCCCCBBBB author=bob created_at=2026-12-14T11:30:00Z bytes=120 reply_kind=reply reply_to=c:7k2m9q excerpt="Fixed in a1b2c3d"
Hint: kata show --comment last --agent -- example-project#abc4 prints the issue's newest comment; put a handle from this index in place of last to read another
```

`bytes` is the comment's stored size and `excerpt` its first 80 bytes. Replies
add `reply_kind` and `reply_to`. Edited comments include `edited_at`. Replies
include `target_edited=true` only when the target changed after the reply.

A harness that keeps only the start and end of
a long output keeps the index at the start, unless the description alone fills
that part, and the newest comments at the end (in `kata brief --agent` the
brief context follows them, so the index is what lists them). Read a comment it dropped with
`kata show <ref> --comment <handle> --agent`; every `handle=` in the index works
there, including replies from other issues in a `--thread` read.

`--comments index` prints this section instead of the comments whatever the
size, and `--comments none` prints neither. `--comment <handle|last>` prints the
issue's fields and that one comment, without `Body:`.

When `--thread` returns its 50-comment maximum, `Comments truncated: true` is
followed by `Next:` with the command that continues the thread after the last
reply shown.

## Guarantees

- `--json` is never weakened or removed; it stays the complete structured API.
- Agent mode does not change daemon API responses. It is only a CLI rendering
  of the same data.
- Agent mode is not the default.
- Interactive commands (`kata tui`) and daemon startup (`kata daemon start`)
  reject agent mode with a usage error instead of launching.

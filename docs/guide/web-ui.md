---
title: Web UI
description: Browse and manage Kata projects and issues in the daemon-served browser application.
last_edited: 2026-12-30
---

# Web UI

Kata's Web UI is a browser client served directly by the daemon over the same
ledger that the CLI and TUI use.

- [Open the application](#open-the-application): launch `kata ui` or open a
  specific issue directly.
- [Projects, lists, and collections](#navigate-projects-and-collections):
  Inbox, Scheduled, Delegated, All open, Logbook, and Settings.
- [Needs attention](#needs-attention): open work waiting on a human (`stuck`,
  `needs-human`, `kata notify` requests, and `needs-review`).
- [Work on a board](#work-on-a-board): switch any project or **All open** to
  Open, In progress, Needs attention, and Closed columns.
- [Manage an issue](#manage-an-issue) and
  [Explore relationships](#explore-relationships): inline editing, checklists,
  comments, attachments, repeats, and the interactive task graph.
- [Work across daemons](#work-across-daemons) and
  [Manage access](#manage-access): switch configured daemons, inspect tokens,
  and configure teams and project visibility.

## Open the application

From a bound workspace, run:

```sh
kata ui
```

That command starts or discovers the local daemon and opens its **Inbox**. To
open an issue directly, pass any issue reference that `kata show` accepts:

```sh
kata ui abc4
kata ui example-project#abc4
```

Kata prints the URL in the selected output format before opening the browser.
If the browser cannot open, the command succeeds and asks you to open that URL
manually. Canceling the command still returns an error.

Kata resolves the reference before opening the browser, then puts the issue and
project UIDs in the URL so the bookmark survives project renames and issue
state changes. `kata daemon status` prints the same browser origin. See the
[CLI reference](../reference/cli.md#web-ui) for route and launch details.

Show, list, ready, and search results also include browser links when the
daemon serves a web UI. CLI JSON exposes `web_url`, and MCP includes the link
in issue summaries. Daemons without a browser UI omit it.

A hidden tab pauses live updates, so its title can be out of date until you show
it again. Over plain HTTP (HTTP/1.1), browsers commonly allow six connections per
address, and each visible Kata window holds one. In Chromium, with six windows
visible, a seventh can't load until you hide or close one.

Release binaries contain the browser assets. A binary installed with
`go install` does not, because that path skips the browser build; use a
[release or `make install`](../get-started/install.md) when you need `kata ui`.

Embedding applications can serve the browser UI below a path such as
`/tools/tasks/`. Navigation, assets, sessions, API requests, and live updates
stay below that path. Hosts configure this through
[`Service.HandlerAt`](../development/embedding.md#mount-below-a-url-path),
while the standalone `kata ui` command keeps its existing route.

## Navigate projects and collections

![Kata Web UI showing a synthetic project and issue hierarchy](/docs/assets/screenshots/web-ui/workspace.png)

When you open **Inbox** or **All open** in list layout with the default sort and no filters,
you can read recently updated tasks while the rest load. The task count,
subtasks, and editing become available when the list finishes loading.

The sidebar lists **Inbox**, **Needs attention**, **Scheduled**, **Delegated**, **All open**, and **Logbook**, then individual projects. **Settings** is at the bottom:

- **Inbox** shows open tasks from every project. A task with a future
  `scheduled_on` stays out of Inbox until that day, while a deadline never hides
  it. Narrow Inbox to one project with the **Project** filter, and sort it from
  the column headers. This view is separate from `kata inbox`, which reads
  [attention requests](../reference/cli.md#teammate-requests) for an actor or
  teammate.

    Choose a project in the **New task** dialog; each task uses the choice you
    make there. The initial choice is the current project on a project page, or
    the designated
    [Inbox project](../reference/metadata.md#project-inbox-designation) elsewhere.
    If you have one project and no designated Inbox, **New task** picks that
    project automatically. With no projects, **New task** opens the Inbox with its
    task field focused.

    On an empty Inbox, type a task and press **Enter** to save it in an Inbox
    project, or choose **Show me around** to add a Getting started project. Until
    Kata has any tasks, an empty Inbox served by the daemon on this machine
    explains what Kata does, provides documentation links, and offers three
    starting paths: adding a task, linking a Git repository, or copying a setup
    prompt for your coding agent. The setup panel clears once the workspace has a
    task. In a direct local session, you can link a repository with **Add
    repository**, which opens the folder picker; other local pages show
    `kata init` to run in the repository's folder.

    To import open GitHub issues and keep them in sync, choose **Bring in GitHub
    issues** and enter `owner/repo`. Kata uses a GitHub credential available to
    the daemon. If GitHub sync fails, the selected project's header shows
    **GitHub sync failed** until a sync succeeds; choose it to see the error and
    when the last successful sync ran.

- **Scheduled** is the agenda of every open task with a start date or deadline:
  missed deadlines under **Overdue**, actionable tasks under **Today**, then
  one group per future date.
- **Delegated** groups open teammate work by its `author/teammate` attribution.
- **All open** and **Logbook** are bookmarkable views for active and completed
  work. Logbook starts with the 100 most recently closed tasks, always listing
  the last one closed first under a heading for each day, and can't be
  re-sorted. Choose **Show more** to load another 100 at a time; after 1,000,
  choose **Load all** to reach the rest of the matching history. A loaded
  subtask has its own row in Logbook, and you can open an older child directly
  from its parent's **Child** links in the detail panel.
- **Projects.** Project entries scope the collection to one project, and
  projects without an `area` appear under **Projects**. Select **New project**
  to create a daemon project without changing any workspace files. In a direct
  local session, select **Add repository** to link a checkout to a project.
- **Settings** shows category pills across the top for **General** (theme, and
  default time zone on a local daemon), **Search by meaning** (turn on or off;
  see [Semantic search](semantic-search.md#enabling-it)), **Backups** (on a
  local daemon), **Attachments** (on a local daemon, to
  [connect Docbank](attachments.md#connect-from-the-web-ui)), and **Access**
  (for administrators). It opens on **Search by meaning**. Sections use
  `?view=settings&section=…`.
  A project with no selected teams is visible only to server owners.

To see tasks whose start date or deadline has arrived, open `?view=today`
directly. **Today** has no separate sidebar entry.

When the browser already has the full list of open tasks, you can switch
between **Inbox**, **Delegated**, and **Today** without downloading the list
again. Opening a direct link, filtering the list, or selecting a task still
requests that view from the daemon.

### Needs attention

**Needs attention** shows open tasks that someone is waiting on a human for,
grouped by urgency:

- **Stuck**: an agent set `work.attention` to `stuck`.
- **Needs a human**: an agent set `work.attention` to `needs-human`.
- **Requests**: a `kata notify` request, including the reached-date requests
  the daemon raises for owners. A browser signed in with an account shows
  requests to that account, like `kata inbox --for <account>`; the owner-local
  browser has no account and shows requests to anyone. Requests the browser
  sent and comment-reply reports, which tell an agent that someone answered its
  comment, are left out; a request from a teammate who shares your account
  still shows.
- **Needs review**: the task carries the `needs-review` label, which the
  default agent contract asks agents to add when they stop before the work is
  done. The agent's `work.attention_msg` appears with the reason when present.

A task appears once, in its most urgent group, and each group keeps its own
sort. Rows that need attention also carry a small badge in every list; its
tooltip and the row's screen-reader text give the reasons, including the
agent's `work.attention_msg` and each request's sender and message. Opening the
task shows the same reasons in full in a **Needs attention** note under its
title. The note's **Mark handled** button clears the same signals as
[moving a card out of Needs attention](#move-cards-and-handle-attention), and
the task keeps its status and owner. See
[Orchestration conventions](../reference/metadata.md#orchestration-conventions-work-keys)
and [Teammate requests](../reference/metadata.md#teammate-requests-notify-keys).

### Filters, columns, and layout

Search and **Status** sit above each collection. The **Filter** menu holds
Project, Relationship, Owner, and Label; active filters appear as chips you can
remove individually. Project lists already have a fixed project, so their
Filter menu omits Project. The **Display** menu controls which columns appear
and whether an issue opens beside or below the list. Collection, scope, filter,
and selected-issue state stays in the URL, so you can bookmark the current view.

Search lists tasks that have every word you type in the title, description,
short ID, or comments, in any order. It ignores
[letter case and most accents](../reference/cli.md#case-and-accents).

With **Search by meaning** on, when the words you type in this computer's
browser match no task, the search box lists tasks that match what you describe,
up to 20 from each project on this computer. Typing there widens the list to all
projects (the All open view).

Each task appears on one compact line with its title, project, due date,
updated time, priority, owner, and labels. With a mouse, the short ID appears on
hover with a copy button; on a touch screen, open the task to see its ID. Focus a
row and press `C` to copy it. Select **Due** to sort by deadline, and drag a
column edge to adjust and save its width. Parent and child issues can be expanded
inline.
In Today and Scheduled, select **Date** to sort each group by deadline.

The optional **Blocked by** column is off by default. Turn it on in **Display**
to see each task's open blockers in every collection view,
including Inbox and Today: up to three IDs, then `+N` for the rest, with all of
them in the hover title. Blockers from the task's own project show their short
ID; blockers from another project show the qualified ID. Closed blockers are
left out, and the column hides at narrow list widths.

At narrow window widths the task list stays primary: at 760px and below the menu button opens the sidebar
in a drawer, and filter controls wrap to fit the list pane, including
side-by-side detail layouts. When a task list is 440px wide or less, on a phone
or in a narrow side pane, it shows each task's project as its color without the
name, hides the ID and owner columns, and keeps the other columns at fixed
widths, so the title takes the remaining space.
On wider windows, drag the sidebar edge to resize it between 180px and 600px, or
use the collapse button beside **New task** to fold it into a thin strip. Kata
saves the width and collapsed state with your other browser preferences.

## Work on a board

On a project or **All open**, switch the **List**/**Board** control at the top
of the list to **Board** to see that project, or all work across projects,
as columns of cards. Other views have no board, so they do not show the
control. A board across projects is titled **All tasks**, because Closed holds
closed issues. Each card
shows its ID, priority, title, owner, subtask progress, deadline, and labels;
a closed card also shows why it was closed, such as **Done** or **Won't do**.
The layout stays in the URL as `layout=board`, so a board is bookmarkable. Choosing a
project or **All open** in the sidebar keeps the board; choosing any other view
returns to the list.

![Kata Web UI status board showing Open, In progress, Needs attention, and Closed columns](/docs/assets/screenshots/web-ui/board.png)

The board has four columns, and each one shows a state Kata already records.
It adds no workflow vocabulary of its own, so there is nothing to configure:

| Column | Holds | Moving a card here |
| --- | --- | --- |
| Open | Open issues nobody has claimed, or whose claim has expired | Releases the owner |
| In progress | Open issues with an owner whose claim has not expired | Claims the issue for you if nobody owns it |
| Needs attention | Open issues waiting on a human: an agent's `stuck` or `needs-human` signal, a `kata notify` request, or the `needs-review` label, as in the [Needs attention](#needs-attention) view | Not a move target; see below |
| Closed | Closed issues, newest first, each card naming its close reason; the daemon sends 30 at a time and **Show more** loads the next 30, up to the newest 1,000, after which **Open Logbook** lets you browse the full history | Opens the **Complete task** form, which asks for a reason, note, and evidence before closing; in a local session, the note and evidence are optional for Done |

Open, In progress, and Needs attention show 50 cards at a time; **Show more**
adds the next 50. A card you move into a column stays in view below the
cards shown, even when it sorts further down.

### Move cards and handle attention

A card in Needs attention shows a badge and the reason, such as **Needs you**
with the agent's message. Moving it out is how you say you've handled it, and
clears what put it there, as
[gated workflows](../workflows/gated-workflows.md#attention-and-reminders)
describe: `work.attention` becomes `ok` (In progress) or is removed (Open),
`work.attention_msg` is removed, the requests you were reading are cleared as
`kata notify --clear` would, and the `needs-review` label comes off. The
card's menu says so (**Mark handled and move to In progress**), and so does
the message after the move. Moving a card out of Closed reopens it, then clears
any of those signals left from before it closed, so it lands where you
dropped it. If the reopen is refused, the signals stay. Each step of a move checks that the issue, labels included, is
still as the board showed it or as the step before left it. If someone changed
it in the meantime, the move stops there, so a new request, signal, or
`needs-review` label is never cleared unread.

No move puts a card into Needs attention. Attention is the working agent's
signal, and the [orchestration convention](../operations/agent-orchestration.md)
has one writer for it. To ask for something instead, choose **Ask…** from the
card's actions menu. It sends a `kata notify` request to the owner, or to the
author when nobody owns the card, the same recipient Kata uses for date
reminders. The card stays where it is. A task holds one request per
recipient, and **Ask…** never replaces one the recipient has not cleared yet:
like `kata notify --no-replace`, it leaves that request in place and the dialog
says so. **Ask…** needs a daemon on API 0.78.0 or newer; with an older one, the
dialog asks you to upgrade it rather than send a request that would replace an
unread one. A request holds at most 1,024 bytes; the dialog says when a
message is longer, and shows the daemon's reason if it refuses one.

### Cards, ordering, and display

Blocked and parked work keeps its column, because `kata ready` only filters it
and does not change who owns it. A card blocked by open issues shows
**Waiting on** with their IDs, and a card with a future schedule or `someday`
shows **Starts** with the date, or **Someday**. You can still claim it.

Cards are ordered by priority. Among cards of the same priority, the one with
the most comments comes first, then the most recently updated, so busy issues
rise to the top. A comfortable card with comments shows a comment icon and
count at the right of its detail row.

The board updates live as people and agents change issues. A card that someone
else moves or adds flashes purple for a moment; your own moves flash blue. Turn
the purple highlight off or on with **Highlight changes by others** in the
board's **Display** menu; the browser remembers the choice.

An issue with subtasks is an epic: its card carries an **Epic** badge, and
subtasks in the same column are listed directly under it, indented one step per
level. A subtask whose epic sits in another column shows that epic's ID beside
its own. Subtasks still move on their own.

Use the arrow at the top right of an epic's card to hide or show its subtasks in
that column. Use **Collapse all** or **Expand all** beside the layout switch to
fold or unfold every parent outside **Closed**. The count on each folded card,
such as **3 hidden**, includes nested subtasks. Your
browser remembers which cards you folded. A filter or search shows every match
until you clear it. Moving a subtask into its parent's column unfolds the parents
the board is showing above it in that column. Cards in **Closed** always show
their subtasks.

Move a card by dragging it, from its actions menu (**…**, the next **Tab** stop
after the card), or by focusing it and pressing **Alt+←** or **Alt+→**, which
skip Needs attention. Arrow keys move
focus between cards and columns. A moved card flashes briefly where it lands,
and a banner confirms the move. Each move is one kata action, so moving the card
back reverses it. Select a card to open its full detail in a side drawer; on a
phone the drawer fills the screen. **Esc**, the close button, or the browser's
back gesture closes it.

On a project board, **Add card** at the foot of Open creates an issue in that
project. Press **Enter** to add and keep typing the next card, or **Esc** to
close the form and keep the unsent title for next time. **Discard** throws it
away. A new card is open and has no owner, labels, or links, so a
**Closed** status filter or an owner, label, or relationship filter hides it,
as does a search its title does not match. The board then says the card was
added but is hidden, and offers **Clear filters**, which returns the board to
every status with no other filters. The board across all projects does not offer **Add card**,
because it has no single project to add to. Read-only and stale sessions show
the board but do not move cards.

The board's **Display** menu, in the same place as the list's, chooses
comfortable cards or compact cards, which show only the ID, priority, and title
on one line; hover a compact card in Needs attention to read its reasons. Closed, and any empty column while other columns have cards, has a
collapse button in its header that shrinks the column to a narrow strip with its
count; a collapsed column still accepts dropped cards. The browser remembers
these choices.

## Manage an issue

Select an issue to open its detail panel, then select its title or a property to
edit it. While editing the title or description, press **Esc** to close the
editor and keep your text as a draft, which returns when you open the editor
again; choose **Discard** to throw the draft away. The description and comments
render Markdown, and parent, child, and linked issue references open the
referenced issue. The panel also supports:

- starting or renewing a temporary assignment from the **Assignment** control;
  the owner row shows its expiry;
- adding, completing, and removing checklist items;
- adding comments with issue-reference completion;
- adding related links and navigating or filtering existing parent, child,
  blocking, blocked-by, and related links;
- completing, reopening, and moving issues; and
- making an issue repeat. A repeated task shows its rule in **Repeats**.

If an issue's **Scheduled** or **Due** date has a time, the panel shows it
after the day, such as **Dec 28, 09:00 America/New_York**. Picking another day
keeps that time and any named timezone. Clearing the field removes the date,
time, and timezone.

The project header lists its repeating tasks. Open the count to edit a rule or
select **Stop repeating**. Tasks the rule already created stay in the project.

Kata creates the next task only when you complete the latest one as **Done**.
If you choose another reason, such as **Won't do**, no next task appears, and
**Repeats** on that task says the series has stopped. To continue, reopen the
task and complete it as **Done**.

When a close saves a
[closing-session reference](../reference/configuration.md#closing-session-transcripts),
the issue's events show `Session: <agent> <id>`, linked when a URL was saved.
See the configuration reference for API and AgentsView compatibility.

When the daemon has [Docbank configured](attachments.md#configure-the-daemon),
the detail panel also lists the issue's attachments. **Attach files** uploads one
or more files, **Preview** shows images, and **Play** plays videos in place. See
[Issue attachments](attachments.md) for size limits and supported types.

With daemon API `0.28.0` or newer, comments show handles, reply targets,
backlinks, and edit markers. Select a reply target or backlink to open its
issue and focus the linked comment. **Reply**, **Confirm**, **Refute**, and
**Supersede** open a typed reply composer from the read view. An unchanged retry
keeps its request identity, and a duplicate refusal offers an explicit force
action. See the [comment rules](../reference/cli.md#issue-lifecycle) for
validation and handle syntax.

Original comments show nonzero incoming counts for Replies, Confirmations,
Refutations, and Superseding replies. Select a kind to inspect each visible
reply's author, time, and evidence, then open its handle. Select **Return to
original comment** to restore focus to the source. Conflicting assertions
remain visible, and superseding replies do not hide the original body. Each
kind includes up to 50 of its newest visible incoming replies in chronological
order. Partial evidence uses a `+` count and a "More replies may be available"
notice. If a target is edited after a reply, both that reply and its incoming
evidence list mark the edit.

Fenced code blocks in descriptions and comments use the fence's language tag
for syntax highlighting, including aliases such as `ts` for TypeScript, and
token colors follow the light or dark theme. Very long documents, or documents
with many code blocks or languages, highlight only the first blocks and render
the rest as plain escaped text. Untagged blocks and unsupported languages also
render as plain escaped text, while inline code keeps its normal formatting.

When the editor pane is narrower than 640 pixels, the title appears above the
actions so it stays readable.

Mutations use the same daemon validation, actor attribution, revision checks,
events, and hooks as the CLI. Controls stay disabled while the latest data is
loading, while you lack write access, or while another change is saving. A
change that Kata cannot make shows
`Can't make changes. Refresh or check access.`

![Kata Web UI issue detail with Markdown, properties, recurrence, links, checklist, and comment](/docs/assets/screenshots/web-ui/issue-detail.png)

## Explore relationships

Open the graph action from an issue to see its reachable relationship graph.
The graph takes two thirds of the pane beside or above the issue, and refits
whenever its pane changes size. Drag the divider to set the graph's size in
pixels for this visit. A key in the corner
shows each line: Blocks is an amber arrow, Parent → child is a solid arrow, and
Related is dashed. Each node shows the issue's status, title, priority,
project mark, and ID. Use the graph filters to choose the link limit,
highlighting, layout, direction, and whether to hide closed tasks. The button
names each setting you change from its default.
Select a node to open its issue beside the graph. With a link limit set, the graph shows tasks within that many links of
the new issue. A minimap appears only when the graph is larger than the view.

![Kata Web UI relationship graph generated from synthetic issues](/docs/assets/screenshots/web-ui/relationships.png)

## Work across daemons

Running `kata ui` without `--daemon` opens the local browser gateway. When
`<KATA_HOME>/config.toml` contains `[[daemon]]` entries, you can use the daemon
switcher to move among them without leaving that browser origin. Configured
bearer tokens stay server-side, and the application remembers the active route
separately for each daemon.

Project visibility can limit the switcher. If team visibility hides at least
one project from your account, or if your token is limited to an issue subtree,
the switcher lists only the local daemon. Configured target tokens do not carry
your project limits, so the gateway refuses to use them for you. If you can see
every project, or if you are signed in as the daemon owner, the switcher lists
configured daemons. A server used only for project sync, with no token saved
for browsing, stays out of the switcher while browser access is unavailable and
returns when access recovers. An explicitly selected server stays listed with
its connection status, and projects keep syncing. See
[Project access](../reference/http-api.md#project-access) for the exact rules.

![Kata Web UI switching between two synthetic configured daemons](/docs/assets/screenshots/web-ui/daemon-switcher.png)

To open one configured target directly instead, run `kata ui --daemon <name>`.
See [Configuration](../reference/configuration.md#daemon-config) for catalog
settings and [Remote daemon](../operations/remote-daemon.md) for network,
authentication, and proxy setup.

## Inspect cron

Open **Cron** in the sidebar to view cron jobs and runs across every project
your session can read on the selected daemon. The page is read-only and does
not update automatically. It refreshes only when you select **Refresh** or
change the tab or a filter. Credentials limited to one issue subtree do not see
**Cron** in the sidebar. See
[Inspect cron in the web UI](../reference/cron.md#inspect-cron-in-the-web-ui)
for the tabs, filters, and run details.

## Check the current connection

The yellow summary at the top shows the active hub, account, and credential
status. It stays visible while you navigate and wraps on narrow screens. A
healthy TUI connection shows only its tab header, with project and daemon names
on the right. The TUI shows a separate summary below that header only when
credentials expire, authentication is required, or the connection is
read-only, unavailable, connecting, reconnecting, or disconnected. The summary
keeps project context and adds the status and hub. The account
appears only for read-only connections; every other attention state shows a
dash, including Reconnecting and Disconnected.

When the web connection is unavailable, or the workspace may be out of date
while reconnecting, select **Retry** in the summary to reload the workspace.
If the server isn't set up for browser sign-in, fix its setup and select
**Check again** to reload the sign-in page.

Account-bound credentials show their canonical actor, and a connection without
an account identity shows how it authenticated instead. The web summary uses
these account labels, while the TUI's read-only state uses the bootstrap,
proxy, and anonymous labels:

| Connection | Account label |
| --- | --- |
| Owner-local socket or direct loopback browser tab | **Local connection** |
| Shared `[auth].token` daemon token | **Shared daemon token** |
| Bootstrap token in token-identity mode | **Bootstrap token** |
| `--insecure-readonly` anonymous reader | **Anonymous (read-only)** |
| Tokenless private-network writes | **Unauthenticated private network** |
| Trusted proxy request without an asserted actor | **Proxy without account** |
| Daemon too old to report how it authenticated | **Not reported by hub** |

When a configured target's `[[daemon]]` token belongs to an account, changes
you make through the switcher are recorded as that account, the same as
`kata --daemon <name>`.

Switching daemons or losing current authority clears the previous account
while reconnection is pending. Finite credentials show **Credential expired**
when their lifetime ends. These summaries never show token values and do not
load the administrator credential inventory.

## Manage access

An administrator can open **Settings** > **Access** to manage tokens, teams, and project visibility. Under **Tokens**, select **New token**, enter an account and an optional name, check **Read-only** for an account that should read but not change issues, projects, tokens or settings, and select **Create**. Copy the token before selecting **Done** or reloading: Kata shows it only once. Select **Revoke** beside a live token to cut off its access.

### Switch to per-person tokens

A shared-token server signs everyone in with one token and can't create per-person tokens. To switch:

1. Sign in with the shared token and open **Settings** > **Access**.
2. Under **Tokens**, select **Switch to per-person tokens**, then **Switch and restart**. Kata sets `require_token_identity = true` in `config.toml` and restarts.
3. Sign in with the shared token again and create a token for yourself.
4. Open Kata in a new tab and sign in with your token to change tasks.

After the switch, agents, command lines, and browsers using the shared token can still read and manage tokens, but can't change tasks. MCP clients need their own token too. Servers already joined through [federation](../operations/federation.md) keep syncing. To join a new one with the shared token, name a hub account that has its own token with `kata federation enroll --actor`, or use a [project relay](project-relays.md). A per-person token can't create or revoke tokens, so sign in with the shared token to do either.

Before it restarts, Kata checks that it can start with the new setting. If that check fails, Kata refuses the switch, tries to restore the old setting, and shows the reason, with the path of the server log if there is one. The restarted server can still fail after the check, for example when its database is unreachable. Kata may then leave `require_token_identity = true` in `config.toml`, so the next start uses per-person tokens. If Kata hasn't come back after two minutes, check the server log. Fix the cause and start the server, or set `require_token_identity = false` first to stay on the shared token.

If other servers share the same `config.toml`, only the one you're on restarts. The others switch the next time they restart.

Kata refuses the switch when the server can't restart itself, or when the restarted server would start with a different shared token, which would lock out clients on the current one.

The token list includes live, expired, and revoked tokens. Filter it by state, scope, and account or name. Each row shows its name, ID, account, scope, and dates, and a **Read-only** chip on read-only tokens. Last use is best-effort, not a request-by-request access log. The list does not include token values, hashes, or token-file paths.

A bootstrap or shared-token administrator can inspect the list even when its browser session cannot change issues. Ordinary local-web, identity-token, scoped-worker, and proxy sessions cannot inspect it. Switching through the local daemon gateway cannot borrow a target's configured credential to gain this view.

## Browser authority and deployment

A browser connecting directly to the daemon's loopback listener receives a
tab-scoped local session. The mint requires the exact listener Host and
normally the exact Origin. An embedded owner-local browser may omit or send an
empty Origin only on this direct-loopback mint; cross-site Fetch Metadata,
forwarded requests, and non-loopback peers remain rejected. Browser requests
combine the resulting tab-local credential with an HttpOnly instance cookie,
and later mutations also require exact-origin CSRF validation. Restarting the
daemon invalidates its browser sessions.

When you set `listen` to a network address, such as `100.64.0.5:7777`, Kata also
opens a loopback browser address on that computer. `kata ui` and
`kata daemon status` use it, and it signs you in without the token. Other
computers use the network address and its configured sign-in. Issue links in CLI,
API, and MCP results keep the network address so they work on every computer. If
Kata has a token, those links ask for it even on this one. Setting `require_token_identity`, proxy
sign-in, or `[web].public_origin` turns the extra address off.

Kata picks a free port for the loopback address the first time it starts with a
new data folder, and uses that port again each time it starts. If another program
has taken the port, Kata picks a free one and keeps that instead. When the port
changes, bookmarks to the old address stop working and your browser preferences
reset. Run `kata ui` to open the current address.

Local sign-in works only at the loopback address or a
[local hostname](#use-a-local-hostname). You can't use that session to
manage tokens, teams, or project access, or to view the token audit log. If Kata
uses a shared token, open the network address and sign in with that token to
perform those tasks.

On a shared host, any local user who can reach the loopback browser address can
use Kata without the token, and can list and link paths as the daemon owner. Use
identity or proxy authentication to disable local sign-in.

Network addresses and identity-authenticated or proxied deployments do not
receive local-web authority automatically. They require the configured login
mechanism, and a proxied deployment also needs an exact public origin. A static daemon token does not disable the direct
loopback session, so `kata ui` remains local and passwordless when API clients
also use that token. Plain HTTP outside loopback is limited to an explicitly
trusted private network; otherwise, terminate HTTPS at the same origin.
`--insecure-readonly` can serve an anonymous browser, but it never grants
mutation authority.

Syntax highlighting uses a bundled WebAssembly regex engine. If a reverse proxy
adds a Content Security Policy, its `script-src` must permit `'self'` and
`'wasm-unsafe-eval'`, matching the daemon's policy. That allows WebAssembly
compilation while keeping JavaScript eval, inline scripts, and scripts from
other origins blocked.

The Web UI supports issue and project workflows and, for authorized
administrators, token, team, and project access management. It does not expose
federation, integration, purge, or owner-filesystem administration. For the full
boundary and reverse-proxy requirements, see [Remote daemon](../operations/remote-daemon.md) and the
[HTTP API browser-session reference](../reference/http-api.md#browser-ui-endpoints).

### Use a local hostname

You can open Kata at a name such as `http://kata.localhost` on the computer it
runs on, without a port number or a token. Use a name that ends in `.localhost`,
or a name you control. If a name can belong to someone else, their site could
reach Kata when your `/etc/hosts` entry is missing.

1. Name the address in `config.toml`, and give the browser listener a fixed port:

    ```toml
    [web]
    listen = "127.0.0.1:7788"
    public_origin = "http://kata.localhost"
    local_hostnames = ["kata.localhost"]
    ```

    If you set a TCP `listen` at the top level, the browser uses that address
    instead of `[web].listen`. It must be a loopback address too.

2. Make the name resolve to your computer. Add it to `/etc/hosts`:

    ```text
    127.0.0.1 kata.localhost
    ```

3. Send port 80 to Kata. With nginx, listen only on loopback, pass the browser's
   `Host` through, and refuse other names:

    ```nginx
    server {
        listen 127.0.0.1:80 default_server;
        return 444;
    }

    server {
        listen 127.0.0.1:80;
        server_name kata.localhost;

        location / {
            proxy_pass http://127.0.0.1:7788;
            proxy_http_version 1.1;
            proxy_set_header Host $http_host;
            proxy_buffering off;
            proxy_read_timeout 1h;
            client_max_body_size 0;
        }
    }
    ```

4. Run `kata daemon restart`, then `kata ui`. Kata opens at the new address and
   signs you in.

If Kata asks for a token, check that the proxy does not add `Via`, `Forwarded`,
`X-Forwarded-*`, `X-Real-IP`, `CF-Connecting-IP`, `CF-Connecting-IPv6`,
`True-Client-IP`, or `Tailscale-User-*`. Kata refuses local sign-in when one of
them is present. nginx adds none by default. A port redirect, such as a macOS
`pf` rule, also works.

!!! warning

    Kata cannot see who connects to your proxy. If the proxy listens on a network
    address, other computers can use Kata without a token. Keep it on loopback.

Kata does not start if you combine `local_hostnames` with a non-loopback listen
address, `[web].allowed_hosts`, `[auth.proxy]`, or
`[auth].allow_unauthenticated_private_network_writes`. With
`require_token_identity`, the name still works but each person signs in with
their own token.

The old `http://127.0.0.1:<port>` address stops signing you in, as with any
`public_origin`.

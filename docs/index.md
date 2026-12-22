---
title: kata documentation
description: Documentation for kata, the local-first issue tracker for humans and coding agents.
---

# kata documentation

kata カタ is a local-first issue tracker for coding agents and the humans
steering them. Agents manage the task ledger from the CLI, and you supervise
their work from the terminal or the browser. These pages are the operating
documentation. For the product story, start at the
[overview](https://katatracker.com/) and the
[guide](https://katatracker.com/guide/).

<section class="kata-install" data-install-panel markdown>
<div class="kata-install-header">
<span class="kata-install-label">Install</span>
<div class="kata-install-platforms" role="group" aria-label="Choose your operating system">
<button type="button" data-install-platform-button="macos" aria-pressed="true">macOS</button>
<button type="button" data-install-platform-button="linux" aria-pressed="false">Linux</button>
<button type="button" data-install-platform-button="windows" aria-pressed="false">Windows</button>
</div>
</div>
```sh { .kata-install-command data-install-platform-content="macos" }
brew install kata
```

```sh { .kata-install-command .kata-install-command--fallback-hidden data-install-platform-content="linux" hidden="hidden" }
curl -fsSL https://katatracker.com/install.sh | bash
```

```powershell { .kata-install-command .kata-install-command--fallback-hidden data-install-platform-content="windows" hidden="hidden" }
powershell -ExecutionPolicy ByPass -c "irm https://katatracker.com/install.ps1 | iex"
```
</section>

Or install from [PyPI](https://pypi.org/project/kenn-kata/) with
`uv tool install kenn-kata` or `pip install kenn-kata`.

## New in 0.27.0

Built-in [semantic search](guide/semantic-search.md) switches from Nomic to
Granite (384 dimensions) for faster local indexing and powers meaning matches
from the [Web UI](guide/web-ui.md) search box. The web app also lets local
sessions close a task with **Done** without a note or evidence, clear **Needs
attention** from the task page with **Mark handled**, link repositories from
the empty Inbox, connect [Docbank](guide/attachments.md) in **Settings ›
Attachments**, switch shared-token servers to per-person tokens in **Access**,
and keep unsaved description and comment drafts across views and reloads.
External sync adds [GitLab issue sync](operations/gitlab-sync.md) and upstream
issue publishing (`kata sync <provider> publish`). Closing issues now supports
claim verification (`--confirmed`/`--refuted`, `verify.required`) and local
[file evidence](reference/configuration.md#file-evidence) (`--file`,
`kata evidence`), and `kata show`, `search`, and `list` display close reasons
and successors. [Cron](reference/cron.md) adds cross-project fleet reads and
latest-run filters, portable export/import/copy bundles, local runtime
heartbeats, batch run pruning, delivery and `--why` dispatch diagnostics,
mutation receipts, separate `define` and `observe` team grants, and TUI
archive/restore and 30-day run stats. This release also adds teammate
contributor attribution, `notify_on_unblock` wakeups, `kata notify --follow-up`,
configured-daemon pinning in `.kata.local.toml`, and faster keyed closes and
comment verdict lookups. Read the [0.27.0 release notes](changelog.md#0270) for
the schema 62 upgrade, built-in Granite migration, and contributor credits, and
see [Updating Kata](get-started/install.md#updating-kata) for installation and
federation upgrade guidance.

## Quickstart

```sh
cd your-repo
kata init                              # bind this workspace to a kata project
kata create "fix login race"           # prints a short id, e.g. abc4
kata list                              # see open work

# close only when the work is verified
kata close abc4 --done \
  --message "Fixed the login race; tests pass." --commit <sha>

kata tui                               # browse and triage interactively
kata ui                                # open the browser application
```

`kata create` prints each issue's short ID, which you use in later commands. If
you work with coding agents, run `kata init --with-agents` to write kata's
operating contract into `AGENTS.md`/`CLAUDE.md`, and run `kata quickstart` to
print the full agent contract. Follow the
[Quickstart](get-started/quickstart.md) for the complete walkthrough.

## Two ways to supervise

![kata TUI showing a simulated issue hierarchy](/docs/assets/screenshots/tui/hero.svg)

Run `kata tui` to triage issues in the terminal, or run `kata ui` to open the
same ledger in a browser workspace with a list view, [status board](guide/web-ui.md#work-on-a-board),
and [Needs attention](guide/web-ui.md#needs-attention) queue:

![kata Web UI showing a synthetic project and issue hierarchy](/docs/assets/screenshots/web-ui/workspace.png)

![kata Web UI status board showing Open, In progress, Needs attention, and Closed columns](/docs/assets/screenshots/web-ui/board.png)

The docs screenshot workflow generates these images from disposable synthetic
data. See the [Web UI guide](guide/web-ui.md) for the list view,
[status board](guide/web-ui.md#work-on-a-board), issue editing, relationships,
recurrences, access management, and configured-daemon switching.

## How it works

When you run a command, the `kata` CLI resolves the project from your
workspace, `.kata.toml`, or `--project`, and talks to a local daemon, starting
one automatically when needed. That daemon owns a SQLite database under
`KATA_HOME`, applies mutations, and records an event stream that the CLI, TUI,
and hooks all read. Because your repo commits only the small `.kata.toml`
binding, issue history stays out of your code history.

Search is lexical by default, and you can opt into
[semantic search](guide/semantic-search.md) with a local or hosted
OpenAI-compatible embeddings endpoint. Optional
[GitHub sync](operations/github-sync.md) can mirror upstream GitHub issues into
kata, and federation can replicate selected projects through a hub.
Private-network remote daemon modes are explicit. Operators can use bearer auth
on trusted private HTTP, or opt a single-user private IP into tokenless writes.
See [Concepts](guide/concepts.md) and [Architecture](design/architecture.md)
for the full model.

Go applications can also run kata in-process through the listener-free
`go.kenn.io/kata` service. The host application mounts the same HTTP API and
owns the listener, authentication boundary, and process lifecycle. See
[Embedding kata in Go](development/embedding.md) for details.

## When to use kata

Use kata when work should stay close to the machine doing it:

- Coding agents need to discover, claim, update, and close work from the CLI.
- You want an instant terminal loop instead of a browser session.
- Work spans local clones, worktrees, experiments, or non-git directories.
- Task state needs to survive chat compaction without becoming a markdown plan.
- Closes need to carry evidence and an audit trail.

kata is not a SaaS issue tracker. Linear, Jira, GitHub Issues, and ClickUp are
shared online systems for roadmaps, dashboards, and cross-team reporting,
whereas kata is a local ledger for the work itself. You can use them side by
side. See [Comparisons](guide/comparisons.md) for the trade-offs.

## Browse the docs

### Use Kata

<div class="grid cards" markdown>

-   [__Concepts__](guide/concepts.md). Projects, workspaces, issue identity,
    events, and close discipline.
-   [__Web UI & board__](guide/web-ui.md). List views, the
    [status board](guide/web-ui.md#work-on-a-board),
    [Needs attention](guide/web-ui.md#needs-attention), inline editing, and
    relationship graphs.
-   [__Workspaces and projects__](guide/workspaces-projects.md). Bind repos,
    worktrees, and non-git directories with `.kata.toml`.
-   [__Issue attachments__](guide/attachments.md). Attach screenshots and files
    through Docbank and cite them on close.
-   [__Semantic search__](guide/semantic-search.md). Add opt-in hybrid vector
    search with local or hosted embeddings.
-   [__Comparisons__](guide/comparisons.md). How Kata fits beside SaaS issue
    trackers, or [migrate from Beads](guide/migrating-from-beads.md).

</div>

### Agents & automation

<div class="grid cards" markdown>

-   [__Agent workflows__](workflows/agents.md). The operating contract, hooks,
    claims, handoffs, and close evidence.
-   [__Model Context Protocol__](reference/mcp.md). Connect MCP clients over
    stdio or Streamable HTTP with on-demand tool loading.
-   [__Cron__](reference/cron.md). Recurring child issues, shared job
    definitions, run controls, and live AgentsView costs.
-   [__Author cron jobs__](guide/cron-authoring.md). Version-matched rules for
    choosing job kinds, schedules, and delivery checks with an agent.
-   [__Cron for teams__](operations/cron-teams.md). Operate shared cron across
    hubs, replicas, and adapter runtimes, plus
    [failure alerts](guide/cron-failure-alerts.md).
-   [__Gated workflows__](workflows/gated-workflows.md). Ordered issue stages,
    human approvals, and [agent orchestration](operations/agent-orchestration.md).
-   [__MCP Events webhooks__](operations/mcp-events.md). Signed inbox wakes to
    a durable HTTP receiver.

</div>

### Sync & operations

<div class="grid cards" markdown>

-   [__Sharing models__](workflows/sharing.md). Choose between local shared
    projects, remote daemons, federation, and hosted mode.
-   [__Share projects between hubs__](guide/project-relays.md). Connect
    selected projects to your personal hub and devices.
-   [__Federation__](operations/federation.md). Replicate projects across hubs
    and spokes with [request signing](operations/federation-signing.md).
-   [__Daemons & hosting__](operations/remote-daemon.md). Remote daemons,
    [local profiles](operations/local-daemon-profiles.md),
    [systemd socket activation](operations/socket-activation.md),
    [hosted mode](operations/hosted-mode.md),
    [containers](operations/containers.md), and
    [diagnosing setup](operations/doctor.md).
-   [__Storage & recovery__](operations/backup-restore.md). JSONL backups and
    restores, plus [PostgreSQL operations](operations/postgres.md).
-   __External tracker sync__. Mirror issues with
    [GitHub](operations/github-sync.md),
    [GitLab](operations/gitlab-sync.md),
    [Linear](operations/linear-sync.md),
    [Notion](operations/notion-sync.md),
    [Plane](operations/plane-sync.md),
    [Twenty](operations/twenty-sync.md),
    [Todoist](operations/todoist-sync.md),
    [TickTick](operations/ticktick-sync.md), or
    [Forgejo](operations/forgejo-connector.md). Send close and reopen changes
    to linked [Roam Research blocks](operations/roam-research-sync.md).

</div>

### Reference & embedding

<div class="grid cards" markdown>

-   [__CLI reference__](reference/cli.md). Every command, flag, and
    [`--agent` output format](reference/agent-output.md).
-   [__Configuration__](reference/configuration.md). `config.toml`, environment
    variables, and [daemon discovery](reference/daemon-discovery.md).
-   [__HTTP API schema__](reference/http-api.md). Versioned OpenAPI contract,
    preconditions, and auth boundaries.
-   [__Go client & embedding__](reference/go-client.md). Typed Go client and
    [embedding Kata in-process](development/embedding.md).

</div>

## For agents and LLMs

Every page on this site has a clean Markdown twin for machine readers and
prompt context:

- Read the full site index at [`/llms.txt`](https://katatracker.com/llms.txt).
- Fetch any docs page as raw Markdown by replacing its trailing `/` with `.md`
  (for example, [`/docs/guide/web-ui.md`](https://katatracker.com/docs/guide/web-ui.md)
  or [`/docs/reference/cli.md`](https://katatracker.com/docs/reference/cli.md)).
- Use **Copy Markdown** or **View Markdown** at the top of any page to copy or
  open its Markdown source directly.

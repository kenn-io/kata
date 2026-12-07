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

## New in 0.25.0

The web UI adds a **Board** view for projects and **All open**, a **Needs
attention** sidebar view, empty-Inbox onboarding with GitHub import, local
checkout linking, per-person API token creation in **Settings** > **Access**,
and daemon time zone and backup settings. `kata tui` gains Docbank attachment
management, daemon-backed search, a configurable issue limit, and cron schedule
presets. Cron adds pause and runtime controls, validation, history, statistics,
staleness flags, skipped runs, declared inputs, replica execution opt-in, agent
session evidence, and live AgentsView run costs. This release also adds Linux
systemd Unix socket activation, `If-Match` write guards, MCP attention requests
and waits with underscore tool names, and faster CLI startup and federation
sync. Read the [0.25.0 release notes](changelog.md#0250) for the schema 59
upgrade, breaking MCP tool-name and replica cron changes, and contributor
credits, and see [Updating Kata](get-started/install.md#updating-kata) for
installation and federation upgrade guidance.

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
same ledger in a full browser workspace:

![kata Web UI showing a synthetic project and issue hierarchy](/docs/assets/screenshots/web-ui/workspace.png)

The docs screenshot workflow generates both images from disposable synthetic
data. See the [Web UI guide](guide/web-ui.md) for projects, collections, issue
editing, relationships, recurrences, and configured-daemon switching.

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

## Next steps

<div class="grid cards" markdown>

-   [__Concepts__](guide/concepts.md). The data model and how the pieces fit.
-   [__Web UI__](guide/web-ui.md). Manage projects and issues in the browser.
-   [__CLI reference__](reference/cli.md). Every command and flag.
-   [__Model Context Protocol__](reference/mcp.md). Connect an MCP client over
    stdio or Streamable HTTP to the workspace project, a fixed allowlist, or
    the whole daemon.
-   [__Native MCP inbox events__](operations/mcp-events.md). Deliver signed inbox wakes to a durable receiver.
-   [__Share projects between hubs__](guide/project-relays.md). Connect a selected
    project to your hub and devices.
-   [__Semantic search__](guide/semantic-search.md). Improve issue discovery
    with opt-in embeddings.
-   [__Local daemon profiles__](operations/local-daemon-profiles.md). Keep personal
    and work spokes separate and recover their existing data.
-   [__GitHub sync__](operations/github-sync.md). Bring GitHub issues into kata.
-   [__Notion sync__](operations/notion-sync.md). Mirror a Notion task data source with optional two-way status.
-   [__Twenty sync__](operations/twenty-sync.md). Mirror Twenty workspace tasks with optional two-way status.
-   [__TickTick sync__](operations/ticktick-sync.md). Import a task project and send completion back.
-   [__Forgejo connector__](operations/forgejo-connector.md). Bind a Forgejo issue to Kata.
-   [__Cron__](reference/cron.md). Share job definitions and create recurring child issues.
-   [__Cron for teams__](operations/cron-teams.md). Operate cron across hubs, devices and adapter runtimes.
-   [__Cron failure alerts__](guide/cron-failure-alerts.md). Notify an inbox when a run fails.
-   [__Author cron jobs__](guide/cron-authoring.md). Choose job settings and verify delivery with an agent.
-   [__Plane sync__](operations/plane-sync.md). Mirror a Plane project into native issues.
-   [__Linear sync__](operations/linear-sync.md). Import a selected team and synchronize completion and reopen.
-   [__Todoist sync__](operations/todoist-sync.md). Mirror a Todoist project and sync task completion.
-   [__Agent workflows__](workflows/agents.md). The operating contract for agents.
-   [__Comparisons__](guide/comparisons.md). kata vs. SaaS issue trackers.

</div>

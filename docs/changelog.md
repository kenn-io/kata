---
title: Changelog
description: Release history for kata
last_edited: 2027-01-02
---

All notable changes to kata, grouped by release. Versioned releases start with
0.5.0; earlier entries are a retroactive project history grouped by ISO week.

## Unreleased

- Project digests and type-filtered event queries (`kata digest` and
  `kata events --type`) now stay fast on large projects. Schema 80 indexes
  events by time window and event type, and project digests stream only the
  fields they aggregate instead of loading full event payloads into memory.
  SQLite databases upgrade in place on startup; PostgreSQL deployments run
  `kata storage postgres migrate` before starting the new binary. See
  [Schema 80](development/postgres-migrations.md#schema-80-event-window-and-type-indexes).
- Keep Beads and other external import mappings intact when a hub purge resets
  a shared project (for both `kata federation join` and
  `kata federation bridge connect`), so running `kata import --source-format beads`
  again stays idempotent instead of duplicating surviving issues, comments, and
  links. Schema 77 adds `federation_reset_import_mappings` and
  `federation_bindings.replay_generation`; PostgreSQL needs
  `kata storage postgres migrate`, and SQLite upgrades in place.
- Linking an existing Docbank file now needs access to every project on the
  daemon, because the vault has no access rules of its own. Before, anyone who
  could edit one task could link, and so download, any file in the vault.
  Uploading still works for everyone who can edit the task. Upgrade computers
  and relays together with the hub, or linking from them can fail with
  `hub_credential_rejected`. See
  [Link a file](guide/attachments.md#link-a-file-already-in-docbank).
- Keep using the Docbank vault you approved. `kata docbank setup` now saves the
  vault's folder as `home` in `[docbank]`. Before, a daemon that started without
  `DOCBANK_HOME` could share files from `~/.docbank` instead. If you already use
  another vault, add its folder as `home`. Older Kata versions refuse to start
  with that line; see
  [Connect from the terminal](guide/attachments.md#connect-from-the-terminal).
- Start the daemon even when the scheduled backup folder is unavailable, such
  as an external drive that is not connected. Kata shows the error in Settings,
  logs it, and retries at the next backup interval, creating the storage
  subdirectory once the folder returns. See
  [Scheduled backups](operations/backup-restore.md#scheduled-backups).
- Keep the current close message, evidence, author, timestamp, and successor of
  closed tasks on directly joined spokes after a hub purge or a fresh join. Hub
  baselines now carry each closed issue's effective close record so
  `kata audit closes`, close-message `kata search`, and `kata show` stay
  complete on upgraded spokes without disrupting older spokes. See
  [Purge and reset](operations/federation.md#purge-and-reset).
- `kata init`, `kata daemon start`, or the web UI now mentions the Kenn app
  private beta once per `KATA_HOME`. Set `KENN_NO_PROMO=1` or
  `disable_promo = true` to never see it. See
  [Kenn app notice](reference/configuration.md#kenn-app-notice).
- Keep a task private when you reconnect a shared project. A task you moved to
  another local project while disconnected now stays there with its text, and
  the hub gets nothing about it until you move it back. Reconnecting used to
  move the task back, replace its description with the hub's, and send later
  comments to the hub. `kata federation bridge connect`, its `--preflight`, and
  `kata federation join` list these tasks. The project that holds one and the
  project it left can't both be shared at the same time. Tasks that an earlier
  version already moved back stay in the shared project. See
  [Issues moved while disconnected](operations/federation.md#issues-moved-while-disconnected).
- Keep syncing when the hub refuses one of your changes. Only that task waits,
  together with tasks you linked to it or that reply to it, and the rest of your
  work reaches the hub. One refused change used to hold back everything you did
  after it in that project. `kata federation quarantine list` shows each refused task, and
  `retry` and `skip` act on exactly the changes it lists. Skipping no longer
  drops earlier work that still waited. After 20 refused tasks in one project,
  sync stops until you retry or skip one. The hub doesn't need an update. On
  PostgreSQL, run `kata storage postgres migrate` with Kata stopped and backed
  up. See [Quarantine](operations/federation.md#quarantine).
- Keep syncing with a PostgreSQL hub when an old comment or description holds a
  NUL character, which cut-off logs sometimes contain. PostgreSQL can't store it,
  so one such comment used to stop everything you sent after it. Now only that
  task waits in the quarantine. Update the hub and the computers that send to
  it. Kata refuses the character in new text, and importing an export into
  PostgreSQL names the comment or task that holds it. See
  [Text with a NUL character](operations/federation.md#text-with-a-nul-character).
- Choose where to save an attachment whose name starts with a dot or contains a
  colon. [`kata docbank attachments get`](reference/cli.md) now asks for `-o` in
  that case. It used to create the hidden file in the current folder.
- Keep `kata init` inside the repository. It now refuses a `.kata.toml` that
  links to a file elsewhere, as it already did with `--workspace`.
- Open the task list and task pages when a task has unusual saved data, such as a
  date that Kata cannot read or a checklist with repeated item IDs. One such task
  could keep the whole page from loading.
- Restore a backup of a disconnected shared project with `--new-instance` on
  PostgreSQL. The restore used to fail with `not found`.
- Set and clear several issue metadata keys in one [`kata meta set`](reference/metadata.md#kata-meta-set)
  command. Repeat `--meta key=value` and `--unset key` to apply all changes
  together. If any key fails validation, the issue stays unchanged.
- Save a task or comment with a very long list of links when Kata uses
  PostgreSQL. About 10,500 links used to be refused with
  `postgres SQLSTATE 54000`, and one such task from a teammate's computer
  stopped all sync for that project. Kata now saves it, and
  [search](reference/cli.md#list-and-inspect) finds single words in its first
  100,000 characters. Creating a task is also faster when it resembles a very long one.
  Run `kata storage postgres migrate` with Kata stopped and backed up. Sync that
  was stuck then continues by itself.
- Open Kata at a name such as `http://kata.localhost` on your own computer
  without entering the token. Put the name in `[web].local_hostnames` and
  `[web].public_origin`, and point a local nginx or port redirect at Kata. Anyone
  logged in to that computer can use the address. See
  [Use a local hostname](guide/web-ui.md#use-a-local-hostname).
- Create tasks and add comments when you open Kata over plain HTTP at an address
  other than `localhost` or `127.0.0.1`. Both used to fail in the browser.
- Open Kata's web page in dark mode without a white flash. The page is now dark
  from the first frame. It used to show a white screen for a moment each time it
  opened.
- Change a display setting in one browser tab without undoing another setting you changed in a different tab.
- Keep bookmarks and browser preferences after Kata stops and starts. Its web
  page now opens at the same address each time. If another program has taken the
  port, Kata picks a free one and keeps that. A port you set in your config still
  wins. The address can change once more when you update to this version. See
  [Browser authority and deployment](guide/web-ui.md#browser-authority-and-deployment).
- Open Kata in a browser without the token on the computer it runs on, even when
  `listen` is a network address such as a Tailscale IP. `kata ui` and
  `kata daemon status` now use a loopback address there, and other computers
  still need the token. Anyone logged in to that computer can use the loopback
  address. See [Browser authority and deployment](guide/web-ui.md#browser-authority-and-deployment).
- Fold subtasks under their parent on the board to shorten long columns. Your
  browser remembers which parents you folded.
- Start the hooks for Gemini CLI, Cursor, and Qwen Code on Windows when the path
  of `kata.exe` has a space or an apostrophe, as in `C:\Users\Ann Smith`. Run
  `kata agent-hook install` for the agent again to repair existing hooks.
- Use Codex's Kata tools after moving your data folder. Run `kata agent setup codex --mcp` with `KATA_HOME` set to the new folder.
- Use the database, server, and sign-in variables from Codex's environment, such as `KATA_DSN`, `KATA_SERVER`, and `KATA_AUTH_TOKEN`, in its Kata tools. Kata saves their names, never their values. Run `kata agent setup codex --mcp` again to update an existing setup. If you open Codex from a desktop icon, use Kata's config file instead. See [Agent setup](reference/cli.md#agent-setup).
- See recently updated tasks sooner when you open **Inbox** or **All open**
  in list layout with the default sort and no filters. The web app shows the newest tasks while the rest load.
- Move an issue with many descendants, merge or purge a large project, or import
  a large Beads project without raising `KATA_HTTP_TIMEOUT`. `kata move`,
  `kata projects merge`, `kata projects purge`, and
  `kata import --source-format beads` now wait for the work to finish. They used
  to give up after 5 seconds by default without saying whether the change was
  saved. On SQLite, moves, merges, and purges are also faster in projects with a
  long history. See
  [Environment variables](reference/configuration.md#environment-variables).
- Open `kata tui` over slower connections and transfer less on every refresh.
  The task list now loads without descriptions, `KATA_HTTP_TIMEOUT` lengthens
  the TUI's request wait, and the header shows `loading…` or `issues not loaded`
  instead of `no issues` while loading or after a load fails.
- Wait less for `kata sync linear once` on a two-way sync. It no longer waits
  1.5 seconds per linked issue to check status.
- Rely on automatic sync after a network or database problem. A GitHub request
  that never gets an answer now fails after 60 seconds, so it no longer stops the
  sync of all other GitHub projects until you restart the daemon. If the database
  is away as a run ends, the project can sync again once it's back, not 30
  minutes later. A first import that takes longer than 30 minutes keeps going
  instead of starting over, and publishing tasks no longer postpones the next
  sync. If several daemons share a database, upgrade all of them.
- Read a task with many links faster over MCP from a remote daemon. `kata_show`
  and `kata_brief` now load linked tasks in one graph request instead of one
  request per link.
- Keep syncing when a GitHub or GitLab parent would form a cycle with a parent
  you set in Kata. Sync used to fail on every run and import nothing. It now
  skips that one link, warns you which one, and adds it after you remove the
  conflicting parent. Beads imports skip such links too. See
  [GitHub sync](operations/github-sync.md#ownership-rules).
- Open more than six Kata tabs over plain HTTP. In Chromium, a seventh tab used to
  stay blank, and the others stopped loading tasks. A hidden tab now pauses live
  updates and catches up when you show it. Each visible window still uses one of
  the connections, commonly six, that a browser allows per address over HTTP/1.1.
- See how to upgrade your database after you update kata. If the default database
  still needs upgrading, `kata daemon status` now says to run
  `kata daemon restart`, or gives the steps for PostgreSQL or a service manager.
  For that database, it used to say only to use a compatible binary.
- Know when your completion note wasn't saved. If someone else closed the task
  first, `kata close` now says the message and evidence weren't saved and how to
  keep the message as a comment. The **V** form in `kata tui` stays open with your
  text so you can copy it.
- Keep your completion note on screen when someone else closes the task first.
  Kata says the task was already completed, so you can copy the note into a
  comment. It used to close the form and save the note nowhere.
- Keep the note in the **Complete task** form when you close the form, switch
  tasks, or reload the tab. It's there when you choose **Complete…** on that task
  again, and completing the task clears it. **Cancel** used to discard it.
- Keep a task description, comment, title edit, completion note, or new task you're
  typing in the browser when Kata restarts or your sign-in renews. You still save
  it yourself. If you have to sign in again, it comes back for the same account or
  with the server's shared token, but not on a remote daemon. Unposted comments and
  unsaved descriptions from earlier releases don't carry over.
- When you close an issue as a duplicate or superseded, or preview that close,
  `kata close` names each issue left with no open blocker while the replacement
  is still open, so you can decide whether the issue should wait for the
  replacement.
- Read other writers' names and errors safely. `kata events`,
  `kata audit closes`, `kata labels`, assignment, claim and lease results, and
  error messages no longer pass terminal escape sequences through, which could
  change your window title or clear the screen. `--json` output is unchanged.
- Write long descriptions and comments in the TUI. Its text areas now
  take up to 10,000 lines instead of refusing new ones past 99.
- Read Persian and Indic words and joined emoji such as 👨‍💻 as written in
  titles and in plain or `--agent` output. Descriptions and comments that Kata
  formats as Markdown on a terminal still lose the joining characters. See
  [Agent output](reference/agent-output.md).
- Keep using the same daemon when you open a Git repository's folder through a
  link from outside that repository. If `~/api` links to `~/work/repo/sub`,
  commands run in `~/api` now follow the `.kata.local.toml` in `sub` or a folder
  above it in `repo`. Kata used to miss that file and could save a new issue in
  the default daemon's database.

    This holds even when the link sits inside another repository. If
    `~/app/api` links to `~/work/repo/sub`, and `app` and `repo` are separate
    repositories, Kata now follows the `.kata.local.toml` in `repo` and ignores
    the one in `app`. If you relied on the file in `app`, copy its settings to
    `~/work/repo/.kata.local.toml`.

    For a link within one repository, or to a folder outside any Git repository,
    Kata still searches from the path you typed.
- Open the same database whichever folder you start the daemon from.
  `[storage].dsn` in `config.toml` now accepts `~/kata.db` for a file in your
  home folder. Kata refuses a relative path such as `kata.db`, which used to
  open a new, empty database when you started the daemon from another folder. If
  yours is relative, set it to the full path of your existing database file
  before you upgrade. See
  [Database selection](reference/configuration.md#database-selection).
- Reach a running daemon when `KATA_HOME` is a link to its real folder.
  `kata daemon status` used to say the daemon was stopped, and
  `kata daemon start` failed because the database was in use. Apps that connect
  to Kata still find the daemon.

    **Before you upgrade**, check whether this applies to you. The daemon's
    storage ID, which names its folder under `<KATA_HOME>/runtime/`, changes if
    the path to your SQLite database goes through a link, if `dsn` in
    `config.toml` starts with `~/` or `sqlite://~/`, or if, on Windows, the path is spelled
    differently from the name on disk, such as in different letter case. If so:

    1. Run `kata daemon diagnose --json` and note `storage_id`.
    2. Stop the daemon with `kata daemon stop`. The new version's `kata`
       commands can't find a daemon that the old version started.
    3. If `dsn` starts with `~/` or `sqlite://~/`, look for a folder literally
       named `~` in the folder the daemon was started from. Older versions put
       the database there, so both `~/kata.db` and `sqlite://~/kata.db` opened
       `/home/ana/work/~/kata.db` if you started the daemon from
       `/home/ana/work`. If you find the file, set `dsn` to its full path, with
       or without `sqlite://` in front. Otherwise the new version looks for the
       database in your home folder.
    4. Upgrade, start the daemon, and run `kata daemon diagnose --json` again.
       If `storage_id` is the same, you're done.
    5. If it changed, stop the daemon. Copy `mcp-events.key` and
       `federation-root.key`, if you have them, from
       `<KATA_HOME>/runtime/<old storage_id>/` to
       `<KATA_HOME>/runtime/<new storage_id>/`, then start the daemon. Without
       the first, [MCP Events](operations/mcp-events.md#back-up-and-restore-the-key)
       notifications stay off. Without the second, writes to
       [federation hub projects](operations/federation.md#root-signing-key) that
       use it fail. Kata never replaces either key once it's in use.

    Hook logs and scheduled backups continue in a new folder named for the new
    ID. Kata keeps your old backups but no longer deletes them as they age.
- Finish upgrading a local profile whose database still has an older Kata's
  schema. `kata daemon diagnose` now shows the version and process ID of the
  profile's daemon if one is still running, and the commands that upgrade the
  database. `kata daemon restart` no longer starts a daemon in the current home
  when none is running there and the selected profile uses a different home. It
  now reports an error that names the profile's home and says to run
  `kata daemon diagnose`.
- See how to start Kata when systemd manages its daemon through a socket and it
  is stopped. `kata daemon status`, `locate`, `diagnose`, and `kata health` now
  say to start its socket and service units. They used to suggest `kata daemon start`
  or `kata daemon recover`, which can't start the daemon in that setup.
- See why a second computer shows the same issues but is missing older changes.
  For each project pulled directly from a hub, `kata federation status` now
  prints the date its local history starts, so you know when to look on the hub
  instead. `--json` and `--agent` include it as `history_starts_at`. See
  [Federation](operations/federation.md#operator-commands).
- Keep two-way status sync going when Plane, Twenty, or Linear answers with a
  server error as Kata reads the status of one task. Changes from the provider
  still arrive, closes and reopens of other tasks are sent by the next runs, and
  the error names the task. That one task used to stop the status sync of all
  others. A server error in answer to the change itself still pauses the sync,
  because Kata can't tell whether the change arrived.
- Sync one project with different providers, such as GitHub and Notion, at the
  same time. A project can have one source for each provider, and that source
  stays fixed. Schema 71 rebuilds SQLite's issue sync bindings in
  place at startup. For PostgreSQL, run `kata storage postgres migrate` before
  starting the new binary. See
  [schema 71](development/postgres-migrations.md#schema-71-issue-sync-binding-identity)
  and the [PostgreSQL upgrade procedure](operations/postgres.md#upgrade-ceremony).
- Get the next task when a synced issue with a Kata repeat is closed as done in
  GitHub, Linear, or another provider. The series used to stop without notice.
  Issues that GitHub closed as duplicates now import as `wontfix` instead of
  `done`, so they don't continue a series.
  To resume one that already stopped, see
  [Resume a stopped series](reference/cli.md#resume-a-stopped-series).
- Read an issue's brief even when its `context.paths` or `context.urls` isn't a
  list of strings. `kata brief` and the MCP `kata_brief` tool used to fail; they
  now leave out that list and show a warning naming the key. See
  [Reading lists](reference/metadata.md#reading-lists).
- Find out when a file or piped text isn't UTF-8 before Kata saves it
  unreadable. `--body-file` and `--body-stdin` on `kata create`, `kata edit`,
  `kata comment`, and `kata comment edit` now stop with an error and save
  nothing. See [Edit](reference/cli.md#edit).
- Keep creating, commenting on, and completing tasks in the browser while
  Kata reloads the current list during a sync.
- Trust "No open blockers remain." in your inbox. When a blocker is added or
  reopened, `kata inbox`, `kata inbox --watch`, the TUI, the `kata_inbox` MCP
  tool, and the browser's **Needs attention** list and task editor now hide the
  notice at once instead of showing it for up to about 30 seconds more. See
  [Metadata](reference/metadata.md#reserved-keys-vs-opaque-pass-through).
- See what `kata edit` and `kata reopen` did to an issue. `kata edit --agent`
  lists only the fields that changed, including a body read from a file or
  stdin. Setting `--owner` on a timed claim makes it permanent even if the
  owner is unchanged, and the result now says so. `kata reopen` shows the owner
  it kept and that the assignment has no expiry. See
  [Mutations](reference/agent-output.md#mutations).
- See which issues are blocked in `kata list --agent`: their rows end with
  `blocked=true`.
- See why a task that repeats, or once did, can't move to another project, and
  that creating a new task there is the way to get it into that project. If the
  task is a subtask, removing its parent link lets the parent move. The
  TUI and `kata move`, including `--dry-run`, used to suggest unpinning the
  task, which Kata has no way to do, and the web Move dialog gave no next step.
- Catch issues that reopen during a wait with `kata wait --recheck`. It rereads
  matched issues on every poll, and `--all` succeeds only when every issue
  matches in the same pass. See
  [Coordination and wait](reference/cli.md#coordination-and-wait).
- On SQLite, requests with an API token wait less time for busy writers
  when recording the token's last use.
- Run daemon hooks when an issue moves to another project. `hooks.toml` now
  accepts `event = "issue.moved"`. Existing hooks on `issue.*` or `*` start
  receiving this event too, once per moved issue, so check that their scripts
  handle it. See [issue lifecycle](reference/cli.md#issue-lifecycle).
- Daemon hooks now receive the issue for changes synced from another computer,
  with its title, owner, labels, and status. The issue is left out if it has
  been purged or has moved to another project since the event. This also
  applies to changes made on the same computer.
- `KATA_PROJECT_NAME` in daemon hooks and the project names in `kata digest` are
  now the project's current name on this computer. Before, they could show a
  name from before a rename, or the name on another computer, which no command
  accepted.
- Keep an issue open when it was reopened on another computer after it was
  closed in Beads, GitHub, GitLab, or another source. The next import on this
  computer used to close it again.
- Save a follow-up for later without a worker claiming it first.
  `kata create "Check upstream replies" --someday` parks the issue as it is
  created, so `kata ready` and `kata next` never offer it in between. See
  [`kata create --meta`](reference/metadata.md#kata-create-meta).
- Find issues by file name, path component, or part of a dotted name on
  PostgreSQL as well as SQLite. The PostgreSQL upgrade rebuilds search data
  for existing issues and comments.
- Correct an issue and publish it again when Todoist, Linear, Notion, Plane,
  TickTick, or Twenty clearly refuses it, for example because the body is too
  long. Kata used to report the result as unconfirmed and block the retry.
  Answers that don't prove nothing was created still need recovery. See
  [Publish a native issue](reference/cli.md#publish-a-native-issue).
- Keep text in angle brackets, such as `<ref>` and `Vec<String>`, when you
  publish an issue to Plane. It used to disappear there, and a later import could
  then remove it from the Kata issue too.
- See why the daemon did not start when its socket path is too long for the
  operating system, and that setting `XDG_RUNTIME_DIR` to a short directory
  fixes it. Commands that start the daemon automatically now show the daemon's
  own error when it exits during startup.
- See in CLI, TUI, and web history whether Claude Code or Codex made an issue
  change with the CLI. Changes made through MCP or the TUI don't get an inferred
  name. If one agent runs inside the other, history shows only the actor unless
  you set `KATA_TEAMMATE`.
  [Session attribution](reference/cli.md#session-attribution)
  leaves reply routing unchanged. Set `KATA_TEAMMATE=` to opt out.
- See which hub a project syncs with in `kata federation status`. Text and
  `--agent` output now print the hub URL and its name in your daemon catalog,
  and the API returns that name as `hub_catalog`. Only daemon owners see it.
- `kata federation quarantine skip` no longer counts as a successful sync, so
  the last sync time stays at the last real push or pull.
- Bridge status shows the new catalog name after `kata federation rebind` moves
  a spoke to a new hub endpoint, and reports `credential_status: missing` when
  no credential is stored.
- Find Chinese, Japanese, and Korean words inside unspaced text with
  `kata search`, so `登录` finds `修复登录页面崩溃问题`. Existing issues are
  searchable without a reindex. See
  [issue lifecycle](reference/cli.md#issue-lifecycle) for the limits.
- Use Kata in repositories whose remote path contains `~`, as on SourceHut
  (`git@git.sr.ht:~someone/tool`) or `git@host:~/repos/x.git`, or accented and
  non-Latin letters, such as an Azure DevOps project named `Café`. Every command
  used to stop with `identity contains disallowed characters`. Upgrade a shared
  daemon as well. See
  [Workspaces and projects](guide/workspaces-projects.md#initialize).
- Edit descriptions longer than 10,000 lines in `kata tui` without losing the
  rest. The built-in editor used to drop everything past that line when you
  saved. It now keeps the full text and asks you to edit it with `Ctrl+e`, and
  it refuses a paste that would go over the limit instead of cutting it.
- See when a repeating task has stopped and how to resume it. Only closing the
  latest task as done creates the next one, but closing it as `wontfix` or for
  another reason used to end the series silently while `kata show` still gave a
  next date. The CLI close now prints the reopen command, and `kata show`, the
  TUI, and the web task page say the series has stopped. Deleting the latest
  task stops the series too, and `kata show` on the older tasks now says so and
  names the `kata restore` command. Closing an older
  reopened task as done again no longer moves the series back or creates a task
  for an earlier date, even after a rule change. `kata show --json` reports a null
  next date for a stopped series. See
  [Resume a stopped series](reference/cli.md#resume-a-stopped-series).
- Keep the edits you made on an offline spoke when someone purges another issue
  on the hub. A close, title, body, or metadata change made after the hub's last
  change to that issue now reaches the hub when the spoke syncs. The hub used to
  undo it on both sides. Upgrade the hub to get this. See
  [Purge and reset](operations/federation.md#purge-and-reset).
- Close a repeating issue as done on a federated spoke and get the next one.
  The hub now creates the next occurrence of its own recurrence when the close
  arrives. A spoke that joined with `--adopt-existing` can again close its
  repeating issues, which creates the next occurrence there and pushes it to the
  hub, and can stop the recurrence with `kata schedule <ref> --repeat -`.
  See [federation](operations/federation.md).
- Work with repeating Todoist tasks in two-way sync. When you complete one in
  Todoist, its closed Kata issue now reopens for the next date. It used to stay
  closed with a pending change and an error. See
  [Repeating tasks](operations/todoist-sync.md#repeating-tasks).
- Close and reopen Todoist tasks from Kata without a false `write failed
  (HTTP 204)` error, and without blocking sync for 30 minutes when the daemon's
  clock is slow.
- Receive upstream edits and closes from Linear, Notion, Plane, Todoist, Twenty,
  GitLab, the import API, and `kata import --source-format beads` after someone
  comments on or labels the issue in Kata. A field changed only in Kata keeps
  its value, including a local priority that Notion, Twenty, or GitLab never
  sends, except that a newer version still sets a Linear issue's owner and a
  Beads issue's body. If both sides changed a field, upstream wins. An issue
  published to Linear or Todoist keeps its Kata priority and owner until they're
  set there. After upgrading, a sync that finds an issue unchanged protects its
  local edits from the next upstream update. If the first sync already sees a
  newer version, that version can replace them. Todoist title and label changes
  arrive even when Todoist reports no update time. See
  [schema 67](development/postgres-migrations.md#schema-67-import-owner-snapshots).
- Keep words such as `@maria` in the title when you publish an issue to Todoist.
  Todoist used to turn them into labels and remove them from the title, and the
  next sync then removed them from the Kata issue too.
- Keep text you add in Kata to a [Notion](operations/notion-sync.md) task whose
  page has an uploaded image or file. Notion signs file addresses again on each
  read, and sync took that for an edit and deleted your text. Paragraphs, quotes,
  lists, and dividers from Notion also stay separate now, so a note below a quote
  no longer looks like part of it. A page you already imported gets this when its
  text next changes in Notion.
- Import Beads parent-child dependencies as `parent` links and non-blocking
  ones, such as `discovered-from`, as `related` links. Every dependency used to
  become a `blocks` link. Run `kata import --source-format beads` again to
  correct a project you already imported. See
  [Migrating from Beads](guide/migrating-from-beads.md#re-running-is-safe).
- Keep due dates, defer dates, design, acceptance criteria, notes, and external
  references when you import from Beads. The import used to drop all six without
  saying so. A due date becomes the issue's deadline, and a defer date its
  scheduled date, so a deferred task stays out of `kata ready` until then. The
  other four go in the issue body. Run `kata import --source-format beads` again
  to add the dates to a project you already imported; the text fields arrive
  when an issue changes in Beads. Upgrade the daemon as well: an older one
  refuses the whole import. See
  [Migrating from Beads](guide/migrating-from-beads.md#field-mapping).
- Keep the source project's metadata, including the Inbox role, when you run
  `kata projects merge`. The target keeps its own value when both projects have
  a key, and the command prints the value it dropped. `--rename-target` now
  accepts the source's name. Renaming a project to a taken name says which
  project has it instead of showing a database error. See
  [Projects](reference/cli.md#projects).
- Merge a project whose cron is paused without starting its jobs by surprise.
  `kata projects merge` used to drop the pause, so enabled jobs could start in
  the target. It now refuses if the target isn't paused, and says how to pause
  the target or resume the source first.
- **Numbers no longer pick the wrong project.** When a number is one project's
  ID and another's name, commands could change the wrong one.
  `kata projects rename 2 garden` used to rename the project
  whose ID is 2 even when another project was named `2`. These commands now stop
  and list both; pass `id:2` or `name:2` to pick one:
    - `kata move`, including `--refs-from` targets
    - `kata projects show`, `meta`, `rename`, `merge`, `remove`, `restore`,
      `purge`, `rewrite-author`, and `access`
    - `kata cron` commands that use `--project`, `kata cron copy --to-project`,
      `kata cron access`, and `--map-issue` targets in `kata cron import` and
      `copy`
    - `kata federation enable <project>` and `enroll <project>`, as an argument
      only; their `--project` flag takes a literal project name
    - `kata federation leave`, as an argument or with `--project`

    A numeric name that is no project's ID now works alone.
    See [Projects](reference/cli.md#projects).
- Run Kata in a smaller container with no shell or package manager. The image is
  now distroless, still runs as UID and GID `1000`, and opens existing volumes
  without changes. **Before upgrading**, check for anything that relied on
  Alpine. `docker exec kata sh`, hooks or connectors written as shell scripts,
  and images that add packages with `apk` no longer work on this base. Run Kata
  commands directly, such as `docker exec kata kata health`, or
  [build your own image](operations/containers.md#add-your-own-programs) from
  the published binary.
- Handle a repeated issue title without leaving the tool you're in. When
  `kata_create` is refused over MCP, the error names the existing issues. In the
  TUI, `Ctrl+f` creates the issue anyway. Create also recognizes a repeated
  Korean or Japanese title that you paste in decomposed Unicode form, as macOS
  file names often are.

- `kata digest --actor "Lee, Morgan"` now shows that person's work. Before, the
  comma split the name in two. Scripts that pass two people as `--actor a,b`
  must now use `--actor a --actor b`, and scripts that kept a name whole with
  `--actor '"Lee, Morgan"'` must drop the inner quotes.
- `kata agent setup` now also detects oh-my-pi (`omp`) and OpenCode on PATH
  and installs their Kata extensions. oh-my-pi gets a native extension that
  adds the contract to the system prompt and tracks attention
  (`kata agent-hook install omp`, `kata init --agent-hooks=omp`). `kata init`
  names the agents it found when it suggests running setup. See
  [Contract in every session](workflows/agents.md#contract-in-every-session).
- Commands no longer do more than you asked when a word is misplaced or a shell
  variable is unset. `kata list closed`, `kata daemon stop other-profile`, and
  every other command that takes no arguments now exit 2 instead of ignoring the
  extra words. `kata export --project ""` no longer exports every project, and
  `kata tokens create` refuses an empty `--expires-in`, `--issue`, or
  `--token-file` instead of creating a token with no expiry or issue limit.
- Use Kata in repositories whose remote path contains `&` or parentheses, such
  as an Azure DevOps project named `R&D` or `Web (Legacy)`. `kata init` used to
  stop with `identity contains disallowed characters`. Upgrade a shared daemon
  as well. See
  [Workspaces and projects](guide/workspaces-projects.md#initialize).
- See why Kata refuses a project name such as `c#`. `kata init --project`,
  `kata projects create`, `kata projects rename`, and
  `kata projects merge --rename-target` now say that names cannot contain `#`
  instead of showing a database error.
- Find text without matching its letter case or accents. `muller` already found
  `Müller` in `kata search`; now it does in the browser's board search and task
  pickers and the TUI's `/` filter too. On SQLite, `kata search` uses the same
  rule, so `strasse` finds `Straße` and `отчет` finds `ОТЧЁТ`, while marks
  outside Latin and Greek still count (`и` doesn't find `й`). `kata search`
  still matches whole words, except in the unspaced scripts it already searched
  inside text, while the browser's search and pickers and the TUI's `/` filter
  also match part of a word. Schema 74 rebuilds SQLite's search indexes in place
  at startup. On PostgreSQL, the database must use `UTF8` encoding with ICU
  support; run `kata storage postgres migrate` before starting the new binary
  (PostgreSQL `kata search` keeps using `unaccent`). See
  [Case and accents](reference/cli.md#case-and-accents) and
  [schema 74](development/postgres-migrations.md#schema-74-search-folding).
- Keep a working Kata when an update can't start on your computer. `kata update`
  now runs the new version before installing it. If that fails, it leaves the
  installed version in place and shows the reason. It used to replace the
  working version without checking the new one.
- Suggested commands, such as the `kata restore` shown after a delete, now name
  the daemon when a config file selected it. Before, running one from another
  folder could act on a different daemon.
- An empty `--daemon`, as from an unset shell variable, is now an error in every
  command. Before, `kata daemon stop --daemon ""` stopped the local daemon. Kata
  also refuses an empty `--output` in `kata export`, `--status` or `--meta` in
  `kata list`, `--event-type` in `kata daemon logs`, and `--expect-project-uid`
  in `kata daemon diagnose` and `recover`.

- Learn that a blocker or parent is gone when it was purged from another
  project. After `kata purge` or `kata projects purge`, `kata events` and open
  clients of every project that lost a link are told to reload. Before, they
  kept showing the old link.
- `kata projects purge` no longer copies issue titles into the audit record, so
  later full exports don't contain them. Records from earlier purges keep their
  titles. See
  [Project commands](guide/workspaces-projects.md#project-commands) for what stays.
- Open a closed issue quickly however often it has been edited. Showing a closed
  issue used to load its whole history, so one with 217,000 metadata changes
  took about 50 seconds and 6 GB of memory, enough to crash the daemon on a small
  server. It now takes a few milliseconds. SQLite adds the schema 76 index at
  startup. On PostgreSQL, run `kata storage postgres migrate` before starting the
  new binary. See
  [schema 76](development/postgres-migrations.md#schema-76-issue-status-history-index).

## 0.28.0
<small>2026-12-23</small>

Kata 0.28.0 adds read-only identity tokens (schema 64), one-command
`kata brief` / `kata_brief` handoff packets, comment indexing and line wrapping
for long `--agent` issue reads, and smarter, configurable duplicate checks on
`kata create`. Search by meaning can now be turned off from Settings without
losing saved provider configuration, local SQLite homes can switch to a
recorded shared embeddings server with `kata daemon local-embeddings`, named
shared servers send model prefixes automatically, local semantic search reads
ranked batches faster, and PostgreSQL accepts full-width embeddings up to
16,000 dimensions. MCP gains `kata agent setup --mcp` registration, repository
defaulting on local stdio creates, startup `kata_project_create` listing with
`--all`, ready-to-use `project#ref` references, `kata_notify` guards, and
closure reasons and successors. The CLI adds `kata projects meta`,
`work.pr_state`, `kata ready --sort priority`, `kata edit
--expected-content-revision`, and `--dry-run` alongside `--dry`. `kata tui`
adds cron latest-run status filtering, latest issue comments, and AgentsView
transcript links (with `[agentsview].former_urls` rewriting). The Web UI pages
**Logbook** 100 tasks at a time, reuses open rows on warm Delegated and Today
visits, shows matching tasks on duplicate creates and titles of filter-hidden
linked tasks, folds **Today** into **Scheduled**, and adds retry buttons.
Federation and storage gain schema 63 and 65 indexes, SQLite read-pool
separation, and clean relay recovery after hub restores, key rotations,
adopted cross-project links, and direct-spoke bridge migrations.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.28.0)
· [Changes since 0.27.0](https://github.com/kenn-io/kata/compare/v0.27.0...v0.28.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.28.0 upgrades the database from schema 62 to schema 65, and older binaries
  cannot open schema 65. Rollback requires that backup and its matching binary.
- SQLite upgrades in place at startup: schema 63 adds the partial index
  `idx_events_claim_violated`, schema 64 adds `api_tokens.access` (defaulting
  to `write`, while read-only tokens use a restricted v1 digest that older
  daemons do not accept), and schema 65 adds `idx_issue_claims_issue` and
  `idx_pending_claim_requests_issue`.
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. Existing
  runtime role grants remain sufficient; building `idx_events_claim_violated`
  (schema 63) blocks writes to `events`, adding `api_tokens.access` (schema 64)
  takes a brief table lock, and building `idx_issue_claims_issue` and
  `idx_pending_claim_requests_issue` (schema 65) blocks claim writes while they
  build. See the
  [upgrade procedure](operations/postgres.md#upgrade-ceremony),
  [schema 63](development/postgres-migrations.md#schema-63-claim-violation-lookup-index),
  [schema 64](development/postgres-migrations.md#schema-64-token-access-level),
  and [schema 65](development/postgres-migrations.md#schema-65-claim-issue-indexes)
  migration requirements.
- Named embedding servers: Kata now sends each model's expected query and
  document prefixes automatically. If you follow a shared Nomic server by name,
  Kata rebuilds its search index once in the background after upgrading while
  keyword search stays available.
- Turning off search by meaning: turning it off from Settings writes
  `off = true` under `[search.embeddings]`, which older Kata releases reject.
- Stricter duplicate-title checks on `kata create`: creating an issue with the
  same multi-word title as an existing open issue (ignoring case, punctuation,
  and word order) now returns `409 duplicate_candidates` even when the body
  differs. Callers that relied on creating a same-title issue with a different
  body need `--force-new` (`force_new`), and identical one-word titles are no
  longer refused on title alone.
- Agent hooks owned by other managers: on
  [Kit-backed harnesses](workflows/agents.md#contract-in-every-session),
  `kata agent-hook install` and `uninstall` now leave hooks tagged by another
  manager untouched unless you pass `--replace`.
- Shortened verdict comments: on issues with `verify.required`, confirmations
  and refutations edited down below 40 characters no longer count as close
  evidence.

**New features**

- Give viewers on a shared identity-mode daemon a read-only token with
  `kata tokens create --actor <name> --read-only` or under **Settings ›
  Access** in the web UI (schema 64, API `0.151.0`). Read-only tokens read what
  their account can read, cannot change issues, projects, tokens, or settings,
  and cannot read a deleted issue's history or administer connectors. Existing
  tokens keep write access, `kata tui` shows Read-only and hides write keys, the
  web UI hides write controls, and token lists show each token's access level.
  See [Read-only tokens](reference/http-api.md#read-only-tokens).
- Hand an issue to an agent with no chat history using `kata brief <ref>` or
  MCP `kata_brief`, adding the parent's body and each blocker's status and
  owner to the `show` packet without modifying the issue. See
  [Issue lifecycle](reference/cli.md#issue-lifecycle).
- Read long issues in one call from harnesses that cut long output. When the
  full output would exceed 16 KiB, `kata show --agent`,
  `kata next --full --agent`, and `kata brief --agent` add a `Comment-Index:`
  section, and under omp (`OMPCODE=1`) description and comment lines wrap at
  720 bytes without changing how Markdown renders. Print one comment with
  `kata show <ref> --comment <handle|last>`, or list or omit comments with
  `--comments index|none`. Configure width and threshold with
  `KATA_AGENT_LINE_WIDTH` and `KATA_AGENT_INDEX_THRESHOLD`, or `line_width` and
  `index_threshold` under `[agent_output]` in `config.toml`. See
  [Agent output layout](reference/configuration.md#agent-output-layout).
- Tune duplicate checks on `kata create` (API `0.152.0`): `--boilerplate-body`
  (MCP `lookalike_body: "ignore"`) scores by title alone,
  `--lookalike-exclude-label` leaves issues with that label out of the check,
  and `--lookalikes report` creates the issue anyway and returns matches as
  `lookalikes` instead of refusing (cannot combine with `--force-new`). See
  [Issue lifecycle](reference/cli.md#issue-lifecycle).
- Register `kata mcp serve` as the user-level `kata` MCP server for Claude Code
  and Codex with `kata agent setup --mcp`, and check it with
  `kata agent setup --mcp --check`. Entries managed by another tool are left
  alone and reported as `foreign`. See
  [Use Kata through MCP](workflows/agents.md#use-kata-through-mcp).
- Create a task from MCP without naming a project when a local stdio connection
  starts inside a repository linked to a project in the server's scope. See
  [MCP reference](reference/mcp.md).
- Guard MCP `kata_notify` clears and sends against replaced requests with
  `if_from` (clear only while that sender still holds the slot) and
  `no_replace` (conflict instead of overwriting a held request), matching the
  CLI guards. See [MCP reference](reference/mcp.md).
- Turn off search by meaning from **Settings › Search by meaning** and return
  to word matching (API `0.132.0`). Turning off asks you to restart Kata and
  keeps your provider settings so turning it back on skips re-downloading the
  built-in model. See [Semantic search](guide/semantic-search.md#enabling-it).
- Switch a local SQLite home's search to follow a recorded shared embeddings
  server with `kata daemon local-embeddings --server <url> --model <model>
  --dimension <n>`. The command verifies that the server returns vectors of
  that size, comments out Kata's own provider settings, and rebuilds the index
  when needed. See [Semantic search](guide/semantic-search.md#enabling-it).
- Keep another agent's text from being erased by a stale save with
  `kata edit --expected-content-revision N` or MCP `kata_edit`
  `content_revision` (API `0.53.0`+). Stale saves fail with `revision_conflict`
  and change nothing. See [Issue lifecycle](reference/cli.md#issue-lifecycle).
- Sort ready work with the highest priority first using
  `kata ready --sort priority` and `kata next --sort priority`, leaving the
  default order unchanged. Against an older daemon that cannot sort ready
  issues, `kata ready` reports an error instead of wrongly limited results. See
  [Issue lifecycle](reference/cli.md#issue-lifecycle).
- Set, unset, and read project metadata from scripts with
  `kata projects meta set|unset|get <project> <key> [value]`. See
  [Project metadata from the CLI](reference/metadata.md#project-metadata-from-the-cli).
- Record whether an issue's pull request is `open`, `merged`, or `closed` in
  `work.pr_state`, and find mismatches with filters such as
  `kata list --status closed --meta work.pr_state=open`. Kata rejects other
  values and never polls the forge, so an external tool with forge credentials
  writes the value. See
  [Orchestration conventions](reference/metadata.md#orchestration-conventions-work-keys).
- Filter cron jobs by latest run status in `kata tui` by pressing `s` on Jobs,
  combined with `/` search (API `0.117.0`+; older daemons keep Last loaded run
  and no `s`). **Last run** now reflects each job's latest run rather than only
  the newest 100 loaded runs. See
  [Latest run per job](reference/cron.md#latest-run-per-job).
- Read the latest comment on a cron run's issue (with author and age) in the
  `kata tui` run detail pane, refreshing when the issue changes and retrying
  failed reads with `r`.
- Open the agent session that closed a cron run's issue from `kata tui` with
  **Open in AgentsView** in the run detail's **Issue transcript** section when
  AgentsView is configured and the close recorded a link.
- Keep close transcript links working after AgentsView moves by listing
  previous base URLs in `former_urls` under `[agentsview]` (restart required,
  API `0.136.0` for `UIHistoryEvent.transcript_url`). Kata rebuilds links
  against the current `browser_url` on read without altering stored events. See
  [Closing-session transcripts](reference/configuration.md#closing-session-transcripts).
- Read every readable issue below a filtered collection's rows in one request
  with `include_descendants=true` on `GET /api/v1/ui/snapshot` (API `0.131.0`).
  Descendants of any status and project come back in a separate `descendants`
  object with their parent links.
- Inspect Docbank configuration mode in `GET /api/v1/health` without contacting
  Docbank via the `docbank_config` block (`configured`, and `state` of
  `unconfigured`, `local`, or `remote`, API `0.146.0`). See
  [Health diagnostics](reference/http-api.md#health-diagnostics).
- Retry transient web errors directly in the browser with **Retry** on the
  "Connection unavailable" and "Reconnecting" banners and when Add repository
  cannot read a folder, plus **Check again** on the "isn't set up for browser
  sign-in" page. See
  [Check the current connection](guide/web-ui.md#check-the-current-connection).

**Improvements**

- Refuse duplicate multi-word titles on `kata create` regardless of body
  differences (ignoring case, punctuation, and word order), and sort candidate
  lists by score then last update with each match's state, such as `ref (open)`
  or `ref (closed: done)` (API `0.152.0`). Identical one-word titles are no
  longer refused on title alone.
- Speed up local semantic search, especially with label filters, by reading
  matches in ranked batches. On a local SQLite search of 1,200 issues
  (excluding query embedding), a search filtered to a label on every 5th issue
  dropped from 234 ms to 20 ms (PostgreSQL was not measured).
- Index claim violations in schema 63 (`idx_events_claim_violated`) so
  `kata federation status` answers quickly on spokes with long event histories.
  On a SQLite project with 120,000 events and 20 claim violations, status
  dropped from 27,100 ms to 6.1 ms. See
  [schema 63](development/postgres-migrations.md#schema-63-claim-violation-lookup-index).
- Index claims and pending claim requests by issue in schema 65
  (`idx_issue_claims_issue` and `idx_pending_claim_requests_issue`) and batch
  SQLite federation pruning. Deleting 1,000 issues while other issues held
  50,000 claims and 20,000 claim requests dropped a SQLite federation prune from
  14.8 s to 46 ms. See
  [schema 65](development/postgres-migrations.md#schema-65-claim-issue-indexes).
- Load the web **Logbook** in pages of 100 closed tasks with **Show more**
  (and **Load all** after 1,000). On a synthetic workspace with 12,601 closed
  tasks behind a throttled hub, first rows appear in 84 ms instead of 3.8 s.
  See [Navigate projects and collections](guide/web-ui.md#navigate-projects-and-collections).
- Reuse already-loaded open tasks when returning from **Delegated** or
  **Today** to **Inbox** for default open rows (direct links, filters,
  searches, and selected tasks still fetch from the server). On a synthetic
  workspace with 4,386 open tasks behind a throttled hub, returning from
  Delegated to Inbox dropped from 1,467 ms to 23 ms to first rows.
- Show matching tasks in the web **New task** dialog and when adding a Board
  card on duplicate titles, letting you click a match to open it or press Add
  again to create it anyway instead of showing a bare `duplicate_candidates`
  error.
- Accept capitals and spaces in the web task label editor (`Customer Report`
  becomes `customer-report`), and guide priority entries such as `P1` to the
  Priority control (or Add menu when unset) instead of printing a CLI command.
- Show the review note left on a `needs-review` task on the web task page and
  on Board compact cards on hover.
- Place **Scheduled** directly below **Needs attention** in the web sidebar and
  remove the **Today** sidebar row while keeping `?view=today` links working.
- Show `closed_reason` and `successor` in MCP `kata_show`, `kata_list`, and
  `kata_search` results.
- Include `kata_project_create` in the startup tool list of
  `kata mcp serve --all` so clients such as Codex that read the tool list once
  at startup can create projects immediately.
- Return HTTP `499` with code `client_closed` when a client disconnects during
  an HTTP request (including held federation watches and long polls) instead of
  500 or 503, keeping real server failures on 5xx.
- Write an `authorization failed` line (with failed step, method, path, and
  error) to `daemon.log` whenever an authorization check returns HTTP `500`,
  keeping the client response generic.
- Explain how to recover when `kata federation leave` fails because the hub
  refuses its enrollment list with 401, 403, or 404, preserving the hub's
  message and suggesting `--hub-token-env` or `--local-only`.
- Report `Optional hub-side federation request signing is off` instead of
  `Federation signing is not configured` in `kata doctor`, reflecting that
  request signing is optional and does not determine `verified` creations.
- Include `error.data.project` (the project `kata init` would create) beside
  `error.data.alias` in `project_not_initialized` errors for unregistered Git
  aliases.
- Name the missing reference (for example, `zzzz: issue not found`) when one
  lookup in a `kata wait` batch fails, keeping the same error code and exit
  status.
- Explain when a restore to a fresh SQLite path is refused while the source
  daemon runs in the current Kata home, pointing to a separate idle Kata home
  so the source daemon can stay running.
- List up to ten open child refs in the hint when `kata close --agent` refuses
  to close a parent with open children, plus a count and `kata show --json`
  command when more remain (scoped callers still get the general refusal).
- Print every close evidence type in `kata close --agent` success output,
  including `confirmed:` and `refuted:` claims with full comment UIDs and
  `file:` citations with source alias and relative path.
- Report `existing comment reused` instead of `comment appended` when a retried
  `kata comment` with the same idempotency key reuses an existing comment.
- Hide the "creation: legacy" line in `kata tui` issue and comment details.

**Bug fixes**

- Exit with code 130 and kind/code `canceled` when `kata wait` is interrupted
  with Ctrl-C or SIGTERM instead of exit 1 (`internal`); `--timeout` still
  exits 8.
- Return `ref` as `project#ref` on multi-project and allowlist MCP servers so
  references from `kata_create` work directly with `kata_claim` and other write
  tools (single-project servers keep short refs).
- Mark `project` as required in MCP tool schemas for project-scoped tools such
  as `kata_create` on multi-project servers while keeping cross-project tools
  (`kata_search`, `kata_list`, `kata_ready`) optional.
- Give same-named Git repositories without remotes (such as `~/work/api` and
  `~/personal/api`) separate projects on `kata init` (API `0.133.0`), prompting
  for `--project` when every candidate name is taken and asking to upgrade
  against older daemons unless `--project` is passed. See
  [Workspaces and projects](guide/workspaces-projects.md).
- Allow direct spokes with cross-project links to move to
  `kata federation bridge connect` one project at a time or via fresh connect
  without failing with `409 relay_cross_project_links` or losing events the
  daemon previously pushed as a direct spoke.
- Sync both projects when joining two linked local projects to a hub with
  `--adopt-existing` even when the hub assigns a different actor in each
  project.
- Recover a relay after its root hub is restored from a backup several resets
  older by resending acknowledged edits the backup lost instead of failing on a
  reset mismatch.
- Recover a hub restored from a backup taken before a root signing key rotation
  by letting a directly connected relay offer its signed rotation chain (API
  `0.134.0`; against older hubs the relay keeps its grant and reports the
  original conflict).
- Exit with code 5 and JSON code `project_merge_uid_conflict` naming the UID
  when a repeated project merge hits an existing project UID instead of
  returning an internal error.
- Show titles of linked tasks in the web **Links** section even when the active
  list filter (such as **Open**) hides those tasks (API `0.153.0`).
- Keep local SQLite reads available while writes queue behind a long
  transaction by giving reads their own pool (up to eight connections on a
  writable store instead of four).
- Send expected query and document prefixes for models on named shared
  embeddings servers (`Nomic Embed Text v1.5`, `EmbeddingGemma`, `Nemotron 1B`,
  and `Nemotron 3.5 Embed 8B` on SQLite) while letting user-set prefixes win.
- Accept PostgreSQL embeddings up to 16,000 dimensions (such as full
  4,096-dimension Nemotron 3.5 Embed 8B) and search them by exact cosine scan
  instead of capping at 4,000.
- Allow explicit host-local storage exports (`KATA_DSN` / `KATA_DB`, plus
  `KATA_POSTGRES_SCHEMA` on PostgreSQL when the profile sets a home) via
  `kata export --allow-running-daemon` while `active_daemon` selects a local
  profile.
- Return `not_found` (exit 4) from `kata export --project-id` for a missing or
  negative project ID instead of `internal` or widening the export to every
  project.
- Accept `--dry-run` again alongside `--dry` on `kata close`, `kata move`, and
  `kata agent-hook`, and exit with code 2 before any write if repeated flags
  disagree (such as `--dry --dry-run=false`).
- Stop confirmations and refutations edited below 40 characters from counting
  as close evidence on `verify.required` issues, keeping redacted objections
  open and stopping shortened rebuttals from resolving them.
- Report the hub's assigned local bound actor as `timed_claim_actor` in
  `kata status` on push-enabled direct-enrolled spokes when it differs from
  your actor (API `0.135.0`).
- Preserve hooks tagged by another manager when installing or uninstalling
  Kit-backed agent hooks unless `--replace` is passed.
- Keep the `kata tui` tab row on the terminal background in dark and light
  themes without a gray band behind part of the row.
- Refresh the web **Settings › Search by meaning** state immediately when
  returning to the page after enabling search by meaning elsewhere.

**Dependency updates**

- Update `go.kenn.io/kit` to `v0.70.1-0.20261218014413-4197a79e73b5` (from
  `v0.67.1-0.20261214134858-ad8171bbfc0b`).
- Update `@kenn-io/kit-ui` to digest `b3f0648` (from `68cd231`).
- Update `modernc.org/sqlite` to `v1.64.0` and `modernc.org/libc` to `v1.83.0`
  so SQLite memory requests skip a shared process lock.
- Update `parse5` to `v8.1.1` for security fix CVE-2026-133245.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for
  `kata brief` / `kata_brief`, `kata agent setup --mcp`, `kata projects meta`,
  `work.pr_state`, `kata ready --sort priority`, `kata edit
  --expected-content-revision`, restored `--dry-run`, schema 63 claim violation
  indexing, full-width 16,000-dimension PostgreSQL embeddings, Docbank health
  configuration reporting, `[agentsview].former_urls`, TUI cron status
  filtering, latest comments, AgentsView transcript links, and styling fixes,
  Web UI Logbook paging, warm Delegated/Today caching, and sidebar cleanup, MCP
  `kata_notify` guards and closure reasons/successors, foreign agent-hook
  preservation, close evidence output and open child hints, verdict length
  enforcement, `kata status` `timed_claim_actor`, `kata wait` cancellation and
  missing-ref diagnostics, host-local `kata export` and import conflict fixes,
  and daemon authorization and federation diagnostics.
- Thanks to [Rod Boev](https://github.com/rodboev) for turning off search by
  meaning from Settings, `kata daemon local-embeddings --server`, ranked-batch
  local semantic search, named embedding server model prefixes, same-named
  local repository project naming, MCP repository defaulting, required
  `project` schemas, `project#ref` references, and startup
  `kata_project_create`, relay recovery for multi-reset and key-rotation hub
  restores, adopted cross-project link sync, web UI retry controls, duplicate
  matching on New task and Board Add card, natural labels, review notes, and
  search settings refresh, and the `modernc.org/libc` update.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  SQLite read-pool separation, showing titles of filter-hidden linked tasks in
  the web UI (API `0.153.0`), per-process API schema caching, Kit OpenAPI
  schema walking, shared-link preview metadata, pre-release changelog and user
  documentation updates, and CI and merge queue improvements.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for read-only identity
  tokens (schema 64, API `0.151.0`), `kata show --agent` / `kata next --full
  --agent` / `kata brief --agent` comment indexing and line wrapping, smarter
  `kata create` look-alike matching and options (API `0.152.0`),
  `include_descendants` on UI snapshots (API `0.131.0`), and
  `error.data.project` on `project_not_initialized`.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for schema 65 claim
  issue indexes and batched SQLite federation pruning, HTTP `499 client_closed`
  handling, programmatic TUI screenshot capture, and docs build cleanup.
- Thanks to [Wes McKinney](https://github.com/wesm) for migrating direct spokes
  with cross-project links to `kata federation bridge connect` and keeping
  `cmd/kata` tests within CI time limits.

## 0.27.0
<small>2026-12-14</small>

Kata 0.27.0 switches built-in semantic search to Granite for much faster local
indexing and brings search by meaning to the web search box. The Web UI adds
one-click local **Done** closes, **Mark handled** on task pages, **Add
repository** from the empty Inbox, **Connect Docbank** in **Settings ›
Attachments**, per-person token switching in **Settings › Access**, and draft
persistence across views and reloads. External sync adds GitLab issue sync and
upstream issue publishing. Closing work gains claim verification and local file
evidence, and `show`, `search`, and `list` display close reasons and
successors. Cron expands with cross-project fleet reads, latest-run filters,
portable export/import/copy bundles, local runtime heartbeats, batch run
pruning, native delivery and `--why` dispatch diagnostics, mutation receipts,
separate `define` and `observe` team grants, and TUI archive/restore and 30-day
run statistics. This release also adds explicit teammate contributor
attribution, unblock notifications, `kata notify --follow-up`,
configured-daemon pinning in `.kata.local.toml`, faster keyed closes and
comment verdict lookups, and schema 62.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.27.0)
· [Changes since 0.26.0](https://github.com/kenn-io/kata/compare/v0.26.0...v0.27.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.27.0 upgrades the database from schema 60 to schema 62, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- SQLite upgrades in place at startup: schema 61 adds the empty
  `cron_access_policies` and `cron_access_teams` tables and
  `idx_cron_access_teams_team`, and schema 62 adds the partial index
  `idx_events_close_idempotency`. Development builds now refuse to migrate an
  existing SQLite database unless you pass
  `kata daemon start --allow-dev-migration` or set
  `KATA_ALLOW_DEV_MIGRATION=1` (release builds, fresh databases, and PostgreSQL
  are unchanged).
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. Reapply
  runtime role grants for `cron_access_policies` and `cron_access_teams` unless
  default privileges already cover new tables; building
  `idx_events_close_idempotency` in schema 62 reads `events` once and blocks
  writes to `events` while it runs. See the
  [upgrade procedure](operations/postgres.md#upgrade-ceremony),
  [schema 61](development/postgres-migrations.md#schema-61-cron-access-policy-tables),
  and [schema 62](development/postgres-migrations.md#schema-62-close-idempotency-index)
  migration requirements.
- Built-in embeddings: stock Nomic configurations switch to Granite (384
  dimensions) and rebuild in the background while keyword search stays
  available. Customized Nomic settings, chosen models, and models set through
  the environment stay in place. Shared-project receivers follow their producer
  after restarting.
- Key file permissions: every configured token file, API key file, and GitHub
  App key now follows one private-file rule. A user-owned `0644` GitHub App key
  now fails until you run `chmod 600`.
- Agent hooks: rerun `kata agent-hook install opencode` with your original
  flags and restart OpenCode so task-tool subagents stop receiving the lead's
  contract and inbox. Rerun `kata agent setup` or
  `kata agent-hook install codex` to update Codex hook matchers so forked
  sessions run Kata's start and contract hooks.
- Federated unblock notifications: `notify_on_unblock` sweeps run on the
  project's hub, so upgrade the hub to 0.27.0 before relying on it for a
  federated project.
- Cron run pruning: `kata cron run prune` runs only on the project's owning
  hub (replicas refuse it) and rebuilds direct spokes, relays, and browser
  streams without the removed runs.

**New features**

- Find tasks by meaning from the web search box when **Search by meaning** is
  on (API `0.130.0`). Typing a description such as "stop brute force attacks"
  now finds "Rate limit login attempts", as `kata search` already did. With the
  setting off, or from another computer, search works as before. See
  [Filters, columns, and layout](guide/web-ui.md#filters-columns-and-layout).
- Close a task with **Done** and no note or evidence in a local web session,
  from the task page or the Board's **Closed** column. The CLI, MCP tools,
  remote sessions, and tasks marked as needing confirmation still require
  evidence, and the task page shows a refused close's error inside the form.
  See [Work on a board](guide/web-ui.md#work-on-a-board).
- Clear a task's **Needs attention** box from its page with **Mark handled**,
  clearing an agent's flag, a request, or the `needs-review` label while
  keeping the task's status and owner. See
  [Needs attention](guide/web-ui.md#needs-attention).
- Link a Git repository from the empty web Inbox with **Add repository**, which
  opens the folder picker in a direct local session (pages signed in with a
  token still show `kata init`). The dialog hides `.git`, `.cache`, and other
  dot-folders until you tick **Show hidden (N)** and remembers the choice for
  the session. See
  [Navigate projects and collections](guide/web-ui.md#navigate-projects-and-collections).
- Turn on file attachments from the web UI with **Connect Docbank** in the new
  **Settings › Attachments** category, or on a task after a "Kata isn't
  connected to Docbank" error (API `0.125.0`). Requires Docbank on Kata's
  machine and a daemon that can restart itself; otherwise Kata shows the setup
  command or `[docbank]` config to add. See
  [Connect from the web UI](guide/attachments.md#connect-from-the-web-ui).
- Switch a shared-token server to per-person tokens from **Settings › Access**
  in the web UI (API `0.124.0`). Kata saves `require_token_identity`, restarts,
  and asks you to create your own token, refusing the switch if the restarted
  server would start with a different shared token. Per-person mode now ignores
  `[mcp]` token settings instead of refusing to start when MCP is on. See
  [Switch to per-person tokens](guide/web-ui.md#switch-to-per-person-tokens).
- Configure a plain-HTTP Docbank on a trusted private network with
  `kata docbank setup --url <url> --trust-private-network`, which writes
  `trust_private_network = true` into `[docbank]`. Public IP addresses stay
  refused. See
  [Connect from the terminal](guide/attachments.md#connect-from-the-terminal).
- Mirror a GitLab.com or self-managed GitLab project's issues, user notes, and
  same-project parent links into Kata with
  `kata sync gitlab enable --repo group/subgroup/project`. Status sync is
  one-way by default; `--status-sync=two-way` pushes Kata close and reopen
  actions back to GitLab. Self-managed hosts must be listed in
  `KATA_GITLAB_SYNC_ALLOWED_HOSTS`, and confidential issues, internal or system
  notes, cross-project or epic parents, and post-import note edits or deletions
  are not mirrored. See [GitLab sync](operations/gitlab-sync.md).
- Publish an open native issue to GitHub, Notion, Linear, Plane, TickTick,
  Todoist, or Twenty with `kata sync <provider> publish <issue-ref>` (API
  `0.123.0`), linking the new upstream object to the same issue so future
  imports update it instead of creating a duplicate. If the create response is
  lost, sync status reports `pending_publication` until you adopt the remote
  object with `--adopt <remote-id>` or record that none was created with
  `--resolve-not-created`. See
  [Publish a native issue](reference/cli.md#publish-a-native-issue) and
  [Restore with published issues](operations/backup-restore.md#restore-with-published-issues).
- Cite independently confirmed claims when closing with
  `kata close --done --confirmed c:<claim>`, or refuted claims on `wontfix`,
  `duplicate`, and `superseded` closes with `--refuted c:<claim>`, and set
  `verify.required` to `true` on an issue to require a confirmed citation
  before a `done` close (API `0.127.0`).
- Cite local files as evidence on `done` and `audit-no-change` closes with
  repeatable `--file <source>:<path>` flags pointing at directories configured
  under `[file_evidence.sources.<alias>]` in the daemon `config.toml`, and
  check whether cited files changed with `kata evidence <ref>` or the MCP
  `kata_file_evidence` tool (API `0.127.0`). See
  [File evidence](reference/configuration.md#file-evidence) and
  [File Evidence Endpoint](reference/http-api.md#file-evidence-endpoint).
- See why a closed issue closed in `kata show`, `kata search`, and `kata list`,
  plus the replacing issue for `duplicate` and `superseded` closes. JSON
  responses carry `successor` on API `0.121.0` or newer; against older daemons
  the CLI prints the reason alone. See
  [Closed issue successor](reference/http-api.md#closed-issue-successor).
- Wake an issue's owner (or author when unowned) when its last open blocker
  closes by setting `notify_on_unblock` to `true` on the issue. Closing or
  deleting a blocker, or archiving its project, triggers the inbox request, and
  a new or reopened blocker withdraws an unread request. Federated projects
  require a 0.27.0 hub. See [issue metadata](reference/metadata.md).
- Request someone's attention and set the issue's follow-up date atomically
  with `kata notify --follow-up <date-or-time>` (API `0.120.0`). Cannot be
  combined with `--clear` or `--broadcast`. See
  [Waiting on a person](workflows/agents.md#waiting-on-a-person).
- Record which teammate made each native issue or claim change with
  `--teammate`, `KATA_TEAMMATE`, `X-Kata-Teammate`, or per-call MCP `teammate`
  (API `0.113.0`), and see retained display contributors such as
  `coordinator / writer` in `kata show`, `kata events`, `kata tui`, MCP
  summaries, and the Web UI (API `0.116.0`). Accountable actors and inbox
  routing stay unchanged, and hooks no longer inherit `KATA_TEAMMATE`. See
  [Request contribution](reference/http-api.md#request-contribution).
- Link a folder and finish a write command in one step: running `create`,
  `comment`, `edit`, or another issue mutation in an unlinked folder on an
  interactive terminal asks `No Kata project here. Run kata init now? [y/N]`.
- Configure `kata search`'s default status filter with `[search] default_status`
  (`open`, `closed`, or `all`) in user `config.toml`; `--status all` overrides
  it and `kata doctor` flags invalid values. See
  [Default status for search](reference/configuration.md#default-status-for-search).
- Pin a workspace to any configured daemon, including remotes, with
  `server.daemon` in `.kata.local.toml`, using that catalog entry's settings
  including `allow_insecure`. See
  [Local override](reference/configuration.md#local-override).
- Inspect which catalog entry and source Go client discovery chose on
  `DiscoveredDaemon` (`Name`, `Source`) and read each `CatalogDaemon` entry's
  non-secret fields (`URL`, `Home`, `InstanceUID`, `AllowInsecure`,
  `TokenSource`). See
  [Go client](reference/go-client.md#check-which-daemon-discover-selected).
- Grant cron definition rights and run observation rights to separate teams
  with `kata cron access show <project>` and `kata cron access set <project>`
  (`--define`, `--define-team`, `--observe`, `--observe-team`, schema 61, API
  `0.128.0`). Existing projects keep `any` for both until an owner sets a
  policy. See [cron permissions](reference/cron.md#permissions).
- Read cron jobs and runs across all authorized projects in one request with
  `GET /api/v1/cron/jobs`, `GET /api/v1/cron/runs`, `kata cron job list --all`,
  `kata cron run list --all`, and MCP `kata_cron_jobs` / `kata_cron_runs`
  without `project` in `allowlist` and `all` modes, with run filters for
  `--issue-uid`, `--executor-label`, `--by-teammate`, and `--since` (API
  `0.109.0`). Job reads also include each job's latest run and filter by
  last-run `--status`, including `never_ran` (API `0.117.0`). See
  [Read cron across projects](reference/cron.md#read-cron-across-projects).
- Export cron jobs and workflows to portable bundles with `kata cron export`
  (`--all` requires API `0.112.0` to report held legacy workflows), load them
  from a file or stdin with `kata cron import` (`--dry-run`, `--keep-enabled`,
  `--map-issue`), copy them between projects or daemons with `kata cron copy`,
  and use MCP `kata_cron_export` and `kata_cron_import`. See
  [Export definitions](reference/cron.md#export-definitions),
  [Copy jobs and workflows](reference/cron.md#copy-jobs-and-workflows), and
  [Native cron through MCP](reference/mcp.md#native-cron-through-mcp).
- Inspect native recurring job delivery progress (pending due count, next due
  time, latest delivered child) in `kata cron job show`, `kata cron job list`,
  and MCP `kata_cron_job` / `kata_cron_jobs` (API `0.119.0`, with fallback on
  older daemons), and ask why a job did not dispatch with
  `kata cron job show <job-uid> --why` or MCP `kata_cron_job_dispatch` (API
  `0.118.0`). See
  [Delivery status](reference/cron.md#delivery-status) and
  [Dispatch decisions and skipped occurrences](reference/cron.md#dispatch-decisions-and-skipped-occurrences).
- Report local cron adapter heartbeats with `kata cron runtime beat` and
  inspect reported adapters (including idle ones and version mismatches) with
  `kata cron runtime list` or MCP `kata_cron_runtimes` (API `0.115.0`).
  Observations live in daemon memory and clear on restart. See
  [Runtime observations](reference/cron.md#runtime-observations).
- Preview and delete old terminal cron runs in bounded batches on the owning
  hub with `kata cron run prune --older-than <duration>` (API `0.114.0`,
  previews by default, deletes with `--force`, keeps newest `--keep` runs per
  job/workflow with default 10, preserves `running` runs). See
  [Run retention](reference/cron.md#run-retention).
- Pass `--receipt` to `kata cron job create`, `update`, or `restore` for a
  versioned JSON envelope combining the saved job and an advisory schedule
  preview. See [Mutation receipts](reference/cron.md#mutation-receipts).
- Read a cron job's locally retained definition history from MCP with
  `kata_cron_job_history`, with paging and optional diffs. See
  [Native cron through MCP](reference/mcp.md#native-cron-through-mcp).
- Archive and restore cron jobs and workflows in `kata tui` with `x` (checking
  the selected revision) and toggle archived definitions with `a`; page a job's
  own runs 20 at a time with **Load older runs** and inspect its 30-day run
  count, success rate, median and p95 duration, and failure streak (API
  `0.89.0`+); and view job/workflow authors and run actor and executor
  attribution in `kata tui`. See
  [Terminal UI](reference/cli.md#terminal-ui),
  [Run statistics](reference/cron.md#run-statistics), and
  [Actor and runtime visibility](reference/cron.md#actor-and-runtime-visibility).

**Improvements**

- Use Granite (384 dimensions) instead of Nomic for built-in semantic search
  embeddings. On 500 synthetic issues on one CPU core with no GPU, indexing
  dropped from 201 s to 24 s. Stock Nomic setups migrate in the background
  while customized recipes stay in place. See
  [Semantic search](guide/semantic-search.md#enabling-it).
- Index keyed close receipts in schema 62 (`idx_events_close_idempotency`) so
  `kata close --idempotency-key` checks keys without scanning a project's event
  history. On a copy of a 2.6 GB SQLite store, end-to-end keyed closes dropped
  from 0.43–0.72 s to 0.02 s. See
  [schema 62](development/postgres-migrations.md#schema-62-close-idempotency-index).
- Start comment verdict chain lookups from the task's own comments: opening a
  task with 800 comments in a 50,000-task project dropped from 34,516 ms to
  40 ms.
- Verify streamed attachment downloads against their recorded SHA-256 digest
  and exact size at every hop (API `0.122.0`), aborting truncated, oversized,
  or substituted bodies while keeping older hubs, relays, and legacy unmarked
  references streaming cleanly. See
  [Use attachments through project relays](guide/attachments.md#use-attachments-through-project-relays).
- Fail over quickly when a remote hub or daemon publishes multiple addresses
  and one stops answering: connections split a 6 s budget across addresses
  (~3 s each for two), remote request budgets (including `KATA_HTTP_TIMEOUT`)
  are at least 11 s, dead HTTP/2 connections close after a missed ping, and
  `kata events --tail` reconnects after 60 s without data.
- Distinguish refused cross-server and relay links from read-only projects
  (API `0.110.0`): cross-server link writes now return
  `409 link_server_mismatch` with `data.spoke_project` and `data.other_project`,
  and relay-boundary refusals return `409 relay_link_unsupported` instead of
  `federated_read_only`. See
  [Adopting an existing project](operations/federation.md#adopting-an-existing-project).
- Show a retry hint from `kata search` when `[search].default_status` hides
  every match on the first page (`excluded_closed` or `excluded_open` in JSON
  `hints`). See
  [Default status for search](reference/configuration.md#default-status-for-search).
- List `kata_close` and `kata_projects` in the startup tool list of
  `kata mcp serve` so clients that cache only the first tool list, such as
  Codex, can close tasks and list projects without refreshing.
- Show on every daemon sharing a PostgreSQL database why a busy hub holds a
  project's downloads and when the next retry runs (API `0.126.0`), surfacing
  the runner leader's saved `sync_retry` for projects paused by another
  project's `429` or `503`.
- Recover provider-managed spokes automatically after an authorization denial
  clears or a credential rotation ends an enrollment, without editing
  `config.toml`, purging local data, or restarting Kata; `kata federation
  status` reports `provider: denied` while retrying.
- Guard existing SQLite databases from accidental migration by development
  daemon builds unless `--allow-dev-migration` or `KATA_ALLOW_DEV_MIGRATION=1`
  is set.
- Keep PostgreSQL issue lookups by UID prefix on index plans instead of falling
  back to sequential scans after repeated queries.
- Apply one private-file rule to every configured token file, API key file, and
  GitHub App key, and omit configured token and API key file paths from health
  and error output.
- Report accurate offline hook status for Pi, OpenCode, and other non-Claude /
  non-Codex agents in `kata agent setup --check` and `kata doctor`, naming the
  `kata agent-hook install` command for missing or partial installs.
- Skip injecting the Kata contract and lead inbox into OpenCode subagents
  started with a parent session, and cap the v1 plugin's parent lookup to one
  call with a 10 s timeout. See
  [Native extension setup](workflows/agents.md#native-extension-setup).
- Share one top tab navigation bar across all `kata tui` screens (`Tab` /
  `Shift+Tab` cycle all four tabs in full-width issue and cron lists) and show
  the connection banner below it only when attention is needed.
- Keep unsaved web task descriptions and comments per browser tab when opening
  another task, visiting the board or Settings, or reloading the page (a
  sign-in renewal clears description drafts).
- Improve web UI feedback and layout: display **Settings** categories as
  wrapping pills across the top, explain why a project's sync is held and when
  it retries in Project sync, give actionable next steps on failed GitHub
  imports and plain-folder Add repository attempts (plus Dismiss on Inbox
  import errors), mark Evidence value required beside a disabled **Complete**
  button, tell users "Restart Kata to finish." with a **Restart Kata…** button
  in **Search by meaning**, open Inbox focused on "Add a task" when clicking
  **New task** on a fresh Kata, and show "No tasks match" with a clear-filters
  hint and a loading spinner while the app initializes.

**Bug fixes**

- Save the first task typed into a new web Inbox on the first Enter, and start
  **New task** on a project page with that project selected.
- Keep date-only issues ready when the local clock rolls back into the previous
  day, and open skipped dates at the start of the next existing day.
- Stop `kata agent setup --check` from flagging a working portable Codex hook
  that invokes `kata` instead of an absolute path as outdated.
- Strip surrounding quotes when pasting a Windows "Copy as path" folder into
  the web **Add repository** dialog.
- Fall back to the default horizontal split in the web issue list when a saved
  split setting is broken, while preserving saved sorts, columns, widths, and
  graph layouts.
- Fix web layout alignment for 1px split handles, button text baselines,
  desktop single copy-command widths, and empty Inbox option icons.
- Give repositories whose Git remotes share a final path segment (such as
  `personal-co/api` and `work-co/api`) separate projects on `kata init` (API
  `0.129.0`), while `--project` and committed `.kata.toml` continue to share a
  project explicitly. Existing shared repositories stay shared until split with
  `kata init --project <new-name> --replace --reassign`.
- Clear `Reconnecting` in `kata tui` after a successful reconnect even while
  the event stream stays idle, and label counts as `loaded` in the TUI header
  (including split and short layouts) when a project exceeds the working-set
  cap.
- Stop Pi child sessions from receiving the lead's contract and inbox on each
  prompt while the lead is alive and the session, issue, daemon, and working
  directory match.
- Bind the comment graph issue scope as one parameter so tokens scoped to large
  subtrees no longer hit SQLite's or PostgreSQL's SQL variable limits.
- Refuse SQLite source imports and issue syncs that would store a parent cycle,
  return `400 validation` for cycles and `409 parent_already_set` for an
  already-parented child on both backends (instead of `500`), and accept
  single-batch parent/child swaps regardless of item order.
- Look up all of a cron run's sessions in AgentsView in parallel instead of
  queuing four at a time, preventing false `usage lookup budget exhausted;
  retry` errors in `kata cron run usage`. See
  [Live run cost](reference/cron.md#live-run-cost).
- Resolve visible cross-project issues passed to `kata close --superseded-by`
  and `--duplicate-of` as qualified references or ULIDs.
- Run Kata's attention-start and contract hooks on forked Codex sessions;
  setup now recognizes older hook matchers as incomplete and refreshes them.
- Allow an agent to claim a task assigned to it from the web task page without
  `--force` on a local tokenless daemon while still refusing claims under a
  different name once claimed.
- Stop web scheduling without sign-in from raising **Needs attention**
  reminders when the date arrives, withdrawing reminders already raised that
  way while keeping tasks under **Today**.
- Require browser sign-in setup on shared ports for requests carrying
  `Sec-Fetch-Site` unless served over a direct loopback local session or
  `--insecure-readonly`.
- Detect GitHub CLI installed on Windows after Kata started by checking
  `C:\Program Files\GitHub CLI\gh.exe` when `gh` is not on `PATH`.
- Set Kata's Linux Unix socket to mode `0600` (exiting if that fails) so local
  clients can connect cleanly with owner-only permissions.
- Return MCP tool results as JSON text alongside structured content for every
  tool except `kata_skills` so text-only clients can read them.
- Report an unusable `[federation.signing] external_url` (or `--hub-url` with
  signing flags) as a configuration error naming the field and its `https` rule
  instead of reporting an invalid request signature.
- Give each MCP Events webhook delivery its own `msg_` `webhook-id` (preserved
  across retries) instead of reusing the event ID, and return `Forbidden`
  (`-32024`) with `destination_not_allowed` when native MCP clients request a
  private callback without a trusted grant. See
  [Deduplicate by webhook-id](operations/mcp-events.md#deduplicate-by-webhook-id).
- Keep `kata claim --if-unowned --ttl` on push-enabled spokes inside the client
  budget when the hub is slow, returning retryable `federation_offline`,
  `server_busy`, or `claim_pending` with exit code 7 instead of
  `daemon_unavailable` at 5 s.

**Dependency updates**

- Update `go.kenn.io/kit` to `v0.67.1-0.20261214134858-ad8171bbfc0b` (from
  `v0.66.0`).
- Update `@kenn-io/kit-ui` to digest `68cd231`.
- Update `golang.org/x/net` to `v0.64.0` for security fixes GO-2026-7051 and
  GO-2026-7052.
- Build with Go 1.27.5, which includes standard library security fixes
  GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, and
  GO-2026-7052.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for Granite built-in
  embeddings, web search by meaning, local web Done closes, task-page Mark
  handled, empty-Inbox Add repository and hidden-folder filtering, web Connect
  Docbank and per-person token switching, web draft persistence and Settings
  pills, workspace `server.daemon` pinning, interactive `kata init` prompts on
  unlinked writes, remote-derived project naming, faster comment verdict chains
  and single-parameter comment scopes, shared-PostgreSQL sync retry reporting,
  unified key file rules, shared-port sign-in guards, owner-only Linux sockets,
  text-only MCP results, and startup `kata_close` / `kata_projects` listing.
- Thanks to [Wes McKinney](https://github.com/wesm) for GitLab issue sync,
  upstream issue publishing, close claim verification and local file evidence,
  separate cron `define` and `observe` grants (schema 61), cron job latest-run
  visibility, portable bundle import/copy and MCP sync, local cron runtime
  heartbeats, batch run pruning, native delivery status and `--why` dispatch
  explanations, mutation receipts, teammate request attribution and display
  contributors, `kata notify --follow-up`, streaming attachment SHA-256
  verification, TUI shared tabs, run paging, and 30-day stats, offline hook
  checks, dev-build SQLite migration guards, PostgreSQL UID prefix plan checks,
  spoke timed-claim budget fixes, PyPI install docs, and the Go 1.27.5 update.
- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for
  cross-project cron fleet reads and run filters, cron bundle export, TUI cron
  actor and runtime attribution, MCP `kata_cron_job_history`, MCP Events
  per-delivery `webhook-id` generation, `kata close --file`, cross-project
  close successors, Pi child-session filtering, forked and portable Codex hook
  fixes, date-only midnight rollback fixes, and TUI `loaded` count and idle
  reconnect fixes.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for TUI cron archive and
  restore, `notify_on_unblock` wakeups, closed issue reasons and successors,
  configurable `[search].default_status` and hidden-match hints, distinct
  cross-server and relay link refusal codes, OpenCode subagent skipping and
  bounded parent lookups, `kata docbank setup --trust-private-network`,
  signing `external_url` error diagnostics, and Go client discovery metadata.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for multi-address
  remote failover and `kata events --tail` idle reconnect, parallel AgentsView
  usage lookups, and provider-managed spoke recovery.
- Thanks to [Joi Ito](https://github.com/Joi) for indexing keyed close receipts
  (schema 62).
- Thanks to [Drew Robinson](https://github.com/ocean) for refusing parent-cycle
  imports on SQLite and returning consistent validation and conflict codes.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  pinning the CI pgvector image by digest.
- Thanks to fmcmac for co-authoring GitLab issue sync.

## 0.26.0
<small>2026-12-08</small>

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. This
  release advances the database from schema 59 to schema 60 to add the
  `idx_events_cron_summary_v2` and `idx_cron_runs_summary_v2` partial indexes,
  and older binaries cannot open the result. SQLite upgrades in place on
  startup. On PostgreSQL, stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials; building the
  indexes blocks writes to `events` and `cron_runs` while the migration runs.
  Existing runtime role grants stay sufficient when upgrading from schema 50 or
  later. See the
  [schema 60 migration requirements](development/postgres-migrations.md#schema-60-cron-run-summary-indexes).
- Federated cron upgrades: upgrade hubs, spokes, relays, and adapters before
  enabling structured run summaries (`cron_run_summary_v2`, API `0.102.0`) or
  authoring literal `argv` workflow steps (`cron_workflow_argv_v1`, API
  `0.107.0`). Older peers receive `409 unsupported_event_features`, and
  downgrading prevents reading stored v2 summaries. Before sending structured
  summary fields, CLI-based adapters should check `cron_run_summary_v2` in both
  `event_features` (daemon) and `cli_features` (local CLI) from
  `kata cron capabilities --json`.
- Codex hooks: rerun `kata agent setup` or `kata agent-hook install codex` to
  update existing `SessionEnd` hooks from 10 seconds to 3 seconds in place and
  clear Codex's timeout clamp warning.

**New features**

- Make issue discovery and mutation tools available at startup in
  `kata mcp serve`.
- Close abandoned running cron runs under your own attribution with
  `kata cron run reap <run-uid>` (API `0.108.0`). Reap previews by default,
  `--apply` records an `unknown` outcome while keeping the original starter,
  summary, and start/end timestamps, and `--force` permits reaping before a
  run's stale deadline or when its stored job definition cannot be decoded by
  this daemon.
  Reap does not stop a running process, and a late adapter can still report the
  final outcome after refreshing the revision. See
  [Reap abandoned evidence](reference/cron.md#reap-abandoned-evidence).
- Define literal `argv` steps (`kind: "argv"`, `argv: [...]`) in cron workflows
  so adapters execute programs directly without shell parsing (API `0.107.0`,
  `cron_workflow_argv_v1`), inspect and edit them in `kata tui`, and fail
  closed with `unsupported_step` on adapters that do not support a step kind.
  See [Workflow definitions](reference/cron.md#workflow-definitions).
- See who last changed a cron job or workflow definition with `updated_by` on
  mutation, show, and list responses in the HTTP API (`0.106.0`), CLI JSON, and
  MCP results, while `author` keeps the original creator (`updated_by` is
  `null` when the winning definition event is not held locally, such as after a
  federation baseline). See [Definitions](reference/cron.md#definitions).
- Author cron jobs with version-matched decision rules from `kata cron guide`
  (`--json` for `{"guide": ...}`) or `kata_skills {"name":"cron"}`. The shared
  guide covers job kinds, known identifiers, agent and model selection,
  staggered schedules, delivery checks, and reporting the next occurrence. See
  [Author cron jobs with an agent](guide/cron-authoring.md).
- Record structured cron run reasons, triggers, steps, usage, and log
  references (`cron_run_summary_v2`), inspect them in `kata tui`, and filter
  history by reason through the CLI (`--reason`), HTTP API (`0.102.0`), and
  MCP. Structured summaries and reason filtering require daemon API `0.102.0`
  or newer; the CLI and MCP refuse older daemons with an upgrade message.
  Existing v1 summaries remain supported, and the two new schema 60 indexes keep
  hub structured-evidence checks flat as run history grows. See
  [Structured run summaries](reference/cron.md#structured-run-summaries).
- Install or remove attention-only agent hooks with `--contract=false` on
  `kata agent-hook install` and `kata agent-hook uninstall` when another plugin
  or tool already supplies Kata's contract. In default user scope, installing
  with `--contract=false` records `[agent_hooks.<agent>].contract = false` in
  `<KATA_HOME>/config.toml` so `kata agent setup`, `kata agent setup --check`,
  and `kata doctor` report `ok` with `contract supplied elsewhere` without
  re-adding the contract hook. Under the default selection, missing hooks are
  now named individually with targeted install steps. See
  [Agent hook preferences](reference/configuration.md#agent-hook-preferences)
  and [Contract in every session](workflows/agents.md#contract-in-every-session).
- Rename the Web UI Status Board's **Done** column to **Closed**, matching
  Kata's `closed` status, and show each closed card's close reason (**Done**,
  **Won't do**, **Duplicate**, **Superseded**, or **No change needed**). See
  [Work on a board](guide/web-ui.md#work-on-a-board).
- Explain what Kata does and show three starting paths on a new user's empty
  Web UI **Inbox** when served by the local daemon: add a task, link a Git
  repository with `kata init`, or copy a short prompt so a coding agent sets
  Kata up, along with documentation links. The setup panel clears once the
  workspace has a task. See
  [Navigate projects and collections](guide/web-ui.md#navigate-projects-and-collections).
- Layer Kata's Web UI typography overrides in `@layer kit.app` under
  `@layer kit.tokens, kit.app, kit.host;` and use `var(--focus-ring)` for focus
  rings so embedding hosts can apply live named themes or custom `KitHostTheme`
  token maps cleanly over Kata's defaults without losing dark mode, high
  contrast, or touch typography scaling, and restore Quiet dark mode's gray
  surface palette (`rgb(21, 22, 24)` page background) for Quiet hosts without
  changing standalone Kata.

**Bug fixes**

- Emit object schemas instead of boolean `true` for `definition` on
  `kata_cron_job_validate` and `kata_cron_workflow_validate` and for `payload`
  on `kata_events`, restoring tool listing for MCP clients built on
  `@modelcontextprotocol/sdk` v1 (`1.22.0` through `1.32.2`) when the `cron`
  section is loaded.
- Accept and ignore an optional string (or `null`) `cursor` on MCP
  `events/list`, stop advertising MCP Events on legacy stdio `2025-11-25`
  handshakes, and report `endpoint_dead` subscription terminations with
  `-32027 CallbackEndpointError` instead of `-32024 Forbidden` so receivers can
  distinguish a failing callback endpoint from revoked access. See
  [Terminated notices](operations/mcp-events.md#terminated-notices).
- Pick the only project automatically in the Web UI **New task** dialog when no
  Inbox project is designated, instead of leaving **Add** disabled until you
  pick it manually.
- Lower Kata's Codex `SessionEnd` hook timeout from 10 seconds to 3 seconds
  (upgrading existing entries in place when setup reruns) so Codex stops
  printing a timeout clamp warning.
- Let Kit enforce its longer Codex hook readiness deadline (up to 22 seconds
  per attempt and 28 seconds total) instead of timing out after 5 seconds on a
  slow first start, and repair Kata hooks inside groups tagged by another
  manager while preserving unrelated hooks.

## 0.25.0
<small>2026-12-07</small>

Kata 0.25.0 adds a web Status Board and Needs attention view, empty-Inbox
onboarding with GitHub import and local checkout linking, web Access token
management, and daemon time zone and backup controls in Settings. The TUI gains
Docbank attachment management, daemon-backed search, a configurable issue limit,
and cron schedule presets. Cron expands with run controls, pause and resume,
validation and next-fire previews, definition history, run statistics, staleness
flags, skipped runs, declared inputs, replica execution opt-in, agent session
evidence, live AgentsView run costs, and a team operations guide. This release
also adds Unix socket activation, `If-Match` write guards, MCP attention
requests and waits with underscore tool names, faster CLI startup and scoped
federation sync, and schema 59.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.25.0)
· [Changes since 0.24.0](https://github.com/kenn-io/kata/compare/v0.24.0...v0.25.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.25.0 upgrades the database from schema 55 to schema 59, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- SQLite: stop every running daemon of the older version before starting the
  0.25.0 binary. The upgrade runs in place at startup: schema 57 adds
  `accepted_upstream` to `pending_claim_requests`, schema 58 sets aside claims
  still pending at upgrade (active requesters can claim again), and schema 59
  rebuilds `cron_runs` without its status check constraint and adds
  `idx_cron_runs_project_skipped`. The rebuild cannot stop older processes that
  still hold the database open, and it refuses to run (leaving the database at
  schema 58) if another table's foreign key, trigger, or view references
  `cron_runs`. See
  [Slow or interrupted upgrade startup](operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. Schema 56
  builds the `idx_issues_metadata` GIN index on `issues` (blocking issue writes
  for roughly half a second per million issues), schemas 57 and 58 update
  `pending_claim_requests` and set aside queued claims pending at upgrade, and
  schema 59 drops `cron_runs_status_check` and adds
  `idx_cron_runs_project_skipped`. Existing runtime role grants stay sufficient
  when upgrading from schema 50 or later because schemas 56 through 59 add no
  new tables, sequences, or functions; if upgrading from before schema 50,
  reapply runtime grants per the
  [upgrade procedure](operations/postgres.md#upgrade-ceremony). Budget up to 58
  PostgreSQL connections per daemon process (up from 54) for the two-connection
  event-clock reader pool. See the
  [schema 56](development/postgres-migrations.md#schema-56-issue-metadata-index),
  [schema 57](development/postgres-migrations.md#schema-57-accepted-federation-claims),
  [schema 58](development/postgres-migrations.md#schema-58-set-aside-queued-claims),
  and [schema 59](development/postgres-migrations.md#schema-59-unchecked-cron-run-status)
  migration requirements.
- MCP tool names: Kata MCP tools now use underscores instead of periods (for
  example, `kata_skills`, `kata_search_tools`, and `kata_search`), and the
  dotted names stop working. Update scripts, saved instructions, and client
  allowlists or blocklists. In workspaces using MCP-only instructions, run
  `kata init --with-agents --agent-mode=mcp` again to refresh them.
- Replica cron execution: spoke and relay daemons now default
  `[cron].replica_execute` to `none` (local and hub-role projects stay `all`).
  Operators who run shared cron jobs locally on a spoke or relay must upgrade
  the daemon, set `[cron].replica_execute` or `[[cron.project]] execute` to
  `"owned"` or `"all"` in `<KATA_HOME>/config.toml`, and restart before
  resuming local adapter execution. Adapters must also have a `running`
  observation admitted before launching work instead of reporting afterward.
- Federated cron upgrades: upgrade hubs before spokes, relays, and adapters
  before recording `skipped` runs (`cron_run_skipped_v1`: older peers refuse a
  project once it holds a skipped run), recording agent sessions on run
  summaries (API `0.97.0`), or relying on pause, `--discard-missed`, and
  runtime run or cancel requests (API `0.91.0`).
- Scripts: `kata digest --since` now rejects mixed day durations such as `1h1d`
  and overflowing day durations. Use `48h` or `2d` instead.
- Muse skill location: `kata agent-hook` now installs the Muse skill under
  `workspace/custom-skills/kata/` and moves copies left in
  `workspace/skills/kata/` by Kata 0.24.0 and earlier. Pass `--skills-dir` to
  choose another relative folder.

**New features**

- Switch a Web UI project or **All open** to **Board** to work across Open, In
  progress, Needs attention, and Done columns, moving cards by drag, from the
  card menu, or with **Alt+←** and **Alt+→** using the same claim, release,
  mark-handled, reopen, and close actions as the CLI. **Ask…** sends the owner
  a `kata notify` request without replacing an unread one (API `0.78.0`), and
  Done pages closed issues 30 at a time (API `0.96.0`). See
  [Work on a board](guide/web-ui.md#work-on-a-board).
- Open **Needs attention** in the Web UI sidebar to see open tasks waiting on a
  human, grouped by `stuck`, `needs-human`, `kata notify` requests, and
  `needs-review`. See
  [Navigate projects and collections](guide/web-ui.md#navigate-projects-and-collections).
- Link a local checkout to a project from the empty project list or sidebar
  (**Add repository**) in the local web app (API `0.99.0`). Choose a folder,
  optionally name the project, and open it; the folder picker requires a direct
  local daemon session.
- Add a first task directly in an empty web Inbox by typing it and pressing
  Enter; Kata creates an Inbox project and saves the task. **Show me around**
  adds a Getting started project with two lessons.
- Import a GitHub repository's issues from an empty web Inbox by choosing
  **Bring in GitHub issues** and entering `owner/repo` (API `0.88.0`). Kata
  imports them into a matching project, keeps them in sync, and shows open
  issues in Inbox using the daemon's GitHub CLI sign-in.
- Create, copy, and revoke per-person API tokens from **Settings** > **Access**
  in the web UI without using the CLI. A new token's secret appears once,
  existing token audit filters remain available, and `?view=credentials` links
  open **Access**. See [Manage access](guide/web-ui.md#manage-access).
- Set a local daemon's default time zone and its backup folder, schedule, and
  retention count from web **Settings** without editing `config.toml` or
  restarting (API `0.80.0`). The Appearance tab is now **General**, and
  existing repeating tasks keep their time zone.
- Embed Kata's web UI with `data-kit-theme="quiet"` on `<html>` so desktop
  apps and embedding pages share the same Quiet palette as other kit-ui apps.
  Kata's default theme stays unchanged.
- List, upload, save, and unlink an issue's attachments in `kata tui` when the
  daemon has Docbank configured. Issue detail shows an **Attachments** section
  with each file's name, media type, and size. Press `U` to attach a file from
  a path, and on a focused attachment press `w` to save it or `delete` /
  `backspace` to unlink it after confirming. See
  [Use attachments in `kata tui`](guide/attachments.md#use-attachments-in-kata-tui).
- Search the daemon from the `kata tui` search bar: in a single-project view,
  press `/` then `ctrl+t` to switch from filtering loaded rows to ranked daemon
  search (`kata search`), listing the best 50 hits among the loaded issues in
  daemon order while keeping active list filters. See
  [Search by meaning in the TUI](guide/semantic-search.md#search-by-meaning-in-the-tui).
- Set how many issues `kata tui` loads with `[tui] limit` in `config.toml` or
  `kata tui --limit N` for one run. The default stays 2,000, and `0` loads all
  matching issues.
- Request and clear attention with `kata_notify` and wait for `closed`,
  `attention`, `needs-human`, `stuck`, or `reply` outcomes with `kata_wait` in
  MCP-only assistants (API `0.90.0` for project notification actor resolution).
  `kata_wait` defaults to 30 seconds and accepts up to 300. See
  [Attention requests and waits](reference/mcp.md#attention-requests-and-waits).
- Follow attention requests for one exact actor or teammate with
  `kata inbox --for <recipient> --watch`, which prints the initial backlog and
  then each changed request (NDJSON with `--json`). Polling defaults to 5
  seconds and `--interval` accepts 1 second or longer. See
  [Watch an exact inbox](reference/cli.md#watch-an-exact-inbox).
- Keep an unread attention request in place with `kata notify --no-replace`
  (API `0.78.0`), which returns a conflict instead of overwriting it, and clear
  a request only while its stored sender matches with
  `kata notify --clear --if-from <actor>`. See
  [Teammate requests](reference/cli.md#teammate-requests).
- Record why an issue was deleted with `kata delete --reason <text>` (API
  `0.73.0`). The reason is stored on the `issue.soft_deleted` event and appears
  in API history, web history, and a `reason:` row in `kata tui`.
- Guard issue edits, reopens, owner changes, and priority, label, and link
  writes with `If-Match: "rev-N"` (API `0.75.0`), returning HTTP 412
  `revision_conflict` without writing when stale. Priority, label, and link
  writes now advance `issues.revision`.
- Point `KATA_SERVER`, workspace `server.url`, or a daemon catalog `url` at an
  explicit Unix socket with `unix:///absolute/path/daemon.sock`. On Linux with
  systemd, set `socket_activation = "systemd"` in `config.toml` so the daemon
  adopts the service manager's socket and Kata no longer starts or restarts it.
  See [Unix socket activation](operations/socket-activation.md).
- Search by meaning through a shared embedding server that lists Kata on the
  next daemon start. A provider configured in Kata takes precedence, all SQLite
  projects on the daemon share the choice, and **Settings** displays the
  endpoint, model, and dimensions. See
  [Enabling semantic search](guide/semantic-search.md#enabling-it).
- Read each hub error by code in `kata federation status` through the new
  `last_hub_errors` field (API `0.87.0`), which lists each hub's `code`,
  `message`, `hint`, and `data` in order. Passing `omit_errors=true` omits it.
- Let a service supervisor restart a daemon that stays alive but stops
  answering: after three consecutive failed `/api/v1/ping` probes, the daemon
  writes all goroutine stacks to `daemon.log`, removes its runtime record, and
  exits with status 1.
- Preview what `kata agent-hook install` or `uninstall` will change in each
  agent's configuration with `--dry` without writing files, including JSON
  output for agents.
- Keep a fixed number of recent backups by setting `retain` to a count such as
  `retain = "7"` in `[backup]` or `KATA_BACKUP_RETAIN`. Duration values such as
  `720h` remain supported and stay the default. See
  [Scheduled backups](operations/backup-restore.md#scheduled-backups).
- See what a recorded cron run cost from its agent sessions' live AgentsView
  usage with `kata cron run usage <run-uid>` (API `0.100.0`). Configure
  `[agentsview]` with `url` and an optional `token_file` on the serving daemon,
  and verify connectivity with the `daemon.agentsview` check in `kata doctor`.
  Kata supports AgentsView v0.47.0 and v0.48.0. See
  [Live run cost](reference/cron.md#live-run-cost).
- Record the agent sessions a cron run used by adding `sessions` and
  `sessions_incomplete` to the run summary in `kata cron run observe` (API
  `0.97.0`), and read them back with `kata cron run show`. An observation
  replaces the whole summary, so resend both fields to preserve them. See
  [Agent session evidence](reference/cron.md#agent-session-evidence).
- Record a due cron occurrence that an adapter or scheduler deliberately did
  not run as status `skipped`, and filter runs with
  `kata cron run list --status` (repeatable, API `0.92.0`, schema 59). Skipped
  runs do not count as failures, and `kata tui` omits them from its Runs tab
  and last-run column when the daemon is on API `0.92.0` or newer.
- Pause one cron job with `kata cron job pause` or a whole project's cron
  delivery with `kata cron pause` (spokes can pause jobs only), resume with
  `--discard-missed` to drop runs missed while paused, and request an immediate
  run or cancellation with `kata cron job request-run` and
  `kata cron run request-cancel` (CLI, MCP, and `kata tui`, API `0.91.0`).
  Adapters honor pause, discard, and requests voluntarily. See
  [Pause, discard, and runtime requests](reference/cron.md#pause-discard-and-runtime-requests).
- Validate an unsaved cron job or workflow with
  `kata cron job validate --file job.json` or
  `kata cron workflow validate --file workflow.json` (CLI, HTTP API, and MCP,
  API `0.94.0`). Results show the normalized definition, errors, and
  hypothetical next fires, plus same-project collisions over the next seven
  days for jobs, without modifying daemon state. See
  [Validate before saving](reference/cron.md#validate-before-saving).
- Preview a saved cron job's upcoming fires with `kata cron job next <job-uid>`
  (`--count` 1 to 100, default 3; `--from` sets an RFC 3339 start time). Paused
  jobs and closed parents return no occurrences. See
  [Preview saved jobs](reference/cron.md#preview-saved-jobs).
- Summarize cron runs over a time window with `kata cron run stats` (CLI, HTTP
  API, and MCP, API `0.89.0`), reporting status counts, success rate, duration
  percentiles, daily buckets, and failure streaks. See
  [Run statistics](reference/cron.md#run-statistics).
- Inspect retained cron job and workflow versions with `kata cron job history`
  and `kata cron workflow history` (API `0.86.0`), including authors,
  timestamps, operations, and field diffs between adjacent versions. See
  [Definition history](reference/cron.md#definition-history).
- Spot cron runs left `running` by a dead runtime: running runs in CLI, HTTP,
  MCP, and TUI reads carry an advisory `staleness` warning once they pass the
  job's timeout plus 15 minutes (or 24 hours by default, API `0.95.0`), and
  `kata tui` marks stale runs and shows their deadline. See
  [Stale running runs](reference/cron.md#stale-running-runs).
- Declare typed cron job inputs in `options.inputs` and pin values in
  `options.input_values`, which adapters resolve through
  `GET .../cron/jobs/{cron_uid}/inputs` (API `0.76.0`). Input values replicate
  as plain text to project peers, so keep credentials and personal data out of
  them. See [Declared inputs](reference/cron.md#declared-inputs).
- Control which replicated cron jobs local adapters may launch with
  `[cron].replica_execute` or `[[cron.project]]` set to `none`, `owned`, or
  `all` (API `0.79.0`). Replicas default to `none`, and excluded jobs fail
  admission with `403 cron_execution_not_enabled`. See
  [Adapter responsibilities](reference/cron.md#adapter-responsibilities) and the
  new [Cron for teams](operations/cron-teams.md) operations guide.
- Pick Hourly, Daily 09:00, Weekdays 09:00, Mondays 09:00, or Fridays 17:00 as
  a schedule preset in the `kata tui` cron job form. The Jobs list shows common
  schedules in words, and job detail keeps the raw expression beside the label.
- Cap per-process PostgreSQL connections when embedding Kata in Go with
  `MaxOpenConns`, `MaxIdleConns`, `FederationLockMaxOpenConns`, and
  `IdempotencyMaxOpenConns` (zero keeps existing defaults; serving needs at
  least 3 primary connections, or 4 with embeddings enabled). See
  [Embedding kata in Go](development/embedding.md).
- Identify which of two host members with the same display name closed an issue
  in embedded Go hosts: `issue.closed` events carry the host principal subject
  as `actor_subject` for project-scoped readers (API `0.84.0`).

**Improvements**

- Read hub errors and recovery steps in `kata federation status` in the CLI and
  TUI: recognized hub errors now display as `code: message. hint` instead of a
  raw JSON body.
- Detect when a spoke is ahead of its hub's retained history: federation event
  polls now return `409 federation_cursor_ahead` (API `0.81.0`) with recovery
  guidance to reconnect after a restore or retry after an interrupted reset.
  See [Reconnect spokes after restoring a hub](operations/backup-restore.md#reconnect-spokes-after-restoring-a-hub).
- Start newly added provider mappings sooner on spokes with many connected
  `[[federation.project]]` entries because daemon startup skips mappings that
  are already connected. Failing credential helpers now report
  `provider_failed` instead of `hub_unavailable`, and `kata federation status`
  prints a `reconciliation:` line for each pending or conflicted mapping (API
  `0.93.0`).
- Stop flooding failing or silent hubs with retries: each project backs off
  after each failure up to 5 minutes, clearing on the first success.
  `kata federation status` reports why and when it will retry next, and
  `sync_retry` reports 500, 502, and 504 responses as `unavailable` (API
  `0.82.0`).
- Apply federation pushes, spoke pulls, push acknowledgements, and relay
  deliveries by reconciling only the touched issues instead of rebuilding the
  whole project on PostgreSQL and on SQLite projects with moved issues. On a
  copy of a 56-project SQLite database, pulling a single-issue edit into the
  largest spoke dropped from 1.85 s to 13.9 ms.
- Prepare catch-up federation push batches faster after a long offline spell:
  sizing a 1,000-event batch dropped from 613 ms to 1.75 ms in a synthetic
  workload while preserving batch boundaries.
- Wake only the changed project's binding on a local write while keeping full
  interval passes across every binding. On a 50-project SQLite spoke in one
  test process, local write-to-sync time dropped from 49.2 ms to 26.8 ms.
- Send fewer plain polls to hubs with quiet spokes: interval passes skip the
  pull while a held poll covers the binding, and each plain poll logs its
  reason at debug level.
- Push newly created and moved issues to the hub within the wake debounce by
  retrying the refused move in the same pass once the source project pushes,
  including chains of moves.
- Keep resumed empty federation polls on PostgreSQL hubs fast after a long gap
  of unrelated hub writes, even after PostgreSQL analyzes `events` or switches
  to a generic plan.
- Surface hub capacity refusals clearly: CLI commands retry up to three times,
  honor `Retry-After`, then print a readable message such as
  `127.0.0.1 is busy; try again in a minute` and exit 7. `KATA_HTTP_TIMEOUT`
  bounds the retry window, and a daemon forwarding to a busy hub returns
  `429 server_busy` naming the hub (API `0.72.0`).
- Start the daemon faster: on an idle host over 10 starts, median time from
  `kata daemon start --foreground --listen` to `/api/v1/ping` dropped from
  130 ms to 47 ms.
- Show `limited` in the embedding headline of `kata federation status`, agent
  output, and the web Embeddings row when status fills its 32-item checked
  window instead of reporting `generated` or `reused`.
- Restart the server from **Settings** > **Search by meaning** with
  **Restart server…** on local and remote servers instead of running
  `kata daemon restart`. **Settings** now explains known indexing failures in
  plain language with next steps for disk-space, quota, and provider-access
  errors (API `0.101.0`).
- Inspect the embedding provider's endpoint, model, and dimensions in search
  status (API `0.85.0`). Administrators of a writable daemon and the local
  owner of an `--insecure-readonly` daemon see them; read-only web sessions on
  a writable daemon, issue-scoped credentials, and web gateway viewers of a
  remote daemon do not.
- Read every active project's aliases in one request with
  `GET /api/v1/projects?include=aliases` (API `0.77.0`). CLI project selection
  uses this batch read on 0.77.0+ daemons instead of issuing one request per
  project.
- Filter by metadata key with `kata list --meta <key>` faster on PostgreSQL
  (schema 56): with 1,000,000 issues in 100 projects and 2,000 matches,
  `kata list --all --status all --meta work.attention` dropped from about
  121 ms to about 43 ms.
- Run `kata` CLI commands with roughly half the startup CPU (mean CPU across 29
  measured commands on linux/amd64 dropped from 21.9 ms to 11.3 ms). Until its
  first garbage collection, a `kata` process, including the daemon, uses a GC
  goal of at least 16 MB instead of its `GOGC` goal.
- Run workspace-scoped commands such as `kata list`, `show`, and `create`
  without spawning `git` subprocesses in ordinary repositories and linked
  worktrees, and parse `config.toml` once per command. With an empty
  `config.toml`, `kata list --limit 5 --json` dropped from 33.84 ms to
  19.98 ms wall time.
- Reuse one daemon HTTP client across the steps of commands such as `list`,
  `show`, `create`, `edit`, and `close`, avoiding extra TCP and TLS handshakes
  against remote HTTPS daemons. On Linux, CLI startup no longer reads
  `/proc/stat`.
- Switch projects faster in the web UI: on the local benchmark, switches
  dropped from 59 to 60 ms at p95 (76 to 80 ms max) to 33 to 38 ms at p95
  (44 to 58 ms max).
- Use the full pane width in web lists, dialogs, settings, and popovers with
  overlay scrollbars instead of native scrollbar gutters on Linux and Windows,
  preventing column shifts when content overflows.
- Use darker grays in web dark mode, both standalone and in a host's Quiet
  theme: `#0c0d10` for the page and sidebar with `#14151a` for the task list.
- Sign in directly from a signed-out web tab with a **Sign in** button instead
  of being told to run `kata ui`, with clear explanations when sign-in fails,
  when Kata refuses a browser on another computer, or when the server has no
  browser sign-in.
- Print the follow-up `--after <reset_after_id>` command after a reset in every
  one-shot `kata events` output format: human output prints it, `--agent` adds
  `next="..."`, and `--json` adds a `reset_required` hint. `kata events --help`
  and `kata quickstart` also note that reset pages return no events.
- Sync unchanged external imports faster on SQLite and PostgreSQL: on a
  2,001-issue synthetic archive on SQLite, an unchanged import dropped from
  1,443 ms to 609 ms excluding provider network time.
- Replay parent links faster during federation ingest on large projects: on
  20,000 issues with 700 parent link changes, folding dropped from 3.54 s to
  108 ms.

**Bug fixes**

- Report a problem in the embedding headline of `kata federation status`, the
  TUI, and the web sync panel whenever any checked issue lacks a healthy
  embedding, instead of reporting `generated` when the first checked embedding
  was healthy.
- Rename Kata's MCP tools to use underscores (for example, `kata_skills`) so
  clients such as Antigravity that reject periods in tool names can call them.
  See [Install MCP-only instructions](reference/mcp.md#install-mcp-only-instructions).
- Report the daemon's token actor in `kata whoami` in token identity mode: when
  the daemon is reachable and its token carries an actor, `whoami` prints that
  actor with `source=daemon` and adds `client_actor` and `client_source` when
  the client-side actor differs. `whoami` never starts a daemon.
- Recover edits made on connected computers after a team restores its Kata root
  from a backup (API `0.98.0`, `relay_receipt_revision_v1`), crediting the
  recovered edits to their authors. Syncing still stalls when a relay is
  several reset steps ahead.
- Finish `kata federation join --adopt-existing` and `kata federation enable`
  on hubs with many federated projects instead of timing out with
  `daemon_unavailable` and rolling back.
- Apply Linear reassignments to the Kata mirror even when someone commented on
  the mirror before the next sync, and let an unseen Linear version replace a
  later local claim on the mirror. Mirrors missed before this fix receive their
  owner on the next Linear edit.
- Keep timed claims made while a spoke cannot reach its hub (schema 57):
  credential errors and 404 responses keep the claim pending and retry at most
  every 15 minutes without failing sync, setting aside a claim still refused
  after seven days unless a forwarding hub answered `pending`.
- Stop granting queued claims older than the lock limit (schema 58, API
  `0.83.0`), preventing an issue from being locked by someone who left more
  than a day earlier.
- Keep pulling hub tasks on a direct spoke while its outbound push waits for a
  hub upgrade or an operator to retry a quarantined batch;
  `kata federation status` explains why outbound edits are waiting.
- Push unrelated edits from a direct spoke in a joined project even when an
  older edit in the batch targets an issue moved to a project the spoke has not
  joined (API `0.74.0`). The hub accepts the rest of the batch and holds only
  the refused events until the spoke joins that project or the issue moves
  back. Older hubs still refuse the full batch.
- Allow `kata claim <ref> --ttl <duration>` on a newly created or moved issue
  in a direct-spoke project without failing with `not_found`: the daemon pushes
  the issue first and returns `503 federation_offline` if it cannot.
- Keep `kata claim --ttl` on large SQLite spokes from timing out with
  `daemon_unavailable` by reconciling only the issues touched by the hub's
  events unless a touched issue has move history.
- Keep SQLite writes responsive while `kata federation status` or the TUI
  federation view measures relay checkpoints: with 53,000 events and four
  concurrent status calls, an unrelated `kata create` dropped from 4.77 s to
  0.05 s.
- Keep leaves under a relay pulling issues when the relay's upstream returns
  404 only to artifact requests, surfacing the failure on the project's
  `last error:` line instead of revoking the relay.
- Fetch relay search artifacts 16 at a time so hub search results work through
  relays behind proxies with URL length limits.
- Keep federation sync running when PostgreSQL briefly refuses a runner lock
  connection, retrying after 1, 2, and 4 seconds and doubling up to one minute.
- Keep federation members reaching the hub while other members hold event polls
  open: the hub no longer caps its private listener at 16 connections, and held
  polls are bounded to 256 total, 32 per CPU, and 32 per enrollment.
- Start and auto-start the daemon from the CLI without timing out when startup
  competes with background work. While a PostgreSQL migration holds its lock,
  CLI waits and `kata daemon diagnose` report `storage_busy` instead of a
  generic restart error.
- Report the real error when a daemon fails after accepting a restart request,
  and stop a failed startup from closing storage while background workers are
  still running.
- Install, check, and remove Kata's Antigravity hooks when `hooks.json` already
  has a `SessionStart` entry. The contract now arrives once per conversation on
  `SessionStart` as a `systemMessage`, and `SessionStart` also starts native
  attention.
- Install Kata's Muse skill under `workspace/custom-skills/kata/`, where Muse
  looks for it, moving copies left in `workspace/skills/kata/` by Kata 0.24.0
  and earlier; `--skills-dir` selects another relative folder.
- Finish `kata agent-hook instructions install muse` and `uninstall muse` when
  Muse's runtime-managed `AGENTS.md` refuses rename-over by writing the file in
  place on Linux and macOS.
- Upgrade older SQLite databases holding kind-only argv workflows while keeping
  the daemon available; those workflows remain unavailable to adapters and new
  execution references while workflow lists continue returning supported ones.
- Recover `kata events --tail`, `GET /api/v1/events/stream`, and
  `kata events --after` polls whose cursor sits past the daemon's head (such as
  after restoring an older database) by returning `reset_required` with the
  current head instead of silently skipping events.
- Reduce PostgreSQL serialization retries when concurrent creates in different
  projects read the event clock: in a small-table write run, 8 writers rose
  from 249 to 554 creates per second. Each daemon process opens a
  two-connection clock reader pool, raising the per-process connection budget
  from 54 to 58.

**Dependency updates**

- Update DOMPurify to 3.5.0 for security advisories.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for web empty-Inbox
  onboarding, browser GitHub issue import, local checkout linking, web Access
  token creation and revocation, Settings time zone and backup controls,
  Settings search restart and failure explanations, signed-out tab sign-in,
  updated dark-mode palette, shared embedding server discovery, search provider
  status reporting, host principal close subjects, backup count retention,
  relay restore recovery, hub capacity and readable error reporting, spoke
  backoff and queued-claim resilience, faster push batch sizing and SQLite
  checkpoint reads, underscore MCP tool names, and faster unchanged imports.
- Thanks to [Wes McKinney](https://github.com/wesm) for scoped SQLite and
  PostgreSQL federation reconciliation, CLI startup and HTTP client reuse
  speedups, PostgreSQL metadata key indexing (schema 56) and candidate lookup
  fixes, faster join adoption and parent-link folding, provider-mapping startup
  skip and helper failure diagnostics, faster web project switching,
  configurable TUI issue limits, Antigravity `SessionStart` hook fixes, SSE
  past-head resets and one-shot reset hints, board focus fixes, and test
  determinism improvements.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the daemon liveness
  watchdog and non-blocking startup/migration handling, `If-Match` write guards
  and revision tracking, `GET /api/v1/projects?include=aliases`, structured
  `last_hub_errors` in federation status, optional PostgreSQL connection pool
  caps, partial direct-spoke ingest past unenrolled moves, targeted local-write
  wakes and held-poll savings, move-chain retries, link timestamp preservation,
  overlay scrollbars in the web UI, `0.24.0` release documentation, and
  benchmark test discipline.
- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for cron run
  pause/resume/discard and runtime request controls, unsaved job and workflow
  validation, saved-job next-fire previews, definition version history, run
  statistics, stale running-run flags, declared job inputs, replica cron
  execution opt-in, agent session evidence, live AgentsView run cost and
  doctor checks, TUI schedule presets, reserved argv workflow fencing, the
  [Cron for teams](operations/cron-teams.md) guide, `kata inbox --watch`, and
  native MCP `kata_notify` and `kata_wait`.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  `kata agent-hook --dry` previews, the web Quiet theme pack, type-aware web
  linting and Vite+ 1.8 toolchain migration, cached NilAway linting, concise
  `AGENTS.md` guidance, the branded Open Graph social card, mobile header and
  outlined カタ mark improvements, and test suite cleanup.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for TUI attachment
  management, TUI daemon-backed search, `kata delete --reason`,
  `kata notify --no-replace` and `--if-from`, `skipped` cron runs and status
  filtering (schema 59), and halving CLI startup CPU.
- Thanks to [Georges](https://github.com/freivokh) for installing the Muse
  skill in `workspace/custom-skills/kata/` and writing Muse's `AGENTS.md` in
  place when rename-over is refused.
- Thanks to [John Sides](https://github.com/jseiden12) for reporting the
  daemon's token actor in `kata whoami` and resetting `kata events` polls whose
  cursor sits past the daemon head.
- Thanks to [Alex Wicks](https://github.com/aw1cks) for explicit `unix://`
  socket targets and Linux systemd socket activation.
- Thanks to [Alexander Jeurissen](https://github.com/alexanderjeurissen) for
  applying Linear assignee changes after newer local comments or claims.
- Thanks to [Drew Robinson](https://github.com/ocean) for the Web UI Status
  Board and Needs attention view.
- Thanks to [Ellis Nieuwpoort](https://github.com/enieuwy) for reading the
  PostgreSQL event clock outside the serializable snapshot to cut write
  contention.

## 0.24.0
<small>2026-11-27</small>

Kata 0.24.0 redesigns the web UI around a resizable, collapsible sidebar, a
side-by-side task list, inline task editing, tabbed Settings, and a header sync
chip. Direct spokes now receive hub changes within milliseconds through held
polls and multiplexed watches, search shared projects by meaning through the
hub, switch replica intent in place, and recover cleanly after rejoining a
project. This release also adds Vertex AI embeddings, `kata agent setup`, bulk
`kata move`, typed `kata cron job create` flags, shared-project attachments,
and zoned scheduling dates.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.24.0)
· [Changes since 0.23.0](https://github.com/kenn-io/kata/compare/v0.23.0...v0.24.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.24.0 upgrades the database from schema 50 to schema 55, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- SQLite: the upgrade runs in place at startup and does not export and reimport
  the store. See
  [Slow or interrupted upgrade startup](operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. The migration
  rebuilds an index on `events` and blocks event writes, converts existing
  vector rows and rebuilds their index, adds another index on `events`, and
  advances through the schema 54 and 55 version fences. Allow an offline window
  that fits the event log and vector data sizes. Existing runtime role grants
  stay sufficient when upgrading from schema 50 because schemas 51 through 55
  add no new tables, sequences, or functions; if upgrading from before schema
  50, reapply runtime grants per the
  [upgrade procedure](operations/postgres.md#upgrade-ceremony). See the
  [schema 51 migration requirements](development/postgres-migrations.md#schema-51-issue-history-index-on-the-event-header),
  [schema 52 migration requirements](development/postgres-migrations.md#schema-52-shared-vector-catalog),
  [schema 53 migration requirements](development/postgres-migrations.md#schema-53-move-events-by-destination-project),
  [schema 54 migration requirements](development/postgres-migrations.md#schema-54-held-federation-cursors),
  and [schema 55 migration requirements](development/postgres-migrations.md#schema-55-local-federation-event-fence).
- Federation hubs before spokes: upgrade hubs before their spokes. Direct-spoke
  semantic search needs hub API `0.55.0` (older hubs fall back to lexical search
  in auto mode), and held edits on returned issues, rejoin reconciliation, and
  cross-project actor proofs require an upgraded hub first. A parent replacement
  queued by v0.19.0 through v0.23.0 can sync after the hub upgrade; an
  already-quarantined batch requires an
  [explicit retry](operations/federation.md#other-validation-quarantines). See
  [semantic search on direct spokes](operations/federation.md#semantic-search-on-direct-spokes).
- Cross-project relay links and shared-project attachments: upgrade peers
  together before linking issues across projects that share an audience (until
  a peer upgrades, a relay stops it with `409 unsupported_event_features`), and
  upgrade every daemon on the route before using attachments through project
  relays.
- Adoption: run 0.24.0 on the hub and the pushing spoke to repeat or resume an
  adoption push. Once a newer copy wins on the hub, every spoke and relay of
  that project must upgrade before it can pull again. See
  [repeating an adoption](operations/federation.md#repeating-an-adoption).
- Zoned dates: upgrade the hub, every spoke and relay, and every daemon that
  shares the database before anyone writes a date with an explicit `[Zone]`.
  Older peers cannot read them, so newer peers refuse to exchange them. See
  [compatibility and rolling upgrades](operations/federation.md#compatibility-and-rolling-upgrades).
- Cron: Kata now refuses schedules that never fire, such as `0 0 30 2 *`
  (February 30), and the `@manual`, `@triggered`, and `@none` descriptors. Fix
  any existing job with `kata cron job edit <job-uid>`. Upgrade a federated hub
  and its spokes in one window: a hub that refuses a pushed definition can
  quarantine that spoke's relay batch.
- Scripts: `kata meta get <ref> <key>` now exits 0 for an unset key (empty
  human value, `count=0` in agent mode, and `value: null` in JSON; previously
  exit 4). Update scripts to check `value: null` after handling command errors.
  `kata daemon status` now exits 0 only for a ready selected daemon (7 for
  stopped, unavailable, or `version_mismatch`, 3 for an unknown named daemon,
  and 1 for other invalid routing configuration).
- Building from source requires Go 1.27.4 or later, which fixes the `net/http`
  vulnerability GO-2026-6859.

**New features**

- Direct spokes now receive hub changes within milliseconds through held polls,
  replacing the up-to-30-second wait for the next sync interval. At a hub that
  advertises watches (API `0.71.0`), an idle spoke holds one watch request for
  all of its direct bindings there, and the hub answers when an event commits
  or 45 seconds pass while still checking each project against its own
  credential. Projects with a signing key, and hubs that advertise only held
  polls (API `0.67.0`), hold one request per project. Hubs without held polls
  keep pulling on the interval. See
  [sync scheduling](operations/federation.md#sync-scheduling).
- Switch a credential-provider replica between `read_only` and `collaborate` in
  place by editing `intent` and restarting the daemon. The binding, tasks,
  events, and sync cursors stay. Downgrading to `read_only` waits until the hub
  has accepted every local change and local claims are released. See
  [change replica intent](operations/federation.md#change-replica-intent).
- Keep a catalog daemon's bearer token in an owner-only file with `token_file`
  in a `[[daemon]]` entry. Credentials resolve as `token`, then `token_file`,
  then `token_env`, and a missing or unreadable selected file fails the
  connection without falling back. See
  [catalog credentials](reference/configuration.md#daemon-config).
- Link issues across projects that share an audience in a relay group.
  Enrollment no longer fails when an existing cross-project link joins two
  projects. Relays check the peer's current access to each referenced project
  before releasing events or checkpoints, and stop older peers with
  `409 unsupported_event_features` before sending a crossing link.
- Open every task view, project, and **Settings** from the web sidebar, which
  replaces the desktop top bar. **Logbook** now has a sidebar link, and
  **Settings** holds the theme choice. On a narrow window, a menu button in a
  slim top bar opens the sidebar as a drawer. See [Web UI](guide/web-ui.md).
- Resize the web sidebar by dragging its edge between 180px and 600px, or
  collapse it to a thin strip with the button beside **New task**. Kata saves
  the width and collapsed state with your other browser preferences.
- Keep the web task list in view beside the open task. With a task open, the
  Project column shrinks to its color mark, and hovering a row shows its short
  ID with a copy button. Sort by **Due**, resize columns from their headings,
  and find filters under **Filter** and column choices under **Display**.
- Edit a task's title, description, project, priority, owner, dates, labels,
  and repeat rule directly in the web task view without switching to a separate
  editor. Choose **Complete** > **Won't do** to stop work on a task with an
  optional note.
- Pick a project in the web **New task** dialog, which starts on the designated
  Inbox. **Complete** previews what closing changes, **Move** names the task
  before listing destinations, and **Repeat** copies the task's title, body,
  owner, priority, and labels. Project headers list each repeat rule's next
  date and latest task ID, with **Edit** and **Stop**.
- Open a task's relationship graph at two thirds of the web pane, click a node
  to open that task beside the graph, and read `Blocks`, `Parent → child`, and
  `Related` lines from the key card. The graph refits when the pane changes
  size.
- Check a synced project's status from a chip beside the project name in the
  web UI, replacing the full-width Project sync strip. The chip's panel has a
  **Refresh** button and, when sync fails, a CLI status command quoted for
  Bash/Zsh and PowerShell. Local projects show no sync status.
- Project readers can run the web UI's sync diagnostic command, which uses the
  read-only `GET /api/v1/projects/resolve?name=` route (daemon API `0.49.0`).
  On an older daemon, the command falls back to owner-only global status.
- Review credentials and manage teams and project visibility under web
  **Settings**, which groups **Appearance**, **Search by meaning**,
  **Credentials**, and **Teams and visibility** as tabs under the Settings
  heading. Saved `?view=settings&section=...` and `?view=credentials` links
  still open their section, and access edits survive section switches and
  failed saves.
- Open an issue's PR from its web page when `work.pr_url` holds a plain `http`
  or `https` URL without embedded credentials. Agent guides explain how to
  record the URL and attach PR evidence when closing work.
- See which parent is ready to close when you close its last open child. Kata
  prints a hint with the `kata close` command for the parent and leaves the
  parent open. `--json` reports it in `hints` as `parent_ready` (daemon API
  `0.69.0`), and `--quiet` hides it.
- Identify open Kata browser tabs by their issue, project, or view as you
  navigate, such as `Fix login race (example-project#jbv1) · Kata`.
- Set `[close.transcript] enabled = "auto"` or
  `KATA_CLOSE_TRANSCRIPT_ENABLED=auto` to attach the closing session when one
  is named and close quietly when none is. `true` and invalid or ambiguous named
  sessions still warn. A mistyped `enabled` value warns at close and no longer
  stops the daemon.
- Select a closing-session transcript target per project, including for moved
  issues, or turn recording off for a project with
  `[close.transcript.project.<name>]` entries. Against a daemon older than HTTP
  API `0.52.0`, a project with an entry closes without a transcript. See
  [closing-session transcripts](reference/configuration.md#closing-session-transcripts).
- Keep scheduled dates and deadlines in their own timezones when issues move
  between daemons by adding an explicit `[Zone]` suffix such as
  `2026-12-10T09:00[America/New_York]`. Future timezone rule updates apply to
  stored zones. Uploads and event pages check whether the receiving peer
  supports zoned dates (API `0.59.0`).
- Stop `kata tui` from overwriting a body that someone else changed while you
  were editing it. Against a daemon on API `0.53.0` or newer, the editor and
  undo of a body edit send the issue's `content_revision` in
  `expected_content_revision`, and the daemon refuses a stale save and writes
  nothing. See the
  [HTTP API reference](reference/http-api.md#editing-an-issue-safely).
- Follow the event stream from Go with
  [`api.Events`](reference/go-client.md#follow-the-event-stream)
  (`(*Client).Events`), which frames events, skips frames over 8 MiB as
  oversized, and reports required resets as a typed value. `kata tui` reads its
  live updates through it, refetches after oversized events, and accepts `id:`,
  `event:`, and `data:` lines with no space after the colon.
- Deliver MCP Events to an HTTPS receiver on a private network by pinning its
  origin to RFC1918, CGNAT, or IPv6 ULA addresses under
  `[[mcp_events.trusted_callbacks]]`. Other callbacks stay public-only, and a
  policy refusal reports `destination_not_allowed`. See
  [trusted private callbacks](reference/configuration.md#trusted-private-callbacks).
- Subscribe to `kata.inbox.changed` through the daemon's `/mcp` endpoint with
  static or identity tokens when `[mcp_events]` is enabled, without running a
  separate `kata mcp serve --http` process.
- Purge an archived project from an embedding host with
  `Service.PurgeArchivedProject`, including a project that is a federation hub.
  The purge retires the hub binding, deletes enrollments, and writes the usual
  purge log; joined spokes must run `kata federation leave <project> --local-only`.
  See [embedding](development/embedding.md#host-managed-projects).
- Replace an issue's body from a file or stdin with
  `kata edit <issue-ref> --body-file <path>` or `--body-stdin`. Both keep
  backticks and trim trailing line feeds. Empty input is rejected and leaves
  the body unchanged; pass `--body ""` to clear it.
- Move up to 5,000 issues at once with `kata move <ref>... <project>` or
  `--refs-from <file>` (rows of `ref` or `ref<TAB>project`). Each issue moves
  alone and reports `moved`, `refused`, `unknown`, or `unattempted`, so one
  refusal does not stop the rest.
- Create native recurring child jobs and adapter prompt jobs without a JSON
  file using [typed cron flags](reference/cron.md#create-with-typed-flags) such
  as `--name`, `--title`, `--every`, `--cron` with `--timezone`, or `--once`.
- Install user hooks for Claude Code and Codex with `kata agent setup`, which
  prints a readiness report for each agent, and use `kata doctor` to find Codex
  hooks that still need `/hooks` trust. See
  [agent setup](workflows/agents.md#contract-in-every-session).
- Use attachments through project relays with Docbank configured only on the
  root (API `0.64.0`), and connect Docbank over plain HTTP on a trusted private
  network with `[docbank] trust_private_network = true` or
  `KATA_DOCBANK_TRUST_PRIVATE_NETWORK=true`. A disabled spoke returns
  `federation_offline` for uploads and links until re-enabled. See
  [Issue attachments](guide/attachments.md#use-attachments-through-project-relays).
- Retry an attachment upload without creating a duplicate reference with
  `kata docbank attachments add --reuse-existing` (daemon API `0.47.0`). Reuse
  on both `add` and `link` now returns `attachment_invalid` when the daemon
  cannot read an existing reference. See
  [issue attachments](reference/cli.md#issue-attachments).
- Press `V` in `kata tui` to open the close form on any daemon and cite an
  issue's attachment as `done` evidence, alone or with typed evidence. `x`
  still closes at once unless the daemon requires evidence. See
  [cite a document when closing work](guide/attachments.md#cite-a-document-when-closing-work).
- See in `kata tui` which issues an agent marked `stuck` or `needs-human`: the
  list row gets a leading `!`, and the issue detail shows the `work.attention`
  value with its `work.attention_msg`. See
  [work conventions](reference/metadata.md#orchestration-conventions-work-keys).
- Order an expanded parent's children by priority in `kata tui`: `o` now cycles
  topological, temporal, and priority order, matching `kata next`.
- Name, rename, or clear an enrolled spoke from `kata tui`: press `F`, then `s`
  for the hub's spoke list, and `N` on a spoke. See the
  [TUI enrollment workflow](operations/federation.md#tui-enrollment-workflow).
- Inspect recent cron job and workflow outcomes in `kata tui`: the detail view
  counts outcomes and draws an outcome strip from the project's latest 100
  runs.
- Choose which projects send issue text to the embedding provider from apps
  that embed Kata by setting `Config.EmbeddingProjectAllowed`. Daemons sharing
  a PostgreSQL schema must return the same decision for each project. See
  [semantic search](development/embedding.md#semantic-search).
- Run semantic search on Google's `gemini-embedding-001` through Vertex AI,
  authenticating with Google Application Default Credentials (no API key
  needed). Set `api = "vertex"` under `[search.embeddings]`, or set
  `KATA_SEARCH_EMBEDDINGS_API`. Leaving it unset keeps the OpenAI-compatible
  behavior. See
  [semantic search configuration](reference/configuration.md#semantic-search).
- Add and remove an issue's labels in one transaction with
  `PATCH /api/v1/projects/{project_id}/issues/{ref}/labels` (daemon API
  `0.70.0`), which applies `add` and `remove` lists fully or not at all and
  returns the issue's resulting labels. See
  [labels](reference/http-api.md#label-endpoints).
- Search shared projects by meaning from a direct spoke as soon as it joins,
  before the first pull finishes. The hub ranks shared issues, so the spoke
  embeds only its local projects. See
  [semantic search on direct spokes](operations/federation.md#semantic-search-on-direct-spokes).
- Keep Linear discussion when you sync a Linear team: comments on imported
  issues now arrive once with their Linear author and creation time. Later
  edits or deletions in Linear do not change the Kata copy. See
  [Linear sync](operations/linear-sync.md).
- Let a service manager own the local daemon by setting top-level
  `autostart = false` in `config.toml`. Kata commands, including
  `kata daemon recover`, wait up to 30 seconds for the supervised daemon and do
  not start their own. See
  [daemon config](reference/configuration.md#daemon-config).
- Add semantic and hybrid search to PostgreSQL-backed Go services with
  `Config.Embeddings`, and run only the semantic indexer without Kata's
  federation, sync, and cleanup workers with `Service.RunSemanticIndex`.
  Automatic search falls back to lexical results when pgvector is missing. See
  [semantic search](development/embedding.md#semantic-search).
- Read a soft-deleted issue's history, including who deleted it and when, on
  standalone daemons from
  `GET /api/v1/projects/{project_id}/events?issue={ref}&actor=<actor>` (daemon
  API `0.58.0`) when that actor could restore the issue. Other callers and
  daemons embedded under a host access controller still get `issue_not_found`.
- Start search by meaning on the next SQLite daemon start when you already
  enabled the built-in server in another Kenn app on the same computer.
  PostgreSQL still requires explicit setup. See
  [semantic search](guide/semantic-search.md#enabling-it).

**Improvements**

- Repeat or resume an adoption or migrate push into a hub project that already
  holds some of the issues, or bring it up to date from a newer copy. A
  snapshot with a newer `updated_at` updates the issue and merges comments by
  UID; older or identical copies write nothing, and pushing an issue held by
  another project on the hub now returns `400 validation` (previously 404). See
  [repeating an adoption](operations/federation.md#repeating-an-adoption).
- Reconnect a detached project through its credential-provider mapping and keep
  its local tasks and event history when its UID matches the approved hub
  project. `read_only` mappings stay pull-only.
- Serve idle spokes with less database work on the hub. An empty poll moves the
  spoke's cursor to the newest event the hub checked, and on a busy hub an
  empty poll of a quiet 1,000-issue project reads 84x fewer pages on SQLite and
  43x fewer on PostgreSQL.
- Keep `kata create` in other projects responsive while full-history pulls and
  full rebuilds prepare outside the writer on large SQLite spokes. In measured
  trials on a 100,000-issue spoke, no creates hit the five-second CLI timeout.
- Stop sending pull bursts to a hub that answers `429` or `503`. The spoke
  pauses pulls and watches for that whole hub for a cooldown based on
  `Retry-After` and its backoff, then sends one recovery probe.
- Check whether an issue has a metadata key without an error: `kata meta get`
  on an unset key exits 0 with an empty human value, `count=0` in `--agent`,
  and `value: null` in `--json`, while an unresolved ref still fails with
  `not_found`.
- Show one author name for work from a laptop, a desktop, and direct server
  writes. CLI, TUI, web, and MCP views drop member, enrollment, and token
  suffixes, and the **Delegated** view groups that work together. Stored actors
  and CLI `--json` exports stay unchanged.
- Tell an unsigned federation request from a bad signature: a hub that requires
  signing now answers `428 hub_signing_required` (API `0.50.0`), while invalid
  signatures keep `401 signature_invalid`. While replay protection warms up
  (at least 96 seconds after start or restart), signed requests get
  `503 signing_warming` with `Retry-After: 5` (API `0.51.0`). See
  [federation signing](operations/federation-signing.md).
- Find federation signing keys that share a secret: startup fails naming the
  conflicting keys, `kata doctor` fails its new `config.federation_signing`
  check, and `config.daemon` explains when `[federation.ingress]` is enabled
  without `[federation.signing]`.
- Upgrade storage through schemas 51 through 55: issue history reads from an
  event-header index (schema 51), PostgreSQL semantic-search vectors convert
  in place without re-embedding (schema 52), federation polls use a
  destination-project move index (schema 53), and version fences protect held
  and local-only federation events (schemas 54 and 55).
- Open a clicked project, Inbox, or Scheduled immediately in the web UI from
  the loaded snapshot (median click to painted list dropped from 116.4 ms to
  16.0 ms, 7.3x faster, against a remote daemon at a 100 ms round trip), and
  show a clicked task immediately before comments and history arrive (median
  first open dropped from 505 ms to 10.7 ms, 47x faster, on about 480 tasks).
- Switch projects faster in the web UI: lists render 75 rows per batch before
  the first paint and add more as you scroll or navigate.
- Watch project sync progress refresh every 30 seconds in a visible web tab and
  when you return, using the new `compact=true` parameter on project federation
  status (API `0.48.0`).
- Recover automatically when the web UI's first daemon roster, workspace, or
  teams read fails transiently (up to three retries over 30 seconds for network
  errors and 408, 429, and 5xx responses), and show clearer load and edit error
  messages such as `Couldn't load workspace` and
  `Can't make changes. Refresh or check access.`
- Learn from the CLI and API when a project is archived and how to restore it:
  `project_not_found` now carries a `kata projects restore <name>` hint for
  callers who may read the project. See
  [HTTP API errors](reference/http-api.md#errors).
- Remove `needs-review` from an issue when it closes so finished issues leave
  that filter. Reopening does not restore the label, and the removal appears in
  the issue's history.
- Reject `work.attention` values other than `ok`, `needs-human`, and `stuck` so
  filters and `kata wait` match what you save. Clearing the field stays
  allowed, and existing issues keep older values until rewritten.
- Reuse each GitHub App installation token across refreshes until it nears
  expiry.
- Read local Unix-socket daemon errors without the placeholder host: a failed
  probe now shows `Get "/api/v1/ping"` beside the socket path.
- Hand off open issues whose timed claim expired: when `work.attention` is
  `ok`, Kata sets it to `needs-human` with "claim expired without hand-off",
  and a later session start restores `ok`.
- Agent guides now tell agents to comment only with findings a later reader
  needs, keep live status in `work.attention_msg`, and leave issues with
  unmerged PRs open with the `needs-review` label.
- Read the job, workflow, and issue of a cron run from the run row itself via
  `job_name`, `workflow_name`, and `issue_short_id` (API `0.57.0`), including
  runs of deleted jobs, workflows, and issues.
- See why a cron expression is rejected: errors include the parser's message
  and hints for `@reboot`, `L`, `W`, `#`, `H`, and `@every`. See
  [cron expressions](reference/cron.md#cron-expressions).
- Restore JSONL backups with less memory: peak RSS during a default import of
  100,000 issues, 10,000 comments, 20,000 label assignments, and 1,000 events
  dropped from 847 MB to 684 MB.
- Restart a local daemon from web **Settings** after turning on search by
  meaning (API `0.45.0`). Confirm the interruption for every project and
  client, then reopen `kata ui` if the browser address changes.
- Use `--priority` for issue priority: adding `p0` through `p4` or any
  `priority:` label now fails with a hint to use `--priority` (API `0.68.0`).
  Existing labels and imports stay intact.
- Keep links between projects merged one at a time with `kata import --merge`
  and print how many unresolved links were skipped. See
  [links between merged projects](operations/backup-restore.md#links-between-merged-projects).
- Check live Docbank connectivity and key acceptance in `kata doctor`'s
  `daemon.docbank` check via
  [`GET /api/v1/docbank/probe`](reference/http-api.md#docbank-probe) (API
  `0.54.0`). Health never contacts Docbank, and `local = true` has no probe.
- Use `kata daemon status` in scripts to check readiness (exit 0 only when
  ready, 7 when stopped or unavailable, 3 for unknown named daemons, and 1 for
  other invalid routing), and see which daemons a Kata command started
  automatically (`started: automatically by a kata command` and
  `auto_started: true` in JSON).
- Diagnose a live but unreachable local daemon with its PID, endpoint,
  `daemon.log` path, and recovery steps in `kata daemon status`,
  `kata daemon diagnose`, and failed CLI commands, with quieter stderr output
  that avoids repeating errors.
- Read a supervised daemon's diagnostics after it hangs: foreground daemons
  also write startup errors and fatal goroutine dumps to
  `<KATA_HOME>/runtime/<storage-hash>/daemon.log`, even when the supervisor
  discards stderr on Linux or macOS. See
  [daemon and diagnostics](reference/cli.md#daemon-and-diagnostics).
- Copy the full continuation command printed with incomplete lexical search
  results, preserving query and filters with `--lexical --cursor <cursor>`,
  quoted for POSIX shells or PowerShell.
- Get an actionable `kata init` hint naming the derived project and suggesting
  create or restore when a workspace's Git remote is not attached to a project.

**Bug fixes**

- Keep publishing after rejoining a federated project under a new enrollment
  (schema 55). The hub acknowledges matching events it already has, and refused
  old-enrollment events stay local so later writes keep publishing.
- Leave a project with `kata federation leave` after a newer hub move overtakes
  an unsent move (`--delete` stays refused), and send held edits from native
  spokes once their issues return to a joined project (schema 54). See
  [leaving a federation](operations/federation.md#leaving-a-federation).
- Keep pulling when an issue moves into or out of a project the spoke has not
  joined. The spoke retains that project's history in an archived placeholder
  named `federation-<uid>` and adopts it when you join later.
- See which issue blocks a push when it now belongs to a project the spoke has
  not joined: the hub answers `403 federation_project_not_enrolled` (API
  `0.56.0`, previously `auth_invalid`), and the spoke keeps pulling hub
  changes.
- Keep syncing after joining a project that the hub moved an issue into: pulls
  relocate the spoke's existing copy with its comments, labels, links, and
  claims, fixing `UNIQUE constraint failed: issues.uid` retries.
- Back off spokes whose hub refuses them (API `0.61.0`): `401` and non-move
  `403` responses back off up to 15 minutes, `429` and `503` retry sooner, and
  `kata federation status` prints a `sync retry:` line with the reason and next
  attempt.
- Show when cross-project links on the hub block a relay reset: the spoke
  reports `409 relay_cross_project_links` as a hub-side refusal and backs off
  that project from one to five minutes (or the sync interval if longer) while
  other projects keep syncing.
- Federate again from SQLite hubs with bulk-moved issues: folding no longer
  rechecks every move for every event, cutting a 221,000-event fold with 3,400
  moved issues from 163 s (past the 60 s client timeout) to 1.2 s (136x
  faster).
- Stop federation polls from returning HTTP 500 when PostgreSQL runs out of
  shared predicate-lock memory.
- Refuse links from a synced project to a local-only project and refuse links
  when either project has an active relay enrollment without a binding for both
  projects.
- Remove or replace a synced cross-project parent and see the updated link
  across synced machines. Direct spokes can also push parent and dependency
  links when an embedded hub assigns the same person different actors in two
  projects; standalone hubs keep the same-actor requirement.
- Enroll a spoke on a hub that requires signing and get a runnable join command
  using the hub's `external_url`, without `--allow-insecure`, ending with
  `--signing-key-id` and `--signing-key-file` placeholders (API `0.60.0`). See
  [federation signing](operations/federation-signing.md).
- `kata federation status --project <project>` shows only that project in
  human, agent, and JSON output and exits 4 when the project has no status.
- Init a nested worktree without rewriting the enclosing folder's binding:
  `kata init --replace --workspace` stops when a parent `.kata.toml` names
  another project and refuses a `.kata.toml` symlink outside the workspace.
- Usage telemetry stays off unless you opted in or set `TELEMETRY_ENABLED=1`; a
  changed choice takes effect on the next Kata start. See
  [Usage reporting](reference/configuration.md#usage-reporting).
- Keep agent activity reports from being dropped on loaded machines: agent
  hooks now wait up to 100 ms for the report to be written.
- Report the release tag from `kata version` for builds made with
  `go install go.kenn.io/kata/cmd/kata@<version>`, and let a release binary's
  `kata ui` replace a same-version local daemon built without browser assets
  (if a service manager runs it, restart the daemon through the service
  manager).
- Keep semantic indexing with the built-in embeddings server from stalling on a
  slow CPU: it now sends 8 inputs per request with a 5-minute timeout and
  splits requests that time out, while configured endpoints keep 64 inputs and
  30 seconds and explicit settings still win.
- Close local daemon discovery connections on macOS and Linux so long-running
  processes do not accumulate open file descriptors.
- Keep `kata close --dry` from posting its `--comment`.
- Start the Windows daemon again after a reboot even when another account's
  process reuses the old daemon's PID by checking the process start time
  ([#1194](https://github.com/kenn-io/kata/issues/1194)).
- Open qualified and project-scoped short issue links in the browser (API
  `0.63.0`), and open `kenn://` links in web issue bodies and comments.
- Keep **New task** active and preserve search focus, draft text, and the
  selected task while a clicked task's detail loads in the web UI.
- Hide unreachable sync-only hubs from the web server menu unless you made one
  the default or selected it, falling back to `local` so the menu is never
  empty.
- Keep the web task list at your chosen width when a wider sidebar or smaller
  window leaves less room, and keep selected team checkboxes checked while
  reloading saved project access after a save.
- Stop intermittent PostgreSQL `invalid input syntax for type bigint` errors
  during federated project resets and federation reads.
- Reject cron schedules whose day never occurs in their months (such as
  `0 0 30 2 *`) and the `@manual`, `@triggered`, and `@none` descriptors.
- Accept a connector's valid response when its output pipe closes late, fixing
  false `external connector process failed` errors, and report protocol
  violations directly.
- Report `503 docbank_key_unavailable` with the failure reason when the daemon
  cannot read its Docbank key (API `0.44.0`, previously `docbank_unauthorized`),
  add a `docbank` diagnostic block to `/api/v1/health` and `kata doctor`, and
  report unset `*_env` variables as
  `env:<NAME>: environment variable is unset or empty`. See
  [key file rules](reference/configuration.md#credentials-and-batching).
- Keep a canceled SQLite daemon health check from panicking, and stop SQLite
  relay exports cleanly when a caller stops reading early.
- Return hub keyword results in a federated spoke's automatic search when the
  hub reports semantic search unavailable (API `0.66.0`); explicit `--semantic`
  and `--hybrid` searches still fail.
- Report `storage_busy` from `kata daemon diagnose` while a starting daemon
  upgrades or imports SQLite storage, and report `local_stopped` from
  `kata daemon status` and `kata daemon diagnose` while a new local daemon
  initializes its SQLite database (previously `unreadable_storage`).
- Finish PostgreSQL schema upgrades on large databases: migration statements no
  longer time out after 30 seconds, while ordinary queries keep the 30-second
  limit. See [PostgreSQL operations](operations/postgres.md).
- Read Linear issues through the selected team to avoid workspace-wide scope
  errors, and clamp Linear closure timestamps that land a few milliseconds
  after `updatedAt`.
- Preserve the import's actor and source authors on external imports into
  relayed projects on PostgreSQL, matching SQLite. Rows imported before this
  fix keep the bound actor.
- Stop embedded Go services on PostgreSQL without reporting worker failures or
  connection errors when shutdown cancels an in-flight query.

**Dependency updates**

- Update Huma to 2.41.0 for validation, schema, and registration fixes.
- Update `golang.org/x/crypto` to v0.59.0 for a security advisory.
- Compile source builds, release binaries, and container images with Go 1.27.4,
  which fixes the `net/http` vulnerability GO-2026-6859.
- Update Kit to v0.60.0.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for the web UI redesign
  (sidebar navigation, side-by-side task list, inline editing, dialogs, task
  graphs, project sync chip, tabbed Settings, PR links, browser tab titles,
  short links, and startup resilience), Vertex AI embeddings, direct-spoke
  semantic search, PostgreSQL embedded semantic search and per-project
  embedding filters, shared local embeddings setup and Settings restart,
  cross-project relay links, rejoin recovery and held spoke edits,
  `kata agent setup`, `--body-file`/`--body-stdin`, `parent_ready` hints,
  `needs-review` cleanup, priority-label validation, unset `kata meta get`
  behavior, federated author display, `work.attention` validation,
  expired-claim hand-offs, faster SQLite rebuilds and JSONL imports, and
  release-command checks.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
  resizable and collapsible web sidebar, TUI priority ordering for expanded
  children, throttled hub watches, PostgreSQL predicate-lock fixes, schema 51
  event-header indexing, repeated adoption pushes, cross-project links in
  `kata import --merge`, `Service.PurgeArchivedProject`, direct-spoke
  cross-project actor proofs, keeping **New task** active during loads, Huma
  2.41.0, faster test suites, and plain-language rewrites across the docs.
- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for
  shared-project attachments through Docbank origins and `--reuse-existing`
  uploads, bulk `kata move`, typed `kata cron job create` flags and cron
  diagnostics, per-project closing transcripts, zoned dates, `autostart = false`
  supervision, `token_file` catalog credentials, pinned private MCP Events
  callbacks and daemon `/mcp` events, `kata daemon status` exit codes and
  unreachable-daemon recovery, `daemon.log` capture, federation signing errors
  and join commands, faster SQLite federation folds, and move handling for
  unjoined projects.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for held federation
  polls and multiplexed hub event watches, cheaper empty hub polls, in-place
  replica intent switching, spoke backoff for refused hubs, instant web project
  and task opens, first-frame website font loading, late-closing connector pipe
  handling, agent-hook telemetry flushes, and initial SQLite startup status.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for the atomic label
  add/remove endpoint, `expected_content_revision` edit guards and TUI conflict
  protection, the `api.Events` typed event stream, TUI attachment close
  evidence and `work.attention` indicators, `[close.transcript]` `"auto"` mode,
  Docbank key diagnostics and `kata doctor` probe, soft-deleted issue history,
  named cron runs, archived-project restore hints, and PostgreSQL import actor
  preservation.
- Thanks to [Wes McKinney](https://github.com/wesm) for TUI federation spoke
  naming, Linear comment imports and team-scoped sync, PostgreSQL migration
  timeout and predicate-pushdown fixes, clean embedded PostgreSQL worker
  shutdown, Docker-only screenshot builds, and 0.23.0 release documentation.
- Thanks to [Alexander Jeurissen](https://github.com/alexanderjeurissen) for
  clamping Linear closure timestamps stamped slightly after `updatedAt`.

## 0.23.0
<small>2026-11-09</small>

Kata 0.23.0 adds one-command search by meaning, terminal UI controls for moving
issues, repeating schedules, and workflows, and guided Docbank setup. Assistants
that use MCP can now set up without a shell, find tools by task, and wake when
their inbox changes. Large stores and federated projects search, create, and
sync faster.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.23.0)
· [Changes since 0.22.0](https://github.com/kenn-io/kata/compare/v0.22.0...v0.23.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.23.0 upgrades the database from schema 46 to schema 50, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- SQLite: the upgrade runs in place at startup and does not export and reimport
  the store. See
  [Slow or interrupted upgrade startup](operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. The migration
  builds indexes on the `issues` and `events` tables, so allow an offline window
  that fits their size. Schema 50 adds a table, so reapply the runtime role
  grants afterward. See the [upgrade procedure](operations/postgres.md#upgrade-ceremony).
- Federation: upgrade the hub before retrying a push quarantined for an actor
  mismatch.

**New features**

- Enable search by meaning with `kata daemon local-embeddings`. A fresh home uses a running Ollama; otherwise, it asks before downloading the shared built-in server. Switching keeps compatible Nomic indexes and warns before changing a federation recipe.
- Turn on search by meaning from the web's Settings page. Watch the download, then run `kata daemon restart` to finish. Reopen `kata ui` to watch indexing. Other viewers can read the status. Unconfigured `kata search` results point to Settings and the CLI setup command on stderr; `--quiet` and `--agent` suppress the line.
- Move an issue to another project from `kata tui` with `M` on the selected row
  of the issue list, after a dry-run preview of the subtree that would move.
  Daemon API `0.35.0` or newer is required. See the
  [CLI reference](reference/cli.md#daemon-and-diagnostics).
- Start, change, or stop an issue's recurrence in `kata tui` with `O` only while the detail is focused.
  The form takes an RRULE (outer spaces trimmed), a start date, and an IANA zone, and
  shows the daemon's error with your input kept. Saves are revision-guarded;
  after a conflict, press `Esc`, then `O` once the detail refreshes.
  An issue that parents a recurring cron job is refused on save, as in
  `kata schedule --repeat`. Clear the rule and save to stop an existing recurrence, keeping its occurrences. A blank rule cannot start a recurrence.
  The detail shows the rule, the next occurrence, and the zone.
  See the [CLI reference](reference/cli.md#daemon-and-diagnostics).
- Create and edit workflows in the `kata tui` Workflows tab with `n` and `e`. Edit the JSON definition with `Ctrl+e` and save with `Ctrl+o`. The form keeps your draft after errors and shows the current definition after concurrent changes. See [CLI reference](reference/cli.md#daemon-and-diagnostics).
- Turn on attachments with `kata docbank setup`: without `--url` it writes
  `[docbank] local = true` for the Docbank on this machine; with `--url` and
  `--key-file` it uses one that runs elsewhere. Setup checks the key before
  writing `config.toml`, restarts running daemons, and changes nothing while a
  `KATA_DOCBANK_*` variable is set or `config.toml` has a different `[docbank]`
  section. See [Issue attachments](guide/attachments.md#configure-the-daemon).
- Attach files through the Docbank on the same machine with
  `[docbank] local = true`, without copying its URL or API key. Docbank restarts
  and updates need no Kata change, and the daemon runs `docbank daemon start`
  when none is running, so `docbank` must be on its `PATH`. Needs Docbank 0.16.0
  or later. A `url` or `KATA_DOCBANK_URL` still selects that Docbank instead. See
  [Issue attachments](guide/attachments.md#configure-the-daemon).
- Find commands by describing a task with `kata cli search "<task>"`, even
  offline. It needs no daemon, workspace, or credentials and returns five
  commands unless you set `--limit`. See the
  [CLI reference](reference/cli.md).
- Find MCP tools for a task with `kata.search_tools`, including tools in
  sections that are not loaded yet. See
  [Find tools for a task](reference/mcp.md#find-tools-for-a-task).
- Set up assistants that use MCP without a shell. Run
  `kata init --with-agents --agent-mode=mcp`, or request `setup` through
  `kata.skills` for instructions to install locally. See
  [Install MCP-only instructions](reference/mcp.md#install-mcp-only-instructions).
- Wake an assistant within about a second of a change to its inbox, even when
  it is not running. Turn on `[mcp_events] enabled = true` in the daemon
  configuration, and MCP clients can subscribe to `kata.inbox.changed` through
  `kata mcp serve`. The daemon stores each subscription, verifies its HTTPS
  callback, and sends a signed webhook ping that names only the recipient; the
  receiver then reads `kata.inbox`. Subscriptions survive daemon restarts and
  need daemon API `0.43.0`. PostgreSQL deployments run
  `kata storage postgres migrate` to reach schema 50 first. See
  [MCP Events](operations/mcp-events.md).
- Connect MCP clients directly to an identity-mode daemon's `/mcp` using each
  caller's identity token. Reads and writes retain that token's actor and
  authorization, and sessions reject requests made with a different token.
  Remove `[mcp] token_file` and `token_env` when enabling identity mode; the
  mount uses caller tokens instead. See
  [Daemon mount with identity tokens](reference/mcp.md#daemon-mount-with-identity-tokens).
- Create your first project from the web UI's empty task list. **New task**
  makes that project Inbox and opens task capture when no projects exist.

**Improvements**

- Open long web UI lists with the first 150 rows and add more as you scroll. The
  browser's own Find sees only rendered rows. End and deep links to late rows
  still draw the remaining rows once.
- Keep large task lists responsive when an unchanged refresh arrives, reuse the loaded list when live updates first connect, and keep Inbox and Scheduled current at midnight.
- Search faster on large SQLite stores when a query combines rare and common words, preserving results, ranking, and match flags.
- Create issues faster on large SQLite stores while keeping look-alike warnings for existing titles with rewritten bodies.
- Create issues faster on large SQLite stores by reading look-alike match flags from the returned page.
- Fetch cross-project ready lists with a limit quickly as stores grow. SQLite and PostgreSQL use an ordered index for `kata ready --all --limit N`, MCP `kata.ready`, and `GET /api/v1/ready` without changing their filters or order. SQLite adds the index in place on upgrade; PostgreSQL needs the [offline migration](development/postgres-migrations.md#schema-47-cross-project-ready-update-order-index).
- Poll and stream one project's events faster on large SQLite stores by skipping unrelated history and earlier departures. SQLite adds the index in place on upgrade; PostgreSQL needs the [offline migration from schema 47](development/postgres-migrations.md#schema-48-project-departure-cursor-index).
- Keep federation polls fast on busy hubs by skipping other projects' event history.
- Keep local writes responsive during SQLite cron-only federation pulls by looking up only the runs carried by each page and their complete observation history. Schema 49 adds a cron event index on SQLite and PostgreSQL.
- Push ordinary issue changes to large SQLite hubs without replaying every
  unrelated issue. Preparation folds touched issue histories; project-wide
  changes and move history retain complete replay, and link reconciliation
  keeps its existing scope.
- Sync shared cron updates faster on large SQLite hubs and spokes. Pushes and
  pulls replay cron history without reconciling unrelated issues and their
  short IDs, including when the same batch carries issue updates.
- See why a multi-word `kata search` came back empty. Lexical search returns
  only issues that contain every word, so an empty multi-word search now
  prints a hint on stderr to search again with fewer words, instead of letting
  an agent conclude that no related issue exists and file a duplicate.
- Read empty multi-word search reasons in CLI JSON and MCP, including filtered
  searches. Empty lists report matching issues of the other status and a retry
  that keeps scope and filters, with PowerShell syntax on Windows.
- Give coding agents a shorter kata contract. The text that hooks inject,
  `kata init --with-agents` writes, and the MCP `workflow` guide serves now
  covers one agent's loop in plain prose: skip kata for questions, search with
  one or two distinctive words, reuse or create one issue, claim it, and close
  it with evidence. Attention signals, branch stamps, fan-out and join, inboxes,
  and planning dates moved to `kata quickstart` and the MCP `teammates` guide.
  In Codex runs, agents now reuse an existing issue instead of filing a
  duplicate, and recording a bug no longer sets attention metadata.
- Agents opening `.kata.toml` learn that the repository tracks work in kata and where to read the agent contract. Rerun `kata init` to add the header to an existing binding.
- Create unprioritized issues with `kata create --priority none` even when the
  invoking client has a default priority. Keyed automation can keep its original
  request stable across changes to that preference.
- Turn close transcripts on or off for one process with
  `KATA_CLOSE_TRANSCRIPT_ENABLED`, without editing `<KATA_HOME>/config.toml`.
  An agent integration can attach its own sessions while other agents on the
  machine keep the file's setting. `true` attaches even without a config file
  and still takes `agentsview_url` and `session_id_env` from it; `false`
  attaches nothing even when the file enables attachment. An invalid value
  warns and the close proceeds without a transcript. Unset or empty leaves the
  file in charge. See
  [Closing-session transcripts](reference/configuration.md#closing-session-transcripts).
- Upgrade SQLite schemas 41 through 49 to 50 in place by adding indexes and the
  empty MCP Events subscriptions table, avoiding a full JSONL export/import and
  its retained database backup. The indexes and
  version stamp commit together; interrupted upgrades retry on the next start.
- Find every cron HTTP operation, its CLI command and MCP tool in the
  [cron route table](reference/cron.md#routes-events-and-records), with run-list
  page defaults for each surface.

**Bug fixes**

- Keep pulling from a federation hub after its event history passes one million
  events. Spokes no longer stall with `after_id: invalid integer`, and other large
  integer query values such as `kata events --after` cursors go out as plain
  numbers.
- Retry federation history after an enrollment actor change when the hub
  already retains the exact events. Upgrade the hub before retrying an
  actor-mismatch quarantine. See
  [quarantine recovery](operations/federation.md#quarantine).
- Let SQLite federation pushes and pulls reach the writer-held fallback after
  slow snapshot preparation instead of exhausting contention retries first.
- Read spoke issues with cached lease state when a busy local writer or a federation endpoint change prevents the optional lease refresh from finishing.
- Let autostarted local-profile daemons use `KATA_HTTP_TIMEOUT` for federation
  requests, so operators can raise the 60-second budget for a slow hub.
- Prevent duplicate creates with identical full title text when either issue's
  body has no searchable words. `--force-new` still creates a separate issue.
- Find matching issues from human-mode `kata create` look-alike refusals, which
  now include the existing issues' qualified refs.
- Open the web UI manually over SSH or in a container: `kata ui` and `kata ui <issue-ref>` print the browser URL in the selected output format before launching the browser and exit 0 with a manual-open hint if no browser opens. Cancelling the command still returns an error.
- Keep strict MCP clients from rejecting the tool catalog when scheduled-job tools load.
- Keep coding agents focused outside kata workspaces. User-scope contract hooks
  installed by `kata agent-hook install` now inject the contract only when the
  session starts under a `.kata.toml`; elsewhere they return an empty response
  instead of telling the agent to search, create, and close kata issues in a
  repository that does not use kata.
- Keep the web page from shifting during routine refreshes on a healthy connection.
- Keep the TUI confirmation for reopening an issue with accumulated recurring
  work readable on short terminals, and prevent delayed confirmations from
  opening over Help.
- CLI crashes now exit 1 with an internal error and bug-report hint in the selected human, JSON, or agent format, instead of exit 2 with a raw panic trace. Foreground daemon crashes keep their trace. See [CLI reference](reference/cli.md).
- Attach oh-my-pi sessions to closes by copying the documented
  [closing-session transcript](reference/configuration.md#closing-session-transcripts)
  configuration. The example now maps `PI_SESSION_ID`, which oh-my-pi sets, to
  `omp`. The old `OMP_SESSION_ID` example never matched, and copying it whole
  recorded oh-my-pi closes as pi sessions.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for search by meaning from the
  CLI and web Settings, faster long lists and Inbox in the web UI, faster search,
  issue creation, ready lists, and federation polling, in-place SQLite upgrades,
  empty-result hints, duplicate-title warnings, large federation cursors, first
  project setup, the printed web URL, the `.kata.toml` agent pointer and shorter
  agent help, and faster, more reliable CI.
- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for offline
  command and MCP tool discovery, MCP-only setup, identity tokens on the daemon
  MCP mount, work on MCP Events, faster federated issue and cron sync, federation
  recovery after actor changes, strict MCP schemas for cron tools, the cron route
  table, `--priority none`, responsive `kata show`, CLI crash reporting, the
  federation timeout fix, stable web connection status, and the refreshed README.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for moving issues,
  recurrence editing, and workflow editing in the TUI, `kata docbank setup` and
  local Docbank discovery, per-process close transcripts, and the oh-my-pi
  transcript example.
- Thanks to [Joi Ito](https://github.com/Joi) for keeping the TUI reopen
  confirmation usable on Help and short terminals.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  standardizing property tests on Rapid, labeling dependency pull requests, and
  quieter sibling pin checks.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the faster CI gate
  and the shared release-age policy for dependency updates.
- Thanks to [Wes McKinney](https://github.com/wesm) for MCP Events inbox wakeups,
  the short agent contract, multi-word search hints, agent hooks that stay quiet
  outside kata workspaces, and duplicate warnings for stop-word titles.

## 0.22.0
<small>2026-11-05</small>

Kata 0.22.0 adds issue deletion in the terminal UI. Large stores get faster
ready queues, issue creation, label loading, project statistics, and GitHub
sync.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.22.0)
· [Changes since 0.21.0](https://github.com/kenn-io/kata/compare/v0.21.0...v0.22.0)

**Before upgrading**

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.22.0 upgrades the database from schema 43 to schema 46, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. The migration
  builds indexes on the events and issues tables and blocks their writes, so
  allow an offline window that fits their size. Existing runtime grants remain
  sufficient. See the [upgrade procedure](operations/postgres.md#upgrade-ceremony).

**New features**

- Delete an issue from `kata tui` with `X` from the list or detail, including
  Inbox and a detail opened from Attention. Saved views drop the deleted
  issue. Type `DELETE <project>#<id>` to confirm; the selection moves to the
  neighbouring row and `u` restores the issue, including from Attention, the
  way `kata restore` does.
  Issue-scoped credentials cannot delete, so they are not offered the key. See
  the [CLI reference](reference/cli.md#daemon-and-diagnostics).

**Improvements**

- Load web UI suggestions faster on large SQLite stores with unrestricted local owner access; scoped and account-bound access keep today's speed.
- Create issues faster on large SQLite stores by scoring look-alike candidates once per issue.
- Load project stats in milliseconds on large stores in the TUI Projects screen, `kata --agent projects list`, and `?include=stats`. "Updated" follows the newest recorded event, as the web UI does; a reconnecting spoke's older relayed events can show an older time until the next local event.
- Speed up label loading for list and ready responses and label filters in semantic or hybrid search on large SQLite stores.
- Resume local writes sooner after spoke rebuilds of large projects by skipping
  issues and comments whose stored values already match the event log.
- Open issues in graph mode on large stores with only the selected issue's reachable graph in the response. Previously, a 100,000-issue fixture sent 119 MB in graph mode versus 34 MB for a plain issue open.
- Resolve issue UID prefixes without scanning unrelated issues, including with
  project-restricted credentials. SQLite orders mixed-case candidates by their
  case-insensitive UID value, then original bytes; PostgreSQL uses byte order
  in every database locale while keeping case-sensitive matching. Existing
  stores upgrade to schema 45 through SQLite's JSONL cutover or the
  [offline PostgreSQL index build](development/postgres-migrations.md#schema-45-issue-uid-prefix-index).
- Fetch the highest-priority ready issue with flat lookup cost as ready queues grow using `kata next` and MCP `kata.next`. SQLite and PostgreSQL walk priority indexes instead of sorting every ready row; PostgreSQL bounds each request and expands it when scheduled issues fill the batch. Daemons with API `0.41.0` or newer return one priority-ordered row per request; older daemons keep the existing selection behavior. Existing stores upgrade to schema 46 through SQLite's JSONL cutover or the [offline PostgreSQL migration](development/postgres-migrations.md#schema-46-ready-priority-indexes).
- Search references faster in the web UI on large stores; a `q` search now returns only issue references.
- Spend 2 REST requests and 1 GraphQL request per 100-issue GitHub status sweep, down from 102 REST requests, while continuing to import upstream closes and reopens. Hosts without the required GraphQL fields keep using REST status reads.
- Sync GitHub comment history with fewer requests by reading repository-wide comment pages and fetching only recent comments on later polls.
- Keep local writes responsive on relay hubs. Creating an issue or receiving an
  unrelated snapshot leaves downstream sync incremental unless it can change the
  reset decision. Handshakes and reset downloads check history without holding
  the writer, except when a second invalidation lands during the check.
- Fill semantic search vectors faster on large stores by resuming each page
  after the previous page's last key instead of rescanning from the start.
- Keep issue creation and missing short ID lookups fast as event history grows.
  Existing stores upgrade to schema 44 through SQLite's JSONL cutover or the
  [offline PostgreSQL migration](development/postgres-migrations.md#schema-44-reset-reference-lookup-index).

**Bug fixes**

- Keep legacy spokes from adding stored sibling-project references after either
  project enrolls for relay. The hub rejects the whole fresh push batch with
  `400 validation` and identifies the offending event; accepted history,
  duplicate retries, missing peers, and cleanup keep their existing behavior.
  See [quarantine recovery](operations/federation.md#quarantine) before skipping
  a refused batch.
- Keep creates and comments responsive during issue syncs by committing imports
  in smaller chunks.

## 0.21.0
<small>2026-11-04</small>

Kata 0.21.0 adds file attachments, moves of whole issue subtrees between
projects, recurrences from the CLI, planning dates and cron management in the
terminal UI, and a daemon-hosted MCP endpoint for remote gateways. Large stores
also open, page, and search much faster.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.21.0)
· [Changes since 0.20.0](https://github.com/kenn-io/kata/compare/v0.20.0...v0.21.0)

**Before upgrading**

For normal federated issue synchronization, upgrade the hub first; spokes can
upgrade later. See [Updating Kata](get-started/install.md#updating-kata) and
the [federation procedure](operations/federation.md#compatibility-and-rolling-upgrades).

- Keep a [backup](operations/backup-restore.md) from before the upgrade. Kata
  0.21.0 upgrades the database from schema 34 to schema 43, and older binaries
  cannot open the result. Rollback requires that backup and its matching binary.
- SQLite: stop other processes using the database, then let the new daemon
  migrate it on startup. A symlinked database file stays a symlink.
- PostgreSQL: stop daemons and imports, then run
  `kata storage postgres migrate` with schema-owner credentials. The migration
  builds indexes on the events, comments, and issues tables, so allow an offline
  window that fits their size. Existing runtime grants remain sufficient. See
  the [upgrade procedure](operations/postgres.md#upgrade-ceremony).
- Upgrade every daemon that shares a store. A 0.21.0 daemon refuses to start
  while another daemon owns the same store, but daemons from earlier releases
  do not take the store lock.
- Upgrade the hub and every connected replica before moving federated issues.
  Forwarding native recurring jobs from a spoke also requires an upgraded hub.
- New client features require their corresponding daemon API. Kata 0.21.0
  includes API `0.40.0`; release and API versions are separate. See the
  [API version history](reference/http-api.md#version-history).
- Search ranking can change. Issue text and each comment are now scored as
  separate documents, and SQLite phrases no longer match across two comments.
- New recurrences need an explicit time zone such as `America/New_York` or
  `UTC`. Existing recurrences that use `Local` keep working.
- Pi users: run `kata agent-hook install pi`, then restart Pi, to stop child
  sessions from taking over the lead session's attention.

**New features**

- Attach screenshots, recordings, and other files to issues from the CLI or the
  web UI. Images preview inline and videos play in the issue. Docbank stores the
  files; Kata stores and syncs only the references. Configure `[docbank]` with a
  vault that every issue reader may access. Use `kata docbank attachments link`
  to attach a file version already in Docbank without uploading it again. See
  [Issue attachments](guide/attachments.md).
- Cite an exact document version as completion evidence with
  `kata close --done --docbank` or `--evidence attachment:<full-id>`. CLI and
  web history keep the document's details after the attachment is removed. See
  [Cite a document when closing work](guide/attachments.md#cite-a-document-when-closing-work).
- Move an issue and its active descendants to another project with `kata move`.
  Moves keep nesting, state, comments, links, and stable IDs. Preview with
  `--dry`, or move only the selected issue with `--single`. Old references keep
  resolving. See [Issue lifecycle](reference/cli.md#issue-lifecycle).
- Move federated issues between active projects on the same hub. Connected
  replicas must use the same actor and allow pushes in both projects. Projects
  connected through a relay cannot move issues yet. See
  [Moving issues between projects](operations/federation.md#moving-issues-between-projects).
- Start, change, or stop a recurrence with
  `kata schedule <ref> <date> --repeat '<rrule>'`. `--repeat -` stops future
  occurrences and keeps existing ones. `kata show` prints the rule, time zone,
  and next occurrence, and `kata show --json` returns them under `recurrence`.
  Guarding a start with `--if-match` requires daemon API `0.37.0`. See
  [Repeat an issue](reference/cli.md#repeat-an-issue).
- Set, change, or clear Scheduled and Deadline dates in `kata tui` with `d`.
  Fields accept the same values as `kata schedule` and `kata deadline`, plus
  `today`, `tomorrow`, `+Nd`, and `+Nw`, and `u` undoes a save. The filter form
  (`f`) adds a **Date** choice for issues due today or scheduled later, and
  issue rows show their dates. The filter requires daemon API `0.36.0`.
- Browse cron jobs, recorded runs, and workflows in `kata tui` tabs with keys
  `1` through `4`. Workflows show their job steps, and run details link to their
  definitions. On the Jobs tab, press `n` to create a job, `e` to edit one, and
  `Ctrl+o` to save. Edits keep your draft if someone else changes the job first.
  See the [`kata tui` keys](reference/cli.md#daemon-and-diagnostics).
- Read comment discussions as trees in the `kata tui` Comments tab. Confirmations,
  refutations, and superseding replies nest beneath the comments they answer,
  marked `(before edit)` when the evidence predates an edit.
- Connect a remote MCP gateway directly to the daemon's `/mcp` endpoint. Set
  `enabled = true` under `[mcp]`, give the endpoint its own bearer token and
  actor, and limit it to named projects or grant `all_projects = true`.
  `[mcp].startup_sections` puts selected tools in the gateway's first catalog.
  See the [MCP reference](reference/mcp.md) and
  [Startup sections](reference/mcp.md#startup-sections).
- Manage cron jobs, workflows, and recorded run evidence from MCP with
  `kata.load_cron`. Execution jobs and workflows still need an external adapter.
  Read Kata's agent workflow guides through `kata.skills`. See
  [Native cron through MCP](reference/mcp.md#native-cron-through-mcp) and
  [Agent guides](reference/mcp.md#agent-guides-kata_skills).
- Name federation spokes on the hub with `kata federation enroll --spoke-name`
  or later with `kata federation enrollments name`. Names appear beside
  enrollment IDs and in hub event history. See
  [Federation](operations/federation.md#operator-commands).
- File new CLI issues at a default priority by setting
  `[create].default_priority`. An explicit `--priority` wins. See
  [Default priority for issue creation](reference/configuration.md#default-priority-for-issue-creation).
- Link closing sessions from more coding agents, such as Amp and OpenCode, in
  AgentsView by mapping each agent to its session variable in
  `[close.transcript.session_id_env]`. See
  [Closing-session transcripts](reference/configuration.md#closing-session-transcripts).

**Improvements**

- Create, update, archive, and restore native recurring jobs from a direct,
  push-enabled spoke without a hub token. Kata forwards the write to the owning
  hub, which validates it and delivers the jobs. Relay and push-disabled
  bindings still refuse, with a hint to run the command against the owning hub.
  See [Cron](reference/cron.md).
- See the next three run times, with time zone abbreviations, in the `kata tui`
  Jobs detail. Reopening a recurring parent asks for confirmation when more
  than one child issue is due and shows the exact count.
- Keep the current search visible above `kata tui` issue, Jobs, Runs, and
  Workflows lists, including when nothing matches. Press `/` to edit it.
- See open blockers in web collection rows with the optional **Blocked by**
  column. Turn it on from the column picker. See the [web UI guide](guide/web-ui.md).
- Open and filter large issue graphs in the browser with much shorter pauses. In
  one measured graph of 16,000 issues, processing dropped from about 29 seconds
  to 157 milliseconds. Logbook, Scheduled, and Upcoming also group large lists
  faster.
- Page through issues in creation order faster through MCP `list` and the API.
  In a measured SQLite project with 100,000 issues, each page returns in about
  1–3 milliseconds. Semantic search refreshes and federation pushes after large
  imports also finish sooner.
- Show issues and search comments without scanning every comment in the
  project. Adding or editing comments on heavily discussed issues is faster too.
  Comment search cost now follows the number of matching comments.
- Open issues with many children or comments quickly when signed in with an
  identity token. In measured examples that previously timed out after five
  seconds, `kata show` now returns in 40–200 milliseconds.
- Keep CLI, TUI, and API writes responsive while the daemon checks due dates in
  projects with many future-dated issues.
- Read `scheduled_on_date` and `deadline_on_date` as `YYYY-MM-DD` dates in
  `kata list --json`, `kata show --json`, and MCP issue rows. See
  [Calendar dates on issue rows](reference/metadata.md#calendar-dates-on-issue-rows).
- Read which alias or project Kata looked up from `error.data` when a command
  fails with `project_not_initialized`. See the
  [HTTP API errors table](reference/http-api.md#errors).
- Build daemon pickers in Go: list the daemon catalog with
  `client.DaemonCatalog()`, connect to an entry by name, and start a stopped
  local daemon. See
  [Go client](reference/go-client.md#connect-to-a-catalog-daemon-by-name).
- See Kata's icon and website in MCP clients that display server metadata. See
  [Server identity](reference/mcp.md#server-identity).
- Generate API clients with typed UUIDs. The OpenAPI document marks UUID fields
  with `format: uuid`, and the Go client uses the standard library `uuid.UUID`.
  The wire format is unchanged.
- Builds from plain `go build` or `go install` no longer send anonymous
  telemetry. Only release builds and the Makefile `build` and `install` targets
  report usage. See [Telemetry reporting rules](reference/configuration.md#reporting-rules).
- Follow the new [Gated workflows](workflows/gated-workflows.md) guide to run
  agent work through human review stages.

**Bug fixes**

- Restart the daemon in its own environment with `kata daemon restart`,
  keeping its network access, credentials, startup options, and idle policy.
  Restart waits up to 90 seconds for a replacement, longer while an SQLite
  migration runs, and `kata update` reports the startup error when the daemon
  refuses to restart. See [Updating Kata](get-started/install.md#updating-kata).
- Stop a second daemon from opening a store that another daemon is serving,
  including one in a sandbox or container with its own process IDs. Kata now
  refuses with an error that says where the owning daemon runs, instead of
  running two daemons on one database. `stop`, `restart`, `reload`, and
  `update` act only on local daemons and say why they skip the others.
- Connect to a running daemon whose process identity Kata cannot check, instead
  of starting a second daemon beside it.
- Load the web issue list and graph for stores with tens of thousands of issues
  without SQL variable-limit errors.
- Write to a hub selected in the web daemon switcher when its catalog token
  belongs to an account. Changes are recorded as that account.
- Complete relay synchronization when an issue's creation was withheld because
  of a private project link. Upgrade the root daemon, then retry quarantined
  batches. SQLite roots also relay accepted legacy-spoke events in ingest order.
- Keep a symlinked SQLite database a symlink during upgrades, so backups and
  other readers keep reaching the upgraded file.
- Move between issues in the `kata tui` detail view without stale responses
  replacing the current issue. Update remote daemons alongside the client for
  issue-filtered history.
- Keep web content in place when switching projects or when a scrollbar
  appears. Healthy web and TUI connections no longer show an attention banner.
- Retry temporary Windows executable locks during `kata update`, keeping
  rollback available.
- Keep Pi child sessions from taking over their lead session's attention.
- Keep bare `kata` and `kata.exe` commands in generated user hooks installed
  with `--executable`, so hooks work across machines with different install
  paths. See [Agent workflows](workflows/agents.md).
- Require an explicit time zone for new recurrence settings instead of the
  daemon's `Local` zone.
- Use Brotli 1.2.7, which fixes known decoder issues.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for issue
  attachments and Docbank evidence, issue moves across projects and hubs, the
  daemon MCP endpoint, MCP cron tools and agent guides, cron forwarding from
  spokes, the TUI cron tabs, comment trees, and search line, spoke names,
  default priority, AgentsView links, relay recovery, agent hook fixes, and the
  gated workflows guide.
- Thanks to [Rod Boev](https://github.com/rodboev) for daemon restarts in their
  own environment, handling daemons in other PID namespaces, large-store web
  loading, faster graphs, comment search, creation-order paging, due-date
  checks, identity-token reads, and semantic search refreshes, and for faster,
  more reliable CI.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for `kata schedule
  --repeat`, TUI planning dates, the Date filter, TUI job creation and editing,
  next run times, recurring reopen confirmation, the Blocked by column, calendar
  dates in JSON, structured `project_not_initialized` data, the Go daemon
  catalog, and cron documentation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
  container image definition, steady web layouts and the removed connection
  banner, the Brotli update, typed UUIDs in the API, Kit updates, and build and
  CI improvements.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for web writes through
  account-bound hub tokens, the scrollbar layout fix, docs page headings,
  context propagation, hardened CI workflows, and preparing the 0.21.0 release.
- Thanks to [Wes McKinney](https://github.com/wesm) for single-owner store
  protection, symlinked database upgrades, discovery of daemons with
  unverifiable identity, Windows update recovery, and landing the MCP cron
  tools.

## 0.20.0
<small>2026-10-23</small>

Kata 0.20.0 adds an Attention inbox to the terminal UI, requests for replies to
specific comments, participant broadcasts, and events for reached schedules.
It also improves SQLite upgrades, daemon restarts, and cron scheduling.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.20.0)
· [Changes since 0.19.0](https://github.com/kenn-io/kata/compare/v0.19.0...v0.20.0)

**Before upgrading**

For normal federated issue synchronization, upgrade the hub first; spokes can
upgrade later. See [Updating Kata](get-started/install.md#updating-kata) and
the [federation procedure](operations/federation.md#compatibility-and-rolling-upgrades).

- Stop other processes using the SQLite database before upgrading. The upgrade
  fix prevents new corruption; it does not repair damage from earlier upgrades.
- Projects with cron data have separate
  [upgrade limits](reference/cron.md#upgrade-limits). Mixed-version cron
  operation across 0.19.0 and 0.20.0 is not fully supported; this does not
  require coordinated upgrades for ordinary issue synchronization.
- New client features require their corresponding daemon API. Kata 0.20.0
  includes API `0.31.0`; release and API versions are separate. See the
  [API version history](reference/http-api.md#version-history).
- Source builds require Go 1.27.3 or later.

**New features**

- Read and handle notification requests in the TUI's new Attention inbox.
  Press `T` to view requests, Enter to open an issue, and `c` to acknowledge
  the displayed request. Acknowledgment requires daemon API `0.13.0` or newer.
  See the [CLI reference](reference/cli.md#daemon-and-diagnostics).
- Request responses to specific comments with `kata notify --re`, and wait for
  a response with `kata wait --until reply`. Linked replies appear in the inbox,
  and `--reply` clears the matching request. See
  [Reply to a finding](workflows/agents.md#reply-to-a-finding).
- Notify an issue's participants and its open children's participants with
  `kata notify --broadcast`. Broadcasts have a 50-recipient limit and rate
  limits. See [Broadcasts](workflows/agents.md#broadcast-only-when-the-group-needs-it).
- Trigger date-driven work through hooks or `kata events --tail` when an open
  issue reaches its scheduled date. The new `issue.scheduled_reached` event
  records the date, timezone, and UTC instant even when the owner's inbox
  already has a request. It runs within 30 seconds while the daemon is running;
  schedules already overdue at upgrade produce no event. See
  [Reached schedules](reference/cron.md#reached-schedules).
- Identify whether Go client discovery selected a remote daemon through
  `Client.Discovered()`, without launching `kata daemon locate`. See
  [Go client](reference/go-client.md#check-which-daemon-discover-selected).

**Improvements**

- Use `7` for Sunday and wrap-around ranges such as `22-2` in cron expressions.
  Weekday steps such as `5/2` include Friday and Sunday. Steps as large as their
  span are rejected, so use `@daily` instead of an hourly `*/24` step, or
  `@hourly` instead of a minute `*/60` step. See
  [Cron triggers](reference/cron.md#triggers).
- Negotiate all cron support through `cron_v1` on connected hubs, spokes, and
  adapters. Upgrade the peers and adapters that read a project's definitions
  before using the new expression forms. The former recurring-delivery
  capability has no alias; native delivery remains hub-owned. See
  [Cron upgrade limits](reference/cron.md#upgrade-limits).
- Copy JSON examples from cron job and workflow create/update help. The help
  also explains how to retry an uncertain create with the same `--uid`.
- Keep local SQLite writes moving during federation pulls and claim checks,
  which spend less time holding the write lock. Semantic search prepares
  documents in batches to reduce indexing time.
- Build Go client programs without linking server dependencies. A minimal
  stripped Linux/amd64 discovery program drops from 24.0 MB to 10.5 MB.
  Client-only discovery of a local PostgreSQL daemon whose DSN uses routing
  options now requires `KATA_SERVER`. See [Go client](reference/go-client.md).
- Count daily feature use, first-issue setup, issue creates and closes, empty
  searches, refused actions, and sync outages through optional usage reports.
  Reports omit search queries and error text, and report project totals in
  ranges. Web issue removal counts as a close. See
  [Telemetry](reference/configuration.md#telemetry) for fields and opt-outs.
- Return from completed commands, hooks, and TUI exits after waiting at most
  50 ms for usage reporting. A failed human CLI report retries on the next
  command; an unanswered report backs off for 15 minutes or until the next UTC
  day. Agent reports stop for the day once the highest daily count bucket is
  reached or telemetry is disabled.
- Group telemetry by `goos` and `goarch` instead of the removed PostHog SDK
  properties `$os`, `$os_version`, `$os_distro`, and `$go_version`. Project totals
  now use `0-5`, `6-20`, `21-100`, and `over-100`; update insights to group by
  those ranges instead of summing or averaging `project_count`.
- Count a parent's children from the browser snapshot's `collection_links`.
  For `contract_version` `2`, these counts match the issue-list API's
  `child_counts`, including through the daemon switcher. See
  [Browser UI endpoints](reference/http-api.md#browser-ui-endpoints).
- Use newly built Kata binaries with Go 1.27.3's certificate distrust updates
  for the eMudhra incident. Source builds require Go 1.27.3.

**Bug fixes**

- Preserve pending SQLite writes after an unclean daemon exit instead of
  replaying old database pages into the upgraded database. Stop other database
  users before upgrading. This prevents new corruption but does not repair
  damage from earlier upgrades. See [Backup and restore](operations/backup-restore.md).
- See SQLite migration progress during daemon restarts. The detached daemon
  keeps running when the CLI times out or stops waiting, simultaneous starts
  reuse a compatible daemon, and interrupted imports remain available for
  recovery. See [Slow or interrupted upgrade startup](operations/backup-restore.md#slow-or-interrupted-upgrade-startup).
- Leave newer daemons running when an older release binary runs a command,
  instead of attempting a downgrade. Commands also refuse replacement when the
  database schema is too new. PostgreSQL validate mode leaves the daemon
  running on a schema mismatch and directs operators to migrate first. See
  [Daemon and diagnostics](reference/cli.md#daemon-and-diagnostics).
- Retain SQLite writers' queue positions under contention. Set
  `[storage.sqlite].busy_timeout` or `KATA_SQLITE_BUSY_TIMEOUT` to adjust waits
  on other database users, then restart the daemon. The default remains `5s`.
  See [Configuration](reference/configuration.md).
- Record every repeated `--pr`, `--commit`, and `--test` value in `kata close`,
  instead of silently keeping only the last. Empty values produce a validation
  error.
- Reject an explicitly empty `--as ""` with exit code 3 instead of acting as a
  fallback user.
- Keep the web toolbar visible in read-only sessions. Blocked New task and
  New project buttons explain why they are unavailable on hover or keyboard
  focus.
- Read syntax-highlighted fenced code blocks in both web themes. Reverse
  proxies that set their own Content Security Policy need `'wasm-unsafe-eval'`
  in `script-src`. See [Web UI](guide/web-ui.md).
- Open the TUI and run affected federation and daemon-lookup commands when
  unrelated daemon settings are invalid. These commands read only the
  configuration sections they use.
- Find cross-project issue links before connecting a federation bridge, with
  guidance on which side's links to remove. The preflight check requires hub
  API `0.31.0` or newer; older hubs report `hub_links_checked: false` with a CLI
  warning. See [Bridge setup](operations/federation.md#connect-a-project-through-the-daemon-catalog).
- Enroll direct devices in identity mode as the hub owner with the bootstrap
  token and `--actor` naming an existing account. Enable the project with an
  account token first. Direct grants remain valid after account tokens expire
  or are revoked, so revoke them with `kata federation revoke <id>`. Bootstrap
  project resolution reads existing aliases without attaching new ones. See
  [Federation token boundaries](operations/federation.md#token-boundaries).
- Rejoin or rebind after hub revocation fails during `kata federation leave`,
  without restarting the daemon. The project stays bound, and config-managed
  reservations retain their leave marker until leave finishes. MCP agents can
  release a prepared leave with the `abort` phase and their `preparation_id`.
  See [Leaving a federation](operations/federation.md#leaving-a-federation).
- Run daily cron jobs later on a spring-forward day when their scheduled time
  falls in the skipped hour. A timezone directive without a schedule returns
  a validation error instead of crashing the parser. See
  [Cron triggers](reference/cron.md#triggers) for daylight-saving limits.
- Keep telemetry opt-outs through local profile autostarts. `DO_NOT_TRACK`, any
  present `CI` variable, and `TELEMETRY_ENABLED=0` are honored. CLI, TUI, and MCP
  clients also honor their own preferences when using an enabled daemon. Only
  plain release versions send reports.
- Shut down services without reporting a worker failure when shutdown
  cancellation rolls back that worker's transaction.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  Attention inbox, reply notifications and broadcasts, scheduled events,
  SQLite writer and restart fixes, federation enrollment and preflight fixes,
  cron capabilities and help, syntax highlighting, and CLI validation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for SQLite
  upgrade protection, smaller Go clients, cron parsing, batched search indexing,
  daemon downgrade protection, federation leave recovery, and build updates.
- Thanks to [Rod Boev](https://github.com/rodboev) for usage reporting and
  opt-outs, bounded telemetry waits, clean service shutdown, and browser,
  Windows, PostgreSQL, and test infrastructure improvements.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the read-only web
  toolbar fix and Node and Bun certificate distrust updates.
- Thanks to [codyw912](https://github.com/codyw912) for preserving repeated close
  evidence flags and rejecting empty values.
- Thanks to [Dangerboi](https://github.com/Dangerboi) for exposing remote-daemon
  discovery to Go clients.
- Thanks to [Wes McKinney](https://github.com/wesm) for the Go certificate
  distrust update and GitHub-hosted build runners.

## 0.19.0
<small>2026-10-17</small>

Kata 0.19.0 lets you share selected projects between hubs, sync tasks with
Notion, Plane, Linear, Twenty, Todoist, and TickTick, and share cron jobs
across devices. Agents can also reply to specific comments, hold timed claims,
and diagnose their setup with `kata doctor`.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.19.0)
· [Changes since 0.18.0](https://github.com/kenn-io/kata/compare/v0.18.0...v0.19.0)

**Before upgrading**

See [Updating Kata](get-started/install.md#updating-kata) for the general
procedure. This release also requires these changes:

- Update scripts to use `kata agent-hook` instead of `kata agent-hooks`.
  Use `--all` instead of `--all-projects` on `digest`, `events`, and `mcp serve`;
  use `--dry` instead of `--dry-run` on `close` and `move`. The old spellings
  are no longer accepted.
- Reinstall user hooks with `kata agent-hook install`. For workspace hooks,
  re-run `kata agent-hook install <harness> --local` or the `kata init` hook
  option that installed them. This replaces hooks that still call the plural
  command. See the [agent-hook reference](reference/cli.md#agent-hook).
- Hook installation now enables available attention hooks by default. Pass
  `--contract-only` to keep contract-only setup.
- Upgrade federated hubs before their spokes. Project relays need 0.19.0 on
  every participating daemon.
- External-agent enrollment no longer sends the local `KATA_AUTH_TOKEN` to the
  hub. Pass `--hub-token-env <env-name>` or configure a daemon catalog entry
  matching `--hub-url`.
- Upgrade remote daemons alongside the CLI and MCP server. Kata 0.19.0 includes
  daemon API `0.28.0`; timed claims require `0.22.0`, `move --dry` previews
  `0.23.0`, close session references `0.26.0`, paginated lists `0.27.0`, and
  comment replies `0.28.0`. See the
  [API version history](reference/http-api.md#version-history).
- PostgreSQL operators should stop the daemon and run
  `kata storage postgres migrate` with schema-owner credentials. Follow the
  [upgrade procedure](operations/postgres.md#upgrade-ceremony).
- Go programs that embed Kata and serve the browser application must pass
  `webui.NewEmbeddedHandler()` in `kata.Config.WebHandler`. See
  [Serve the browser application](development/embedding.md#serve-the-browser-application).

**New features**

- Share selected projects between federation hubs, which relay them to your
  other devices. Team access controls limit project visibility, creation records
  show the account used, and search embeddings travel with the project. Recovery
  snapshots have a 64 MiB limit, and permanent creation receipts count toward
  it. See [Share projects between hubs](guide/project-relays.md).
- Import tasks from [Notion](operations/notion-sync.md),
  [Plane](operations/plane-sync.md), [Linear](operations/linear-sync.md),
  [Twenty](operations/twenty-sync.md), [Todoist](operations/todoist-sync.md),
  and [TickTick](operations/ticktick-sync.md) with daemon-managed credentials
  and scheduled sync.
- Sync closes and reopens with GitHub, Notion, Plane, Linear, Twenty, and
  Todoist through optional two-way status sync. New bindings default to one-way.
  TickTick sends completion of ordinary tasks; reopening and recurring
  completion still require action in TickTick.
- Connect existing Forgejo issues with the built-in
  [Forgejo connector](operations/forgejo-connector.md). It imports the issue and
  comments posted after binding, publishes opted-in comments, and closes the
  Forgejo issue after verified completion in Kata. Automatic field mappings are
  not available for Forgejo.
- Sign federation requests and restrict a separate listener to federation
  operations. Existing deployments stay unsigned by default. See
  [Federation request signing](operations/federation-signing.md).
- Share cron job definitions, workflows, and attributed run history across
  devices with `kata cron`. External schedulers run the jobs. See
  [Native cron](reference/cron.md).
- Create recurring child issues and inbox requests from the owning hub. Each
  occurrence is an independent issue, and you choose how missed occurrences are
  handled. The hub daemon must keep running.
- Claim work temporarily with `kata claim <ref> --ttl 30m`. Claims last from one
  minute to 24 hours, renew when claimed again, and return expired work to
  `ready` and `next`. See [claiming](reference/cli.md#labels-ownership-and-claiming).
- Reply to a specific comment as a reply, confirmation, refutation, or
  replacement from the CLI, MCP, terminal UI, or web UI, and follow links back
  to the original. Retry a comment safely with `--idempotency-key`. See
  [Reply to a finding](workflows/agents.md#reply-to-a-finding).
- Read one recipient's attention requests across projects with
  `kata inbox --all`. In the terminal UI, press `I` to open tasks from the
  designated Inbox project.
- Undo recent issue changes with `u` in the terminal UI. Kata keeps up to 20
  eligible actions per session and refuses an undo that conflicts with newer
  changes.
- Diagnose setup problems with [`kata doctor`](operations/doctor.md), a
  read-only report with suggested fixes. [Local daemon profiles](operations/local-daemon-profiles.md)
  add diagnosis and explicit recovery while checking the expected database and
  project identities.
- Assign work, read attention requests, inspect project details, and search
  Kata's bundled documentation through new
  [MCP tools](reference/mcp.md#progressive-tool-catalog).
- Retrieve every matching issue through paginated lists and single-project
  lexical searches. Results say whether retrieval is complete and return a
  cursor when more pages remain. Use `--priority-unset` to find issues without a
  priority. See [exhaustive issue discovery](reference/mcp.md#exhaustive-issue-discovery).
- Copy a hub backup without its access using `kata import --as-standalone`. The
  copy keeps content and historical authors but drops token authority,
  federation credentials, connections, and federation leases. See
  [Make an independent copy](operations/backup-restore.md#make-an-independent-copy-of-a-federated-hub).
- Set separate document and query prefixes for embedding models, with optional
  dimension requests. Changing a prefix rebuilds embeddings while search falls
  back to lexical results. Load embedding API keys from
  `search.embeddings.api_key_file` and refresh them with `kata daemon reload`.
  See [semantic search settings](reference/configuration.md#semantic-search).
- Attach an optional Codex or Claude Code session reference to a close. The web
  issue history shows the saved reference. This setting is off by default. See
  [Closing-session transcripts](reference/configuration.md#closing-session-transcripts).
- Install coding-agent instructions and attention hooks with
  `kata agent-hook install`. Setup finds configured agents, supports
  project-local installation with `--local`, and covers consumer Muse through an
  instructions installer. OpenClaw inbox sharing requires explicit opt-in. See
  [Agent hook](reference/cli.md#agent-hook).
- Run the container image from environment variables, mounted credential files,
  and persistent storage, including scheduled backups. See
  [Containers](operations/containers.md).

**Improvements**

- See open work across projects in the web Inbox. Future scheduled issues stay
  hidden until their start date, and the Scheduled view groups start dates and
  deadlines by day. See [Web UI](guide/web-ui.md#navigate-projects-and-collections).
- Read descriptions and comments with proper Markdown spacing,
  syntax-highlighted code, and clearer typography. Narrow issue lists avoid
  horizontal scrolling, and issue links open their targets.
- Move through the terminal UI with Emacs shortcuts, including `C-n`, `C-p`,
  `C-v`, and `M-v`.
- Find commands through expanded `kata --help` and examples, and use
  `kata label remove` as an alias for `kata label rm`. Errors include a
  next-step hint in human, agent, and JSON output. Invalid `close` flags exit 2
  and malformed `--evidence` values exit 3, instead of 1.
- Limit GitHub imports with `--since` and watch live sync progress. Incremental
  sync no longer scans all issue history for parent relationships. See
  [Limit imported history](operations/github-sync.md#limit-imported-history).
- Keep SQLite available for local work during federation pushes, which hold the
  database write lock for less of each sync.
- See download progress in the shell installer, which retries stalled or failed
  transfers and suggests other install options when it gives up.
- Build Go integrations with daemon discovery, Unix-socket connections,
  structured errors, and a test helper that runs a real service. Embedded
  services can omit browser assets. See the [Go client](reference/go-client.md).
- Anonymous usage reports now distinguish CLI, browser, and terminal use, and
  count daily agent activity from hooks and MCP together. They include daily
  screen views and session-duration buckets. `KATA_TELEMETRY_ENABLED=0` on the
  daemon turns reporting off. See [Telemetry](reference/configuration.md#telemetry).

**Bug fixes**

- Keep federation pulls progressing during steady local SQLite writes. Queued
  writes take turns instead of repeatedly losing access to the database.
- Read local metadata without waiting on an unavailable hub. Optional lease
  refreshes before local reads and edits have a 500 ms budget, and hub issue
  reads no longer wait for a write lock to refresh claim status.
- Avoid federation deadlocks between concurrent authorization checks and
  incoming sync writes.
- Run Kata in Windows checkouts reached through directory junctions.
- Keep the terminal UI's split detail aligned with the selected issue after
  closing a filtered result. Failed saves keep your input for retry, and form
  text wraps within modal padding.
- Read label names consistently from `.issue.labels` in `kata show --json`,
  including an empty array for unlabeled issues.
- Reject unsupported federated moves during `kata move --dry`, using the same
  validation as a real move.
- Preserve edited-content revision counters during SQLite upgrades. Owner and
  status changes also advance issue revisions, so guarded metadata writes
  detect intervening changes.
- Keep a destination file that appears during `kata import --target` instead of
  overwriting it.
- See readable embedding credential errors in health checks and explicit
  semantic searches. Keyless providers work without an `Authorization` header,
  OpenAI-compatible servers that reject a `dimensions` field are supported, and
  an issue too long for the embedding model no longer blocks indexing of later
  issues.
- Get initialization guidance when running remote project commands from an
  unbound directory, instead of a filesystem error from the daemon's host.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for project
  relays, federation request signing, native cron and recurring child issues,
  the Notion, Plane, Linear, Twenty, Todoist, TickTick, and Forgejo
  integrations, two-way status sync, comment replies, timed claims, the global
  inbox, terminal UI undo and Emacs shortcuts, the web Inbox and Scheduled
  views, `kata doctor`, local daemon profiles, coding-agent hook setup, new MCP
  tools, pagination, container deployment, embedding prefixes, closing-session
  references, CLI help and hints, and federation reliability fixes.
- Thanks to [Rod Boev](https://github.com/rodboev) for usage reporting, the
  terminal UI's shared Markdown renderer, preserved revisions across SQLite
  upgrades, client error handling, dependency security updates, and Windows and
  test reliability improvements.
- Thanks to [Wes McKinney](https://github.com/wesm) for the web UI restyle,
  optional browser assets for embedded services, standalone hub copies,
  terminal UI layout fixes, project relay documentation, and release
  documentation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for Go
  client improvements, embedding and search updates, fairer SQLite write
  queuing, and safer `kata import --target`.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for shell installer
  progress and retries, reliable hook file replacement on Windows, and test
  reliability fixes.
- Thanks to [Steve Francia](https://github.com/spf13) for Windows directory
  junction support.
- Thanks to [Eran Sandler](https://github.com/erans) for fixing a federation
  deadlock.
- Thanks to [Sloane Ortel](https://github.com/srvo) for federation writer-lock
  test coverage.

## 0.18.0
<small>2026-09-17</small>

Kata 0.18.0 helps you hand work to teammates, request their attention, and
limit a worker's access to one issue and its children. You can also find work
by status or age and receive inbox requests when planning dates arrive.

[Release downloads](https://github.com/kenn-io/kata/releases/tag/v0.18.0)
· [Changes since 0.17.2](https://github.com/kenn-io/kata/compare/v0.17.2...v0.18.0)

**Before upgrading**

- Upgrade every participating daemon before relying on federation to preserve
  teammate attribution. See [teammate workflows](workflows/agents.md#teammate-heads-up).
- Upgrade remote daemons alongside the CLI and MCP server. Status-filtered
  search requires daemon API `0.20.0`; oldest-first lists require `0.21.0`.
  Kata 0.18.0 includes API `0.21.0`. Release and API versions are separate;
  see the [HTTP API version history](reference/http-api.md#version-history).
- Issue-scoped credentials require
  [token identity mode](operations/remote-daemon.md#identity-tokens) and must
  be created on the authoritative daemon, not a spoke replica.
- When updating from before 0.18.0, run `kata daemon restart` with the
  original startup options after installing the new binary. The older updater
  does not restart the daemon automatically. Reopen `kata ui` if its port
  changed.

**New features**

- Request attention with `kata notify <ref> --to <recipient> --message <reason>`
  and read requests with `kata inbox --for <recipient>`. Clear a request after
  handling it. Closing an issue hides its requests; reopening restores any
  that were not cleared. See [Teammate requests](reference/cli.md#teammate-requests).
- Attribute new issues, comments, and attention requests to a teammate: a
  temporary participant working under an existing actor's identity. Set
  `KATA_TEAMMATE` or pass `--teammate`, and address a request to
  `actor/teammate`. The accountable actor and issue owner stay separate from
  teammate attribution. See [Agent workflows](workflows/agents.md#teammate-heads-up).
- Delegate one issue and its current descendants in the same project with an
  expiring credential through the [CLI](reference/cli.md#remote-and-identity-tokens) or
  [MCP](reference/mcp.md#events-tokens-and-federation). Workers can read and
  complete that work and create children under an accessible parent. They
  cannot access unrelated issues or create more credentials.
- Inspect credential scope, expiry, revocation, and last observed use in the
  TUI and the web app's [Access section](guide/web-ui.md#manage-access).
  Recorded use is best-effort, not a complete access log.
- Find open teammate work grouped by author and teammate in the web app's
  [Delegated view](guide/web-ui.md#navigate-projects-and-collections).
- Receive an inbox request when a schedule or deadline is reached. Kata
  addresses the owner, or the author if the issue has no owner. Existing
  requests remain in place until cleared, and acknowledged notices do not
  repeat for the same date and recipient. See
  [Planning dates](reference/metadata.md#reserved-keys-vs-opaque-pass-through).
- Search only open or closed issues with `kata search --status open` or
  `--status closed`. HTTP and MCP searches accept the same filter. Omitting
  it searches both statuses. See [Search](guide/semantic-search.md).
- List the oldest matching issues first with `kata list --sort oldest`,
  including across projects with `--all`. Sorting happens before `--limit`;
  human output uses a flat list to preserve that order. See the
  [CLI reference](reference/cli.md#issue-lifecycle).
- Connect federated projects using an operator-supplied credential helper
  instead of copying tokens manually. Choose read-only replication,
  collaboration, or explicit migration. Status shows approval and any supplied
  expiry. See [External credential providers](operations/federation.md#external-credential-providers).
- Discover running HTTP MCP listeners with `kata mcp status --json`, including
  ports, backend targets, and token-file paths. Use `kata mcp serve --runtime-dir`
  to select an already running local daemon. See
  [MCP listener discovery](reference/mcp.md#discover-running-http-listeners).

**Improvements**

- Open issues using browser links in show, list, ready, and search results.
  CLI JSON exposes `web_url`, and MCP issue summaries include links. Daemons
  without a browser UI omit them. See [Web UI](guide/web-ui.md#open-the-application).
- Find the existing issue when creation is refused because of a conflict.
  CLI JSON includes the error details, and agent output includes matching
  issue references.
- Quit the TUI without confirmation by setting `confirm_quit = false` under
  `[tui]`. Confirmation remains enabled by default. See
  [TUI preferences](reference/configuration.md#tui-preferences).

**Bug fixes**

- Keep the local daemon and web UI current after `kata update`. After replacing
  the binary, the updater asks a running daemon to restart with its existing
  settings. A stopped daemon stays stopped. Older daemons require a manual
  `kata daemon restart`; see [upgrade instructions](get-started/install.md#updating-kata).
- Use Kata's MCP tools with the Anthropic Messages API without tool-schema
  rejection. Tool inputs no longer use unsupported top-level `oneOf` or
  `allOf` combinations.
- Read issue titles while editing in a narrow web pane. Below 640 pixels,
  the editor places the title above its actions.
- Follow destructive-command confirmation help without a rejected value.
  The help now shows the required project-qualified issue ID.
- Avoid connector readiness failures caused by temporary Windows file-sharing
  violations. Kata retries those reads.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for teammate
  attribution and inbox requests, issue-scoped credentials, the Delegated
  view, planning-date notifications, search status filters, and documentation.
- Thanks to [Rod Boev](https://github.com/rodboev) for oldest-first lists, the
  TUI quit setting and layout work, the Delegated view JSON fix, and Windows
  and test reliability improvements.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for browser
  links, MCP listener discovery, clearer create-conflict errors, and API
  client improvements.
- Thanks to [Ruaridh Williamson](https://github.com/ruaridhw) for readable
  issue titles in narrow panes and corrected destructive-command help.
- Thanks to [Henry Burden](https://github.com/hsb3) for MCP tool schemas that
  work with the Anthropic Messages API.
- Thanks to [Wes McKinney](https://github.com/wesm) for federation credential
  helpers, daemon restart after updates, and release documentation.

## 0.17.2
<small>2026-09-08</small>

**Bug fixes**

- Commands such as `kata tui` no longer fail during daemon upgrades or later
  startup when the operating system reuses an old daemon's process ID for
  another process.

## 0.17.1
<small>2026-09-08</small>

**Bug fixes**

- Restore the complete release downloads, including Homebrew archives, Debian
  and RPM packages, and a source archive with the dependencies and web assets
  needed to build Kata offline.

This release contains the same application code as 0.17.0. It repairs release
packaging and includes the finalized 0.17.0 documentation.

## 0.17.0
<small>2026-09-08</small>

Kata 0.17.0 helps agents claim work and retry a close when they did not receive
its response. CLI commands start faster, simple remote writes need fewer
requests, and applications that embed Kata can serve its browser UI below a
URL path.

**Before upgrading**

- Upgrade remote daemons alongside the CLI. The faster remote writes send
  project names in the write request; older daemons reject that form.
- Update custom API clients for empty collections (`[]` and `{}`),
  case-sensitive request field names, and rejection of `null` arrays. See the
  [HTTP API contract](reference/http-api.md#version-history).
- The SQLite history fix prevents loss during future upgrades. It does not
  restore history lost during an earlier upgrade. Keep a
  [backup](operations/backup-restore.md) before upgrading.

**New features**

- Check issue ownership with [`kata status <ref>`](reference/cli.md#issue-lifecycle).
  It reports the issue's status and revision, your effective identity, the
  owner, and whether a federation write lease is active, expired, or pending.
  A lease reserves an issue for a holder while it is live.
- Extend a timed federation lease without releasing it first with
  [`kata federation lease renew <issue-ref> --ttl <duration>`](operations/federation.md#leases-and-write-gates).
  Renewal accepts durations from 60 seconds to 24 hours.
- Claim an issue only if nobody owns it with `kata claim --if-unowned`. Use
  `kata unassign --expect-owner <owner>` to remove an assignment only if the
  owner still matches. See [Claim work](workflows/agents.md#claim-work).
- Retry an issue close after a lost response with `kata close --idempotency-key`.
  The key identifies a request so Kata can recognize a retry. Reusing it for
  the same request returns the original result and avoids
  duplicate follow-up comments. Add `--if-match` to reject the close if the
  issue has changed. See [Close only when verified](workflows/agents.md#close-only-when-verified).
- Mount the browser application below a URL path when
  [embedding Kata](development/embedding.md#mount-below-a-url-path).
  Navigation, API requests, sessions, live updates, and assets stay under the
  selected path.
- Grant database-backed identity tokens permission to administer connectors
  and links to external issues with `allow_identity_connector_administration = true`
  alongside `require_token_identity = true`. This setting defaults to off and
  grants every active identity token that permission across the daemon. See
  [Token identity mode](reference/configuration.md#token-identity-mode).

**Improvements**

- Start CLI commands with less delay. In a 200-run cold-start comparison,
  median time for a validation command fell from 19.8 ms to 8.9 ms.
- Send simple remote `create`, `edit`, `comment`, and `label add` commands with
  one HTTP request instead of three. Commands involving relationships still
  require a separate project lookup. See [Remote daemon](operations/remote-daemon.md).
- Read more context in `kata search --agent` results, including owner,
  priority, revision, and a body excerpt. Agent output for `list` and `show`
  also includes the revision needed for `--if-match` writes. See
  [Agent output](reference/agent-output.md#reads).
- Receive empty JSON arrays and objects instead of `null` collections in API
  responses. Requests now require case-sensitive field names and reject
  `null` for arrays.
- Follow the new step-by-step [guide](https://katatracker.com/guide/) or browse
  [reference documentation](https://katatracker.com/docs/). Existing
  documentation URLs redirect to their new locations.

**Bug fixes**

- Keep audit history from before an issue move during SQLite upgrades and
  project-filtered legacy exports. Unexplained missing events stop the upgrade
  and leave the original database unchanged.
- Preserve original issue, comment, and relationship authors when adding an
  existing project to federation across multiple batches, including resumed
  transfers.
- Preserve relationship creation dates in new federation snapshots and
  subsequent rebuilds on SQLite and PostgreSQL. Older snapshots without dates
  retain their existing behavior.
- Avoid delaying unrelated PostgreSQL writes by skipping unchanged comments
  during federation rebuilds.
- Report `create_outcome_unknown` when a timeout, cancellation, dropped
  connection, or incomplete response leaves issue creation uncertain.
  Check whether the issue exists before retrying, and use `--force-new` only
  after confirming that no issue was created.
- Limit similar-issue checks to the first 500 Unicode code points of the title
  and body, avoiding oversized queries for long issues.
- Keep comment retries working after an issue moves between projects. Comment
  idempotency keys now belong to individual issues.

## 0.16.0
<small>2026-08-27</small>

Kata 0.16.0 connects issues to work in external systems. You can also record
completion evidence for work done outside a repository, import one project
without replacing the database, and let auto-started daemons stop when idle.

**New features**

- Link a Kata issue to a top-level item in an external system through an
  [external root bridge](reference/cli.md#external-root-bridges). Configure a
  connector with `[[connector]]` in `<KATA_HOME>/config.toml`, then use
  `kata connector`, `kata bridge`, or the MCP `kata.load_external_roots` tools
  to find items, map fields, and bind, pause, resume, reconcile, or unbind them.
  The external item controls the linked title and body. Incoming comments and
  lifecycle changes sync by default; sending comments back requires opt-in
  for each binding.
- Build connectors with the versioned `kata.connector.v1` protocol, public Go
  SDK, and conformance checks usable from any language. Each connector keeps
  the external service's credentials and API calls inside its own process.
- Record `external:<account>` evidence when closing `done` work completed by
  email, phone, or another channel with no repository artifact. The audit
  keeps this weaker form of evidence visible. If an evidence type is supplied
  but disallowed, Kata reports that reason instead of saying evidence is missing.
- Import one project's JSONL snapshot into an existing SQLite or PostgreSQL
  database with `kata import --merge`. Other projects stay unchanged. The
  import preserves project and issue UIDs, refuses UID collisions, skips
  cross-project links, and leaves imported federation authority disabled.
- Let a local daemon that Kata started automatically stop when idle. This is
  opt-in. The daemon waits for active requests and finite background work;
  running stdio and HTTP MCP servers keep it alive automatically. Kata logs
  the idle exit. An explicit `kata daemon start` replaces an auto-started
  daemon eligible for idle shutdown with one that stays running.

**Improvements**

- Limit the total tokens sent to an embedding provider with the optional
  `model_context_tokens` and `max_batch_tokens` settings. Without them, Kata
  continues to batch by item count alone.
- Reject untrusted plaintext daemon targets before sending a request. An HTTP
  target outside loopback requires private-network trust or an
  `allow_insecure` opt-in.
- Keep `kata wait` error output in the selected CLI format. Kata resolves the
  target and output mode once per command.
- Simplify how API schemas and deprecated federation `claim` fields are
  produced. JSON types define their own OpenAPI shapes, and `claim` values
  come from the corresponding `lease` fields. Published schemas and generated
  clients are unchanged.
- Read disabled web controls more easily in dark mode. The remaining actions
  use shared Kit buttons and theme settings.
- Finish accepted hook jobs during daemon shutdown instead of dropping them.
  Kata cancels running hooks in time to meet the 25-second shutdown limit.
  `kata daemon restart` waits up to 30 seconds for the old process to exit.

**Bug fixes**

- Open local `kata ui` tabs without a token login when the daemon has a static
  API token. Direct loopback sessions use the existing local browser authority.
- Load the initial web snapshot in Firefox. The browser's daemon gateway no
  longer adds a body to GET and HEAD requests.
- Keep the task list usable in narrow windows. Below 700 pixels, the sidebar
  moves into a drawer, and filters wrap to fit the list pane.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  external root bridges and connector protocol, external close evidence,
  per-project merge import, and the daemon credential and web action
  improvements.
- Thanks to [codyw912](https://github.com/codyw912) for idle shutdown of
  auto-started daemons.
- Thanks to [Wes McKinney](https://github.com/wesm) for the Firefox web UI
  startup coverage.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
  local web UI access fix and narrow layouts, embedding token budgets, and the
  Go 1.27 upgrade.

## 0.15.1
<small>2026-08-20</small>

Kata 0.15.1 lets MCP clients connect over HTTP, reports which daemon a client
will use, and gives clearer errors when a local daemon cannot start. Remote
TUI users must supply the same close evidence as other remote clients.

**New features**

- Connect MCP clients over Streamable HTTP, the MCP protocol's HTTP transport.
  The listener requires a bearer token read from an environment variable.
  Existing project scope, actor attribution, daemon authorization, and tool
  rules still apply.

**Improvements**

- Discover the selected daemon with `kata daemon locate`. It reports whether
  the daemon is local or remote, its transport, URL scheme, and request base
  URL without exposing credentials.
- Explain permission failures in the daemon's runtime directory before trying
  to start it, including when a restricted environment may be the reason.

**Bug fixes**

- Apply normal close-message and evidence requirements to remote TUI clients.
  The TUI exception applies only to the owner's local Unix socket and direct
  loopback connections without forwarding.
- Check daemon runtime-directory permissions consistently through Kit's shared
  validation, including symlink, ownership, and private-directory failures.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  Streamable HTTP MCP transport, support-aware daemon discovery, and remote
  TUI close safeguard.
- Thanks to [codyw912](https://github.com/codyw912) for clear daemon autostart
  errors in restricted environments.
- Thanks to [Wes McKinney](https://github.com/wesm) for the shared
  runtime-store writability check and the release documentation.

## 0.15.0
<small>2026-08-16</small>

Kata 0.15.0 lets agents manage more of their work through Model Context
Protocol (MCP) tools. It adds scheduling, deadlines, and agent guidance that
refreshes during a session, plus clearer errors for local daemon connections.

**New features**

- Manage issues, projects, activity, recurrences, federation, synchronization,
  imports, tokens, and storage through MCP. Thirteen section loaders make up
  to 55 typed tools available as needed, so an agent does not have to load the
  entire catalog at startup. Tools remain limited to the server's project scope.
- Set planning dates with `kata schedule` and `kata deadline`, or the
  `kata.set_schedule` and `kata.set_deadline` MCP tools. A future schedule
  keeps an issue out of ready work until that date; a deadline does not.
- Read the agent briefing with `kata quickstart --format contract`. It prints
  the same instructions as `kata init --with-agents`, without file markers
  or file changes. `kata init --with-codex-hooks` supplies those instructions
  on session startup, resume, clear, and compaction.
- Check the version with `kata --version`. It supports the same human, JSON,
  and agent output as `kata version`.

**Improvements**

- Allow an embedded local browser to create a direct-loopback web session
  when `Origin` is missing or empty. This exception applies only to session
  creation. Exact Host, loopback, forwarding-header, and cross-site Fetch
  Metadata checks still apply.
- Move older federation bindings to their validated HTTPS endpoint when their
  `allow_insecure` opt-in was saved only with the same-endpoint credential.
  These bindings predate storing that setting on the binding itself.
- Speed up tests by skipping durability flushes in both SQLite stores when
  the test-only `KATA_TEST_FAST_SQLITE` mode is enabled. Production durability
  is unchanged.

**Bug fixes**

- Report the recorded process ID, endpoint, and connection error when a
  running local daemon cannot be reached. Kata no longer treats it as stopped
  and tries to start another daemon.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  expanded MCP server, planning-date workflows, agent contract output, and
  conventional version flag.
- Thanks to [Wes McKinney](https://github.com/wesm) for originless embedded
  local sessions, legacy federation rebinding, and the release documentation.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for removing durability
  flushes from SQLite fast mode.
- Thanks to [codyw912](https://github.com/codyw912) for clear unreachable
  local-daemon errors.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the Go
  1.26.6 toolchain security update included in this release.

## 0.14.3
<small>2026-08-10</small>

**New features**

- Let Forge reuse Kata's issue details, including properties, checklists,
  links, and comments, through a network-free shared presentation package and
  bounded daemon reads.

**Improvements**

- Ensured release artifacts use the requested release tag throughout the
  automatic and manual publishing paths.

**Bug fixes**

- Restored login discovery for Web UI tabs opened directly, preserving the
  server-advertised authentication handoff.

## 0.14.2
<small>2026-08-10</small>

**New features**

- Added the official `kenn-io/tap/kata` Homebrew installation path for macOS
  and Linux.
- Added import support for SQLite-era Beads databases through the existing
  `kata import --source-format beads` workflow.
- Added a build-time distribution marker so Homebrew, `.deb`, `.rpm`, and
  third-party packages retain ownership of their installed binary while
  `kata update --check` remains available.
- Added a checksummed release source archive with production browser assets and
  vendored Go dependencies for reproducible, network-free Homebrew Core builds.

**Improvements**

- Upgraded `go.kenn.io/kit` from v0.14.0 to v0.19.1.
- Added prerelease-safe publishing so release candidates do not replace the
  latest stable GitHub release or update the stable Homebrew tap formula.
- Kept stable release notes based on the previous stable tag after publishing
  a release candidate from the same commit.

**Bug fixes**

- Protected edited TUI new-issue and new-child-issue drafts with discard
  confirmation when Esc is pressed, without prompting for untouched forms.
- Corrected `scheduled_on` timezone handling and civil-time semantics across
  readiness queries and browser snapshots.

## 0.14.1
<small>2026-08-08</small>

kata 0.14.1 adds a first-class browser workspace and native MCP integration,
expands cross-project and label-filtered discovery, and makes release,
federation, and daemon operations safer and more observable.

**New features**

- Added a daemon-served Web UI for managing projects, issue collections,
  fields, comments, checklists, relationships, recurrences, and multiple
  configured daemons.
- Added a native, project-bound stdio MCP server with 13 structured issue
  tools, protocol negotiation, fixed actor attribution, and bounded results.
- Added `kata list --all`, with status, priority, owner, label, exclusion, and
  metadata filters that compose across all non-archived projects.
- Added repeatable `--label` and `--no-label` filters to project-scoped
  `kata search`, applied before lexical limits and during vector-result
  hydration.
- Allowed `kata tui <issue-ref>` to resolve and open an issue's detail view
  directly.
- Exposed the standard Go profiling handlers under `/debug/pprof/` on the
  daemon's existing authenticated listener.

**Improvements**

- Centralized Claude Code and Codex hook configuration on kit's shared
  agent-hook manager while preserving the existing init flags, lifecycle
  matchers, attention behavior, unrelated configuration, and workspace
  symlink boundary.
- Added field-scoped Markdown rendering to `kata show --render` for issue
  descriptions and comments while preserving literal record structure and
  machine-readable output.
- Made `ready --all` and `next --all` compose with owner and label filters.
- Excluded issues parked with `someday=true` or a future `scheduled_on` date
  from scoped, global, and browser ready queues.
- Limited workspace binding discovery to the current Git root, preventing an
  ancestor repository's `.kata.toml` from capturing a nested repository.
- Avoided federation-wide link reconciliation for batches that cannot affect
  links and gave synchronization requests their own bounded timeout.
- Kept the release installers compatible with releases that predate embedded
  Web UI validation while requiring current releases to validate their assets.
- Added daemon API-version preflights before filtered global list/ready and
  filtered search operations, so older daemons fail with an upgrade message
  instead of silently ignoring filters.

**Bug fixes**

- Kept GoReleaser validation from dirtying the release checkout before archive
  publication, allowing the release workflow to validate and publish the
  embedded Web UI artifacts successfully.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  native MCP server, cross-project list filters and version checks, scoped
  search label filters, parked-ready semantics, and direct TUI issue opening.
- Thanks to [Wes McKinney](https://github.com/wesm) for the Web UI, bounded
  federation work, Git-root workspace discovery, legacy installer support,
  and clean GoReleaser validation.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for Markdown rendering
  in `kata show`.
- Thanks to [Joi Ito](https://github.com/Joi) for composing `ready --all` and
  `next --all` with scoped filters.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
  standard daemon profiling endpoints.

## 0.13.0
<small>2026-07-31</small>

kata 0.13.0 makes federation endpoint changes safer, automates enrollment,
and improves agent and embedded-service integrations.

**New features**

- Added explicit, retry-safe `kata federation rebind` endpoint migration for
  moving one spoke or every local spoke to a named HTTPS hub catalog entry.
  The daemon validates the unchanged hub project identity with the existing
  enrollment and drains old-endpoint sync work before preserving tokens,
  capabilities, actors, and sync cursors across the URL/security-only update.
- Added startup-configured spoke-to-hub project mappings that create or adopt
  local projects, enroll them idempotently, retry hub failures without
  affecting daemon readiness, and expose sanitized aggregate progress in
  `/health`. Federation teardown remains an explicit `kata federation leave`.
- Added project-scoped federation enrollment creation, history, and revocation
  methods to the mountable Go service for hosts that use the restricted
  embedding profile.
- Added `kata init --with-codex-hooks` to install the `work.attention` harness
  into a Codex CLI workspace's `.codex/hooks.json`. Only the `SessionStart`
  half is wired, since Codex has no stable session-end hook event yet; cover
  the end half with a launcher wrapper until upstream ships one.

**Improvements**

- Kept remote TUI project resolution path-free by using only portable project
  names and Git identities for configured remote daemons.
- Authenticated federation ingest before body decoding and added bounded host
  admission for large uploads, returning a retryable `429` response when an
  embedding host is saturated.
- Added federation credential host validation and optional host-side access
  revalidation so credentials remain bound to their configured origin and
  embedded hosts can deny revoked outside authority without replacing Kata
  authentication.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for federation endpoint
  rebinding, configuration-driven enrollment, embedded federation lifecycle
  controls, path-free remote TUI resolution, safer federation ingest, and
  credential host validation.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the Codex CLI
  attention hooks.

## 0.12.1
<small>2026-07-21</small>

kata 0.12.1 hardens daemon credential routing, embedded-service boundaries, and
repeatable query filters.

**Improvements**

- Added restricted embedding policies and transaction fences so host-owned
  authorization is enforced at the same boundary as Kata writes and worker
  operations.
- Preserved repeated values in query filters, including label, exclusion,
  metadata, actor, and digest filters.

**Bug fixes**

- Refused Git-tracked `.kata.local.toml` files so a committed daemon redirect
  cannot route a global bearer token to an untrusted origin.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the tracked-local
  configuration guard that prevents daemon credential misrouting.
- Thanks to [Wes McKinney](https://github.com/wesm) for restricted embedding
  policies, transaction fences, and repeated query-filter handling.

## 0.12.0
<small>2026-07-20</small>

kata 0.12.0 gives embedded integrations host-controlled access policies and
project lifecycle APIs, and makes TUI input safer and easier to navigate.

**New features**

- Added host-controlled authentication and per-operation authorization for
  mounted Go services through `Config.Access`. Embedding hosts supply the
  authenticated principal; kata exposes the matched operation and project
  scope to their controller, records the host-supplied actor, hides denied
  resources, and revalidates access during long-lived event streams.
- Added retry-safe `Service.EnsureProject` and `Service.ArchiveProject` methods
  so embedding hosts can provision exact project UID/name bindings and archive
  projects without deleting their stable identity, task history, or events.

**Improvements**

- Made Ctrl-O the canonical TUI save/apply chord while retaining Ctrl-S as a
  compatibility alias for existing users.
- Allowed Up and Down to navigate live search results before committing the
  filter, with reversible query/results focus and an explicit keep-filter exit.
- Protected non-empty TUI comment drafts with discard confirmation when Esc is
  pressed; canceling preserves the full in-memory form state, and the modal
  footer advertises the active discard and keep-editing actions.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for host-controlled
  embedded access, project lifecycle APIs, and safer TUI input and navigation.

## 0.11.1
<small>2026-07-19</small>

kata 0.11.1 makes pgvector optional for PostgreSQL deployments that do not use
semantic search.

**Improvements**

- Allowed core PostgreSQL task, federation, and lexical-search storage to start
  without pgvector. Kata creates vector tables only when pgvector 0.7 or later
  is already installed in `public`; configuring semantic search without it
  reports the feature as unavailable without affecting core storage.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for optional pgvector
  support in PostgreSQL deployments.

## 0.11.0
<small>2026-07-18</small>

kata 0.11.0 completes PostgreSQL support across kata's storage and sharing
workflows and exposes the application as a listener-free Go service. It also
strengthens machine-readable identity and semantic-search input validation.

**New features**

- Added complete PostgreSQL support for the storage contract, daemon operation,
  federation, claims, external and JSONL import, export and atomic snapshot
  restore, lexical search, and pgvector-backed semantic search. Configure it
  with `KATA_DSN`, `[storage].dsn`, or a `postgres://` / `postgresql://` URL.
- Added `kata storage postgres migrate` and `status`, validation-only runtime
  configuration, server-identity-verified TLS requirements, and separate
  schema-owner and serving roles for production PostgreSQL deployments.
- Exposed the module root at `go.kenn.io/kata` as a mountable Go service.
  Applications construct a service with `kata.New`, mount its HTTP `Handler`,
  run federation, GitHub sync, and timed-claim workers with `Run`, and release
  owned storage and workers with `Close`; kata does not take over the listener,
  signals, or host process lifecycle.

**Improvements**

- Added the stable canonical identity `"name": "kata"` to `kata version
  --json`, alongside the existing version and build fields, so automation can
  identify the binary without parsing human-readable output or contacting a
  daemon.
- Rejected embedding responses with null components or zero-norm vectors before
  they can be persisted or used for a query. Background fills remain pending
  and retry after an invalid provider response instead of marking unusable
  vectors complete.

**Bug fixes**

- Honored `KATA_HTTP_TIMEOUT` for probes of explicitly configured remote
  servers, while keeping the separate one-second local runtime-discovery probe.
  Slow healthy WAN and reverse-proxied daemons now get the same request budget
  as the command that follows the probe.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for complete PostgreSQL
  support, the mountable Go service, and configured-remote timeout handling.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for stable
  JSON version identity and invalid embedding-vector rejection.

## 0.10.0
<small>2026-07-11</small>

kata 0.10.0 makes ready-work selection priority-aware, carries cross-project
relationships through federation, and improves daemon and agent-workflow
operations.

**New features**

- Added `kata next`, which deterministically selects one ready issue. Explicit
  priorities beat unprioritized work, lower numeric priorities win, and ties
  retain the ready API's order. It supports the scoped `ready` filters,
  cross-project `--all` selection, compact human/agent/JSON output, and
  `--full` issue detail.
- Rendered parent/child trees in human `kata list` output with box-drawing
  connectors while preserving server order in JSON and agent output. Children
  whose parent is outside the fetched result remain visible at the top level.
- Added `kata daemon restart`. It validates replacement settings before
  stopping the current local daemon, waits for graceful shutdown, and starts a
  replacement with configured or explicitly repeated listener settings.
- Synchronized cross-project links across federated projects. Link events are
  retained when a peer has not arrived yet, then materialize after both
  endpoint projects join the same hub federation group regardless of project
  enrollment or synchronization order.
- Added `kata federation quarantine list` and `show` so operators can inspect
  project ownership, event ranges and UIDs, timestamps, and retained errors
  before retrying or skipping. Federation project detail in the TUI now shows
  the same retained quarantine errors.

**Improvements**

- Reported live semantic-search backfill progress through the `/health`
  `embeddings` object, including start and last-progress timestamps plus a
  smoothed processing rate and ETA once enough progress samples exist.
- Improved human `kata daemon status` output with the daemon address, PID,
  binary version, and uptime. JSON status includes the database path and start
  time for programmatic diagnostics.
- Added `kata init --with-hooks` for Claude Code workspaces and moved the
  attention lifecycle logic into the installed `kata` binary. The generated
  exec-form hooks no longer depend on a repository script whose contents could
  change behind an already approved command.
- Extended the managed block written by `kata init --with-agents` with the
  `work.branch`, `work.attention`, and `work.attention_msg` conventions.
  Re-running the command refreshes an older managed block in place.
- Improved `kata wait --timeout` and `--poll-interval` validation: a bare
  number remains rejected as ambiguous, but the error now suggests the
  seconds-qualified spelling and lists supported duration units.

**Bug fixes**

- Fixed a federation deadlock where two projects whose first pending batches
  referenced each other's new issues could both become permanently
  quarantined. Compatible spokes also resend older push quarantines created by
  the former missing-peer validator without advancing the cursor; unrelated
  validation failures remain quarantined.
- Preserved labels in project-scoped and cross-project `kata ready` results by
  returning the same hydrated issue projection used elsewhere in the API.
- Fixed GitHub issue and comment pagination when a `Link` header uses GitHub's
  numeric `/repositories/{id}/...` URL form. kata rewrites that form to the
  bound owner/repository path before applying its credential egress guard.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for parent/child list
  rendering, ready-result labels, duration guidance, `work.*` managed guidance,
  and the binary-backed attention hooks.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  federated cross-project link convergence, quarantine recovery and discovery,
  and live embedding progress reporting.
- Thanks to [Wes McKinney](https://github.com/wesm) for priority-aware
  `kata next`, daemon restart, and daemon status improvements.
- Thanks to [Barret Schloerke](https://github.com/schloerke) for numeric GitHub
  pagination URL support.

## 0.9.0
<small>2026-07-09</small>

kata 0.9.0 adds coordination primitives for agent launchers and dashboards,
improves scriptable metadata handling, and refreshes semantic search storage and
terminal rendering.

**New features**

- Added `kata wait`, a read-only fan-out/join command for scripts that need to
  block until one or more issues close or report attention through
  `work.attention`. It supports `--until closed|attention|needs-human|stuck`,
  `--any`/`--all`, polling control, timeouts with a dedicated exit code, and
  JSON output for wrappers.
- Added first-class issue metadata commands and API support. `kata meta set`,
  `kata meta unset`, and `kata meta get` read and patch issue metadata, support
  raw JSON values where needed, and expose optimistic concurrency through
  `--if-match` / `If-Match` revisions.
- Added documented `work.*` metadata conventions for branch orchestration
  workflows, including `work.branch`, `work.attention`, and
  `work.attention_msg`, plus an agent-orchestration runbook for launchers,
  working agents, coordinators, and merge automation.

**Improvements**

- Polished human-readable `kata list` and `kata ready` output with clearer
  status glyphs, priority chips, label chips, owner display, and summary
  footers while preserving machine-readable `--json` and `--agent` output.
- Improved daemon HTTP API performance by gzip-compressing eligible JSON
  responses when clients send `Accept-Encoding: gzip`; server-sent event
  streams stay uncompressed so they keep streaming normally.
- Moved semantic search storage from a single embeddings table in `kata.db`
  to a sidecar vector index built on the shared `kit` vector layer, named
  after the database file (`kata.vectors.db` for the default `kata.db`),
  with chunked embeddings instead of a fixed truncation cap and
  generation-based model swaps: changing `model`, `dims`, or
  `fingerprint_salt` fills a new generation in the background and cuts over
  automatically. During that backfill the vector leg is unavailable — `auto`
  searches degrade to labeled lexical results and explicit
  `semantic`/`hybrid` requests return 503 until the cutover — instead of
  losing the vector index outright; lexical search is unaffected. The
  sidecar is disposable derived state — safe to delete, excluded from
  backups, rebuilt by re-embedding.
- The first daemon start after upgrading re-embeds every issue; the rebuilt
  index activates immediately and serves partial semantic results while the
  backfill drains (the `embeddings` backlog in `/health` reports progress).
  JSONL export no longer carries `issue_embedding` records; import of older
  archives that still contain them skips those records instead of failing.
- Soft-deleting an issue now removes its vectors at the next reconcile, so
  deleted content is never re-sent to the embedding endpoint by later index
  rebuilds. Searches with `include_deleted` rank soft-deleted issues
  lexically only; restoring an issue re-embeds it and semantic recall
  resumes.
- Updated the TUI stack to Charm's v2 Bubble Tea, Bubbles, Lip Gloss, and
  Glamour packages for improved terminal rendering and input behavior.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `kata wait`, issue
  metadata commands, `work.*` orchestration conventions, and human-readable
  `list` / `ready` polish.
- Thanks to [Wes McKinney](https://github.com/wesm) for gzip API compression,
  semantic search vector storage, and the TUI stack update.

## 0.8.0
<small>2026-07-04</small>

kata 0.8.0 adds a graph-shaped issue API for clients that need to visualize or
analyze connected work, makes daemon projects easier to create without a local
workspace, and records testing guidance for behavior-based validation.

**New features**

- Added `GET /api/v1/projects/{project_id}/issues/{ref}/graph` for reachable
  issue graphs. The endpoint walks parent, `blocks`, and related relationships
  from a source issue, supports `depth=full` or a bounded hop count, can hide
  closed non-source issues with `hide_done=true`, includes cross-project
  `qualified_id` values, and reports unresolved link endpoints without dropping
  the rest of the graph.
- Added `kata projects create <name>` for creating or returning an active
  daemon project by name without writing `.kata.toml`, `.gitignore`, or agent
  guidance files and without attaching a workspace alias.
- Added testing guidance that discourages tautological content assertions,
  especially shell tests that grep scripts or config for implementation text,
  and favors assertions against observable behavior, persisted state, command
  output, API responses, events, or rendered UI.

**Improvements**

- Documented the name-only project creation workflow in quickstart and CLI
  reference docs so projects that are not tied one-to-one to a repository can
  be created before any workspace is initialized.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
  reachable issue graph API and testing-without-tautologies guidance.
- Thanks to [Wes McKinney](https://github.com/wesm) for name-only project
  creation.

## 0.7.0
<small>2026-06-29</small>

kata 0.7.0 improves discovery, sharing, and release operations. Search can now
use opt-in embeddings for semantic recall while preserving lexical behavior by
default, GitHub sync gains safer daemon-side credentials and parent-link
reconciliation, and federation handles larger adoption and push workloads more
reliably.

**New features**

- Added opt-in semantic search for SQLite-backed projects. Configure an
  OpenAI-compatible `/embeddings` endpoint under `[search.embeddings]` to make
  default `kata search` run hybrid lexical/vector search; use `--lexical`,
  `--hybrid`, or `--semantic` to force a mode. Search remains lexical with no
  embedding config, and automatic fallback reports degraded mode instead of
  silently hiding vector failures.
- Added daemon-scoped GitHub sync credentials. Shared daemons can use
  `[[github_sync.app]]` GitHub App credentials matched by `(host, owner)`,
  env-token fallback is host-scoped with `[github_sync].token_host`, and GitHub
  Enterprise hosts must be explicitly allow-listed.
- Added GitHub sub-issue parent-link synchronization. GitHub-sourced parent
  links are imported and reconciled as source-managed kata parent links, while
  unsupported Enterprise schemas preserve existing source-managed parent links
  instead of deleting them.
- Added `kata projects rewrite-author` and the matching HTTP action for
  project-scoped current-state identity hygiene. It rewrites exact matches in
  issue authors, issue owners, comment authors, and link authors before export,
  sharing, or federation enrollment.
- Added `kata comment edit` and the matching HTTP route. Comment edits preserve
  the comment UID, author, creation time, and thread position, which makes them
  useful for pre-federation content redaction.
- Added `kata projects purge` for permanently deleting archived projects and
  freeing their names, with force/confirmation guards, audit tombstones, JSON
  output, and federation-binding refusal.

**Improvements**

- Improved federation adoption by chunking baseline snapshot pushes so large
  existing projects can be adopted without sending one oversized push request.
- Improved federation push reliability by splitting oversized outbound batches
  and retrying them as smaller batches instead of quarantining only because a
  request was too large.
- Improved `kata update` behavior for development builds. Update checks fetch
  fresh release data, show the latest official release and artifact metadata,
  and require `--force` before replacing a dev build.
- Published release artifacts automatically from tag pushes through the
  release workflow.
- Served nav-listed Markdown documentation sources from docs builds, so public
  `.md` URLs come from the same deployment as the rendered pages.
- Refreshed release documentation and docs navigation for semantic search,
  GitHub sync credentials, project purge, author rewrite, and comment redaction.

**Acknowledgements**

- Thanks to [andy-vdg](https://github.com/andy-vdg) for the scoped GitHub sync
  service credential work and GitHub parent-link synchronization.

## 0.6.0
<small>2026-06-24</small>

kata 0.6.0 expands kata's release and sharing surface: GitHub Issues can now
feed a kata project, private-network daemon deployments have an explicit
tokenless write mode for trusted single-user networks, and Windows users have a
hosted release installer.

**New features**

- Added one-way GitHub issue sync with `kata sync github`, backed by
  daemon-owned bindings, cursors, import mappings, status, and a poller. The
  first provider imports GitHub issues and issue comments through daemon-side
  GitHub credentials, skips pull requests, prefixes imported titles by
  default, and keeps GitHub as the source of truth for synced fields.
- Added provider-neutral issue-sync API/storage foundations so GitHub sync
  state participates in backup, restore, JSONL cutover, and daemon status
  flows. Restored sync bindings come back disabled until explicitly re-enabled
  on the new host.
- Added support for running GitHub sync on federation hubs, so GitHub-origin
  kata events can replicate to spokes while direct GitHub sync on spokes stays
  rejected.
- Added explicitly enabled tokenless writes and event streams for daemons bound
  to literal private IP addresses. Operators can opt in with
  `[auth].allow_unauthenticated_private_network_writes = true` or
  `KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES=1`; token administration
  remains blocked without authentication.
- Added a hosted Windows PowerShell release installer at
  `https://katatracker.com/install.ps1`, including release-asset selection,
  checksum verification, user-local install, and user `Path` updates.

**Improvements**

- Improved local-first federation resilience by preserving relationship writes
  to newly created local issues while their create or snapshot events are still
  pending push to the hub. Once the hub has acknowledged the materializing
  event, later missing-issue responses remain visible errors.
- Tightened the pending-push federation exception to `issue_not_found` errors
  so broader hub route or project misconfiguration is not hidden.
- Changed explicit `kata daemon start` to start a background daemon by default
  and return after startup is confirmed; `kata daemon start --foreground`
  remains the service-manager and hosted-deployment mode.
- Sped up Windows development and release validation by moving broad CLI and
  daemon handler fixtures off slower git/init paths when tests only need a
  seeded project.
- Revamped the README and docs front page into a clearer landing page with
  direct install, quickstart, and feature-orientation paths.
- Expanded the 0.5.0 changelog into a fuller first-release history.

**Bug fixes**

- Restored TUI daemon selection recovery when switching from the daemon
  selector to a daemon with no registered projects. Escape now returns to the
  selector for that switch path while direct empty-daemon startup still shows
  the onboarding state.
- Preserved the federation trust boundary for delayed push scenarios without
  hiding real broken mappings or missing hub state after the pending local
  issue has materialized.

## 0.5.0
<small>2026-06-22</small>

kata 0.5.0 is the first versioned public preview release. It includes the core
local-first issue tracker, a full terminal UI, agent-oriented workflows,
hub-and-spoke federation, portable backup/import paths, and the first release
automation for binary distribution.

**New features**

- Local-first issue tracker backed by a daemon-owned SQLite database, workspace
  bindings, project discovery, project aliases, stable issue ULIDs, and short
  refs derived from those ULIDs.
- Issue lifecycle commands for creating, listing, showing, editing, commenting,
  closing, reopening, deleting, restoring, and purging issues.
- Labels, ownership, assignment, claim/unclaim workflows, parent/child
  hierarchy, blockers, related links, cross-project links, and cross-project
  ready views.
- BM25-ranked issue search, look-alike duplicate protection, create
  idempotency keys, and safe retry behavior for automation.
- Interactive `kata tui` with project switching, nested and flat issue lists,
  issue detail pages, filters, search, inline issue creation, editor-backed
  body/comment editing, mutations, help, split-pane layout, and realtime event
  refresh.
- Durable event polling and SSE streams, including `kata events --tail` for
  NDJSON consumers and reset handling after destructive history changes.
- Daemon hooks with TOML configuration, bounded queues, worker pools, timeouts,
  output capture, log rotation, pruning, and reload support.
- JSONL export/import for backup, migration, schema cutovers, and project
  restore workflows, plus importer support for Beads projects.
- Hub-and-spoke federation for shared kata projects, including enrollment,
  actor attribution, shared daemon catalogs, TUI daemon switching, and
  reversible spoke leave/rejoin.
- Remote-client mode with trusted private-network bearer auth, token-based
  identity, trusted-proxy actor headers, and explicit daemon selection.
- Hosted-mode daemon support for platforms that provide a `$PORT` contract,
  including Cloud Run, Render, Fly.io, Railway, App Engine, and similar hosts.
- Windows daemon support alongside Unix socket operation, with runtime addresses
  published as URLs for clients.
- OpenAPI support with `kata openapi`, a committed schema, generated client
  artifacts, and API schema version reporting in `/health`.
- Release tooling for annotated tags, tag verification, GitHub release
  artifacts, self-update discovery through `kata update --check`, and
  installable release packages.

**Improvements**

- CLI ergonomics now include `kata version`, `kata whoami`, `kata health`,
  project list/show/rename/merge/restore commands, daemon
  start/status/stop/log/reload commands, and `--comment` support on mutation
  commands.
- Agent-facing output gained a stable text format, better close-justification
  safeguards, claim-oriented ready filters, and `kata init --with-agents` for
  writing kata guidance into `AGENTS.md` or `CLAUDE.md`.
- TUI rendering gained hierarchy controls, labels in list/detail views,
  responsive narrow layouts, strict status filters, ANSI-safe text handling,
  no-color support, bracketed paste, opt-in mouse support, and cleaner
  reconnect behavior.
- Documentation now covers installation, quickstart workflows, agent usage,
  configuration, remote daemons, federation, hosted deployment, backup/restore,
  OpenAPI compatibility, SaaS issue tracker comparisons, design notes, and
  docs-site maintenance.
- Release builds now publish archives, checksums, Linux packages, Windows
  binaries, and metadata names that match the installer and updater discovery
  contract.

**Bug fixes**

- Fixed active daemon selection, stale daemon upgrades, remote-client
  resolution, named daemon auth isolation, and schema-skew quarantine recovery.
- Hardened credential routing so local daemon tokens, catalog daemon tokens,
  and explicit `--hub-token` paths do not cross unintended origins.
- Hardened JSONL import/export, destructive command confirmation, purge audit
  records, schema migration paths, and orphaned-state recovery.
- Improved SQLite contention handling with retries for transient write locks.
- Fixed percent-encoded git remote URL handling during init.
- Fixed optional OpenAPI client response modeling and generated-artifact drift
  checks.
- Relaxed close throttling so safeguards remain useful without blocking
  legitimate sibling issue closures.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for TUI
  navigation and presentation work, Beads import and priority/schema-cutover
  support, SQLite contention retries, generated OpenAPI client support, issue
  project moves, daemon lifecycle/git helper adoption, telemetry, and module
  path migration.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for agent guidance
  consolidation, hosted-mode `$PORT` binding and docs, trusted-proxy actor
  headers, active-daemon client handling, Unix runtime URL publication, and the
  storage abstraction/Postgres schema shell.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `kata init
  --with-agents`, `kata openapi`, the committed OpenAPI schema, `/health`
  API schema version reporting, and API compatibility documentation.
- Thanks to [Andy Hadjigeorgiou](https://github.com/andyxhadji) for ready
  filters, claim workflows, and the cross-project `kata ready --all` view.
- Thanks to [Nat Torkington](https://github.com/njt) for Windows daemon support
  and percent-encoded git remote URL handling during init.
- Thanks to [Jesse Vincent](https://github.com/obra) for consolidating
  relationship editing into create/edit flags and adding `--comment` support to
  mutation commands.
- Thanks to [Chris K Wensel](https://github.com/cwensel) for the
  `KATA_HTTP_TIMEOUT` environment setting, project reset-counter support, and
  early opt-in remote-client mode.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for the per-actor
  activity digest over kata's event stream.

---

## Project History

### 2026-W25 (Jun 15 - Jun 21, 2026)

- Added versioned-release planning, changelog generation, annotated tag
  creation, tag verification, GitHub artifact workflow, self-update command
  design, and release documentation.
- Added cross-project links that survive issue moves.
- Added global daemon selection and fixed named-daemon authentication
  precedence across CLI, health checks, and TUI paths.
- Fixed federation schema-skew quarantine recovery and improved agent recovery
  when follow-up comments fail after mutations.
- Relaxed close throttling so bursty but legitimate sibling closes remain
  possible with proper evidence.

### 2026-W24 (Jun 8 - Jun 14, 2026)

- Added reversible federation leave/rejoin flows across CLI, daemon, and TUI.
- Added issue project move support and generated OpenAPI clients.
- Documented API compatibility and added `/health` API schema version reporting.
- Added generated API artifact drift checks before push.
- Fixed optional generated-client response objects and SQLite transient write
  contention handling.
- Improved `kata init --with-agents` handling for `CLAUDE.md`.

### 2026-W23 (Jun 1 - Jun 7, 2026)

- Added private-network remote-client mode, bearer-token safeguards, trusted
  proxy actor headers, simple token identity, and hosted daemon support.
- Added federation enrollment UX with actor-bound hub support.
- Added `kata init --with-agents`, flat TUI issue lists, OpenAPI schema
  generation, API docs, and docs screenshot hydration.
- Added docs infrastructure, SaaS tracker comparison material, Vercel deployment
  helpers, and curated design documentation.
- Added Windows daemon support, Unix runtime URL publication, daemon lifecycle
  adoption, telemetry, and storage abstraction groundwork.

### 2026-W22 (May 25 - May 31, 2026)

- Built the first hub-and-spoke federation workflows for enrollment,
  pull/push sync, quarantine, trust-boundary documentation, and local-first
  project adoption.
- Added shared daemon catalogs with TUI switching and trusted private-network
  bearer auth.
- Added cross-project ready queues, ready filters, claim workflows, and stable
  agent output formatting.
- Added project archive/restore behavior and safer list/import handling for
  larger project data.
- Hardened JSONL export/import, backup guidance, and WAL checkpoint
  documentation.
- Added hosted-mode support for `$PORT` platforms and consolidated agent
  guidance under `AGENTS.md`.

### 2026-W21 (May 18 - May 24, 2026)

- Switched the Go module path to `go.kenn.io/kata`.
- Continued TUI hierarchy, split-detail, and navigation polish.
- Prepared project restore, remote, hosted, and federation work that landed in
  the following week.

### 2026-W20 (May 11 - May 17, 2026)

- Added short issue refs derived from ULIDs in place of per-project numbers.
- Added close justification safeguards, anti-abuse guardrails, `--comment` on
  mutation commands, `kata version`, install docs, and backup/restore docs.
- Added daemon metadata, recurrence, auth, and issue move foundations.
- Fixed remote-client resolution and schema cutover behavior for pre-existing
  foreign-key orphans.

### 2026-W19 (May 4 - May 10, 2026)

- Added project views, cross-project issue APIs, project archival, early
  remote-client mode, and the first public PR contributions.
- Added TUI split-detail navigation fixes, child graph ordering, list header
  redesign, opt-in mouse support, marker-gutter polish, and unified detail
  scrolling.
- Added the Beads importer, first-class priority support, and schema cutover
  model.
- Added SQLite lock retries, daemon stale-socket cleanup, module version
  revision formatting, and percent-encoded git remote init fixes.
- Consolidated relationship editing into create/edit flags.

### 2026-W18 (Apr 27 - May 3, 2026)

- Bootstrapped kata's local-first architecture: project binding, SQLite
  storage, daemon API, runtime discovery, Cobra CLI root, and test tooling.
- Added issue/comment lifecycle storage, events, project initialization,
  health checks, lifecycle smoke tests, and daemon handler coverage.
- Added relationships, labels, ownership, ready queries, search, idempotency,
  soft delete, restore, purge, and purge auditing.
- Added polling and SSE events, `kata events --tail`, reset handling, and hook
  execution with queues, worker pools, captured output, rotation, pruning, and
  reload.
- Built the first full TUI, then expanded it with filters, search, editor
  integration, help, hierarchy rendering, responsive layouts, label chips,
  split-pane mode, and document-style detail pages.
- Added JSONL export/import, schema cutover support, stable UID references, and
  the federation foundation.

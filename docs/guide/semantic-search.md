---
title: Semantic search
description: Configure hybrid semantic search and understand embeddings, ranking, fallbacks, and operations.
last_edited: 2026-12-30
---

# Semantic search

By default, `kata search` is lexical and matches the words you type against
issue titles, bodies, comments, and close messages. Word matching misses
issues that describe the same problem in different terms, which matters most when an agent searches
before creating a duplicate. Semantic search adds a vector (embedding) leg so
a query like "auth redirect duplicates" can find an issue titled "Login
callback double-submits on Safari" even though they share no keywords.

Semantic search is **opt-in**. Without an embedding endpoint, `kata search`
matches words. When search by meaning is off, a local daemon prints a stderr
hint pointing to **Settings** and the CLI setup command. `--quiet` and
`--agent` suppress that hint, and stdout stays unchanged.

For exact configuration fields, see
[Configuration](../reference/configuration.md#semantic-search). For command
flags, see the [CLI reference](../reference/cli.md).

## How it works

When you configure an embedding endpoint, the daemon embeds each issue's title
and body and stores the resulting vectors in backend-native derived storage.
Long text is chunked instead of truncated, so long issues get full coverage. A
search then runs two legs and merges their results:

- **Lexical leg.** The existing full-text search, unchanged.
- **Vector leg.** Embeds your query and finds issues whose vectors are closest
  to it.

Kata merges both lists with reciprocal rank fusion, so an issue that ranks high
in either leg surfaces, and an issue that ranks high in both rises to the top.

Kata can run a shared local embeddings server, use an OpenAI-compatible
`/embeddings` endpoint, or connect to [Vertex AI](../reference/configuration.md#semantic-search).

## Enabling it

You can turn on search by meaning from the web UI or from the CLI.

To turn on search by meaning in the web UI, run `kata ui`, select **Settings**
at the bottom of the sidebar, and choose **Turn on** under **Search by
meaning**. **Settings** applies to every project on the daemon. Choosing **Turn
on** downloads any missing files, saves the setting, and starts indexing without
restarting Kata. You can watch the task counts in **Settings**; if the download
fails, fix the reported problem and choose **Turn on** again.

Only a local owner session or a daemon access administrator can use this action.
Other viewers, including viewers connected through the daemon switcher, see the
status.

To return to word matching, open **Settings › Search by meaning** and choose
**Turn off**. The next search matches words only, indexing stops, and everyone
stays connected. On a direct federation spoke, **Turn off** stops hub-forwarded
search by meaning too.

**Turn off** writes `off = true` under `[search.embeddings]`, so search by
meaning stays off after a restart. Kata keeps your provider settings, the
downloaded files, and the index. When you choose **Turn on** again with the same
model, Kata indexes only what changed while it was off. Older Kata releases
reject the `off` key.

If you use PostgreSQL, prepare pgvector and Kata's semantic-search tables first
by following the [PostgreSQL setup guide](../operations/postgres.md), then
choose **Turn on** again.

The built-in server choice is shared with supported apps on the same computer.
When another supported app enables it, a SQLite daemon starts indexing on its
next start unless Kata already has a configured provider. Another app can also
name an embedding server for Kata to use; a SQLite daemon uses it on its next
start when the server's app list includes Kata and Kata has no provider of its
own. To use either choice without restarting, choose **Turn on**. If search by
meaning is already on, choose **Turn off** first. While Kata is turned off, it
stays off when another app turns on search by meaning.

Kata sends Kit requests to `/embed`, marking issue chunks as documents and
searches as queries. It supplies the role prefixes Kit describes for each known
model, including the
[Nemotron 3.5 Embed 8B preset](../reference/configuration.md#nemotron-35-embed-8b).
For another model that needs prefixes, such as Gemini Embedding 2, set
`base_url`, `model`, `document_prefix`, and `query_prefix` directly in Kata;
Kata ignores prefix settings alone for a named server with an unknown model.

A provider configured in Kata takes precedence over both shared choices, and
PostgreSQL requires explicit setup in Kata. A saved built-in setting also
starts when its files are installed. If those files are missing, SQLite
downloads them for a saved stock configuration or a recorded shared choice;
otherwise, run `kata daemon local-embeddings` to approve the download.

Kata records the shared choice after setup succeeds. If Kata cannot confirm
that the choice was saved, setup still succeeds and Kata logs the failure,
though other apps may miss the choice if it was not saved. The CLI writes that
warning to stderr. **Settings** writes it to the detached daemon's
`daemon.log`, or to stderr when the daemon runs in the foreground.

You can also turn on search by meaning from the CLI:

```sh
kata daemon local-embeddings
```

Kata shows the download size and installs the built-in server and model without
asking for confirmation; the model takes about 62 MB. On platforms without a
built-in server, such as Intel Macs, Kata looks for a running Ollama. A running
daemon starts indexing right away, while a stopped daemon picks up the setting
on its next start. You can watch indexing progress with `kata health --json`.

If you already use another provider, Kata asks before switching to the built-in
server. Pass `--yes` to approve the switch in a script.

On a SQLite home where search by meaning is already enabled, pass `--server`,
`--model`, and `--dimension` matching a recorded shared server to comment out
Kata's own provider settings and follow that shared choice instead. See the
[CLI reference](../reference/cli.md#daemon-and-diagnostics) for details.

The built-in default uses Granite with 384 dimensions. A saved stock Nomic
configuration moves to Granite in the background, including Nomic at Ollama's
default local address on platforms with a built-in server, while customized
Nomic settings and other models stay in place. Until the new index is ready,
automatic and hybrid searches return keyword matches and semantic search is
unavailable.

A shared-project receiver stays on Nomic while its root pins the stock Nomic
recipe, and switches after the root changes the pin and the receiver's daemon
restarts. A non-root pinned producer also stays on Nomic until its root changes
the pin. A daemon that roots any project moves to Granite, and other projects it
receives from a root still on Nomic use keyword search until that root moves.

The setup command preserves comments and formatting outside the rewritten
settings. Switching providers still requires a restart. If the daemon refuses
the switch, setup restores the configuration file. Older Kata releases reject
the `local` config key. Use the updated binary after enabling it.

A `base_url` from any source takes precedence over `local = true`. The setup
command refuses to run while `KATA_SEARCH_EMBEDDINGS_BASE_URL` is set; unset
that variable and rerun. A service with that variable set still uses its
configured server after restart. Kata ignores API key settings while the
built-in server is selected.

### Use Ollama or another provider

1. Start an embeddings endpoint. For a fully local setup, install
   [Ollama](https://ollama.com) and pull an embedding model:

   ```sh
   ollama pull mxbai-embed-large
   ```

2. Add a `[search.embeddings]` block to `<KATA_HOME>/config.toml`, or replace
   the existing block, and set `local = false` in it:

   ```toml
   [search.embeddings]
   base_url = "http://localhost:11434/v1"
   model    = "mxbai-embed-large"
   dims     = 1024
   ```

   An external provider requires both `base_url` and `model`. When no
   credential source is configured, Kata sends requests without an
   `Authorization` header. Local Ollama needs no placeholder key.

   For a provider that requires a key, use
   `api_key_file = "~/.config/kata/embedding.key"` with an owner-only file
   (`chmod 600` on Unix), or set `api_key_env` to the name of an environment
   variable supplied to the daemon's launch environment. Keep literal keys out
   of `config.toml`. Use an absolute file path or a path starting with `~/`;
   symlinks are accepted. See the
   [configuration reference](../reference/configuration.md#semantic-search).
   `api_key_env` works only when that variable is set in the daemon
   environment. A daemon autostarted by a CLI command inherits that command's
   environment. It does not pick up keys exported later in another shell. A
   key file is more reliable across autostart and service launches. See
   [first-run embeddings setup](../get-started/quickstart.md#optional-first-run-embeddings-setup)
   for secure hosted-provider examples and verification commands.

   Credential precedence is inline > file > env, and an unavailable selected
   source does not fall back to another source. After replacing a key file, run
   `kata daemon reload`; model or endpoint changes require a restart. See
   [Configuration](../reference/configuration.md#semantic-search) for every
   field (`dims`, `batch_size`, `model_context_tokens`, `max_batch_tokens`,
   `timeout_seconds`, `fingerprint_salt`, `trust_private_network`). If your
   provider limits total input tokens per request, set both token fields to
   keep background embedding batches below that limit; leave them unset for
   count-only batching.

3. Restart or start the daemon. Kata picks up the configuration and begins
   embedding existing issues in the background right away.

4. Confirm that the endpoint is live and watch the backfill drain by checking
   the `embeddings` object in the JSON health response:

   ```sh
   kata health --json   # see the "embeddings" object: backlog, last_success_at
   ```

After setup finishes, Kata embeds new and edited issues automatically.

## Search modes

`kata search` accepts three mutually exclusive mode flags. With none of them,
it runs in **auto** mode:

| Mode | Flag | Behavior |
| --- | --- | --- |
| auto (default) | *(none)* | Hybrid when embeddings are configured, lexical otherwise. |
| lexical | `--lexical` | Full-text search only; today's behavior. |
| hybrid | `--hybrid` | Fuse the lexical and vector legs. |
| semantic | `--semantic` | Vector results only. |

Auto mode is the right default for almost everything, including agents. It
improves recall when embeddings are on and stays unchanged when they are off.
Use `--lexical` for exact keyword or identifier lookups, and use `--semantic`
when you want pure concept matching regardless of wording.

Every response reports the effective mode. In `--json` and `--agent` output, it
appears in the `mode` field (`lexical`, `hybrid`, or `semantic`); see the
[agent output reference](../reference/agent-output.md) for the exact shape.

## Search by meaning in the TUI

`kata tui`'s `/` search filters the rows already loaded, by title and ID. To
find an issue by what it is about, press `/` in a project, then `ctrl+t` to ask
the daemon instead. The daemon ranks the project's issues in auto mode and
the TUI takes its best 50 hits, flat and in the daemon's order. It shows only
the hits among the issues it has loaded (2,000 by default; configurable with
`[tui] limit` or `--limit`), and the
other list filters (status, labels, owner, date) narrow those. A note beside the
search line says whether the daemon ranked by words and meaning or by words
only, and, in a project with more issues than the TUI loads, how many of the 50
hits lie beyond them.

The choice lasts until you quit. Press `ctrl+t` again to filter the loaded rows
by text. Results come after you stop typing; a blank query shows the normal
list. `enter` keeps the results while the query stays; results that arrive
after you close the search line are dropped, so reopen it to ask again. `esc`
restores the previous list, and `c` clears the filters and the results. Daemon search
needs one project, so in the all-projects view `ctrl+t` does nothing. It does
not set up embeddings: without them the daemon ranks by words, and the note
says so.

## Lexical and semantic freshness

Lexical search is always up to date the moment you write an issue. Creating an issue
and searching for it right away works as before, which keeps the agent
search-before-create flow reliable.

The vector index is **eventually consistent**. A background reconciler embeds
new and edited issues, usually within a few seconds. A busy endpoint or a
large backfill can delay the next refresh. A brand-new issue is missing from
the vector leg until its first embedding lands, though lexical search still
finds it. An edited issue keeps serving its previous vector until the
reconciler re-embeds it, so the vector leg can rank it on the old text while
the lexical leg already matches the new text in the same results. In both
cases, freshness depends on the reconciler catching up.

You can monitor the reconciler in `kata health --json` under `embeddings`:

- `configured`. Whether an endpoint is set.
- `embedded`. How many issues are embedded at their current revision for the
  configured generation.
- `skipped`. How many issues were deliberately stamped without vectors after
  the configured model rejected their content.
- `backlog`. How many issues are waiting to be embedded or re-embedded,
  plus pending comments during comment indexing.
- `rate_per_second` and `eta_seconds`. A smoothed measured rate and estimated
  time remaining, omitted until at least two positive progress samples exist.
- `started_at` and `last_progress_at`. When the current backfill began and when
  its most recent issue was persisted, which helps distinguish slow progress
  from a stalled endpoint.
- `last_success_at`. When the reconciler last completed a successful cycle,
  including a cycle with no pending issues; query requests do not update it.
- `last_error_status`. The HTTP status of the most recent embedding-endpoint
  error response, if any. It is set only when the endpoint answered with an
  HTTP error; an unreachable endpoint leaves it unset.

## When the endpoint is unavailable

If the embedding endpoint is unreachable during a query, behavior depends on
the search mode:

- **Auto mode.** Degrades to lexical results and labels the response so the
  fallback is never silent. Human output prints a `# mode=lexical degraded: …`
  note, `--json` includes `degraded` and `degraded_reason`, and `--agent`
  includes `degraded=<reason>`.
- **`--hybrid`.** Returns keyword matches with a reason when the model isn't
  ready or the index is rebuilding. It still fails if search by meaning is off,
  local provider credentials fail, the index can't open, the hub is busy,
  credentials restrict issue access, or filters exhaust the candidate limit.
- **`--semantic`.** Returns an error whenever search by meaning can't run.

Search accepts `--status open`, `--status closed` or `--status all` in every
mode. Omitting the flag uses `[search].default_status` from the client's config
(see [Default status for search](../reference/configuration.md#default-status-for-search))
and otherwise searches both statuses. Both retrieval legs filter before applying
their result limits. Because the vector leg checks the current issue status,
closing or reopening an issue takes effect without waiting for embeddings to
refresh. Comments match by word by default. You can also
[include comments in searches by meaning](#find-decisions-in-comments).

Kata limits how many matching passages it checks. Even without filters, many
matching comments on one issue can use up that limit before Kata finds other
issues. In that case, even `--hybrid` and `--semantic` return the matches found
with `degraded` set.

If status or label filters exhaust the limit before Kata fills the requested
page of semantic matches, an auto search returns the available results with
`degraded` set. Explicit `--hybrid` and `--semantic` searches return HTTP 503
instead. Kata also warns when it fills the page but can't check for more matches.

A persistent endpoint problem shows up in health output as a growing `backlog`
and a stale `last_success_at`, while the reconciler backs off and retries. When
the endpoint answers with an HTTP error, `last_error_status` records that
status. Misconfigurations such as a bad key or wrong model surface there
instead of looping silently. When the endpoint is unreachable outright and
returns no HTTP response, `last_error_status` stays unset, and the growing
`backlog` and stale `last_success_at` are your signals.

## Change the model

Each stored vector belongs to a generation keyed by a fingerprint of the model,
dimensionality, and text recipe used to produce it. If you change `model`,
`dims`, `fingerprint_salt`, any literal document or query prefix or suffix, or
`request_dimensions`, Kata builds a new generation and re-embeds all issue text
in the background. See the
[configuration reference](../reference/configuration.md#semantic-search) for
the exact controls. Empty affixes and `request_dimensions = false` keep the
existing generation.

While that backfill runs, the vector leg is **unavailable**. Queries embedded
under the new configuration cannot be scored against the old generation's
vectors, so auto and hybrid searches return keyword matches with a reason.
Semantic searches return HTTP 503. Lexical search keeps
working throughout. Once the new generation finishes filling, Kata cuts over to
it automatically, semantic results resume, and Kata reclaims the old
generation's storage. If you keep the same model name but its weights change
underneath you, for example after re-pulling an Ollama tag, bump
`fingerprint_salt` to force the same re-embed.

## Find decisions in comments

To include comment bodies in searches by meaning, add `comments = true` to
`[search.embeddings]` or set `KATA_SEARCH_EMBEDDINGS_COMMENTS=true` and
restart the daemon. **This sends existing and new comment bodies to the
configured provider.** The default is false. The setting alone does not
enable a provider.

Enabling comment embeddings slows searches on large installations: with 40,000 issues and 40,000 comments, search time rose from about 0.3 seconds to 0.9 seconds.

Every daemon sharing a PostgreSQL schema must use the same `comments`
value. The daemon holding the reconciler lease decides whether to build
or remove comment vectors for all of them.

The daemon indexes comments in batches after the configured issue index
becomes active. You can search while it catches up. The daemon checks for new and edited issues
between batches. During comment indexing, `backlog` includes pending
comments. The embedded and skipped counts, rate, and ETA refer to issues.

If the model rejects a comment as too long or refuses its content, Kata
skips that comment without increasing the issue `skipped` count. Word
search still finds it. For the current index, Kata retries it when the
comment changes.

A matching comment returns its issue once, using the best
similarity across the issue and all its comments. This applies to semantic and
hybrid searches in the CLI and MCP and to the Web UI's search by meaning.
Word search continues to include comments regardless of the setting.

To opt out, leave the provider configured and set `comments = false` in the
file. If `KATA_SEARCH_EMBEDDINGS_COMMENTS` is set, unset it or set it to
`false` as well, because it overrides the file. Then restart the daemon to stop
using comment vectors immediately. On the next index refresh, Kata removes the
mirrored comment text and vectors; turning the setting back on rebuilds only
comment vectors.

An index refresh also removes comments from deleted issues and archived
projects, and an edit can match its old wording until the next refresh.

## Privacy and federation

Configuring an embedding endpoint sends issue titles and bodies to that
endpoint on every embed. That is the consent boundary. For sensitive projects,
prefer a local endpoint such as Ollama on loopback so issue text never leaves
the host. Kata sends the embedding API key only to the configured `base_url`
origin. Comment bodies require the separate opt-in above.

Before each call to the encoder, Kata checks project access and verifies
that the comment is still live and unchanged. The provider client can retry
or split that call internally, for example after a timeout or HTTP 413.
Those requests reuse the original check.

For direct spokes, the hub's setting controls comment matches. Relay spokes keep
issue-only vectors for relayed projects, and shared embedding artifacts contain
only issue vectors.

Each daemon embeds its own private, unshared projects. The search index is
local derived state, and it is not copied to a direct spoke. A direct spoke
searches shared projects by meaning through its hub instead of embedding them.
The spoke sends the query text to the hub, which sends it to its configured
embedding provider. If the hub is unreachable or too old, automatic and hybrid
searches return local keyword matches with a reason. If the hub lacks a model
or its provider rejects its key, hybrid search returns local keyword matches
and explains the error. Automatic search can still return keyword matches
from the hub, including issues you haven't synced yet.
Semantic search fails in these cases. The root and daemons joined with
`kata federation bridge connect` reuse vectors from one selected producer when
the input and recipe match, and only that producer generates missing shared
vectors; see
[Sharing embedding vectors](../operations/federation.md#sharing-embedding-vectors).
An all-project MCP semantic or hybrid search returns available results and
names local projects without embeddings.

SQLite stores the vectors in a sidecar database, and PostgreSQL stores them in
pgvector tables in its selected Kata schema when that optional extension is
installed. Both JSONL [backup/export](../operations/backup-restore.md) forms,
full backups and project exports, keep complete portable embedding artifacts,
and a project export includes only that project's artifacts. A restore
validates those artifacts and reuses an artifact's vectors without requesting
new embeddings only when the artifact's input and recipe match the daemon's
current embedding configuration. The daemon re-embeds issues without a matching
artifact. Legacy index embeddings are still excluded. Archives exported by
older kata versions that still contain embedding records import cleanly; Kata
skips those records and the reconciler rebuilds the vectors.

## Scope and limits

- **PostgreSQL requirements.** PostgreSQL semantic search requires pgvector 0.7
  or later, while core task and lexical-search storage do not. Its first
  implementation uses bounded exact cosine scans, and SQLite uses sqlite-vec
  KNN. See [PostgreSQL operations](../operations/postgres.md) for setup.

For the design rationale and internals, see the
[semantic search design note](../design/semantic-search.md).

### Missing or rejected credentials

`kata health` reports `credential: missing`, `rejected`, or `ok` along with the
selected `credential_source`, and never prints the secret. When a provider
rejects a request, health output includes a readable `last_error` and
`last_error_at`, which clear on the next successful provider call. Human and
agent health output warn on stderr, while `--json` includes the diagnostic
fields without a stderr warning. Top-level health `ok` continues to describe
daemon and database health, so ordinary issue tracking and lexical search keep
working during an embedding credential problem.

If a selected key file or environment variable cannot supply a key, Kata sends
no provider requests and retains the backlog. The error reason identifies the
source and the problem. Fix that source and run `kata daemon reload`;
credential resolution does not fall back to a lower-priority source.

When no credential source is configured, requests omit `Authorization`. If a
provider responds with HTTP 401 in that case, Kata reports that an API key is
required. HTTP 401 with a key reports a rejected key, and HTTP 403 reports
denied access, which does not necessarily mean the key is invalid. Later
queries and background embedding attempts can retry after these provider
responses, and a successful request clears the error.

Local provider credential errors cause `kata search --semantic` and `--hybrid` to fail with a
readable validation error. Default search falls back to lexical results with
one `# mode=lexical degraded: …` header in human output and no extra stderr
warning. JSON and agent formats carry the degradation reason. An unconfigured
lexical-only daemon has no degradation label.

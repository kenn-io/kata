---
last_edited: 2026-12-24
---

# Semantic search technical notes

Status: implemented. This note captures the semantic search design
rationale; for current operator-facing behavior see the
[semantic search guide](../guide/semantic-search.md) and
[Configuration](../reference/configuration.md#semantic-search). The
"Storage" section reflects the backend-native indexes: a kit-based SQLite
sidecar and optional pgvector tables for PostgreSQL.

Kata's lexical search matches titles, bodies, comments, and close messages
using SQLite FTS5 or PostgreSQL full-text search. Lexical search misses
issues that describe the same problem in different words, which is the exact
case that matters for agents running search-before-create. This note describes the
design for semantic search: embedding-based vector retrieval fused with the
existing lexical search, opt-in by configuration, degrading to today's
behavior whenever embeddings cannot help.

## Goals and non-goals

Goals:

- `kata search` finds paraphrased and conceptually-related issues, not just
  token matches, when an embedding endpoint is configured.
- No embedding endpoint or network calls for deployments that do not opt in,
  and no behavior change to ranking or scores. PostgreSQL core storage does
  not require pgvector when semantic search is off.
- Index freshness is owned by the daemon, never by user discipline. Stale or
  missing embeddings degrade recall gracefully; they never break search.
- Both storage backends reach the same observable contract, by different
  execution strategies where that is the better engineering trade.

Non-goals for v1 (future levers, in rough order of expected value):

- Embedding-assisted duplicate detection. The create-time look-alike
  soft-block keeps its lexical retrieval + Jaccard gate
  (`internal/similarity/`); a follow-up can add a cosine gate over the same
  vectors this design stores.
- LLM reranking and query expansion (qmd-style stages; they need a
  generation model, which this design deliberately does not require).
- TUI affordances beyond what arrives transparently through the API.

Federated projects do not each embed everything they store:

- A direct spoke does not embed shared projects. It sends each search over them
  to its hub, which ranks them with its own index and embedding provider.
- The root and daemons joined with `kata federation bridge connect` reuse
  issue vectors from one selected producer when the input and recipe match;
  only that producer generates missing shared vectors. See
  [sharing embedding vectors](../operations/federation.md#sharing-embedding-vectors).
- Local-only projects embed locally.

## Trust, privacy, and credentials

Configuring an embedding endpoint sends issue titles and bodies to that
endpoint. That is the consent boundary: the operator who writes the config
section is authorizing that data flow. The docs recommend a local endpoint
(for example Ollama on loopback) for sensitive projects.
Sending comment bodies also requires `[search.embeddings].comments = true`.

Credential handling follows the existing bearer-token trust model:

The built-in server (`local = true` without a configured `base_url`) is keyless
and ignores API key settings. A configured endpoint from any source takes
precedence and uses the credential rules below.

- The embedding API key is attached only to requests whose origin exactly
  matches the configured `base_url` origin. The client reuses the
  origin-pinned transport machinery from `internal/config/bearer.go`
  (`bearerTransport`, `BearerPolicy.CheckTargetURL`): cross-origin
  redirects are refused rather than followed, so a key configured for one
  origin can never leak to another.
- Plaintext HTTP targets follow the same safety ladder as other bearer
  targets: HTTPS always allowed; HTTP to loopback allowed; HTTP to literal
  non-public IPs only with `trust_private_network = true` in the embeddings
  section; anything else (public IPs, DNS hostnames) requires HTTPS. v1 has
  no public-plaintext escape hatch; point such targets at an HTTPS endpoint
  or an SSH tunnel.

## Architecture

```
write path:  mutation commit ──nudge──▶ reconciler ──▶ RefreshMirror
                                           │              (backend-native derived tables)
                                           ▼
                                     kitvec.Fill ──▶ embedding client (batched HTTP)
                                     (active-or-building generation)

query path:  search q ──┬─▶ FTS leg (existing SearchFTS) ──┐
                        │                                   ├─▶ RRF merge ─▶ results
                        └─▶ embed(q) ─▶ Index.Query ───────┘
                              │ (3s timeout)         (active generation only)
                              └─ failure ─▶ lexical-only, degraded:true
```

Components:

- `internal/embedding`: the OpenAI-compatible embeddings client and the text
  recipe. Storage-free: it does not import `internal/db` and operates on
  plain strings (`EmbedText(title, body string)`). Named `embedding`, not
  `embed`, to avoid colliding with the Go stdlib package.
- `internal/vector`: owns the mirror, generation lifecycle, fill, and query
  over a SQLite/sqlite-vec sidecar or canonical PostgreSQL/pgvector tables.
  Both use the `go.kenn.io/kit/vector` fill contract. See "Storage" below.
  `internal/db` feeds the mirrors through `ListIssueContent` and
  `ListCommentContent`. The worker uses `CommentContentByUIDs` to recheck
  comments before encoding. A newly opened index ignores stored comment
  vectors until the host enables them with `SetCommentEmbeddings`.
  `NewConfiguredEmbeddingReconciler` applies the daemon setting at startup.
- `internal/daemon`: the reconciler goroutine (started only when
  configured), which refreshes the mirror and drives the generation fill,
  and the hybrid orchestrator inside the search handler. The RRF merge is a
  pure function.

## Configuration

```toml
[search.embeddings]
base_url = "http://localhost:11434/v1"  # any OpenAI-compatible /embeddings
model    = "nomic-embed-text"
# api_key      = "..."          # or api_key_file / api_key_env
# fingerprint_salt = ""         # bump to force re-embed when weights change
# trust_private_network = false # plaintext HTTP to literal non-public IPs
# timeout_seconds, batch_size, dims  # defaulted; override rarely
```

- `local = true` enables the shared built-in Granite server (384 dimensions by
  default; stock Nomic setups move to Granite in the background while customized
  Nomic settings stay on Nomic). A configured `base_url` takes precedence, and
  requires `model`; partial external provider configuration is a startup error.
- Credentials use `ResolveSecret` precedence: `api_key` > `api_key_file` >
  `api_key_env`. See [Credentials and batching](../reference/configuration.md#credentials-and-batching)
  for the current source and file requirements.
- The client POSTs `{model, input: [...]}` to `{base_url}/embeddings` and
  L2-normalizes returned vectors at the boundary, so similarity is a dot
  product everywhere downstream.

## Embedding pipeline

### Text recipe and fingerprint

kata embeds `title + "\n\n" + body` per issue, chunked via kit's
`vector.Split` (2000 runes per chunk, 200-rune overlap) instead of truncated
to a fixed cap, so long issues get full semantic coverage rather than losing
everything past the old ~8k-character cutoff. Comments always remain
searchable by word. With `comments = true`, each live comment body is also a
separate document with the same chunking and its own mirror, stamps, chunks
and generations. The mirror hashes the parent issue UID and body into a
revision, so a project move alone keeps the vector usable. Each refresh
reads the live comment bodies once and compares revisions without reading
the stored bodies again. This catches edits with the same timestamp.
Unchanged comments keep their vectors. The worker rereads each comment's
full body for every encoder batch containing one of its chunks. Small
batches can therefore increase database reads for long comments.

Spoke bindings, including relays, are excluded from the comment feed.
An issue can be deleted or a comment edited during a long backfill. Before
each encoder call, including retries that isolate individual documents, the
worker rechecks project authority, the live parent and the exact body.
The check applies to the encoder call. Kit can retry or split that call
internally after a timeout, HTTP 413, a server batch hint or a provider
input limit. Those requests reuse the original check.
Kit passes the encoder only chunk text. If identical text in a prepared page
could belong to a revoked project, the worker defers those documents until
the next refresh removes the revoked rows.

The setting stays out of the generation fingerprint because comment vectors
have separate storage. Toggling it preserves issue vectors and portable
issue artifacts. With comments disabled, the worker removes their mirror
text and vectors before checking project eligibility for issues. An issue
admission or fill failure cannot delay that cleanup. If the comment mirror refresh
fails, the worker still indexes issues, skips the comment fill and reports
the failure for retry. SQLite cannot reopen a retired key, so the worker
retains the empty generation for reuse.

Each cycle fills issues first. Only once the configured issue key is active
can the worker activate its comment generation and reclaim older ones. This
preserves the previous comment key if a model switch stops before issue
cutover. The worker then streams pending comments in bounded pages and
encoder batches until the pass finishes or is interrupted. Each saved batch
is searchable. The worker checks for new and edited issues between batches of up to 128 comments.

The generation fingerprint is `kitvec.Generation{Model, Dimensions,
Params}.Fingerprint()` over `{model, dims, recipe_version,
fingerprint_salt}`, plus each nonempty literal `document_prefix`,
`document_suffix`, `query_prefix`, and `query_suffix`, and
`request_dimensions` when true. Empty affixes and a false dimension request
preserve the existing fingerprint. Any component change re-embeds all issue
text in a *new generation* rather than marking existing rows stale in place:
the reconciler fills it in the background while lexical search remains
available, then cuts over automatically once the fill completes and reclaims the retired
generation's storage (see "Storage"). Mid-swap the vector leg is
**unavailable**: the active generation's fingerprint no longer matches the
configured embedder's, and scoring a new-configuration query vector against
old-configuration stored vectors would be meaningless (same dims) or an error (dims
change), so the search handler refuses the leg until the cutover: auto
degrades to labeled lexical, and explicit hybrid/semantic return 503. Lexical
search carries throughout, and semantic results resume the moment the new
generation activates. The salt is the operator's lever for "same model name,
different weights" (for example a re-pulled Ollama model). The endpoint URL
is deliberately not in the fingerprint: moving a port or switching localhost
to a tunnel must not force a full re-embed.

### Reconciler

One goroutine, started only when embeddings are configured. Each cycle does
two things: refresh the sidecar mirror from the canonical store (upsert rows
whose `content_revision` or `project_uid` differs from the mirror's; remove
rows, and their vectors in every generation, for issues that left the
feed because they were soft-deleted, purged, or their project was deleted), then run kit's
`Fill` for the
desired generation, which embeds
any mirror row that generation doesn't yet cover. There is no separate
durable queue: the mirror's `content_revision` column plus kit's own
per-generation coverage bookkeeping is the queue.

A mirror row needs (re-)embedding under the active-or-building generation
when either:

1. it has no coverage yet in that generation (never embedded, or the
   generation is new); or
2. its `content_revision` changed since the generation last covered it (the
   embedded source text changed).

A model/dims/salt change does not mark existing rows dirty in place; it
starts a new generation instead (see "Text recipe and fingerprint" above).

The `content_revision` counter needs to move *exactly* when embeddable
content changes. The existing `issues.revision` is unsuitable on both ends:
it is the metadata If-Match counter (`internal/db/sqlitestore/store_metadata.go`),
and title/body edits do not touch it: `editIssue` bumps only `updated_at`
(`internal/db/sqlitestore/queries.go`). Reusing `revision` would therefore
miss the very edits that matter, and broadening it would silently change
metadata optimistic-concurrency semantics. So this design adds a dedicated
`issues.content_revision`, monotonic, bumped by every writer that actually
changes title or body and by nothing else. Today those writers are
`EditIssue`, `EditIssueAtomic` (the active PATCH route,
`internal/daemon/issueapi/handlers_issues.go`), and issue import
(`updateImportedIssue`, `internal/db/sqlitestore/imports.go`). The two
interactive paths already funnel field changes through
`issueFieldUpdatePlan`, which is the natural bump site (it must distinguish
a title/body change from an owner-only edit, since owner does not bump),
while import bumps in its direct `UPDATE`. Owner, priority, status,
comments, links, and metadata all leave `content_revision` unchanged, and
`revision` is left untouched. Timestamps are not used either: `updated_at`
also moves on non-content mutations (status flips), and its millisecond
precision can collapse same-instant edits.

Soft-deleted issues are excluded from `ListIssueContent` (the mirror's
feed). This is a privacy contract, not a convenience: mirror content is what
gets sent to the configured embedding endpoint, and deleting an issue must
stop that outbound flow; otherwise every initial sidecar build or
generation rebuild would re-send historical deleted content to the provider.
The next refresh after a deletion removes the mirror row and its vectors in
every generation (the same path that handles purge and project deletion), so
an `include_deleted` search ranks soft-deleted issues lexically only; their
semantic recall returns when a restore puts them back in the feed and the
reconciler indexes them again.

Cycle: wake on a debounced (~1–2s) post-commit nudge, on startup, and on a
periodic safety sweep (~5m) that recovers anything missed across restarts.
The embedding client batches up to `batch_size` (default 8 for the built-in server, 64 for configured endpoints) inputs
per request; kit's `Fill` drives how many chunks go into a batch and upserts
each chunk's coverage independently, so partial progress survives a crash or
error mid-fill. Because `content_revision` moves only on real content
change, status flips and comment adds never enter the issue queue, so there is no
hash-recompute or no-op-touch step. The one inefficiency is a title/body edit
that reverts to a prior value (`A→B→A`): the counter advances both times, so
the unchanged content can be re-embedded once. That is rare and harmless, and
buys a simpler, exact dirty signal over carrying a content hash.

Failure classes:

- A document the model permanently rejects is skipped. Kit classifies each
  failed response from its status and the provider's error code or message,
  and the fill skips a document only when Kit reports an input rejection: the
  input is too long or refused by content policy. The document is stamped as
  skipped (it stops being pending and gains no semantic recall until its
  content changes) and the fill continues past it. A 400 Kit cannot attribute
  to the input (bad model name, unsupported field, malformed request,
  oversized batch) is handled as definitive misconfiguration below; a
  systemic 400 must never stamp the corpus as skipped.
- Any other 4xx except 408 and 429 (401, 403, 404, 422, request-level 400)
  is definitive misconfiguration: pin backoff at the maximum immediately (no
  hot loop) and surface the error in health. This includes a 4xx that Kit
  cannot classify, because the same request fails the same way on retry.
  Committed events leave pending work for that retry without shortening or
  extending the delay. An explicit credential reload retries immediately.
- 429: honor `Retry-After` when present, otherwise normal backoff.
- 5xx / timeouts / connection errors: exponential backoff, 1s doubling to a
  5m cap. The backlog gauge is published before each issue fill starts, decreases
  after each successfully persisted issue document, and is refreshed on
  failure or success. `/health` therefore exposes live progress during a long
  issue backfill without reporting stale zero across an outage.

Reconciler health includes current-generation embedded, skipped, and pending
coverage plus progress timing and ETA alongside provider status. It joins the
`/health` payload (following the `api_schema_version` reporting precedent) and
is the operator's view of index freshness.

During comment indexing, the health backlog includes pending comments. The embedded and skipped counts, rate, and ETA describe issues. A rejected comment is
stamped without vectors for its current revision and generation and does not
increase the issue skip count. A successful cycle updates `last_success_at`
after the optional comment pass. An error in that pass fails the cycle even if
issue coverage is complete.

### Freshness contract

- **Lexical: same-commit.** FTS triggers fire in the writing transaction;
  create-then-search (including the agent duplicate-check pattern) behaves
  exactly as today.
- **Semantic: eventual, seconds.** Nudge debounce plus one batch call,
  typically under ~5s against a local endpoint, somewhat more against a
  cloud API, unbounded only while the embedder is down (visible in
  `/health`). Until a row is (re-)embedded it contributes nothing to the
  vector leg and is carried by the FTS leg; an edited issue serves its old
  vector for the lag window while FTS already ranks the new text.

An issue is therefore never unsearchable because of embedding lag; only its
semantic recall lags.

## Storage

### Backend-native derived storage

SQLite vectors live in a sidecar the daemon opens (creating it if absent)
next to the main database the first time `[search.embeddings]` is configured
(`internal/vector.Open`). Its name is derived from the database filename
(`kata.db` → `kata.vectors.db`) so two databases in one directory never
share sidecar state. It is derived state, rebuildable from
`kata.db` at any time: a structural mismatch in the mirror schema version
(`vector_meta`) deletes and recreates the file rather than migrating it in
place, and an operator can delete it outright; the reconciler rebuilds it
on the next cycle, re-embedding issues without a matching embedding
artifact and, when enabled, the comments this daemon embeds. It is therefore
excluded from backup guidance and not part of the JSONL export contract (see
"JSONL export/import" below).

kata owns two tables in the sidecar: `vector_meta` (the schema-version guard
above) and `issue_mirror(issue_uid TEXT PRIMARY KEY, project_uid TEXT,
content TEXT, content_revision INTEGER, embed_gen TEXT)`. `content` is the
rendered recipe (`title + "\n\n" + body`, untruncated), and `embed_gen` is
kit's nullable per-row generation stamp. kit's `sqlitevec.Store` owns the
rest, prefix-qualified from `vectorsPrefix = "issue_vectors"`:
`issue_vectors_generations`, `issue_vectors_chunks`, `issue_vectors_stamps`,
and one `vec0` virtual table per generation (`issue_vectors_v<ordinal>`,
cosine metric) created via `sqlitevec.New[string, string]`. Doc keys are
issue UIDs; kata never writes chunk rows directly. `kitvec.Fill` chunks
content (`vector.Split`, 2000 runes with 200-rune overlap) and writes chunks,
stamps, and vec0 rows together.

Comment embeddings add a third kata table, `comment_mirror(comment_uid TEXT
PRIMARY KEY, issue_uid TEXT, project_uid TEXT, content TEXT, content_revision
INTEGER, embed_gen TEXT)`, whose `content` is the comment body, and a second
kit store prefixed `comment_vectors` with the same table layout. Its doc keys
are comment UIDs.

When pgvector 0.7 or later is available in `public`, PostgreSQL keeps the
corresponding mirror, generation, stamp, and chunk rows in its selected Kata
schema. The schema-owner ceremony creates these optional derived tables; the
daemon's runtime role needs DML only. Generations carry `id`, `gen_key`,
`fingerprint`, `dimension`, and `state`; stamps and chunks use `generation_id`
and `doc_key`. The mirror has no `embed_gen` column. Chunk embeddings use
unbounded `public.halfvec` so model dimensions can change without runtime DDL.
Both forms are derived state, and portable JSONL restore deliberately rebuilds
them from issues, any matching embedding artifacts (see "JSONL export/import"
below) and, when enabled, comments.

Every PostgreSQL reconciler polls for a database/schema-scoped advisory lease
on a dedicated connection before touching this derived state and holds it for
the reconciler lifetime. Additional daemon replicas remain idle as standbys and
take over within about a second when the connection closes. Every derived-state mutation
runs on that same dedicated connection, so loss of the PostgreSQL session both
releases leadership and fences the former leader from further writes. This
prevents duplicate embedding calls and prevents differently configured replicas
from repeatedly replacing each other's active generation. SQLite vector state
is process-local and needs no equivalent lease.

### Generation lifecycle and cutover

The desired generation is derived from config
(`kitvec.Generation{Model, Dimensions, Params: {"recipe", "salt"}}`); its
fingerprint is the generation key. `EnsureBuilding` creates a `building`
generation the first time a fingerprint is seen, without disturbing whichever
generation is `active`. The reconciler runs `kitvec.Fill` against the
building generation while the active one keeps answering searches
unchanged. When a fill completes for a non-active generation, `CutOver`
activates it and marks every other generation `retired`, then reclaims each
retired generation's storage through Kit. SQLite drops its `vec0` table and
deletes its chunk and stamp rows; PostgreSQL deletes the shared chunk and stamp
rows. Reclaim is unconditional and
idempotent, so a crash between retire and reclaim self-heals on the next
cutover. Cold start is the deliberate exception to build-then-cutover: when
no generation is active (fresh vector storage, or the first start after an
upgrade that reset it), the reconciler cuts the new generation over
immediately, before the fill, so search serves partial results during the
initial backfill and the health backlog explains the coverage. `Index.Query`
reads only the active generation, never a building one, so a model swap
keeps the new issue index hidden until cutover. Comment hits can appear
incrementally after that cutover.

### JSONL export/import

The only vectors in JSONL exports are retained embedding artifacts, which the
reconciler reuses after a restore when the input and recipe match. Issue
vectors indexed before v0.19.0 and not re-embedded since or too large for an
artifact are left out and embedded again. Comment vectors are also left out,
and embedded again after a restore only when comment embeddings are enabled.
JSONL export dropped the `issue_embedding` record kind kata's earlier
single-table embeddings design used to emit; the sidecar is treated the same
as SQLite's FTS index: cheap, trigger- or reconciler-rebuilt derived state that
does not earn export cost. Import
still recognizes the `issue_embedding` kind for archives written by older
kata versions: it acknowledges and drops each such record without error, and
the reconciler re-embeds the affected issues on the next cycle from live
content. `content_revision` still travels on `IssueExport`
(`internal/db/export_types.go`) so an imported issue's mirror refresh is
driven by the same revision the source daemon had, independent of whether
the archive carried any embedding data.

### SQLite vector execution: sqlite-vec KNN per generation

Queries run kit's `sqlitevec` `vec0` KNN against the active generation's
table, not a brute-force scan. `kit/vector/sqlitevec` registers the
sqlite-vec extension through `modernc.org/sqlite`'s pure-Go `vec_f32(?)`
literal path, so kata's no-cgo build carries no native extension dependency.
`Index.Query` (`internal/vector/query.go`) issues the KNN query, then
`kitvec.RollupByDocument` collapses per-chunk hits to one score per issue
(best chunk wins). The search handler (`internal/daemon/search/hybrid_search.go`)
resolves each hit's issue UID against the live `issues` table before
returning it: project scope, `deleted_at` filtering, and all returned
fields come from that query, so sidecar staleness can affect ranking only,
never visibility: a stale hit either fails the join (purged) or is filtered
(deleted, wrong project). The KNN index is daemon-global while search is
project-scoped, so the vector leg over-fetches (`fetchCap`, 200) before
rollup and the visibility join, then applies `cosineFloor = 0.3` so weak
hits do not pad results. When the first batch comes back full but filters
down to fewer in-project hits than wanted (another project's higher-scoring
chunks crowded the batch), the leg retries once at `knnDeepLimit` (1000)
before giving up: one bounded retry, not a loop. The vector leg also narrows
the candidate boundary to the searched project before the KNN. On SQLite that
pre-filters the vec0 KNN with the project's current chunk rowids, so the index
ranks only those vectors and another project's closer chunks cannot starve the
searched project out of the window; PostgreSQL applies the same boundary as a
predicate on its KNN query.

### PostgreSQL vector execution: pgvector exact cosine

PostgreSQL uses Kit's `pgvector.Store`
over `public.halfvec`. Queries use pgvector's cosine-distance operator and a
bounded exact scan of the active generation, followed by the same chunk rollup,
project/liveness hydration, similarity floor, and bounded deep retry as SQLite.
The unbounded column is intentionally not ANN-indexed: pgvector ANN indexes
require a fixed dimension, which would make model changes demand runtime DDL
and conflict with the split-role operator posture. Dimension-specific ANN
tables remain a future scale lever once measurements justify their lifecycle
cost.

## Query pipeline

### Modes

`mode = auto | lexical | hybrid | semantic` (CLI: `--lexical` / `--hybrid` /
`--semantic`; mutually exclusive flags).

- `auto` (default): hybrid when embeddings are configured, lexical
  otherwise. Degradation within auto is silent-but-labeled.
- `lexical`: exactly today's FTS path.
- `hybrid`, `semantic` (explicit): deterministic or an honest error. 400
  when embeddings are unconfigured, 503 when the vector leg cannot run
  (query embed failure or vector store failure). Never a silent downgrade.
- `semantic` against an empty current-fingerprint index (backfill not yet
  complete) is 200 with empty results: the request was served correctly;
  `/health` backlog explains the emptiness.

### Execution

The vector leg reuses one query embedding for the issue and optional comment
windows. Both windows use the same depth, project scope and revision checks.
Kata maps comment hits to issue UIDs and keeps the highest similarity for
each issue across both windows. It loads live issues in score order in
batches, skipping hits below the similarity floor. A full comment window
with no extra chunk to probe needs no deeper search on its own.
Kata retries at 1,000 chunks per source if the next chunk in either window
meets the similarity floor and either the result is short or the chunk outranks
the last retained issue. The candidate ceiling warning appears when that
retry still leaves relevant chunks unread and too few issues to fill the page.
Status or label filters can cause this, as can issues with many matching
chunks. The ceiling makes an explicit mode return 503 only when the page is
short because of filters or, on a direct spoke, because the hub's hits include
issues deleted locally.

Both legs start concurrently; the FTS leg never waits on the embedder.
Per-leg output depth is `max(limit*3, 50)`, capped at 200. The vector leg
first checks that the active generation's fingerprint matches the configured
embedder's; on mismatch during backfill after a configuration change, the leg
is unavailable (degraded / 503) rather than scoring a query against vectors
from the previous embedding configuration. The leg then embeds the raw query
text (3s timeout, unchunked, with any configured query affixes), queries the active generation for
`fetchCap = 200` raw KNN hits (over-fetched ahead of the project/liveness
hydration in "Storage", with the single retry described above), and drops hits below cosine 0.3 so weak
vectors do not pad results. Serving only the fingerprint-matching active
generation makes cross-model comparison structurally impossible: rows still
in a building generation are invisible to the vector leg until that
generation cuts over, and the FTS leg carries them meanwhile.

Fusion is reciprocal rank fusion with k=60 and equal leg weights:
`score(d) = Σ_legs 1/(60 + rank_leg(d))`. Ties break deterministically
(`updated_at` desc, then id). `matched_in` keeps its FTS column values and
gains `"semantic"` when the vector leg contributed the document.

There is no BM25-probe shortcut (qmd's optimization): the probe exists to
dodge expensive LLM query-expansion stages this design does not have, and
with legs running in parallel a probe saves nothing.

`degraded` is narrowly defined: the vector leg could not run or complete
*for this query* (query embed failure, dims mismatch with the configured
model, vector store failure) in a mode that wanted it. A nonzero reconciler
backlog is health state, not per-query degradation.

`include_deleted=true` ranks soft-deleted issues through the lexical leg
only: their mirror rows and vectors are removed at the first refresh after
deletion (see "Reconciler": deleted content must not keep flowing to the
embedding endpoint), and hydration serves live issues only regardless of
`include_deleted`, so the contract holds per request even in the window
between a soft delete and the refresh that removes its stale vectors.

## API and CLI contract

`SearchResponse` gains `mode` (always present), `degraded` and
`degraded_reason` (omitempty). `score` semantics are mode-scoped, documented
at `SearchHit` (`internal/api/types.go`). Lexical scores use negated FTS5 BM25
on SQLite and `ts_rank_cd` on PostgreSQL. A lexical hit that needs a close
message for any word scores zero. A positive score with `close_message` in
`matched_in` means the issue matched without a close message. Hybrid
search uses the RRF score and semantic search uses cosine similarity.

This is explicit API evolution, not strict invisibility: `api_schema_version`
takes a minor bump, the compatibility doc records that *ranking and score
semantics of unconfigured search are unchanged* while the response gains
`mode: "lexical"` and `/health` gains reconciler state. The alternative,
omitting fields unless configured, was rejected because clients could not
distinguish an old daemon from an unconfigured one, undermining the purpose
of version reporting. An always-present `mode` also tells agents whether
semantic search is even on. A CLI/API compatibility test pins the
unconfigured-default response shape and score semantics.

The CLI has three output surfaces, each handled to a precise shape:

- `--json`: the response envelope is passed through unchanged
  (`printSearchResults` JSON branch, `internal/cli/issuecmd/search.go`), so `mode`,
  `degraded`, and `degraded_reason` appear automatically.
- Agent mode (`printSearchResults` agent branch, `internal/cli/issuecmd/search.go`) is a machine surface governed by
  `docs/reference/agent-output.md`, where field order is part of the
  contract and new fields may be *appended* without an `agent_format`
  version bump. So `mode` is appended after the existing header fields, in
  the exact order `OK search count=<n> query=<q> mode=<mode>`, and
  `degraded=<reason>` follows only when the query degraded (nullable fields
  are omitted when absent, per the contract). Result rows gain `semantic` in
  their comma-separated `matched=` list when the vector leg contributed.
  Because `count` and `query` keep their names, positions, and meanings,
  this is purely additive and `agent_format` stays `1`; the HTTP API is what
  takes the `api_schema_version` bump, since its JSON envelope always carries
  `mode`. The compatibility test pins the appended field order, `mode=lexical`
  on an unconfigured daemon, and unchanged lexical score semantics.
- Human mode (`%-8s  %.2f  %-8s  %s  (%s)` per row, `printSearchResults` human branch, `internal/cli/issuecmd/search.go`)
  is an ergonomic surface. The header rule is keyed on whether the output is
  the plain baseline, not on the effective mode alone: a leading
  `# mode=<mode>` line (carrying a `degraded: <reason>` note when present)
  prints whenever `mode` is hybrid/semantic **or** `degraded` is true.
  Baseline lexical (`mode=lexical` and not degraded, which covers an
  unconfigured daemon, `auto` with embeddings off, and explicit `--lexical`)
  stays byte-identical to today (no header, `%.2f`) and is pinned by the
  compatibility test. This split is what keeps `auto` degradation
  "silent-but-labeled" rather than silent: when `auto` falls back because the
  embedder is down, the effective mode is `lexical` but `degraded` is true,
  so a `# mode=lexical degraded: <reason>` line still tells the human that
  semantic results are missing. Scores render with `%.4f` only for hybrid and
  semantic (RRF/cosine values cluster around 0.01–0.03, which `%.2f` would
  flatten); degraded-lexical results are ordinary BM25 and keep `%.2f`.

## Failure modes

| Failure | Behavior |
| --- | --- |
| Embeddings unconfigured | `auto` → lexical, `mode:"lexical"`, not degraded (it is the baseline); explicit `hybrid`/`semantic` → 400 |
| Embedder unreachable at query | `auto` → lexical + `degraded:true` + reason; explicit `hybrid`/`semantic` → 503 |
| Query embed dims ≠ configured dims | Treated as embed failure (degraded / 503) + health error |
| Status or label filters exhaust the candidate ceiling before filling the requested limit | `auto` → reachable hybrid results + `degraded:true` + reason; explicit `hybrid`/`semantic` → 503 |
| Multiple passages from the same issue exhaust the candidate ceiling without filters | `auto`, `hybrid`, and `semantic` return available results with `degraded:true` and a reason |
| Embedder unreachable in reconciler | Backoff per failure class; backlog grows; search unaffected (FTS carries) |
| Definitive 4xx in reconciler | Max backoff immediately + health error; no hot loop |
| Rows not yet embedded (reconciler backlog) | Invisible to vector leg (not yet stamped in the active generation), carried by FTS leg; not degradation |
| Model swap in progress (active generation fingerprint ≠ configured embedder) | Vector leg unavailable until cutover: `auto` → lexical + `degraded:true`; explicit `hybrid`/`semantic` → 503 |
| PostgreSQL missing pgvector or optional vector tables | Core storage starts normally; configuring semantic search reports the feature unavailable |
| Missing or version-mismatched vector storage at query time | Treated as vector-leg failure (degraded / 503) |
| Mirror/fill lag (edited issue before next reconcile) | Ranking-only effect; visibility always resolved against live `issues` |

## Testing

TDD throughout (red, green, refactor). Highlights, not an exhaustive list;
the storage-conformance bullet below describes the original v1 test plan
against the single-table design; `internal/vector`'s actual suite covers
the backend-native equivalents instead: mirror refresh and staleness, fill and
backfill, generation cutover with reclaim, project filtering, soft-delete
removal on the next mirror refresh (re-indexed on restore), and mirror
version-mismatch handling.

- `internal/embedding` against an `httptest` fake: wire shape, key attached
  only to the pinned origin, cross-origin redirect refusal (mirroring the
  `bearer.go` tests), batching, timeout, 429-with-Retry-After versus 401
  classification, the no-truncation recipe, generation fingerprint
  composition (each component independently changes it), L2 normalization.
- RRF as a pure function: overlapping/disjoint/empty legs, similarity floor,
  determinism and tie-breaks.
- Storage conformance suite shared by both backends: upsert round-trips
  including CHECK violations (dims, vector
  length, fingerprint length); the three dirty predicates (missing,
  fingerprint mismatch, `content_revision` mismatch); that `content_revision`
  bumps via every title/body writer (`EditIssue`, `EditIssueAtomic`, import)
  but not on owner-only edits, status flips, or comment adds; fingerprint
  filtering; visibility joins under soft-delete/restore/purge; exact top-k
  refill with deleted-heavy caches; the fingerprint-scoped cache key and
  freshness probe; JSONL round-trip carrying `content_revision` so a
  previously-edited issue's imported embedding is not falsely stale, plus the
  `embedded_content_revision <= content_revision` validation dropping bad
  rows; live-only exclusion of unexported parents.
- Daemon: reconciler against a fake embedder (backfill, nudge debounce,
  model-swap gradual migration, backoff classes, health fields); handler
  mode-resolution matrix (hung embedder returns FTS results degraded;
  explicit-mode 400/503; semantic-on-empty-index 200).
- CLI/API compatibility test pinning the unconfigured-default search across
  surfaces: JSON envelope and agent status line carry `mode:"lexical"` /
  `mode=lexical`; human output is byte-identical to today; lexical score
  ordering and higher-is-better semantics unchanged. A companion human-rendering test pins
  that degraded `auto` (embedder down, effective `mode=lexical`,
  `degraded:true`) *does* print the `# mode=lexical degraded: <reason>` note,
  distinguishing baseline lexical from degraded lexical.
- e2e with a deterministic fixture-map embedder and neutral placeholder
  data: create → instant lexical hit; after reconcile → paraphrase found
  semantically; embedder killed → degraded lexical.
- PostgreSQL e2e against a real pgvector container: canonical issue content →
  mirror → batched embedding fill → `halfvec` persistence → cosine ranking.
- Explicitly untested: real model quality; no network in tests.

## Phasing

- **Phase 1: SQLite end-to-end plus all backend-neutral machinery.** The
  `internal/embedding` client, config section and validation, storage
  interface methods with the sqlitestore implementation, reconciler, RRF
  merge and mode resolution, API/CLI surface, JSONL export/import, health
  reporting.
- **Phase 2: PostgreSQL lexical and semantic parity (complete).** `SearchFTS` and
  `SearchFTSAny` use the Postgres tsvector projection with the same observable
  filtering and `matched_in` contract as SQLite. The backend-native vector
  store uses pgvector `halfvec` exact cosine search and shares the reconciler,
  generation, mode, and result contracts with SQLite.

## Future work

In rough order of expected value: embedding-assisted duplicate detection
(cosine gate beside Jaccard in the look-alike soft-block);
TUI degraded-state affordance in the search bar; LLM rerank and query
expansion; quantization (int8) if vector storage size ever matters.

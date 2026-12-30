# plugins / search

Part of [plugin context pages](../index.md). The plugin registers
reverse-RPC handlers with the omni server (`ModeExclusive` — one instance
owns all search collections): dense k-NN over pgvector plus BM25 over
Postgres tsvector (`simple` dictionary, so identifiers match exactly,
unstemmed). Both live in the one `search_chunks` table.

## Storage: vectors in Postgres (pgvector)

A chunk's text, keyword index and embedding are one `search_chunks` row.

- **Column:** `embedding halfvec(768)`, nullable (migration 9).
- **Index:** `search_chunks_embedding_bq_idx`, HNSW over
  `binary_quantize(embedding)::bit(768)` with `bit_hamming_ops` — a small
  index of 1 bit per dimension.
- **Query** (`PGClient.KNNQuery`, one statement for every visible repo): the
  inner select takes the `max(20*k, 200)` (capped at 1000) chunks nearest by
  Hamming distance, filtered by repo, the document principals (the same
  predicate BM25 uses) and `embedding IS NOT NULL`; the outer re-ranks them by
  exact cosine distance and keeps at most `k` per repo. Score is
  `1 - cosine distance`. It runs in a transaction that sets `hnsw.ef_search`
  to the candidate count and `hnsw.iterative_scan` so filters cannot starve
  the scan. The `semantic` mode sorts the merged hits by score before cutting
  to `k`; `hybrid` merges them with BM25 by RRF.
- **Hybrid is two statements:** each side of `hybrid` retrieval is one
  statement for all visible repos. The keyword side
  (`PGClient.BM25QueryPerRepo`) gets per-repo recall from a window —
  `row_number() over (partition by repo_id order by score desc)`, at most `k`
  rows per repo — not a fan-out of one query per repo, so a prose-heavy repo
  cannot fill every slot and the cost does not grow with the repo count. The
  `text` mode still uses `BM25Query`'s global top `k`.
- **One transaction per document:** `indexDocument` records the document,
  deletes its old chunks and inserts the new ones together (with a NULL
  embedding and the text to embed; see [Embedding queue](#embedding-queue)),
  so a document row never claims a version whose chunks are missing. Deleting a document or repo cascades to its vectors. There is
  nothing to reconcile and no second store.
- **Requires pgvector 0.8.0 or later** (halfvec and bit indexing 0.7.0,
  iterative scans 0.8.0). `db.Open` runs `CREATE EXTENSION IF NOT EXISTS
  vector` and compares `extversion` numerically. If it cannot be created or is
  older, the plugin registers **unconfigured** and the roster shows the reason
  (it names the database and says: install pgvector 0.8.0 or later and run
  `CREATE EXTENSION vector` in that database as a superuser). The RPM
  requires `pgvector_18` (PGDG, see [deployment](../../deployment.md)) and its
  `%post` attempts the `CREATE EXTENSION`.
- **Upgrading re-embeds.** Migration 9 clears every document's content hash
  and source version, so the next sweep re-reads and re-embeds the whole
  corpus into the new column. The old in-process store's files (`data/vecstore`,
  or `/var/lib/omni-search/vecstore`) are not imported; they are unused and may
  be deleted. `VECSTORE_DIR` is gone from the ini (a leftover key in an overlay
  is ignored).
- The `collection` field in `search.repo.register` / `search.source.add`
  replies and the `index_name` column are kept as a stable label only.

### `recallcheck`

`go run ./cmd/recallcheck [-n 200]` (from `plugins/search`) reads the plugin's
ini for the database, samples N stored embeddings as queries and compares the
top 10 of `KNNQuery` with the top 10 of an exact scan (`ORDER BY embedding <=>
$1` with index scans off). It prints mean recall@10 and the worst query, and
changes nothing. Run it on the real corpus after upgrading, and again if the
candidate count is ever changed.

## Handlers

- `search.repo.register { repo_id, display_name, base_url, allowed_groups, read_grant? }`
  `allowed_groups` are the groups whose members see the repo; empty is everybody.
  `read_grant { handler, group_id }` says it in their place: whoever may invoke
  `handler` for the group sees the repo, which is asked of omni with the caller's
  token at every query. A plugin whose own handlers decide who reads its things
  names the one that reads, and the index follows it: a role held in a group above
  counts, and a member without the role finds nothing. When omni does not answer,
  the repo is left out. The wiki plugin's repositories use it.
- `search.repo.delete { repo_id }`
- `search.repo.invalidate { repo_id }` → `{ documents: [doc_id] }`: `search.index` answers
  `unchanged` to a text it has; after this it indexes each of the repo's documents in full the
  next time it is sent, and until then finds it as it is. The answer is what the index holds, so
  whoever fills the repo can delete what it no longer has. `wiki.reindex` does both.
- `search.overlap { repo_id, min_similarity? }` → `{ groups: [{ similarity, figures_differ,
  passages: [{ doc_id, path, title, anchor?, excerpt }] }], total, passages, waiting }`: passages
  of different documents that say nearly the same (cosine of 0.92 or more unless
  `min_similarity` says otherwise). `figures_differ` marks a group where two of them have
  different numbers in them, which is where to look for contradictions. It compares the vectors
  the index has and asks no model; `waiting` passages have none yet. At most 40,000 passages.
- `search.source.add { source_id, driver, location, … }` — `folder` (a
  directory tree, swept on an interval), `git` (a repo served by the git
  plugin, synced on `git.changed`) or `table` (the rows of an opted-in
  `@scoped` table; `location.table`). A `table` source added at runtime
  replies `permissions_pending: true` when the table was not in the manifest
  announced at startup (see below).
- `search.source.list`, `search.source.sync`, `search.source.remove`
- `search.index { repo_id, doc_id, source_type, content, metadata }` —
  push one document; the server parses, chunks and writes it. Its chunks are
  keyword-searchable at once and become semantic when the embedding queue
  fills in their vectors. `source_type` picks the splitter: `markdown` (by
  heading), `slides` (a SlideScript deck, one chunk for each slide, with the deck's
  title and description in what is embedded and the anchor `#slide-N`, from 1), `go`
  (by declaration), `paragraph`, or `length`, also for an unknown type. A source
  that names no types reads `.go`, `.md` and `.ss` files.
- `search.delete { repo_id, doc_id }`
- `search.query { query, allowed_repos?, docs?, exclude_docs?, k?, mode?, include? }` — hybrid
  retrieval; `include.content` is `"excerpt"` (300-char cut) or `"full"`.
  `docs` keeps the search to these document ids (an empty list finds nothing)
  and `exclude_docs` leaves some out. Both are part of the SQL, so the search
  still answers its whole `k`.
- `search.embed { texts }` — raw vectors from the query embedder.
- `search.embed.status {}` — the embedding queue: `pending`,
  `pending_backfill`, `failed` and, per lane, `name`, `state`, parity,
  `embedded`, `last_error`. Counts and endpoint names only, never chunk text.
  The pages `search_index` (whether everything is in the index) and `overlap` (what one repo
  says more than once, asked for with a button) are cards for an operator's screen; with
  `rows: true` this handler and `search.overlap` answer them ready to show.
- `search.map.status`, `search.map.build`, `search.map.points`,
  `search.map.place` — the [map of the corpus](#the-map-of-the-corpus).
- `search.summarize { query_id, … }` — an LLM answer over retrieved chunks.
- `search.answer { question, allowed_repos?, docs?, exclude_docs?, k?, split?, style?, instructions? }`
  — a grounded answer in one call; see [Answers](#answers).
- `search.answer.rules {}` — the default style, the rules every answer keeps
  to and the limits, for a client that lets people write the style.
- `search.get { repo_id, doc_id|path, granularity?, … }` — `file`, `decl`
  (whole declaration sliced by stored line ranges), or `chunk`.
- `search.symbol { symbol, repo_id?, … }`

Content arrives two ways: a **declared source** the plugin sweeps itself
(prefer this — the plugin can express deletion and completeness), or a
**push** for content with no addressable origin. Both land through the
same `indexDocument` path, so a source and a push chunk identically.

## Answers

`search.summarize` writes free text over the hits of an earlier query.
`search.answer` says how much of the question the documents answer, and on what
the answer rests, so a client can show "not found" instead of a guess:

```json
{"confidence": "partial", "text": "Rye is baked daily.", "sources": [1],
 "parts": [{"question": "How often is rye baked?", "answered": true, "text": "Daily.", "sources": [1]},
           {"question": "Who bakes it?", "answered": false}],
 "passages": [{"repo_id": "kb", "doc_id": "bread.md", "section_title": "Rye", "anchor": "#rye", "excerpt": "…", "parts": [0, 1]}]}
```

- `confidence` is `high` (every part is answered), `partial` or `none` (there is
  no `text`). `sources` are numbers of `passages`, from 1.
- With `split`, a question that asks several things, such as a questionnaire's,
  is first taken apart by the model into at most 6 questions, each is searched
  for on its own, and `parts` says what became of each. Up to 14 passages go to
  the model, taken from the searches in turn. A question that asks one thing has
  no `parts`. When the splitting fails, it is answered as one.
- `style` says how answers are written and `instructions` what this one needs
  besides. Neither is ever searched for. The rules (`search.answer.rules`) come
  after both: only what the passages show, and "not found" for the rest.
- The model is the one of the summaries (`LLM_ENDPOINT`), with the same AI quota
  and spend records. Without a passage it is not asked. A reply that cannot be
  read is asked for once more; after that the call fails rather than answer
  "none". The whole call takes at most 55 seconds.

## Tools for models

Models reach search through omni's `/mcp`, which lists three read-only
text tools (dots become underscores: `search_find`, `search_read`,
`search_symbols`). Each wraps the program-facing handler beside it and
returns plain text — no JSON envelope — with the caller's own identity,
so repository and document visibility are identical to the handler's.
`search.query`, `search.get` and `search.symbol` stay plain handlers
for programs (mci, garnish, the wiki plugin); they are never listed.

- `search.find { query, k?, mode?, repos?, summary? }` — same retrieval
  as `search.query`. `query` is required; `k` defaults to 8; `mode` is
  `hybrid` (default), `semantic`, `text` or `filename`; `repos`
  restricts to repository ids; `summary` (default false) puts the LLM
  answer first (the AI quota check that guards the summariser still
  applies). One block per hit with rank, repository id, document id,
  path and line range, section title and excerpt, then a line saying
  how to read more:

  ```text
  ### 1. Orchard Notes
  repo `tools-pub` doc `orchard/notes.md` `orchard/notes.md#L1-L5`
  The zebracake is a mythical striped pastry.
  It appears only in test fixtures.

  Read more with search_read {"repo_id": "tools-pub", "doc_id": "orchard/notes.md"}.
  ```

- `search.read { repo_id, doc_id|path, granularity?, symbol?, chunk_index? }`
  — same retrieval as `search.get`. `repo_id` and one of `doc_id` or
  `path` are required; `granularity` is `file` (the whole document,
  default), `decl` (one declaration, needs `symbol`) or `chunk` (one
  indexed chunk, needs `chunk_index`). A one-line header with the path
  and line range, then the content as text:

  ```text
  `orchard/notes.md#L1-L5`

  # Orchard Notes

  The zebracake is a mythical striped pastry.
  It appears only in test fixtures.
  ```

- `search.symbols { symbol, repo_id?, view?, include_unexported? }` —
  same lookup as `search.symbol`. `symbol` is required; `view` is
  `struct` (the declaration plus its fields, methods and neighbours,
  default), `decl` (just the declaration) or `list` (names matching a
  prefix). Matches as text, each with its repository, path, line range
  and declaration:

  ````text
  repo `tools-pub`
  ### type Widget

  // Widget is a test widget.
  ```go
  type Widget struct {
      Name string
      hidden int
  }
  ```

  `orchard/widget.go#L4-L9`

  **Fields**

  - `Name string` — Name is the widget name.
  ````

## Startup checks

Before registering any handler the plugin probes its embedder with one
fixed short string and requires exactly one 768-float vector back:

- **Configuration fault** — the endpoint answers but cannot embed (a
  404/501, a wrong model, a different vector width). The plugin registers
  unconfigured with the endpoint and the failure as its reason, so the
  roster shows *why* instead of a silent crash-loop.
- **Operational fault** — the endpoint never answers (connection refused,
  DNS, timeout). The plugin exits non-zero so the supervisor retries.

This probe is of the **query embedder**, the one `search.query` and
`search.embed` use. Remote indexing lanes are not probed at startup: each
runs its own [parity check](#parity-check) once the plugin is up, and an
unreachable remote endpoint never keeps the plugin from starting.

A `search.query` that still fails at runtime names the endpoint it used
(`embed query via <endpoint>: …`), in case the endpoint changed underneath
a running plugin.

## Sources: explicit paths plus auto-detected knowledge bases

Both settings below are declared plugin config, edited from the garnish
plugins page (Sources / KB checkout roots), persisted to the plugin's ini
file, restart to apply. Neither is read from the environment. See [Configuration](../../configuration.md).

`SEARCH_SOURCES` is the list of additional paths to index: comma-separated
`[id=]driver:location[;k=v]` entries (`folder:/srv/checkouts/glimmer`,
`git:docs/kb`), authoritative for the sources it names. Sources added
through `search.source.add` are runtime sources and are never touched by
it. See `internal/source/config.go` for the grammar.

The knowledge-base corpus needs no listing: `SEARCH_KB_ROOTS` names
checkout roots (comma-separated directories), and at startup the plugin
scans each root's immediate subdirectories for a `docs/kb` tree. Every
repo that has one becomes a `kb-<repo>` folder source rooted at that
tree, markdown only — so a new repo's context files are indexed without
any config change. A repo whose `docs/kb` is already covered by a
declared source is skipped (no double indexing); a `kb-<repo>` source
whose tree disappears is dropped with its documents, like a removed
`SEARCH_SOURCES` line. Runtime sources declared through
`search.source.add` are still never touched.

### The `table` driver

`table:<TableName>` in `SEARCH_SOURCES`, or `driver: "table"` with
`location.table` (the DSL name, e.g. `acme_Notes`) through `search.source.add`.
One source per table, one document per row; the default sweep interval is one
hour because events carry freshness and the sweep is the backstop.

**What is indexed.** Each row renders as one block per indexed column,
`<column>: <value>`, blank line between blocks, empty values skipped. The
indexed columns are the table's `searchable` text columns that are not
`hidden`, in declaration order. Nothing else is read into the index.

**Two opt-ins, no third.** The schema author marks columns with the
`searchable` modifier; an operator approves the plugin's access. The plugin
declares `read <table>` and `subscribe <table>` (lowercased table name) in its
manifest for every `table` source at startup, before it connects, and the
server files its usual AccessRequests ticket. The SDK cannot re-announce a
manifest on a live connection, so a source added at runtime for a table not
declared at startup is answered with `permissions_pending: true`: the access
request is filed at the plugin's next start.

**Refusals.** The merged DSL (`GET /schema/dsl`) is re-read on every sweep, so
a schema change applies at the next one. The source records a reason in its
status and indexes nothing when the table does not exist (fix
`location.table`), is not `@scoped`, carries `@personal` or `@permissions`, has
an `abac` column, or has no `searchable` text column (add the modifier).

**Visibility fails closed.** The plugin reads every group's rows, so each
document carries the row's group as its only principal (`group:<group_id>`); a
row with no group is skipped and counted in the log, never indexed without a
restriction. The repo is registered without `allowed_groups`.

**Hit to row.** A hit's `repo_id` is the source, whose `location.table` names
the table (`search.source.list`); its `doc_id` is the row `id`.

**Events and sweep.** After a source's first successful sweep the plugin opens
one subscription per table (`<lowerFirst(table)>Events`); an event re-reads just
that row (indexed, re-indexed, or deleted when gone) and never lists the table.
After a reconnect a normal sweep catches up on missed events. Lists page by
`id` (keyset, 1,000 per page).

**Lost access.** When the read grant is refused, a source that has indexed
documents has all of them deleted, its subscription stopped, and the reason
recorded in its status (`reason`); a never-authorized source only records the
reason. When access returns, the next sweep rebuilds the source.

**Limitation.** A row is found only by DIRECT members of its group: the caller
identity carries direct memberships only, so a parent-group member who can read
the row in the table will not find it in search.

## Chunking, by source type

Chunking happens exactly once, server-side, in `internal/pipeline`.
Clients push whole documents; they never chunk.

- **markdown** — CommonMark-aware splitting (langchaingo): fenced code
  blocks stay whole, table rows split per-row with the header repeated
  into each chunk, lists and blockquotes understood, headings inside
  fences ignored. Oversize sections pack to a 1500-byte budget with
  up-to-150-byte overlap that restarts at a clean sentence or block
  boundary. Every chunk carries its breadcrumb (`H1 > H2 > H3`) and the
  document context in the *embed input only* — display text stays clean —
  plus 1-based line ranges and the anchor of the section's heading, by the same
  rule as the page that shows it (glimmer's package `anchors`). The embedder gets words where
  markdown has signs: a picture's description, a link's text, the column's name
  before each value of a table's row, and what a mermaid diagram's nodes and
  arrows say. The stored text and the keyword index keep what was written. A
  document indexed before this gets it when it is indexed again.
- **go** — AST declarations via `go/ast`: methods grouped under their
  receiver type, doc comment plus signature leading each embed input,
  `Kind`/`Symbol`/`Receiver` metadata, real declaration line ranges (this
  is what `search.get` with `granularity: decl` slices by).
- Anything else falls through to paragraph/length splitting with the
  same budgets and overlap.

Budgets are bytes with wide headroom (chunks ≈ 400 tokens against an
8192-token embedder); the 4000-byte embed-input cap truncates content
before the dense head, never the reverse.

## Freshness and re-indexing

Indexing dedupes by a hash of the content and of the `context_description` it
was pushed with, which is in every chunk's embed input: when neither changed it is
a no-op (a sweep reports them `unchanged`). Consequences:

- A chunker upgrade does **not** rewrite existing chunks by itself.
  Re-index the affected sources to move a corpus onto new boundaries;
  until then old and new chunks coexist silently.
- Writes purge-then-insert per document under the same id, so a
  re-index never leaves stale chunks beside fresh ones.
- Indexing never embeds inline. A re-indexed document's new chunks are
  keyword-searchable immediately and drop out of semantic results until the
  queue has re-embedded them (see below); a large re-index therefore shows up
  as a `pending` count in `search.embed.status`, not as a slow sweep.

## The map of the corpus

A map places the embedded chunks in three dimensions so that passages close in
meaning lie together. Whoever looks after an index sees on it what no list
shows: two pages that say the same, a subject nobody wrote about, text that
landed in the wrong repository. The projection is
[UMAP](https://github.com/Codega-dev/umap), whose module the build expects in
`../umap` beside this repository, as it does glimmer in `../glimmer`.

Every call names a scope, `{ repos?, path? }`: some repositories (default all)
and a folder in them (default everything). Each scope has a map of its own. The
plugin knows no languages; where a corpus has a folder per language, that
folder's path is the map of one.

- `search.map.build { …scope }` starts a build and returns at once. One runs at
  a time, on one core: seconds for a thousand passages, minutes for ten
  thousand. Above 20,000 the map is an even sample. The one before stays to be
  seen until the new one is stored.
- `search.map.status { …scope }` answers `built`, `built_at`, `chunks` placed of
  the `corpus` there is, `changed` (how many are new or different since; all
  three count only what the caller could find by searching),
  `building` and `done` (0 to 1), `busy` while another scope is being built, and
  the `error` of a build that failed.
- `search.map.points { …scope, offset? }` answers up to 5,000 points with their
  repository, document, path, section title and the first 240 characters, and
  `next`, the offset to go on from (0 at the end). `search.get` with
  `granularity: "chunk"` has the whole text.
- `search.map.place { …scope, text }` answers where a text belongs: the weighted
  middle of the 15 passages nearest to it in meaning, and the radius that holds
  half of them.

Coordinates alone are stored. What a map shows of a passage is read when it is
asked for and filtered as a search is, so a passage that was deleted, or that the
caller may not see, is neither shown nor counted. A build costs time and memory, so
the calls belong to `search_admin` (`invoke search.*`) and not to `search_user`.

The plugin serves the map as a page too, `search_map` (`pages/search_map.glimmer.go`): it is
built from there, a text is put on it, and what is selected in it is listed and read beside it.
Its lists ask `search.map.status` and `search.map.points` with `rows: true`.

## Embedding queue

Embedding is a queue, not a step of indexing. `indexDocument` parses and
chunks, then writes each chunk with `embedding` NULL and `embed_input` set
(the chunk with its retrieval scaffolding), in the same single transaction as
before, and wakes the workers. It makes no embedder call.

**Lifecycle of a chunk.** Written → *pending* (`embedding IS NULL AND
embed_input IS NOT NULL AND embed_error IS NULL`; a partial index on
`(embed_backfill, queued_at)` serves exactly that) → a lane claims it, embeds
`embed_input`, writes the vector and sets `embed_input` NULL, in one
transaction. A pending chunk is already found by keyword, symbol and filename
search; it is found by meaning once embedded. A chunk that fails alone is
given its error text in `embed_error` and leaves the queue; re-indexing its
document replaces the row and clears it. Rows migration 9 left with no vector
and no `embed_input` are not pending: their documents are invalidated and the
next sweep rewrites them.

**Ordering.** Lanes claim `ORDER BY embed_backfill, queued_at` with
`FOR UPDATE SKIP LOCKED`, so whatever lane is free takes non-backfill work
first, oldest first. `embed_backfill` is true only for a document a **source
sweep** found new to the index (no row, or a row whose `content_hash` was
cleared by a format change). A pushed document (`search.index`) and an edit to
an already-indexed document are never backfill: someone is waiting on those,
and a 25-million-chunk corpus must not queue them behind itself.

**Lanes.** Every lane is a name, an embedder, a batch size and a concurrency.
The claim transaction stays open across the embed call, so a crashed or
cancelled lane releases its rows and no chunk is embedded twice at once.

| lane | embedder | batch | concurrency |
|------|----------|-------|-------------|
| `local` | the query embedder (ONNX in-process, or `EMBED_ENDPOINT`) | 8 | exactly 1 |
| `remote <url>`, one per `EMBED_INDEX_ENDPOINTS` entry | `HTTPEmbedder` for `EMBED_MODEL`, 120 s timeout | 32 | `EMBED_INDEX_CONCURRENCY` |

The local lane's concurrency is 1 on purpose: the ONNX embedder gates
inference with two slots, one lane goroutine holds at most one, so a query
never waits behind more than one in-flight indexing inference. With no remote
endpoints the local lane is the whole queue — that is the small-install path.
Queries are always embedded locally.

Failures: an unreachable endpoint (`embed.ErrUnreachable`) rolls the batch
back and retries with exponential backoff from 1 s to 60 s, forever. Any other
batch failure retries its rows one at a time; a row that fails alone gets
`embed_error`. If every row of a batch of four or more fails alone, the fault
is taken to be the endpoint's and the batch is backed off and retried instead,
so a broken remote cannot mark a corpus failed. A lane never exits because of
one bad chunk.

**Config.** Both keys are in `configs/search-plugin.ini` (restart required):
`EMBED_INDEX_ENDPOINTS` — comma-separated base URLs, blank by default; and
`EMBED_INDEX_CONCURRENCY` — parallel requests per endpoint, default 2. Remote
endpoints are plain HTTP on a trusted network: no API key or header is sent.

### Parity check

A remote lane embeds a fixed probe set (eight strings: a short question, a Go
function, a markdown paragraph, a table, SQL, prose, a struct and one input of
about 3,500 characters so truncation differences show) with both the query
embedder and its own, before it claims anything, and compares the vectors by
cosine similarity.

- **mean < 0.90** — a different vector space (wrong model, pooling or
  normalization). The lane is **refused**: it logs the measured values and the
  endpoint, reports state `refused` with the reason in `last_error`, and stays
  refused until the plugin restarts.
- **mean ≥ 0.90** — the lane runs; the mean and minimum are logged and shown
  in `search.embed.status` as `parity_mean` / `parity_min`.
- **unreachable** — not a refusal: the check is retried with the same backoff.

How to read the numbers: `cmd/embedserve` runs the plugin's own embedder, so
its mean and minimum are ~1.0. Ollama serves the same weights as a GGUF at a
different quantization with its own truncation, so expect a mean a little
below 1 (that drift is exactly what the number measures; it has not been benchmarked here, so trust your own reading) and a lower minimum,
usually the long input, whose truncation differs from the local 1024-token cut.
A mean near the threshold means the vectors are only loosely comparable;
0.90 is a floor for "the same model", not a target.

### Status and progress

`search.embed.status` returns `pending`, `pending_backfill`, `failed` and per
lane: `name`, `state` (`running`, `waiting`, `backoff`, `refused`),
`parity_mean`, `parity_min`, `embedded` (chunks since start) and `last_error`.
While anything is pending the plugin logs one line every five minutes with the
pending count and the embed rate.

### Setting up a remote lane

With **Ollama** on the GPU machine: `ollama pull
unclemusclez/jina-embeddings-v2-base-code` (the `jina/…` namespace does not
exist, and `ollama pull` exits 0 after failing to find it), then on the search
host set `EMBED_INDEX_ENDPOINTS = http://gpu-box:11434` (and leave `EMBED_MODEL`
at its default). Check `search.embed.status` for the lane's parity.

With **`cmd/embedserve`**: on the remote machine, from `plugins/search`, run
`go run ./cmd/embedserve -model-dir <dir> -addr :8077` (the same ONNX files the
local embedder uses) and set `EMBED_INDEX_ENDPOINTS = http://gpu-box:8077`. The
vectors are byte-identical to the local ones.

## The webcorpus convention

`webcorpus` is the repo id for curated web documentation: an explicit
allowlist of pages (manifest, freshness state, and sync tooling live
with the consumer — garnish `docs/webcorpus.yaml`,
`cmd/webcorpus-sync`), fetched with conditional GETs and pushed whole.
To verify a feature or UX-pattern claim against citable sources, query
with `allowed_repos: ["webcorpus"]` — repo scoping is the pinning
mechanism. Unknown body fields are ignored, so clients may send
forward-compatible hints, but only documented fields take effect.

## Ticket collections

Tickets live in omni's ticket tables, not in a synced repo, so they reach
the index as pushes from mci (`mci ticket-index`, package
`internal/ticketsearch`), one pushed document per ticket section:

- Collection `tickets-<group>`, registered with `allowed_groups:
  [<group>]` — repo scoping is the ACL. The plugin answers the
  collection only to callers in those groups.
- Doc ids `ticket:<id>#c<n>`: `#c0` is always the header (title, enum
  keyword line, description head); later docs are body sections and
  comment batches. Each pushed doc is a whole document to the chunker
  above — mci sections, the plugin chunks.
- `source_type: ticket`. `metadata` is `map[string]string` — non-string
  JSON values fail the unmarshal, so chunk indexes and enums travel
  stringified. Keys: `ticket_id`, `kind`, `component`, `state`, `group`,
  `chunk`, `chunker`, plus scalar side-channel fields. Enums are exact
  filters, never scored prose.
- `search.query` takes no metadata filter (unknown body fields are
  ignored): scope with `allowed_repos`, over-fetch, filter enums
  client-side, and dedupe chunks back to their ticket.
- Freshness: the sync re-pushes everything (hash dedup makes steady
  state cheap), prunes docs for vanished or shrunk tickets via
  `search.delete`, and rebuilds on chunker-version bumps — a
  metadata-only change does not move the content hash, so `unchanged`
  cannot be trusted across versions.

## Measure retrieval, not plumbing

A retrieval suite that tests only plumbing — ranking happens, the score floor excludes, fallbacks work — passes against a corpus that ranks confidently and wrongly. Every search corpus therefore also gets an env-gated live test: it skips when no endpoint is configured, and otherwise queries in sentences a person would write, never in the corpus's own wording. The test reports top-1 and top-3 hit rates and asserts a loose floor; a tight floor fails on noise and gets edited away.

Calibrate score floors against a measured distribution, and write the measurement (corpus, query count, observed scores) in the comment beside the constant. Prefer an absolute floor plus a relative floor, for example 0.6 times the best hit's score, so a strong query keeps only near-best results and a weak query still returns nothing below the absolute floor.

When a query misses, check whether the document's description is written in construction vocabulary — the names of the types, packages and mechanisms that build the thing — rather than the words someone types when they need it. Rewrite the description in the user's words before you tune the floor.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/search/permissions.txt`](../../../../plugins/search/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)). `table` sources add `read` and `subscribe` on their table to it at startup.

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Files & storage](../../files-and-storage.md) — the store pushed trees upload through.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/search"}
filter: {"component": {"_in": ["plugins", "plugins/search"]}}
```

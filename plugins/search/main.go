// Command search is the system-wide search plugin for omni. It registers as
// a reverse-RPC handler with the omni server (ModeExclusive — one instance
// owns all search collections) and provides hybrid semantic + keyword search
// across heterogeneous content sources.
//
// Dense vector search (k-NN) runs in Postgres with pgvector (a halfvec column
// with an HNSW index over its binary quantization); BM25 keyword search runs
// via Postgres tsvector using the 'simple' dictionary so
// technical identifiers like error class names and function names match exactly
// without stemming.
//
// Content reaches the index two ways. A DECLARED SOURCE names a driver that
// the plugin drives itself — it lists what the source should contain, reads
// only what changed, and prunes what disappeared, on a schedule the plugin
// owns. A PUSH is a producer handing over one document; it stays supported for
// content with no addressable origin, but a pusher cannot express deletion or
// completeness, so prefer a source wherever one fits.
//
// Handlers:
//
//	search.repo.register   { repo_id, display_name, base_url, allowed_groups, read_grant? } -> { repo_id, collection }
//	search.repo.delete     { repo_id }                                           -> { ok }
//	search.repo.list       {}                                                    -> { repos: [...] }
//	search.overlap         { repo_id, min_similarity? }                          -> { groups: [{ similarity, figures_differ, passages: [...] }], total, passages, waiting }
//	search.repo.invalidate { repo_id }                                           -> { documents: [doc_id] }; each is indexed in full the next time it is sent
//	search.source.add      { source_id, driver, location, include?, exclude?,
//	                         types?, interval?, display_name?, base_url?,
//	                         allowed_groups? }                                   -> { source_id, collection, syncing }
//	search.source.list     {}                                                    -> { sources: [...] }
//	search.source.sync     { source_id, wait? }                                  -> { source_id, result | syncing }
//	search.source.remove   { source_id, purge? }                                 -> { ok, purged }
//	search.index           { repo_id, doc_id, source_type, content, metadata }  -> { status, chunks }
//	search.delete          { repo_id, doc_id }                                   -> { ok }
//	search.query           { query, allowed_repos?, k?, mode?,
//	                         include?: { results?, summary?, glfm?,
//	                                     content?: "excerpt"|"full" } }          -> { query_id, results?,
//	                                                                                  results_glfm?, summary?,
//	                                                                                  summary_glfm?, summary_error? }
//	search.find            { query, k?, mode?, repos?, summary? }                -> text
//	search.read            { repo_id, doc_id|path, granularity?, symbol?,
//	                         chunk_index? }                                      -> text
//	search.symbols         { symbol, repo_id?, view?, include_unexported? }      -> text
//	search.embed           { texts }                                             -> { model, dims, vectors }
//	search.embed.status    {}                                                    -> { pending, pending_backfill, failed,
//	                                                                                  lanes: [{ name, state, parity_mean?, parity_min?,
//	                                                                                            embedded, last_error? }] }
//	search.map.status      { repos?, path? }                                     -> { built, built_at?, chunks, corpus, changed,
//	                                                                                  building, done, busy?, error? }
//	                       (status and points with rows: true answer the page of the map: see map_rows.go)
//	search.map.build       { repos?, path? }                                     -> as search.map.status
//	search.map.points      { repos?, path?, offset? }                            -> { built_at, total, next, repos, points }
//	search.map.place       { repos?, path?, text }                               -> { x, y, z, radius }
//	search.summarize       { query_id, query?, glfm? }                           -> { summary, source_ids,
//	                                                                                  summary_glfm?, sources? }
//	search.get             { repo_id, doc_id|path,
//	                         granularity?: "file"|"decl"|"chunk",
//	                         symbol?, chunk_index?, glfm? }                      -> { content, start_line, end_line, glfm? }
//	search.symbol          { symbol, repo_id?, view?: "struct"|"decl"|"list",
//	                         include_unexported?, glfm? }                        -> { matches: [...] }
//
// GLFM output (results_glfm, summary_glfm, glfm) is the document text
// format specified in the glimmer knowledge base at docs/kb/glfm.md. This
// plugin is its single producer; consumers display it verbatim.
//
// Drivers:
//
//	folder — location.path; a directory tree on the machine running the plugin.
//	         Swept on an interval (default 5m).
//	table  — location.table; one document per row of an opted-in @scoped table
//	         (searchable, non-hidden text columns), visible only to members of the
//	         row's group. Synced per row on the table's events; hourly sweep backstop.
//	git    — location.handler (default "git"), .worktree, .subpath; a repository
//	         served by the git plugin, reached through the server's proxy so no
//	         second clone or deploy key is needed. Synced on git.changed.
//
// Configuration comes from /etc/omni/search-plugin.ini (production) or
// configs/search-plugin.ini (dev fallback), read directly — never from the
// environment. The LLM_API_KEY secret lives in the plugin's own secrets file,
// /etc/omni/search-plugin.secrets (0600; configs/search-plugin.secrets in
// dev); the ini's peer-auth database default carries no password and needs
// no secret.
//
// Ini keys (all non-secret keys come ONLY from the ini file; the environment
// is IGNORED for them — edit configs/search-plugin.ini, not the environment):
//
//	SEARCH_SOURCES  — comma-separated source declarations, "[id=]driver:location[;k=v]",
//	                  e.g. "folder:/srv/checkouts/glimmer, git:docs/kb". Authoritative
//	                  for the sources it names: a deleted entry drops that source and
//	                  its documents on the next start. Sources added through
//	                  search.source.add are never touched by it.
//	SEARCH_KB_ROOTS — comma-separated checkout roots whose docs/kb trees are
//	                  indexed automatically: every immediate subdirectory with
//	                  a docs/kb directory becomes a kb-<name> folder source,
//	                  markdown only. A tree already covered by a SEARCH_SOURCES
//	                  folder entry is skipped (no double indexing); a tree
//	                  that disappears is dropped with its documents, like a
//	                  removed SEARCH_SOURCES line. Unlistable roots are
//	                  skipped, so dev paths in a shared config don't fail
//	                  startup elsewhere. Empty disables the scan.
//	SEARCH_DATABASE_URL — postgres:// connection string (ini peer-auth default:
//	                      postgres:///omni_search?host=/var/run/postgresql&user=omni-search;
//	                      dev fallback: postgres://postgres:postgres@localhost/omni_search?sslmode=disable;
//	                      under `omni dev --all` the supervisor passes --project and
//	                      the fallback database is per project, omni_<project>_search,
//	                      so two servers never share tables. A URL set here is used
//	                      as written).
//	                      A passworded role's password is the PGPASSWORD secret,
//	                      never part of the ini URL.
//	                      The database is created automatically if it does not exist.
//	OMNI_ENDPOINT   — omni server HTTP endpoint (default: http://localhost:8080/query)
//	EMBED_MODEL_DIR — path to jina-embeddings-v2-base-code ONNX files
//	                  (model_quantized.onnx + tokenizer.json, from
//	                  https://huggingface.co/jinaai/jina-embeddings-v2-base-code).
//	                  This is the intended way to embed: inference runs in-process
//	                  on the CPU, with no network call and no second service to
//	                  keep in step. Needs a cgo build and the ONNX Runtime shared
//	                  library (ORT_LIB_PATH overrides the search for it). Takes
//	                  priority over EMBED_ENDPOINT.
//	ORT_LIB_PATH    — ONNX Runtime shared library path (default: the standard
//	                  locations).
//	EMBED_ENDPOINT  — OpenAI-compatible embeddings base URL, used only when
//	                  EMBED_MODEL_DIR is unset (default: http://localhost:11434)
//	EMBED_MODEL     — model name passed to EMBED_ENDPOINT; default:
//	                  unclemusclez/jina-embeddings-v2-base-code (768-dim). It must
//	                  be the same weights the in-process path runs, or the two
//	                  transports write vectors that cannot be compared. Note that
//	                  `ollama pull` prints its failure and still exits 0, so a
//	                  misspelled model here fails silently at pull time and only
//	                  shows up as unusable relevance.
//	EMBED_INDEX_ENDPOINTS     — comma-separated remote embedders that take the indexing
//	                  backlog (blank: the local lane does it all); parity-checked
//	                  against the local embedder before they claim anything.
//	EMBED_INDEX_CONCURRENCY   — parallel requests per remote endpoint (default 2)
//	LLM_ENDPOINT               — OpenAI-compatible endpoint (summarize disabled when unset)
//	LLM_MODEL                  — model identifier (default: claude-haiku-4-5-20251001)
//	LLM_API_KEY                — LLM API key (SECRET: secrets file only, never the ini)
//	LLM_INPUT_PRICE_PER_MILLION  — USD per million prompt tokens (default: 0 = no cost tracking)
//	LLM_OUTPUT_PRICE_PER_MILLION — USD per million completion tokens (default: 0)
//	CACHE_QUERY_TTL            — query cache TTL as a Go duration (default: 5m)
//	CACHE_QUERY_MAX            — query cache max entries (default: 200)
//	SEARCH_SYNC_WORKERS — documents one sweep reads+indexes concurrently
//	                  (default: min(8, NumCPU)). Raise it when sweeps are
//	                  I/O-bound (a /mnt/c folder source under WSL); each worker
//	                  in flight is one batched ONNX inference.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // plugin.Window.Time, on a host without zones

	"example.com/omni-plugin-search/internal/cache"
	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/embed"
	"example.com/omni-plugin-search/internal/embedqueue"
	"example.com/omni-plugin-search/internal/llm"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni-plugin-search/internal/source"
	"example.com/omni/plugin"
)

// The plugin's manifest, built in because its package installs the program alone:
// what it asks to be granted, and the roles a tenant gets.
var (
	//go:embed permissions.txt
	permissionsTxt []byte
	//go:embed roles.txt
	rolesTxt []byte
)

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	projectName = plugin.ProjectFromArgs(os.Args[1:])

	// Non-secret config first: ini file or hardcoded dev defaults.
	// The LLM secret comes from the plugin's secrets file; the environment
	// is ignored.
	cfg, secrets := loadSearchConfig()

	creds, err := plugin.Connect("search-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, secrets, os.Args[1:]))
	if err != nil {
		log.Fatalf("search plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("search plugin: %v", err)
	}
	p.Name = "search"
	// Announced at registration and recorded on the Plugins row: permissions.txt
	// is what this plugin needs beyond its own fragment tables, granted when an
	// operator approves the AccessRequests ticket the server files for it.
	// roles.txt holds the tenant roles, instantiated per group when the operator
	// enables the module for it; never at root.
	if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
		log.Fatalf("search plugin: %v", err)
	}
	p.HandlerMode = plugin.ModeExclusive
	declareErr := declareConfig(p, cfg)

	dbURL := cfg.DatabaseURL

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A missing schema file is a configuration fault (wrong working
	// directory, undeployed ini) — it never fixes itself, so register
	// dark with the reason instead of crash-looping where nobody sees it.
	if declareErr != nil {
		log.Printf("search plugin: config schema: %v — registering as unconfigured", declareErr)
		if rerr := p.RunUnconfigured(ctx, "config schema: %v", declareErr); rerr != nil && rerr != context.Canceled {
			log.Fatalf("search plugin: %v", rerr)
		}
		return
	}

	// PostgreSQL — auto-creates database + applies migrations (including
	// search_chunks with GIN tsvector index).
	log.Printf("search plugin: connecting to database …")
	database, err := db.Open(ctx, dbURL)
	if err != nil {
		if errors.Is(err, db.ErrVectorExtension) {
			// Never fixes itself: register dark with the reason instead of
			// crash-looping where nobody sees it.
			log.Printf("search plugin: database: %v — registering as unconfigured", err)
			if rerr := p.RunUnconfigured(ctx, "%v", err); rerr != nil && rerr != context.Canceled {
				log.Fatalf("search plugin: %v", rerr)
			}
			return
		}
		log.Fatalf("search plugin: database: %v", err)
	}
	defer database.Close()
	log.Printf("search plugin: database ready")

	pgClient := search.NewPGClient(database.Pool())

	// Embedder: ONNX in-process when a model directory is configured, which is
	// the intended deployment; otherwise HTTP to an OpenAI-compatible endpoint.
	// embedModel names the weights, not the transport — both paths below run
	// the same model, and search.embed stamps its vectors with this so a client
	// can tell whether its own corpus is comparable. It is reported CANONICALLY
	// (namespace and tag stripped), so the stamp survives the same weights being
	// fetched under a different registry name.
	//
	// The HTTP default names a repo that actually resolves: "jina/…" is not a
	// real Ollama namespace, and because `ollama pull` prints "manifest: file
	// does not exist" and then exits 0, the previous default failed invisibly
	// and left the plugin unable to embed at all.
	embedModel := cfg.EmbedModel
	embedder, embedDesc, err := buildAndProbeEmbedder(cfg)
	if err != nil {
		if errors.Is(err, embed.ErrMisconfigured) {
			// A fault that will never fix itself (an endpoint that
			// answers but cannot embed, a model directory that will
			// not load): register dark with the reason instead of
			// crash-looping where nobody sees it.
			log.Printf("search plugin: embedder: %v — registering as unconfigured", err)
			if rerr := p.RunUnconfigured(ctx, "%v", err); rerr != nil && rerr != context.Canceled {
				log.Fatalf("search plugin: %v", rerr)
			}
			return
		}
		// Operational (connection refused, DNS, timeout): the endpoint
		// may come up on its own. Exit non-zero so the supervisor
		// retries, per RunUnconfigured's doc.
		log.Fatalf("search plugin: embedder unreachable: %v", err)
	}
	log.Printf("search plugin: embedder ready (%s)", embedDesc)

	llmClient := llm.New(llm.Config{
		Endpoint:              cfg.LLMEndpoint,
		Model:                 cfg.LLMModel,
		APIKey:                cfg.LLMAPIKey,
		InputPricePerMillion:  cfg.LLMInputPrice,
		OutputPricePerMillion: cfg.LLMOutputPrice,
	})

	cacheTTL := cfg.CacheTTL
	cacheMax := cfg.CacheMax
	qc, stopCache := cache.New(cacheMax, cacheTTL, 60*time.Second)
	defer stopCache()

	srv := &server{
		db:            database,
		pgSearch:      pgClient,
		queryEmbedder: embedder,
		embedModel:    embedModel,
		llm:           llmClient,
		qcache:        newQueryIDStore(qc),
		rootCtx:       ctx,
	}

	// The embedding queue: indexing writes chunks without vectors and these
	// lanes fill them in. Started before sources so a restart resumes the
	// backlog at once.
	srv.queue = embedqueue.New(database.Pool(), buildLanes(cfg, embedder)...)
	go srv.queue.Run(ctx)

	srv.mayInvoke = p.Client.CallerMayInvoke
	srv.plugin = p // give server a ref so summarize can report AI spend

	// Sources: the plugin pulls its own content on a schedule it owns. The
	// caller reaches sibling plugins (the git driver's git.readdir/git.read)
	// through the server's proxy with this plugin's own key.
	pluginCall, err := newPluginCaller(p.Client)
	if err != nil {
		log.Fatalf("search plugin: %v", err)
	}
	dslFetch, err := newDSLFetcher(p.Client)
	if err != nil {
		log.Fatalf("search plugin: %v", err)
	}
	srv.sources = source.NewManager(database, srv, source.Deps{
		Call:  pluginCall,
		Query: p.Query,
		DSL:   dslFetch,
	}, cfg.SyncWorkers)
	// One event stream per table source, on its own subscription: a single
	// refused subject would refuse a combined subscription for everyone.
	srv.sources.SetSubscribe(func(ctx context.Context, field string,
		onItem func(context.Context, string), onReconnect func(context.Context)) {
		sub := plugin.NewSubscriber(p.Client)
		sub.Field = field
		sub.OnReconnect = onReconnect
		_ = sub.Run(ctx, func(ctx context.Context, ev plugin.Event) error {
			if p.Dedup.Seen(ev) {
				return nil
			}
			onItem(ctx, ev.ResourceID)
			return nil
		})
	})

	// Runs before any sync so a format or model change invalidates the
	// corpus first and the very next sweep rebuilds it. Fatal on failure:
	// carrying on would serve results from vectors the current embedder
	// cannot produce, which reads as silently broken relevance.
	if err := srv.ensureIndexFormat(ctx); err != nil {
		log.Fatalf("search plugin: index format: %v", err)
	}

	// SEARCH_SOURCES is authoritative for the sources it names, and
	// SEARCH_KB_ROOTS for the kb trees it finds: converge creates them and
	// drops the ones that are gone. A malformed value is fatal — starting
	// up while silently ignoring the operator's declaration would serve a
	// corpus nobody asked for.
	if err := srv.convergeSources(ctx, cfg.SourcesRaw, cfg.KBRootsRaw); err != nil {
		log.Fatalf("search plugin: converge sources: %v", err)
	}

	// Table sources need read and subscribe on their table: add them to the
	// manifest the server turns into an operator access request. This is the
	// last point before p.Run announces it.
	if specs, err := database.ListSpecs(ctx); err != nil {
		log.Printf("search plugin: table permissions: %v", err)
	} else {
		p.Permissions = tableGrants(p.Permissions, specs)
		srv.declaredTables = map[string]bool{}
		for _, spec := range specs {
			if spec.Driver == source.DriverTable {
				srv.declaredTables[strings.ToLower(spec.Location["table"])] = true
			}
		}
	}

	p.Handle("search.repo.register", srv.repoRegister)
	p.Handle("search.repo.delete", srv.repoDelete)
	p.Handle("search.repo.list", srv.repoList)
	p.Handle("search.repo.invalidate", srv.repoInvalidate)
	p.Handle("search.overlap", srv.overlap)
	p.Handle("search.source.add", srv.sourceAdd)
	p.Handle("search.source.list", srv.sourceList)
	p.Handle("search.source.sync", srv.sourceSync)
	p.Handle("search.source.remove", srv.sourceRemove)
	p.Handle("search.index", srv.index)
	p.Handle("search.delete", srv.delete)
	// search.query stays a plain RPC for programs (mci, garnish, the
	// wiki plugin). Models reach the same retrieval through the
	// search.find, search.read and search.symbols text tools below
	// (omni's MCP lists them as search_find, search_read and
	// search_symbols).
	p.Handle("search.query", srv.query)
	registerSearchTools(p, srv)
	p.Handle("search.embed", srv.embed)
	p.Handle("search.embed.status", srv.embedStatus)
	p.Handle("search.map.status", srv.mapStatus)
	p.Handle("search.map.build", srv.mapBuild)
	p.Handle("search.map.points", srv.mapPoints)
	p.Handle("search.map.place", srv.mapPlace)
	p.Handle("search.summarize", srv.summarize)
	p.Handle("search.answer", srv.answerQuestion)
	p.Handle("search.answer.rules", srv.answerRules)
	p.Handle("search.get", srv.get)
	p.Handle("search.symbol", srv.symbol)
	// Served glimmer views: the card file lives in cards/
	// (search.glimmer.go — a real glimmer file), loaded directly by
	// garnish's folder loader as the plugins page card view, and served
	// over search.views.describe everywhere else. Display-only
	// (registration-row push scope), so the view needs no data plumbing
	// beyond the file itself.
	p.Handle("search.views.describe", serveSearchViews)
	p.OnEvent("fileAclsEvents", nil, srv.handleAclChanged)
	p.OnEvent("fileAclsEvents", nil, srv.handleAclChanged)

	// Drivers that can say when their content changed drive their own syncs;
	// their interval sweep stays on as a backstop for a missed event.
	p.OnEventTypes(source.AllWatchEvents(), func(_ context.Context, ev plugin.Event) error {
		srv.sources.SyncEvent(ctx, ev.EventType)
		return nil
	})

	// Sources start syncing before the websocket connects: the first index of
	// a large repo takes minutes, and there is no reason to serve empty
	// results for that long when the content is already reachable.
	go srv.sources.Run(ctx)

	log.Printf("search plugin: connecting to %s (%s)", creds.Endpoint, configDescribe(cfg))
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("search plugin: %v", err)
	}
}

// buildAndProbeEmbedder builds the configured embedder (ONNX in-process when
// EMBED_MODEL_DIR is set, else HTTP) and probes it before any handler is
// registered. On success it returns the embedder and a one-line describe
// string naming the transport, the endpoint or directory, and the served
// width. On failure the error wraps embed.ErrMisconfigured (register
// unconfigured — the message names the endpoint or directory) or
// embed.ErrUnreachable (exit non-zero so the supervisor retries).
func buildAndProbeEmbedder(cfg Config) (embed.Embedder, string, error) {
	if dir := cfg.EmbedModelDir; dir != "" {
		// An operator named this directory explicitly; if the model
		// will not load from it, restarting changes nothing.
		e, err := embed.NewONNXEmbedder(dir, cfg.ORTLibPath)
		if err != nil {
			return nil, "", fmt.Errorf("EMBED_MODEL_DIR=%s: %w: %w", dir, embed.ErrMisconfigured, err)
		}
		if err := embed.Probe(e); err != nil {
			return nil, "", fmt.Errorf("EMBED_MODEL_DIR=%s: %w", dir, err)
		}
		return e, fmt.Sprintf("onnx dir=%s width=%d", dir, embed.Dims), nil
	}
	ep := cfg.EmbedEndpoint
	// The default model is the same weights the in-process path runs, so
	// switching between EMBED_MODEL_DIR and EMBED_ENDPOINT never silently
	// mixes vector spaces. Prefer EMBED_MODEL_DIR: it needs no second
	// service, and cmd/embedserve exists for callers who want this endpoint
	// backed by these exact weights.
	e := embed.NewHTTPEmbedder(ep, cfg.EmbedModel)
	if err := embed.Probe(e); err != nil {
		return nil, "", fmt.Errorf("EMBED_ENDPOINT=%s EMBED_MODEL=%s: %w", ep, cfg.EmbedModel, err)
	}
	return e, fmt.Sprintf("http endpoint=%s model=%q width=%d", ep, cfg.EmbedModel, embed.Dims), nil
}

// Lane shapes. The local lane's batch matches the in-process embedder's own
// batching; a remote endpoint takes bigger requests and gets longer to answer.
const (
	localLaneBatch    = 8
	remoteLaneBatch   = 32
	remoteLaneTimeout = 120 * time.Second
)

// buildLanes returns the embedding queue's lanes: the LOCAL lane over the
// query embedder, plus one REMOTE lane per EMBED_INDEX_ENDPOINTS URL.
//
// **invariant:** the local lane has Concurrency exactly 1. The in-process
// embedder gates inference with embedSem (two slots); one lane goroutine holds
// at most one of them, so a query's Embed never waits behind more than one
// in-flight indexing inference.
//
// **invariant:** a remote lane's Reference is the query embedder: it must
// prove it produces the same vector space before it claims a chunk.
func buildLanes(cfg Config, query embed.Embedder) []embedqueue.Lane {
	lanes := []embedqueue.Lane{{
		Name: "local", Embedder: query, Batch: localLaneBatch, Concurrency: 1,
	}}
	for _, url := range cfg.EmbedIndexEndpoints {
		e := embed.NewHTTPEmbedderTimeout(url, cfg.EmbedModel, remoteLaneTimeout)
		lanes = append(lanes, embedqueue.Lane{
			Name: "remote " + e.Endpoint(), Endpoint: e.Endpoint(), Embedder: e,
			Batch: remoteLaneBatch, Concurrency: cfg.EmbedIndexConcurrency,
			Reference: query,
		})
	}
	return lanes
}

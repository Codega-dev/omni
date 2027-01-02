package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-search/internal/cache"
	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/embed"
	"example.com/omni-plugin-search/internal/embedqueue"
	"example.com/omni-plugin-search/internal/glfm"
	"example.com/omni-plugin-search/internal/llm"
	"example.com/omni-plugin-search/internal/pipeline"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni-plugin-search/internal/source"
	"example.com/omni/plugin"
	"github.com/jackc/pgx/v5"
)

// addAISpendMutation inserts one row into omni's aicalls table so the
// server can accumulate the caller's monthly AI spend for quota tracking.
// It fires asynchronously — a failure is logged but does not affect the
// caller's response. group_id is the server-vouched billing group from
// the request envelope (empty stamps NULL: excluded from group sums).
const addAISpendMutation = `
mutation($userId: UUID!, $groupId: UUID, $amountCents: Int!) {
    createAiCalls(input: { user_id: $userId, group_id: $groupId, amount_cents: $amountCents }) { id }
}`

// server holds the shared components every handler uses.
//
// **invariant:** all fields except plugin and sources are non-nil after
// construction in main; both are set immediately after and before any handler
// is called.
// **invariant:** rootCtx outlives every request context, so work a handler
// starts and does not wait for (a source sync) is not cancelled when the
// handler returns.
type server struct {
	db       *db.DB
	pgSearch *search.PGClient
	// queryEmbedder is the QUERY role: the one embedder search.query and
	// search.embed use, and nothing else. Indexing never calls it directly;
	// the local lane of queue wraps it (see main), the remote lanes are other
	// embedders entirely.
	queryEmbedder embed.Embedder
	// queue is the embedding queue indexDocument wakes. May be nil (tests
	// that never drain), which Wake tolerates.
	queue *embedqueue.Queue
	// embedModel names the model behind queryEmbedder, so search.embed can stamp
	// its vectors. It names the MODEL, not the transport: the ONNX and HTTP
	// paths run the same weights on purpose, and a caller comparing stamps is
	// asking "is this the same vector space", not "how did you compute it".
	embedModel string
	llm        *llm.Client
	qcache     *QueryIDStore
	plugin     *plugin.Plugin // for reporting AI spend back to omni
	// mayInvoke asks omni whether the caller may invoke a handler for a group
	// (visibility.go); main sets Client.CallerMayInvoke. Nil means nobody may.
	mayInvoke func(ctx context.Context, handler, groupID string) (bool, error)
	sources   *source.Manager
	rootCtx   context.Context

	// declaredTables are the lowercased table names the startup manifest
	// asked read and subscribe on.
	tablesMu       sync.Mutex
	declaredTables map[string]bool

	maps mapBuilds
}

// QueryIDStore wraps the cache and generates monotonically increasing query IDs.
//
// **invariant:** qc is non-nil after construction.
type QueryIDStore struct {
	mu  sync.Mutex
	seq uint64
	qc  *cache.QueryCache
}

func newQueryIDStore(qc *cache.QueryCache) *QueryIDStore {
	return &QueryIDStore{qc: qc}
}

func (s *QueryIDStore) store(entry cache.QueryEntry) string {
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("qry-%016x", s.seq)
	s.mu.Unlock()
	s.qc.Set(id, entry)
	return id
}

func (s *QueryIDStore) get(id string) (cache.QueryEntry, bool) {
	return s.qc.Get(id)
}

// ---- search.repo.register ---------------------------------------------------

func (s *server) repoRegister(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID        string   `json:"repo_id"`
		DisplayName   string   `json:"display_name"`
		BaseURL       string   `json:"base_url"`
		AllowedGroups []string `json:"allowed_groups"`
		// ReadGrant, when given, says who sees the repo in place of
		// AllowedGroups: whoever may invoke Handler for the group.
		ReadGrant *struct {
			Handler string `json:"handler"`
			GroupID string `json:"group_id"`
		} `json:"read_grant"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.RepoID == "" {
		return nil, fmt.Errorf("repo_id is required")
	}
	var readHandler, readGroup string
	if g := req.ReadGrant; g != nil {
		if g.Handler == "" || g.GroupID == "" {
			return nil, fmt.Errorf("read_grant needs a handler and a group_id")
		}
		readHandler, readGroup = g.Handler, g.GroupID
	}
	callerID, _ := plugin.IdentityFromContext(ctx)
	collectionName, err := s.ensureRepo(ctx, db.Repo{
		RepoID:        req.RepoID,
		DisplayName:   req.DisplayName,
		BaseURL:       req.BaseURL,
		AllowedGroups: req.AllowedGroups,
		ReadHandler:   readHandler,
		ReadGroup:     readGroup,
		OwnerUserID:   callerID.UserID,
	})
	if err != nil {
		return nil, err
	}
	return jsonOK(map[string]any{"repo_id": req.RepoID, "collection": collectionName})
}

// ensureRepo registers a repo, idempotently. The returned collection name is
// a stable label (the index_name column): vectors live in search_chunks, not
// in a per-repo collection.
func (s *server) ensureRepo(ctx context.Context, r db.Repo) (string, error) {
	r.IndexName = collectionNameFor(r.RepoID)
	r.BaseURL = strings.TrimRight(r.BaseURL, "/")
	if err := s.db.InsertRepo(ctx, r); err != nil {
		return "", fmt.Errorf("register repo: %w", err)
	}
	return r.IndexName, nil
}

// ---- search.repo.delete -----------------------------------------------------

func (s *server) repoDelete(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID string `json:"repo_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.RepoID == "" {
		return nil, fmt.Errorf("repo_id is required")
	}
	if _, err := s.db.GetRepo(ctx, req.RepoID); err != nil {
		return nil, err
	}
	// Deleting the repo record cascades through search_documents → search_chunks,
	// which carry the vectors.
	if err := s.db.DeleteRepo(ctx, req.RepoID); err != nil {
		return nil, fmt.Errorf("delete repo record: %w", err)
	}
	return jsonOK(map[string]any{"ok": true})
}

// ---- search.repo.list -------------------------------------------------------

func (s *server) repoList(ctx context.Context, body []byte) ([]byte, error) {
	sees := s.seer(ctx)

	repos, err := s.db.ListRepos(ctx)
	if err != nil {
		return nil, err
	}

	type repoView struct {
		RepoID      string `json:"repo_id"`
		DisplayName string `json:"display_name"`
		BaseURL     string `json:"base_url"`
	}
	var visible []repoView
	for _, r := range repos {
		if !sees(r) {
			continue
		}
		visible = append(visible, repoView{
			RepoID:      r.RepoID,
			DisplayName: r.DisplayName,
			BaseURL:     r.BaseURL,
		})
	}
	return jsonOK(map[string]any{"repos": visible})
}

// ---- search.index -----------------------------------------------------------

// indexRequest is one document to index. Both entry points build it: the
// search.index handler for pushed content, and a source sync for content the
// plugin pulled itself. Everything below this point is shared, so a source
// and a push land in the index by exactly the same route.
type indexRequest struct {
	RepoID        string
	DocID         string
	SourceType    string
	Context       string
	Content       string
	Path          string
	Filename      string
	FolderID      string
	DocPrincipals []string
	SourceVersion string
	ModifiedAt    time.Time
	// FromSweep is set by IndexDoc: the request came from a source sweep, not
	// a push. Only a sweep's new documents are embedding-queue backfill.
	FromSweep bool
}

func (s *server) index(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID             string            `json:"repo_id"`
		DocID              string            `json:"doc_id"`
		SourceType         string            `json:"source_type"`
		ContextDescription string            `json:"context_description"`
		Content            string            `json:"content"`
		Metadata           map[string]string `json:"metadata"`
		FolderID           string            `json:"folder_id"`      // Folders.id of the containing folder; empty = root
		DocPrincipals      []string          `json:"doc_principals"` // principals with ≥ view access; empty = inherits repo visibility
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.RepoID == "" || req.DocID == "" {
		return nil, fmt.Errorf("repo_id and doc_id are required")
	}

	docPath := req.Metadata["path"]
	if docPath == "" {
		docPath = req.DocID
	}
	modifiedAt := time.Now()
	if ts := req.Metadata["modified_at"]; ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			modifiedAt = t
		}
	}

	status, chunks, err := s.indexDocument(ctx, indexRequest{
		RepoID:        req.RepoID,
		DocID:         req.DocID,
		SourceType:    req.SourceType,
		Context:       req.ContextDescription,
		Content:       req.Content,
		Path:          docPath,
		Filename:      req.Metadata["filename"],
		FolderID:      req.FolderID,
		DocPrincipals: req.DocPrincipals,
		ModifiedAt:    modifiedAt,
	})
	if err != nil {
		return nil, err
	}
	return jsonOK(map[string]any{"status": status, "chunks": chunks})
}

// indexDocument parses, chunks and writes one document to Postgres, replacing
// whatever was previously indexed under the same id. It never embeds: each
// chunk is written with a NULL embedding and its embed_input, which makes it
// an embedding-queue entry (see internal/embedqueue) — keyword-searchable now,
// semantic once a lane fills the vector in.
//
// **invariant:** indexDocument makes no embedder call.
func (s *server) indexDocument(ctx context.Context, req indexRequest) (status string, chunkCount int, err error) {
	// Postgres TEXT columns reject invalid UTF-8, and source files occasionally
	// carry stray Windows-1252 bytes or deliberately malformed sequences
	// (encoding-test fixtures). Sanitize once here — the shared entry point for
	// push and sweep indexing — so the chunker, embedder, and the store all
	// see the same valid text. The hash is computed over the sanitized form,
	// which is what everything downstream stores.
	req.Content = strings.ToValidUTF8(req.Content, "�")
	hash := contentHash(req.Context, req.Content)
	existing, err := s.db.GetDoc(ctx, req.RepoID, req.DocID)
	isNew := errors.Is(err, pgx.ErrNoRows) || (err == nil && existing.ContentHash == "")
	if err == nil && existing.ContentHash == hash {
		if err := s.refreshUnchanged(ctx, existing, req); err != nil {
			return "", 0, err
		}
		return "unchanged", existing.ChunkCount, nil
	}

	if _, err := s.db.GetRepo(ctx, req.RepoID); err != nil {
		return "", 0, fmt.Errorf("unknown repo %q: %w", req.RepoID, err)
	}

	parser := pipeline.Lookup(req.SourceType)
	sections := parser.Parse([]byte(req.Content))
	chunks := pipeline.Chunkify(sections, req.Context, req.SourceType)
	if len(chunks) == 0 {
		return "empty", 0, nil
	}

	// Backfill only for a sweep's new (or format-invalidated) document: a push
	// or an edit is someone waiting on the result and goes ahead of the bulk.
	backfill := req.FromSweep && isNew

	docPath := req.Path
	if docPath == "" {
		docPath = req.DocID
	}
	filename := req.Filename
	if filename == "" {
		filename = path.Base(docPath)
	}
	modifiedAt := req.ModifiedAt
	if modifiedAt.IsZero() {
		modifiedAt = time.Now()
	}

	docs := make([]search.IndexDoc, len(chunks))
	for i, c := range chunks {
		docs[i] = search.IndexDoc{
			RepoID:         req.RepoID,
			DocID:          req.DocID,
			SourceType:     req.SourceType,
			SectionTitle:   c.SectionTitle,
			SectionParents: c.SectionParents,
			SectionAnchor:  c.SectionAnchor,
			SectionLevel:   c.SectionLevel,
			ChunkIndex:     c.ChunkIndex,
			Filename:       filename,
			Path:           docPath,
			FolderID:       req.FolderID,
			DocPrincipals:  req.DocPrincipals,
			ModifiedAt:     modifiedAt,
			Content:        c.Content,
			EmbedInput:     c.EmbedInput,
			Backfill:       backfill,
			StartLine:      c.StartLine,
			EndLine:        c.EndLine,
			Kind:           c.Kind,
			Symbol:         c.Symbol,
			Receiver:       c.Receiver,
			Keywords:       pipeline.CodeKeywords(c.SectionTitle, c.Symbol, c.Receiver),
		}
	}

	// One transaction: the document record (with its final hash), the old
	// chunks' deletion and the new chunks, queued for embedding. Any failure
	// rolls back and leaves the previous version intact, so a document row
	// never claims a version whose chunks or vectors are missing.
	if err := s.pgSearch.ReplaceDocument(ctx, db.DocRecord{
		RepoID:        req.RepoID,
		DocID:         req.DocID,
		SourceType:    req.SourceType,
		ContentHash:   hash,
		ChunkCount:    len(chunks),
		FolderID:      req.FolderID,
		DocPrincipals: req.DocPrincipals,
		SourceVersion: req.SourceVersion,
		Content:       req.Content,
	}, docs, nil); err != nil {
		return "", 0, fmt.Errorf("index: %w", err)
	}
	s.queue.Wake()
	return "indexed", len(chunks), nil
}

// docMetaStore is the part of the database refreshUnchanged writes.
type docMetaStore interface {
	UpdateDocSourceVersion(ctx context.Context, repoID, docID, version string) error
	UpdateDocPrincipals(ctx context.Context, repoID, docID string, principals []string) error
}

// refreshUnchanged records what moved without the content: the new change
// token (or a touched file would be re-read on every sweep) and the document
// principals. The principals matter for visibility: a table row moved to
// another group keeps its text, and must stop being visible to the old group.
// Principals are read from the document row at query time, so this one write
// is the whole change.
func (s *server) refreshUnchanged(ctx context.Context, existing db.DocRecord, req indexRequest) error {
	return refreshUnchangedDoc(ctx, s.db, existing, req)
}

// refreshUnchangedDoc is refreshUnchanged over an interface, so the rule is
// testable without a database.
func refreshUnchangedDoc(ctx context.Context, store docMetaStore, existing db.DocRecord, req indexRequest) error {
	if req.SourceVersion != "" && existing.SourceVersion != req.SourceVersion {
		if err := store.UpdateDocSourceVersion(ctx, req.RepoID, req.DocID, req.SourceVersion); err != nil {
			return fmt.Errorf("record doc version: %w", err)
		}
	}
	if !samePrincipals(existing.DocPrincipals, req.DocPrincipals) {
		if err := store.UpdateDocPrincipals(ctx, req.RepoID, req.DocID, req.DocPrincipals); err != nil {
			return fmt.Errorf("record doc principals: %w", err)
		}
	}
	return nil
}

// samePrincipals reports whether two principal lists hold the same set.
func samePrincipals(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]int, len(a))
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
		if m[x] < 0 {
			return false
		}
	}
	return true
}

// ---- search.delete ----------------------------------------------------------

func (s *server) delete(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID string `json:"repo_id"`
		DocID  string `json:"doc_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.RepoID == "" || req.DocID == "" {
		return nil, fmt.Errorf("repo_id and doc_id are required")
	}
	if err := s.deleteDocument(ctx, req.RepoID, req.DocID); err != nil {
		return nil, err
	}
	return jsonOK(map[string]any{"ok": true})
}

// deleteDocument removes one document. Its chunks, with their vectors,
// cascade. Shared by the search.delete handler and by a source sync's prune
// pass.
func (s *server) deleteDocument(ctx context.Context, repoID, docID string) error {
	if err := s.db.DeleteDoc(ctx, repoID, docID); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}

// ---- search.query -----------------------------------------------------------

// queryInclude selects what a query response carries. Every field is
// optional and the zero value reproduces the original behaviour — results
// only, excerpts only, no GLFM — so a caller written against the earlier
// API is unaffected.
type queryInclude struct {
	// Results, when false, drops the per-hit list from the response. Only
	// meaningful together with Summary: it asks for the answer without the
	// evidence. Defaults to true; use the accessor, not the field.
	Results *bool `json:"results"`
	// Summary runs the same LLM path search.summarize does, in this call,
	// over the chunks just retrieved. Doing it here sidesteps the cache TTL
	// that a follow-up summarize call can miss.
	Summary bool `json:"summary"`
	// GLFM adds results_glfm / summary_glfm: the response rendered as the
	// document text every surface displays.
	GLFM bool `json:"glfm"`
	// Content selects how much of each chunk comes back: "excerpt" (the
	// default 300-character cut) or "full" (the whole chunk).
	Content string `json:"content"`
}

// wantResults reports whether the hit list belongs in the response.
func (q queryInclude) wantResults() bool { return q.Results == nil || *q.Results }

// wantFullContent reports whether hits carry their whole chunk text.
func (q queryInclude) wantFullContent() bool { return q.Content == "full" }

// retrieval is what one search looks for and where.
type retrieval struct {
	query string
	repos []string // of those the caller may see; empty is all of them
	docs  search.DocFilter
	k     int    // 0 is 10
	mode  string // one of validModes; "" is hybrid
}

// retrieve runs one search as the caller: the passages, the best first, and the
// repositories searched, by id. No repository means there is none the caller may see.
func (s *server) retrieve(ctx context.Context, req retrieval) ([]search.KNNResult, map[string]db.Repo, error) {
	if req.k <= 0 {
		req.k = 10
	}
	if req.mode == "" {
		req.mode = "hybrid"
	}
	// Both dispatch switches below are exhaustive over these four and have no
	// default, so an unrecognised mode used to skip every branch and return an
	// empty result set with no error — indistinguishable from "nothing matched".
	if !validModes[req.mode] {
		return nil, nil, fmt.Errorf("query: unknown mode %q; want one of hybrid, semantic, text, filename", req.mode)
	}

	callerID, hasID := plugin.IdentityFromContext(ctx)
	cPrincipals := callerPrincipals(callerID, hasID)
	sees := s.seer(ctx)

	var repos []db.Repo
	if len(req.repos) > 0 {
		for _, rid := range req.repos {
			r, err := s.db.GetRepo(ctx, rid)
			if err != nil {
				continue
			}
			if sees(r) {
				repos = append(repos, r)
			}
		}
	} else {
		all, err := s.db.ListRepos(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range all {
			if sees(r) {
				repos = append(repos, r)
			}
		}
	}
	if len(repos) == 0 {
		return nil, nil, nil
	}

	repoIDs := make([]string, len(repos))
	for i, r := range repos {
		repoIDs[i] = r.RepoID
	}

	// Embed once for any mode that needs the query vector.
	var queryVec []float32
	if req.mode == "hybrid" || req.mode == "semantic" {
		vecs, err := s.queryEmbedder.Embed([]string{req.query})
		if err != nil {
			return nil, nil, fmt.Errorf("embed query via %s: %w", s.embedLabel(), err)
		}
		queryVec = vecs[0]
	}

	pg := s.pgSearch.Within(req.docs)
	var knnAll, pgAll []search.KNNResult

	switch req.mode {
	case "hybrid":
		// Each side answers every visible repo in one statement. A single
		// global BM25 LIMIT K let one prose-heavy repo fill every keyword
		// slot and cut a code-only BM25 hit at global rank K+1 before RRF
		// ever saw it — exactly the "filter rescues it" symptom. BM25 keeps
		// per-repo recall with a window (row_number over repo_id) inside the
		// one statement, which does what a per-repo fan-out did without
		// spending a connection per repo; the diversity-capped merge then
		// takes it from there.
		knnCh := make(chan []search.KNNResult, 1)
		go func() {
			res, err := pg.KNNQuery(ctx, repoIDs, cPrincipals, queryVec, req.k)
			if err != nil {
				log.Printf("search: knn: %v", err)
			}
			knnCh <- res
		}()
		res, err := pg.BM25QueryPerRepo(ctx, repoIDs, cPrincipals, req.query, req.k)
		if err != nil {
			log.Printf("search: bm25: %v", err)
		}
		pgAll = res
		knnAll = <-knnCh

	case "semantic":
		res, err := pg.KNNQuery(ctx, repoIDs, cPrincipals, queryVec, req.k)
		if err != nil {
			return nil, nil, err
		}
		knnAll = res

	case "text":
		res, err := pg.BM25Query(ctx, repoIDs, cPrincipals, req.query, req.k)
		if err != nil {
			return nil, nil, err
		}
		pgAll = res

	case "filename":
		res, err := pg.FilenameQuery(ctx, repoIDs, cPrincipals, req.query, req.k)
		if err != nil {
			return nil, nil, err
		}
		pgAll = res
	}

	var merged []search.KNNResult
	switch req.mode {
	case "hybrid":
		merged = search.MergeRRFWithPerRepoCap(knnAll, pgAll, req.k, perRepoCap(req.k, len(repos)))
	case "semantic":
		// KNNQuery keeps up to k per repo; order across repos by score
		// before cutting to k.
		merged = knnAll
		sort.SliceStable(merged, func(i, j int) bool { return merged[i].Score > merged[j].Score })
		if len(merged) > req.k {
			merged = merged[:req.k]
		}
	case "text", "filename":
		merged = pgAll
		if len(merged) > req.k {
			merged = merged[:req.k]
		}
	}

	repoByID := make(map[string]db.Repo, len(repos))
	for _, r := range repos {
		repoByID[r.RepoID] = r
	}
	return merged, repoByID, nil
}

func (s *server) query(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query        string       `json:"query"`
		AllowedRepos []string     `json:"allowed_repos"`
		K            int          `json:"k"`
		Mode         string       `json:"mode"`         // "hybrid" | "semantic" | "text" | "filename"
		Docs         []string     `json:"docs"`         // only these doc_ids, when present; [] is none
		ExcludeDocs  []string     `json:"exclude_docs"` // not these doc_ids
		Include      queryInclude `json:"include"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if !req.Include.wantResults() && !req.Include.Summary {
		return nil, fmt.Errorf("include asks for neither results nor a summary")
	}
	if req.Query == "" {
		return nil, fmt.Errorf("query is required")
	}
	merged, repoByID, err := s.retrieve(ctx, retrieval{
		query: req.Query, repos: req.AllowedRepos, k: req.K, mode: req.Mode,
		docs: search.DocFilter{Only: req.Docs, Except: req.ExcludeDocs},
	})
	if err != nil {
		return nil, err
	}
	if len(repoByID) == 0 {
		return jsonOK(map[string]any{"query_id": "", "results": []any{}})
	}

	type resultItem struct {
		RepoID       string  `json:"repo_id"`
		DocID        string  `json:"doc_id"`
		SectionTitle string  `json:"section_title"`
		Breadcrumb   string  `json:"breadcrumb"`
		Anchor       string  `json:"anchor"`
		URL          string  `json:"url"`
		Excerpt      string  `json:"excerpt"`
		Score        float32 `json:"score"`

		// Added alongside the originals so existing callers keep working:
		// the source location a citation needs, and the code structure a
		// symbol query filters on. Zero lines mean "unknown".
		Path       string `json:"path"`
		Filename   string `json:"filename"`
		ChunkIndex int    `json:"chunk_index"`
		StartLine  int    `json:"start_line"`
		EndLine    int    `json:"end_line"`
		Kind       string `json:"kind,omitempty"`
		Symbol     string `json:"symbol,omitempty"`
		Receiver   string `json:"receiver,omitempty"`
		// Rank is the 1-based position in this result set. Callers should
		// present rank rather than Score: the score's meaning changes with
		// the mode (RRF in hybrid, cosine in semantic, a constant in
		// filename), so it is not a comparable relevance percentage.
		Rank int `json:"rank"`
	}

	var results []resultItem
	var cached []cache.CachedChunk
	for i, r := range merged {
		repo := repoByID[r.RepoID]
		breadcrumb := buildBreadcrumb(r.SectionParents, r.SectionTitle)
		anchor := ""
		if r.SectionAnchor != "" {
			anchor = "#" + r.SectionAnchor
		}
		docURL := buildURL(repo.BaseURL, r.Path, anchor)
		results = append(results, resultItem{
			RepoID:       r.RepoID,
			DocID:        r.DocID,
			SectionTitle: r.SectionTitle,
			Breadcrumb:   breadcrumb,
			Anchor:       anchor,
			URL:          docURL,
			Excerpt:      excerptFor(r.Content, req.Include),
			Score:        r.Score,
			Path:         r.Path,
			Filename:     r.Filename,
			ChunkIndex:   r.ChunkIndex,
			StartLine:    r.StartLine,
			EndLine:      r.EndLine,
			Kind:         r.Kind,
			Symbol:       r.Symbol,
			Receiver:     r.Receiver,
			Rank:         i + 1,
		})
		cached = append(cached, cache.CachedChunk{
			RepoID:        r.RepoID,
			DocID:         r.DocID,
			SectionTitle:  r.SectionTitle,
			SectionAnchor: r.SectionAnchor,
			Breadcrumb:    breadcrumb,
			URL:           docURL,
			Content:       r.Content,
			Score:         r.Score,
			Path:          r.Path,
			StartLine:     r.StartLine,
			EndLine:       r.EndLine,
			ChunkIndex:    r.ChunkIndex,
			Kind:          r.Kind,
			Symbol:        r.Symbol,
		})
	}

	qid := s.qcache.store(cache.QueryEntry{Query: req.Query, Chunks: cached})

	resp := map[string]any{"query_id": qid}
	if req.Include.wantResults() {
		resp["results"] = results
	}
	if req.Include.GLFM {
		resp["results_glfm"] = glfm.Sources(sourcesOf(cached))
	}
	if req.Include.Summary {
		// A summary that cannot be produced must not fail retrieval: the
		// endpoint may have no LLM configured, or the caller may be out of
		// AI quota, and the hits are still worth returning. The error is
		// reported as data so a consumer can say so and show sources.
		summary, err := s.summarizeChunks(ctx, req.Query, cached)
		switch {
		case err != nil:
			resp["summary_error"] = err.Error()
		default:
			resp["summary"] = summary
			if req.Include.GLFM {
				resp["summary_glfm"] = glfm.ComposeSummary(summary, sourcesOf(cached))
			}
		}
	}
	return jsonOK(resp)
}

// sourcesOf reduces cached chunks to the citation shape the GLFM writer
// takes, one entry per chunk in rank order.
func sourcesOf(chunks []cache.CachedChunk) []glfm.Source {
	out := make([]glfm.Source, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, glfm.Source{
			Title:     c.SectionTitle,
			Path:      c.Path,
			URL:       c.URL,
			StartLine: c.StartLine,
			EndLine:   c.EndLine,
		})
	}
	return out
}

// excerptFor returns the chunk text a result carries: the whole chunk when
// the caller asked for full content, else the standard excerpt cut.
func excerptFor(content string, inc queryInclude) string {
	if inc.wantFullContent() {
		return content
	}
	return excerpt(content, 300)
}

// summarizeChunks runs the LLM over retrieved chunks and returns the
// answer. Shared by search.query's include.summary and the search.summarize
// handler so there is one summarization path, one quota check, and one
// spend report.
//
// The chunks' full Content is used, not the excerpts a query response
// shows: the summary should be written from everything that was retrieved.
func (s *server) summarizeChunks(ctx context.Context, question string, chunks []cache.CachedChunk) (string, error) {
	if err := aiAllowed(ctx); err != nil {
		return "", err
	}
	texts := make([]string, 0, len(chunks))
	for _, c := range chunks {
		texts = append(texts, c.Content)
	}
	result, err := s.llm.Summarize(ctx, question, texts)
	if err != nil {
		return "", fmt.Errorf("summarize: %w", err)
	}

	s.reportSpend(ctx, result.CostCents)
	return result.Summary, nil
}

// aiAllowed refuses a call that would use a model for a caller who is over their AI
// quota.
func aiAllowed(ctx context.Context) error {
	// Dual-quota gate (see quotas-and-rate-limits.md): an action gated
	// on AI spend is allowed only while NEITHER the user axis NOR the
	// billing-group axis is over. A missing envelope (ok == false) is
	// unlimited; a negative limit is unlimited; zero denies even at zero
	// usage.
	if userQuota, ok := plugin.QuotaFromContext(ctx); ok && userQuota.AIOver() {
		return fmt.Errorf("ai quota exceeded: monthly limit of %d cents reached", userQuota.MaxAISpendCents)
	}
	if groupQuota, ok := plugin.GroupQuotaFromContext(ctx); ok && groupQuota.AIOver() {
		return fmt.Errorf("ai group quota exceeded: monthly limit of %d cents reached", groupQuota.MaxAISpendCents)
	}
	return nil
}

// reportSpend records what a model call cost against the caller.
func (s *server) reportSpend(ctx context.Context, costCents int64) {
	callerID, hasID := plugin.IdentityFromContext(ctx)
	// Report AI spend asynchronously so it doesn't block the response. A
	// zero CostCents means the model has no configured pricing (e.g. a
	// local Ollama), so there is nothing to report. Both IDs are stamped
	// at write time — the user always, the server-vouched billing group
	// when the envelope carried one — and never derived later.
	if costCents > 0 && hasID && callerID.UserID != "" && s.plugin != nil {
		var groupID any
		if callerID.BillingGroupID != "" {
			groupID = callerID.BillingGroupID
		}
		vars := map[string]any{"userId": callerID.UserID, "groupId": groupID, "amountCents": costCents}
		go func() {
			var out struct{}
			if err := s.plugin.Mutate(context.Background(), addAISpendMutation, vars, &out); err != nil {
				log.Printf("search: report ai spend: %v", err)
			}
		}()
	}
}

// ---- search.summarize -------------------------------------------------------

func (s *server) summarize(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		QueryID string `json:"query_id"`
		Query   string `json:"query"`
		// GLFM adds summary_glfm and the structured sources behind it.
		GLFM bool `json:"glfm"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.QueryID == "" {
		return nil, fmt.Errorf("query_id is required")
	}
	entry, ok := s.qcache.get(req.QueryID)
	if !ok {
		// The cache is bounded and expiring. A caller that wants a summary
		// with its results should ask for it in the query itself
		// (include.summary), which never has to find the entry again.
		return nil, fmt.Errorf("query_id %q not found or expired; retry search.query", req.QueryID)
	}
	q := req.Query
	if q == "" {
		q = entry.Query
	}

	summary, err := s.summarizeChunks(ctx, q, entry.Chunks)
	if err != nil {
		return nil, err
	}

	sourceIDs := make([]string, 0, len(entry.Chunks))
	seen := map[string]bool{}
	for _, c := range entry.Chunks {
		if !seen[c.DocID] {
			seen[c.DocID] = true
			sourceIDs = append(sourceIDs, c.DocID)
		}
	}

	resp := map[string]any{"summary": summary, "source_ids": sourceIDs}
	if req.GLFM {
		sources := sourcesOf(entry.Chunks)
		resp["summary_glfm"] = glfm.ComposeSummary(summary, sources)
		resp["sources"] = sources
	}
	return jsonOK(resp)
}

// ---- helpers ----------------------------------------------------------------

// collectionNameFor produces a Qdrant-safe collection name from a repo ID.
// Qdrant accepts [a-zA-Z0-9_-]; anything else becomes a hyphen.
func collectionNameFor(repoID string) string {
	var sb strings.Builder
	sb.WriteString("search-")
	for _, r := range strings.ToLower(repoID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	return sb.String()
}

// indexFormatVersion identifies the shape of what gets indexed: the
// section tree, the chunk fields, and the embedding model behind the
// vectors. It is folded into every document's content hash, so bumping it
// makes every stored hash stale and the next sweep rebuilds the corpus.
// Bump it whenever a change would make freshly indexed documents
// incomparable with already indexed ones.
//
// 2: receiver-grouped Go sections with line numbers and symbols; chunk
// content split from embed input; jina-embeddings-v2-base-code (768-dim).
//
// 3: a section's anchor is the one its page gives the heading; the embedder gets words
// where markdown has signs.
const indexFormatVersion = 3

// indexFormatKey is where the applied version is recorded in search_meta.
const indexFormatKey = "index_format_version"

// contentHash is what tells a changed document from an unchanged one. The context a
// document was pushed with is part of it: it is in every chunk's embed input, so a new
// title or description over the same content needs new vectors. A document without one
// hashes as its content alone.
func contentHash(docContext, content string) string {
	text := strconv.Itoa(indexFormatVersion) + "\x00" + content
	if docContext != "" {
		text += "\x00" + docContext
	}
	h := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", h)
}

// ensureIndexFormat compares the running index format against the one the
// corpus was built with and, on a mismatch, invalidates every document so
// the next source sweep re-reads and re-chunks it. Documents stay
// searchable with their old vectors until each is rebuilt.
func (s *server) ensureIndexFormat(ctx context.Context) error {
	want := strconv.Itoa(indexFormatVersion)
	have, err := s.db.GetMeta(ctx, indexFormatKey)
	if err != nil {
		return fmt.Errorf("read index format: %w", err)
	}
	if have == want {
		return nil
	}
	n, err := s.db.InvalidateAllDocs(ctx)
	if err != nil {
		return fmt.Errorf("invalidate documents: %w", err)
	}
	if err := s.db.SetMeta(ctx, indexFormatKey, want); err != nil {
		return fmt.Errorf("record index format: %w", err)
	}
	log.Printf("search: index format %s → %s; invalidated %d documents for rebuild",
		orNone(have), want, n)
	return nil
}

// orNone renders an empty stored version readably in the rebuild log.
func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// embedLabel names the embedder for query-time errors: the endpoint it
// posts to, so a later 502 names the culprit even if the endpoint changed
// underneath a running plugin. Embedders with no endpoint (in-process,
// fake) fall back to the model name.
func (s *server) embedLabel() string {
	if ep, ok := s.queryEmbedder.(interface{ Endpoint() string }); ok {
		return ep.Endpoint()
	}
	return s.embedModel
}

// callerCanSee returns true when the caller may access the repo.// Empty allowedGroups means the repo is public.
func callerCanSee(allowedGroups, callerGroups []string, hasIdentity bool) bool {
	if len(allowedGroups) == 0 {
		return true
	}
	if !hasIdentity {
		return false
	}
	for _, ag := range allowedGroups {
		for _, cg := range callerGroups {
			if ag == cg {
				return true
			}
		}
	}
	return false
}

func buildBreadcrumb(parents []string, title string) string {
	parts := append(append([]string(nil), parents...), title)
	return strings.Join(parts, " > ")
}

func buildURL(baseURL, docPath, anchor string) string {
	base := strings.TrimRight(baseURL, "/")
	p := "/" + strings.TrimLeft(docPath, "/")
	return base + p + anchor
}

func excerpt(content string, n int) string {
	content = strings.TrimSpace(content)
	if len(content) <= n {
		return content
	}
	cut := n
	for cut > n-20 && cut > 0 && content[cut] != ' ' {
		cut--
	}
	if cut == 0 {
		cut = n
	}
	return content[:cut] + "…"
}

// ---- ACL change subscription -------------------------------------------------

// handleAclChanged is called by the fileAclsEvents subscription whenever an
// ACL row is created, updated, or deleted in omni. It updates doc_principals
// in the search index so subsequent queries reflect the new access control
// without requiring a full re-index.
func (s *server) handleAclChanged(ctx context.Context, ev plugin.Event) error {
	if s.plugin.Dedup.Seen(ev) {
		return nil
	}
	aclID := ev.ResourceID
	if aclID == "" {
		return nil
	}

	if strings.HasSuffix(ev.EventType, ".deleted") {
		// The row is gone from omni; use the local shadow to find which
		// resource was affected, then re-fetch the current effective principals.
		fileID, folderID, err := s.db.PopAclShadow(ctx, aclID)
		if err != nil {
			return nil // not in shadow — can't determine affected resource
		}
		return s.refreshPrincipalsFor(ctx, fileID, folderID)
	}

	// Created or updated: fetch the ACL row from omni.
	var result struct {
		FileAcl *struct {
			FileID   *string `json:"file_id"`
			FolderID *string `json:"folder_id"`
		} `json:"fileAcl"`
	}
	if err := s.plugin.Query(ctx,
		`query($id: UUID!) { fileAcl(id: $id) { file_id folder_id } }`,
		map[string]any{"id": aclID}, &result); err != nil {
		log.Printf("search: acl changed: fetch acl %s: %v", aclID, err)
		return nil
	}
	if result.FileAcl == nil {
		return nil
	}
	fileID, folderID := "", ""
	if result.FileAcl.FileID != nil {
		fileID = *result.FileAcl.FileID
	}
	if result.FileAcl.FolderID != nil {
		folderID = *result.FileAcl.FolderID
	}
	_ = s.db.UpsertAclShadow(ctx, aclID, fileID, folderID)
	return s.refreshPrincipalsFor(ctx, fileID, folderID)
}

// refreshPrincipalsFor recomputes doc_principals for the document identified
// by fileID, or all documents in folderID and its descendants when fileID is empty.
func (s *server) refreshPrincipalsFor(ctx context.Context, fileID, folderID string) error {
	var docs []db.DocRecord
	var err error
	switch {
	case fileID != "":
		docs, err = s.db.ListDocsByDocID(ctx, fileID)
	case folderID != "":
		// Ask omni for the folder's ltree path, then all descendant folder IDs.
		folderIDs, ferr := s.descendantFolderIDs(ctx, folderID)
		if ferr != nil || len(folderIDs) == 0 {
			return ferr
		}
		docs, err = s.db.ListDocsByFolderIDs(ctx, folderIDs)
	default:
		return nil
	}
	if err != nil || len(docs) == 0 {
		return nil
	}
	for _, doc := range docs {
		principals, err := s.fetchEffectivePrincipals(ctx, doc.DocID, doc.FolderID)
		if err != nil {
			log.Printf("search: refresh principals %s: %v", doc.DocID, err)
			continue
		}
		if err := s.db.UpdateDocPrincipals(ctx, doc.RepoID, doc.DocID, principals); err != nil {
			log.Printf("search: refresh principals: update db: %v", err)
		}
	}
	return nil
}

// descendantFolderIDs fetches the ltree path for folderID from omni, then
// returns all Folders IDs whose path is a descendant-or-equal of that path.
// Uses the GiST-indexed pathDescendantOf filter so this is a single fast query.
func (s *server) descendantFolderIDs(ctx context.Context, folderID string) ([]string, error) {
	// Resolve the folder's ltree path.
	var folderResult struct {
		Folder *struct {
			Path string `json:"path"`
		} `json:"folder"`
	}
	if err := s.plugin.Query(ctx,
		`query($id: UUID!) { folder(id: $id) { path } }`,
		map[string]any{"id": folderID}, &folderResult); err != nil {
		return nil, err
	}
	if folderResult.Folder == nil {
		return nil, nil
	}
	// Fetch all descendant folder IDs (including the folder itself).
	var descendantResult struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	if err := s.plugin.Query(ctx,
		`query($path: String!) { folders(filter: { path: { pathDescendantOf: $path } }) { id } }`,
		map[string]any{"path": folderResult.Folder.Path}, &descendantResult); err != nil {
		return nil, err
	}
	ids := make([]string, len(descendantResult.Folders))
	for i, f := range descendantResult.Folders {
		ids[i] = f.ID
	}
	return ids, nil
}

// fetchEffectivePrincipals asks omni for all FileAcls rows that cover fileID:
// direct file-level grants, plus grants on the file's folder and all its
// ancestors. Uses pathAncestorOf so the GiST index handles the traversal.
func (s *server) fetchEffectivePrincipals(ctx context.Context, fileID, fileFolderID string) ([]string, error) {
	seen := map[string]bool{}

	// File-level grants.
	var fileAcls struct {
		FileAcls []struct {
			Principal string `json:"principal"`
		} `json:"fileAcls"`
	}
	if err := s.plugin.Query(ctx,
		`query($id: UUID!) { fileAcls(filter: { file_id: { eq: $id } }) { principal } }`,
		map[string]any{"id": fileID}, &fileAcls); err == nil {
		for _, a := range fileAcls.FileAcls {
			seen[a.Principal] = true
		}
	}

	// Folder-level grants: resolve the file's folder path, then find all
	// ACLs on ancestor folders (including the folder itself) in one query.
	if fileFolderID != "" {
		var folderResult struct {
			Folder *struct {
				Path string `json:"path"`
			} `json:"folder"`
		}
		if err := s.plugin.Query(ctx,
			`query($id: UUID!) { folder(id: $id) { path } }`,
			map[string]any{"id": fileFolderID}, &folderResult); err == nil && folderResult.Folder != nil {
			var ancestorAcls struct {
				FileAcls []struct {
					Principal string `json:"principal"`
				} `json:"fileAcls"`
			}
			// pathAncestorOf returns folders whose path is an ancestor of (or equal to)
			// the given path — i.e. the folder itself and all parent folders.
			if err := s.plugin.Query(ctx,
				`query($path: String!) {
					fileAcls(filter: { folder: { path: { pathAncestorOf: $path } } }) { principal }
				}`,
				map[string]any{"path": folderResult.Folder.Path}, &ancestorAcls); err == nil {
				for _, a := range ancestorAcls.FileAcls {
					seen[a.Principal] = true
				}
			}
		}
	}

	principals := make([]string, 0, len(seen))
	for p := range seen {
		principals = append(principals, p)
	}
	return principals, nil
}

// callerPrincipals builds the principal set for the caller: always includes
// "*" (public), plus user:<id> and group:<id> for each identity the server
// vouched for. Search backends use this to pre-filter on doc_principals.
func callerPrincipals(id plugin.Identity, hasID bool) []string {
	p := []string{"*"}
	if !hasID {
		return p
	}
	if id.UserID != "" {
		p = append(p, "user:"+id.UserID)
	}
	for _, g := range id.GroupIDs {
		p = append(p, "group:"+g)
	}
	return p
}

func jsonOK(v any) ([]byte, error) { return json.Marshal(v) }

// embedRequest asks for raw vectors for a handful of texts.
type embedRequest struct {
	Texts []string `json:"texts"`
}

// embedResponse carries the vectors and the model that produced them. The
// stamp is the point: a caller holding precomputed vectors can only compare
// against ours if both came from the same model, and silently mixing two
// embedding spaces produces rankings that look plausible and are meaningless.
type embedResponse struct {
	Model   string      `json:"model"`
	Dims    int         `json:"dims"`
	Vectors [][]float32 `json:"vectors"`
}

// validModes is the set the query dispatch understands. Kept beside the
// handler so adding a mode to the switches without adding it here fails
// loudly at the door rather than returning nothing.
// perRepoCap bounds how many hits one repo may contribute to a hybrid
// top-K before the diversity merge defers the rest. A single repo can
// still fill via the merge's fill pass when fewer repos contend, so this
// never shortens single-repo answers — it only stops one prose-heavy
// repo from evicting every code hit.
func perRepoCap(topK, numRepos int) int {
	if numRepos <= 1 || topK <= 0 {
		return 0
	}
	cap := (topK + 2) / 3
	if cap < 2 {
		cap = 2
	}
	if cap > topK {
		cap = topK
	}
	return cap
}

var validModes = map[string]bool{
	"hybrid":   true,
	"semantic": true,
	"text":     true,
	"filename": true,
}

// embedStatus is search.embed.status: how much of the corpus is waiting for a
// vector and what each lane is doing. Counts, lane names and endpoints only;
// never chunk text.
//
// With rows it says it in words, for the page search_index (upkeep_rows.go).
func (s *server) embedStatus(ctx context.Context, body []byte) ([]byte, error) {
	st := embedqueue.Status{Lanes: []embedqueue.LaneStatus{}}
	if s.queue != nil {
		var err error
		if st, err = s.queue.Status(ctx); err != nil {
			return nil, err
		}
	}
	if asksRows(body) {
		return jsonOK(embedRows(st))
	}
	return jsonOK(st)
}

// maxEmbedTexts caps one request. This handler exists for small client-side
// corpora — a query, or a few dozen short descriptions — not for indexing,
// which goes through search.index and its batching.
const maxEmbedTexts = 64

// embed returns vectors for the given texts using the same embedder the
// search corpus was built with.
//
// It is the seam a client needs to run its own nearest-neighbour search over a
// corpus it ships itself: garnish embeds a page-template description at build
// time and the user's query at run time, and both have to land in this
// model's space to be comparable.
func (s *server) embed(ctx context.Context, body []byte) ([]byte, error) {
	var req embedRequest
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, fmt.Errorf("embed: %w", err)
		}
	}
	if len(req.Texts) == 0 {
		return jsonOK(embedResponse{Model: embed.CanonicalModel(s.embedModel), Dims: embed.Dims, Vectors: [][]float32{}})
	}
	if len(req.Texts) > maxEmbedTexts {
		return nil, fmt.Errorf("embed: %d texts exceeds the %d-text limit; batch them", len(req.Texts), maxEmbedTexts)
	}
	// Length matters more than count here: activation memory grows with the
	// square of the sequence, so a handful of texts at the model's 8192-token
	// ceiling costs far more than sixty-four short ones. Reject rather than
	// truncate — a silently shortened text yields a vector that lands in the
	// wrong place with nothing in the response to say so.
	for i, t := range req.Texts {
		if len(t) > pipeline.EmbedBudgetChars {
			return nil, fmt.Errorf("embed: text %d is %d bytes, over the %d-byte limit; "+
				"split it the way search.index chunks a document", i, len(t), pipeline.EmbedBudgetChars)
		}
	}
	vectors, err := s.queryEmbedder.Embed(req.Texts)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	return jsonOK(embedResponse{Model: embed.CanonicalModel(s.embedModel), Dims: embed.Dims, Vectors: vectors})
}

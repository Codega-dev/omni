package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/embed"
	"example.com/omni-plugin-search/internal/embedqueue"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni-plugin-search/internal/source"
)

// countingEmbedder is the query embedder of a server under test: it counts
// calls so a test can prove indexing never makes one.
type countingEmbedder struct{ calls atomic.Int64 }

func (c *countingEmbedder) Embed(texts []string) ([][]float32, error) {
	c.calls.Add(1)
	return embed.FakeEmbedder{}.Embed(texts)
}

func queueServer(t *testing.T) (*server, *countingEmbedder) {
	t.Helper()
	d := dbtest.Open(t)
	if err := d.InsertRepo(context.Background(), db.Repo{RepoID: "r", DisplayName: "r", IndexName: "r"}); err != nil {
		t.Fatal(err)
	}
	ce := &countingEmbedder{}
	return &server{db: d, pgSearch: search.NewPGClient(d.Pool()), queryEmbedder: ce}, ce
}

func chunkState(t *testing.T, s *server, docID string) (n, backfill, pending int) {
	t.Helper()
	err := s.db.Pool().QueryRow(context.Background(), `
		SELECT count(*), count(*) FILTER (WHERE embed_backfill),
		       count(*) FILTER (WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL)
		  FROM search_chunks WHERE doc_id = $1`, docID).Scan(&n, &backfill, &pending)
	if err != nil {
		t.Fatal(err)
	}
	return
}

const queueDoc = "# Title\n\nFirst paragraph about hnsw indexes.\n\n## Second\n\nSecond paragraph about backoff.\n"

func TestIndexDocumentEnqueuesWithoutEmbedding(t *testing.T) {
	s, ce := queueServer(t)
	ctx := context.Background()
	status, chunks, err := s.indexDocument(ctx, indexRequest{RepoID: "r", DocID: "d", SourceType: "markdown", Content: queueDoc})
	if err != nil || status != "indexed" || chunks == 0 {
		t.Fatalf("indexDocument = %q %d %v", status, chunks, err)
	}
	if n := ce.calls.Load(); n != 0 {
		t.Fatalf("indexDocument called the embedder %d times, want 0", n)
	}
	n, _, pending := chunkState(t, s, "d")
	if n != chunks || pending != chunks {
		t.Fatalf("chunks=%d pending=%d, want all %d pending", n, pending, chunks)
	}
	// Keyword-searchable before any vector exists.
	hits, err := s.pgSearch.BM25Query(ctx, []string{"r"}, nil, "backoff", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("BM25 on a pending chunk = %d hits, %v", len(hits), err)
	}
}

func TestLaneDrainMakesDocumentFindableByKNN(t *testing.T) {
	s, _ := queueServer(t)
	ctx := context.Background()
	if _, _, err := s.indexDocument(ctx, indexRequest{RepoID: "r", DocID: "d", SourceType: "markdown", Content: queueDoc}); err != nil {
		t.Fatal(err)
	}
	var input string
	if err := s.db.Pool().QueryRow(ctx, `SELECT embed_input FROM search_chunks WHERE doc_id='d' ORDER BY chunk_index LIMIT 1`).Scan(&input); err != nil {
		t.Fatal(err)
	}
	q := embedqueue.New(s.db.Pool(), embedqueue.Lane{Name: "local", Embedder: embed.FakeEmbedder{}, Batch: 8, Concurrency: 1})
	s.queue = q
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { q.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()
	s.queue.Wake()

	vec, _ := embed.FakeEmbedder{}.Embed([]string{input})
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := s.pgSearch.KNNQuery(ctx, []string{"r"}, nil, vec[0], 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(res) > 0 && res[0].DocID == "d" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("document never became findable by KNNQuery")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestBackfillRule(t *testing.T) {
	s, _ := queueServer(t)
	ctx := context.Background()
	index := func(doc, content string, sweep bool) {
		t.Helper()
		if _, _, err := s.indexDocument(ctx, indexRequest{RepoID: "r", DocID: doc, SourceType: "markdown", Content: content, FromSweep: sweep}); err != nil {
			t.Fatal(err)
		}
	}
	allBackfill := func(doc string) bool { n, b, _ := chunkState(t, s, doc); return n > 0 && b == n }
	noneBackfill := func(doc string) bool { n, b, _ := chunkState(t, s, doc); return n > 0 && b == 0 }

	index("sweep-new", queueDoc, true)
	if !allBackfill("sweep-new") {
		t.Error("sweep + new document must be backfill")
	}

	index("push", queueDoc, false)
	if !noneBackfill("push") {
		t.Error("a pushed document must never be backfill")
	}

	// Edit of an already-indexed document, from a sweep: not backfill.
	index("sweep-new", queueDoc+"\nAn edit.\n", true)
	if !noneBackfill("sweep-new") {
		t.Error("sweep + edit of an indexed document must not be backfill")
	}

	// Invalidated by a format change (content_hash cleared), then swept.
	if _, err := s.db.Pool().Exec(ctx, `UPDATE search_documents SET content_hash = '' WHERE doc_id = 'push'`); err != nil {
		t.Fatal(err)
	}
	index("push", queueDoc, true)
	if !allBackfill("push") {
		t.Error("sweep + invalidated document must be backfill")
	}

	// A push over an invalidated document is still not backfill.
	if _, err := s.db.Pool().Exec(ctx, `UPDATE search_documents SET content_hash = '' WHERE doc_id = 'push'`); err != nil {
		t.Fatal(err)
	}
	index("push", queueDoc, false)
	if !noneBackfill("push") {
		t.Error("a push is never backfill, even over an invalidated document")
	}
}

func TestIndexDocSetsFromSweep(t *testing.T) {
	// IndexDoc is the sweep's entry point: its documents are backfill.
	s, _ := queueServer(t)
	if err := s.IndexDoc(context.Background(), source.Doc{SourceID: "r", DocID: "swept", SourceType: "markdown", Content: []byte(queueDoc)}); err != nil {
		t.Fatal(err)
	}
	if n, b, _ := chunkState(t, s, "swept"); n == 0 || b != n {
		t.Fatalf("IndexDoc chunks=%d backfill=%d, want all backfill", n, b)
	}
}

func TestBuildLanes(t *testing.T) {
	q := &countingEmbedder{}
	lanes := buildLanes(Config{EmbedModel: "m", EmbedIndexEndpoints: []string{"http://a:1", "http://b:2/"}, EmbedIndexConcurrency: 3}, q)
	if len(lanes) != 3 {
		t.Fatalf("%d lanes, want local + 2 remote", len(lanes))
	}
	if l := lanes[0]; l.Embedder != embed.Embedder(q) || l.Batch != 8 || l.Concurrency != 1 || l.Reference != nil {
		t.Fatalf("local lane = %+v", l)
	}
	for _, l := range lanes[1:] {
		if l.Batch != 32 || l.Concurrency != 3 || l.Reference != embed.Embedder(q) {
			t.Fatalf("remote lane = %+v", l)
		}
	}
	if lanes[2].Endpoint != "http://b:2" {
		t.Fatalf("endpoint = %q", lanes[2].Endpoint)
	}
	if got := len(buildLanes(Config{}, q)); got != 1 {
		t.Fatalf("no endpoints: %d lanes, want only the local lane", got)
	}
}

func TestConfigEmbedIndexKeys(t *testing.T) {
	c := loadSearchConfigFrom(map[string]string{"EMBED_INDEX_ENDPOINTS": " http://a:1 , ,http://b:2 "}, "", "")
	if len(c.EmbedIndexEndpoints) != 2 || c.EmbedIndexEndpoints[1] != "http://b:2" || c.EmbedIndexConcurrency != 2 {
		t.Fatalf("config = %+v", c)
	}
	if c := loadSearchConfigFrom(nil, "", ""); len(c.EmbedIndexEndpoints) != 0 {
		t.Fatalf("blank default = %v", c.EmbedIndexEndpoints)
	}
}

// An HTTP remote lane whose endpoint drops the connection and then recovers:
// the lane retries and drains.
func TestRemoteLaneRecoversFromTransportError(t *testing.T) {
	s, _ := queueServer(t)
	ctx := context.Background()
	if _, _, err := s.indexDocument(ctx, indexRequest{RepoID: "r", DocID: "d", SourceType: "markdown", Content: queueDoc}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isDown := down
		mu.Unlock()
		if isDown {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close() // a transport error for the client
			return
		}
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		vecs, _ := embed.FakeEmbedder{}.Embed(req.Input)
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		var out struct {
			Data []item `json:"data"`
		}
		for i, v := range vecs {
			out.Data = append(out.Data, item{v, i})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	lanes := buildLanes(Config{EmbedModel: "m", EmbedIndexEndpoints: []string{srv.URL}, EmbedIndexConcurrency: 1}, embed.FakeEmbedder{})
	q := embedqueue.New(s.db.Pool(), lanes[1])
	q.BackoffMin, q.BackoffMax, q.Poll = 20*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { q.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()

	time.Sleep(300 * time.Millisecond)
	if _, _, p := chunkState(t, s, "d"); p == 0 {
		t.Fatal("chunks drained while the endpoint was down")
	}
	mu.Lock()
	down = false
	mu.Unlock()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, _, p := chunkState(t, s, "d"); p == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("lane never drained after the endpoint recovered")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

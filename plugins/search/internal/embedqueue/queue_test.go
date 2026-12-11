package embedqueue_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/embed"
	"example.com/omni-plugin-search/internal/embedqueue"
)

// recorder wraps an embedder and counts calls per input.
type recorder struct {
	inner embed.Embedder
	mu    sync.Mutex
	seen  map[string]int
	order []string
	fail  func(texts []string) error
	gate  chan struct{} // when non-nil, Embed blocks until it is closed
}

func newRecorder(inner embed.Embedder) *recorder {
	return &recorder{inner: inner, seen: map[string]int{}}
}

func (r *recorder) Embed(texts []string) ([][]float32, error) {
	r.mu.Lock()
	for _, t := range texts {
		r.seen[t]++
		r.order = append(r.order, t)
	}
	fail, gate := r.fail, r.gate
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if fail != nil {
		if err := fail(texts); err != nil {
			return nil, err
		}
	}
	return r.inner.Embed(texts)
}

func (r *recorder) count(in string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[in]
}

// seed registers repo and inserts pending chunks "<doc>-<i>" for doc.
func seed(t *testing.T, d *db.DB, repo, doc string, n int, backfill bool, queuedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := d.Pool().Exec(ctx, `INSERT INTO search_repos (repo_id, display_name, base_url, index_name)
		VALUES ($1, $1, '', $1) ON CONFLICT DO NOTHING`, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool().Exec(ctx, `INSERT INTO search_documents (repo_id, doc_id, source_type, content_hash, chunk_count)
		VALUES ($1, $2, 'text', 'h', $3) ON CONFLICT DO NOTHING`, repo, doc, n); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		in := fmt.Sprintf("%s-%d", doc, i)
		if _, err := d.Pool().Exec(ctx, `INSERT INTO search_chunks
			(repo_id, doc_id, chunk_index, content, embed_input, embed_backfill, queued_at)
			VALUES ($1, $2, $3, $4, $4, $5, $6)`, repo, doc, i, in, backfill, queuedAt); err != nil {
			t.Fatal(err)
		}
	}
}

func counts(t *testing.T, d *db.DB) (pending, embedded, failed int) {
	t.Helper()
	err := d.Pool().QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL),
		       count(*) FILTER (WHERE embedding IS NOT NULL),
		       count(*) FILTER (WHERE embed_error IS NOT NULL)
		  FROM search_chunks`).Scan(&pending, &embedded, &failed)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func fast(q *embedqueue.Queue) *embedqueue.Queue {
	q.Poll = 50 * time.Millisecond
	q.BackoffMin = 20 * time.Millisecond
	q.BackoffMax = 80 * time.Millisecond
	return q
}

func run(t *testing.T, q *embedqueue.Queue) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.Run(ctx); close(done) }()
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestLaneDrainsQueue(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 20, false, time.Now())
	rec := newRecorder(embed.FakeEmbedder{})
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{Name: "local", Embedder: rec, Batch: 8, Concurrency: 1}))
	run(t, q)
	waitFor(t, "drain", func() bool { p, _, _ := counts(t, d); return p == 0 })
	_, emb, failed := counts(t, d)
	if emb != 20 || failed != 0 {
		t.Fatalf("embedded=%d failed=%d, want 20 and 0", emb, failed)
	}
	var left int
	_ = d.Pool().QueryRow(context.Background(), `SELECT count(*) FROM search_chunks WHERE embed_input IS NOT NULL`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d rows keep embed_input after embedding", left)
	}
	st, err := q.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 0 || len(st.Lanes) != 1 || st.Lanes[0].Embedded != 20 {
		t.Fatalf("status = %+v", st)
	}
}

func TestOrderingNonBackfillFirst(t *testing.T) {
	d := dbtest.Open(t)
	old := time.Now().Add(-time.Hour)
	seed(t, d, "r", "old-backfill", 6, true, old)
	seed(t, d, "r", "new-edit", 3, false, time.Now())
	rec := newRecorder(embed.FakeEmbedder{})
	// Batch 1 and concurrency 1 make the call order the claim order.
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{Name: "local", Embedder: rec, Batch: 1, Concurrency: 1}))
	run(t, q)
	waitFor(t, "drain", func() bool { p, _, _ := counts(t, d); return p == 0 })
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for i, in := range rec.order {
		wantEdit := i < 3
		if strings.HasPrefix(in, "new-edit") != wantEdit {
			t.Fatalf("call %d embedded %q; order %v: non-backfill must precede backfill", i, in, rec.order)
		}
	}
}

func TestTwoLanesNeverEmbedTheSameChunk(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 120, true, time.Now())
	slow := func(texts []string) error { time.Sleep(5 * time.Millisecond); return nil }
	a, b := newRecorder(embed.FakeEmbedder{}), newRecorder(embed.FakeEmbedder{})
	a.fail, b.fail = slow, slow
	q := fast(embedqueue.New(d.Pool(),
		embedqueue.Lane{Name: "a", Embedder: a, Batch: 4, Concurrency: 2},
		embedqueue.Lane{Name: "b", Embedder: b, Batch: 4, Concurrency: 2}))
	run(t, q)
	waitFor(t, "drain", func() bool { p, _, _ := counts(t, d); return p == 0 })
	for i := 0; i < 120; i++ {
		in := fmt.Sprintf("doc-%d", i)
		if n := a.count(in) + b.count(in); n != 1 {
			t.Fatalf("%q was embedded %d times, want exactly 1", in, n)
		}
	}
	if len(a.seen) == 0 || len(b.seen) == 0 {
		t.Logf("one lane took everything (a=%d b=%d); still correct", len(a.seen), len(b.seen))
	}
}

func TestCancelMidBatchLeavesRowsPending(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 5, false, time.Now())
	rec := newRecorder(embed.FakeEmbedder{})
	rec.gate = make(chan struct{})
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{Name: "local", Embedder: rec, Batch: 5, Concurrency: 1}))
	stop := run(t, q)
	waitFor(t, "batch in flight", func() bool { return rec.count("doc-0") == 1 })
	stop()
	close(rec.gate) // the abandoned Embed finishes; its result must be dropped
	time.Sleep(100 * time.Millisecond)
	p, emb, _ := counts(t, d)
	if p != 5 || emb != 0 {
		t.Fatalf("pending=%d embedded=%d after cancel, want 5 and 0", p, emb)
	}
}

func TestUnreachableIsRetriedWithBackoff(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 6, false, time.Now())
	rec := newRecorder(embed.FakeEmbedder{})
	var mu sync.Mutex
	calls := 0
	rec.fail = func([]string) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls <= 3 {
			return fmt.Errorf("%w: connection refused", embed.ErrUnreachable)
		}
		return nil
	}
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{Name: "remote", Embedder: rec, Batch: 6, Concurrency: 1}))
	run(t, q)
	waitFor(t, "backoff state", func() bool {
		st, _ := q.Status(context.Background())
		return len(st.Lanes) == 1 && st.Lanes[0].State == embedqueue.StateBackoff
	})
	waitFor(t, "drain after recovery", func() bool { p, _, _ := counts(t, d); return p == 0 })
	if _, emb, failed := counts(t, d); emb != 6 || failed != 0 {
		t.Fatalf("embedded=%d failed=%d, want 6 and 0 (transport errors must not mark chunks failed)", emb, failed)
	}
}

func TestPoisonInputIsIsolated(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 6, false, time.Now())
	if _, err := d.Pool().Exec(context.Background(),
		`UPDATE search_chunks SET embed_input = 'POISON' WHERE chunk_index = 2`); err != nil {
		t.Fatal(err)
	}
	rec := newRecorder(embed.FakeEmbedder{})
	rec.fail = func(texts []string) error {
		for _, s := range texts {
			if s == "POISON" {
				return errors.New("input too long")
			}
		}
		return nil
	}
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{Name: "local", Embedder: rec, Batch: 6, Concurrency: 1}))
	run(t, q)
	waitFor(t, "drain", func() bool { p, _, _ := counts(t, d); return p == 0 })
	_, emb, failed := counts(t, d)
	if emb != 5 || failed != 1 {
		t.Fatalf("embedded=%d failed=%d, want 5 and 1", emb, failed)
	}
	var msg string
	if err := d.Pool().QueryRow(context.Background(),
		`SELECT embed_error FROM search_chunks WHERE chunk_index = 2`).Scan(&msg); err != nil || !strings.Contains(msg, "too long") {
		t.Fatalf("embed_error = %q, %v", msg, err)
	}
	// The lane is still alive: a new chunk is embedded.
	seed(t, d, "r", "doc2", 1, false, time.Now())
	q.Wake()
	waitFor(t, "lane still running", func() bool { p, _, _ := counts(t, d); return p == 0 })
	if _, emb, _ := counts(t, d); emb != 6 {
		t.Fatalf("embedded=%d after a later chunk, want 6", emb)
	}
}

type otherEmbedder struct{}

func (otherEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		v, _ := embed.FakeEmbedder{}.Embed([]string{"other:" + s})
		out[i] = v[0]
	}
	return out, nil
}

func TestParityRefusesDifferentSpace(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 4, false, time.Now())
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{
		Name: "remote", Endpoint: "http://gpu:11434", Embedder: otherEmbedder{},
		Reference: embed.FakeEmbedder{}, Batch: 4, Concurrency: 1}))
	run(t, q)
	waitFor(t, "refusal", func() bool {
		st, _ := q.Status(context.Background())
		return len(st.Lanes) == 1 && st.Lanes[0].State == embedqueue.StateRefused
	})
	time.Sleep(150 * time.Millisecond)
	st, _ := q.Status(context.Background())
	if st.Pending != 4 {
		t.Fatalf("refused lane claimed chunks: pending=%d", st.Pending)
	}
	l := st.Lanes[0]
	if l.ParityMean == nil || *l.ParityMean >= embed.ParityThreshold || !strings.Contains(l.LastError, "parity mean") {
		t.Fatalf("lane = %+v", l)
	}
}

func TestParityAcceptsSameSpaceAndReportsIt(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 4, false, time.Now())
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{
		Name: "remote", Embedder: embed.FakeEmbedder{}, Reference: embed.FakeEmbedder{}, Batch: 4, Concurrency: 1}))
	run(t, q)
	waitFor(t, "drain", func() bool { p, _, _ := counts(t, d); return p == 0 })
	st, _ := q.Status(context.Background())
	l := st.Lanes[0]
	if l.State == embedqueue.StateRefused || l.ParityMean == nil || *l.ParityMean < 0.999 || l.ParityMin == nil {
		t.Fatalf("lane = %+v", l)
	}
}

func TestParityUnreachableRetriesInsteadOfRefusing(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "doc", 4, false, time.Now())
	cand := newRecorder(embed.FakeEmbedder{})
	var mu sync.Mutex
	calls := 0
	cand.fail = func([]string) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls <= 2 {
			return fmt.Errorf("%w: connection refused", embed.ErrUnreachable)
		}
		return nil
	}
	q := fast(embedqueue.New(d.Pool(), embedqueue.Lane{
		Name: "remote", Embedder: cand, Reference: embed.FakeEmbedder{}, Batch: 4, Concurrency: 1}))
	run(t, q)
	waitFor(t, "drain after the endpoint comes up", func() bool { p, _, _ := counts(t, d); return p == 0 })
	st, _ := q.Status(context.Background())
	if st.Lanes[0].State == embedqueue.StateRefused {
		t.Fatal("an unreachable endpoint must not refuse the lane")
	}
}

func TestStatusCountsAndNoChunkText(t *testing.T) {
	d := dbtest.Open(t)
	seed(t, d, "r", "bf", 3, true, time.Now())
	seed(t, d, "r", "edit", 2, false, time.Now())
	if _, err := d.Pool().Exec(context.Background(),
		`UPDATE search_chunks SET embed_error = 'boom' WHERE doc_id = 'edit' AND chunk_index = 0`); err != nil {
		t.Fatal(err)
	}
	q := embedqueue.New(d.Pool(), embedqueue.Lane{Name: "local", Embedder: embed.FakeEmbedder{}, Batch: 1, Concurrency: 1})
	st, err := q.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 4 || st.PendingBackfill != 3 || st.Failed != 1 {
		t.Fatalf("status = %+v", st)
	}
	if fmt.Sprintf("%+v", st) != fmt.Sprintf("%+v", embedqueue.Status{Pending: 4, PendingBackfill: 3, Failed: 1, Lanes: st.Lanes}) {
		t.Fatal("status carries more than counts and lanes")
	}
}

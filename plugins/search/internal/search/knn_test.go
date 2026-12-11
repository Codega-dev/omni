package search_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/search"
)

func indexDocs(repo, doc string, vecs [][]float32) []search.IndexDoc {
	out := make([]search.IndexDoc, len(vecs))
	for i, v := range vecs {
		out[i] = search.IndexDoc{RepoID: repo, DocID: doc, ChunkIndex: i, Content: doc + " chunk", Embedding: v}
	}
	return out
}

func record(repo, doc, hash string, n int, principals []string) db.DocRecord {
	return db.DocRecord{RepoID: repo, DocID: doc, SourceType: "text", ContentHash: hash, ChunkCount: n, DocPrincipals: principals}
}

func register(t *testing.T, d *db.DB, repo string) {
	t.Helper()
	if err := d.InsertRepo(context.Background(), db.Repo{RepoID: repo, DisplayName: repo, IndexName: repo}); err != nil {
		t.Fatal(err)
	}
}

func countEmbeddings(t *testing.T, d *db.DB, repo string) int {
	t.Helper()
	var n int
	if err := d.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM search_chunks WHERE repo_id = $1 AND embedding IS NOT NULL`, repo).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHalfvecLiteral(t *testing.T) {
	if search.HalfvecLiteral(nil) != nil {
		t.Fatal("nil vector must store NULL")
	}
	if got := *search.HalfvecLiteral([]float32{1, 0.5, -0.25}); got != "[1,0.5,-0.25]" {
		t.Fatalf("literal = %q", got)
	}
}

func TestKNNCandidates(t *testing.T) {
	for k, want := range map[int]int{1: 200, 10: 200, 11: 220, 50: 1000, 500: 1000} {
		if got := search.KNNCandidates(k); got != want {
			t.Errorf("KNNCandidates(%d) = %d, want %d", k, got, want)
		}
	}
}

// A document written through ReplaceDocument is found by its own vector, as the
// top hit, with a score near 1.
func TestKNNSelfHit(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	pg := search.NewPGClient(d.Pool())
	register(t, d, "r")
	vecs := dbtest.ClusteredVectors(1, 24, 4)
	if err := pg.ReplaceDocument(ctx, record("r", "doc", "h1", len(vecs), nil), indexDocs("r", "doc", vecs), nil); err != nil {
		t.Fatal(err)
	}
	for i, v := range vecs {
		res, err := pg.KNNQuery(ctx, []string{"r"}, []string{"*"}, v, 5)
		if err != nil {
			t.Fatal(err)
		}
		if len(res) == 0 || res[0].ChunkIndex != i {
			t.Fatalf("query %d: top hit = %+v, want chunk %d", i, res, i)
		}
		if math.Abs(float64(res[0].Score)-1) > 0.01 {
			t.Fatalf("query %d: score = %v, want near 1", i, res[0].Score)
		}
	}
}

// A failure after the chunk insert rolls everything back: the previous version
// keeps its hash, its chunks and its vectors.
func TestReplaceDocumentAtomic(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	pg := search.NewPGClient(d.Pool())
	register(t, d, "r")
	v1 := dbtest.ClusteredVectors(2, 3, 3)
	v2 := dbtest.ClusteredVectors(3, 5, 5)
	if err := pg.ReplaceDocument(ctx, record("r", "doc", "v1", 3, nil), indexDocs("r", "doc", v1), nil); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("injected")
	err := pg.ReplaceDocument(ctx, record("r", "doc", "v2", 5, nil), indexDocs("r", "doc", v2), func() error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the injected failure", err)
	}
	got, err := d.GetDoc(ctx, "r", "doc")
	if err != nil {
		t.Fatal(err)
	}
	if got.ContentHash != "v1" || got.ChunkCount != 3 {
		t.Fatalf("doc = %+v, want the v1 record untouched", got)
	}
	if n := countEmbeddings(t, d, "r"); n != 3 {
		t.Fatalf("%d embedded chunks, want the 3 of v1", n)
	}
	res, _ := pg.KNNQuery(ctx, []string{"r"}, []string{"*"}, v1[1], 1)
	if len(res) != 1 || res[0].ChunkIndex != 1 || res[0].Score < 0.99 {
		t.Fatalf("v1 vector no longer answers: %+v", res)
	}

	// And a good re-index replaces the chunks (3 -> 5), not appends.
	if err := pg.ReplaceDocument(ctx, record("r", "doc", "v2", 5, nil), indexDocs("r", "doc", v2), nil); err != nil {
		t.Fatal(err)
	}
	if n := countEmbeddings(t, d, "r"); n != 5 {
		t.Fatalf("%d embedded chunks after re-index, want 5", n)
	}
}

func TestDeleteRemovesVectors(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	dbtest.Seed(t, d, "r", "a", nil, dbtest.ClusteredVectors(4, 3, 3))
	dbtest.Seed(t, d, "r", "b", nil, dbtest.ClusteredVectors(5, 2, 2))
	dbtest.Seed(t, d, "other", "c", nil, dbtest.ClusteredVectors(6, 2, 2))
	if err := d.DeleteDoc(ctx, "r", "a"); err != nil {
		t.Fatal(err)
	}
	if n := countEmbeddings(t, d, "r"); n != 2 {
		t.Fatalf("after doc delete: %d vectors in r, want 2", n)
	}
	if err := d.DeleteRepo(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if n := countEmbeddings(t, d, "r"); n != 0 {
		t.Fatalf("after repo delete: %d vectors in r, want 0", n)
	}
	if n := countEmbeddings(t, d, "other"); n != 2 {
		t.Fatalf("other repo lost vectors: %d", n)
	}
}

func TestKNNPrincipalFilter(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	pg := search.NewPGClient(d.Pool())
	vecs := dbtest.ClusteredVectors(7, 2, 2)
	dbtest.Seed(t, d, "r", "open", nil, vecs[:1])
	dbtest.Seed(t, d, "r", "secret", []string{"group:g1"}, vecs[1:])

	docs := func(principals []string) map[string]bool {
		res, err := pg.KNNQuery(ctx, []string{"r"}, principals, vecs[1], 10)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, r := range res {
			m[r.DocID] = true
		}
		return m
	}
	if got := docs([]string{"*", "user:u"}); got["secret"] || !got["open"] {
		t.Fatalf("caller without the principal sees %v, want only open", got)
	}
	if got := docs([]string{"*", "group:g1"}); !got["secret"] || !got["open"] {
		t.Fatalf("caller with the principal sees %v, want both", got)
	}
}

// Up to k rows per repo, best first by score, across repos.
func TestKNNPerRepoCap(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	pg := search.NewPGClient(d.Pool())
	vecs := dbtest.ClusteredVectors(8, 12, 2)
	dbtest.Seed(t, d, "a", "d", nil, vecs[:6])
	dbtest.Seed(t, d, "b", "d", nil, vecs[6:])
	res, err := pg.KNNQuery(ctx, []string{"a", "b"}, []string{"*"}, vecs[0], 3)
	if err != nil {
		t.Fatal(err)
	}
	per := map[string]int{}
	for i, r := range res {
		per[r.RepoID]++
		if i > 0 && r.Score > res[i-1].Score {
			t.Fatalf("not best-first at %d: %v then %v", i, res[i-1].Score, r.Score)
		}
	}
	if len(res) != 6 || per["a"] != 3 || per["b"] != 3 {
		t.Fatalf("got %d rows %v, want 3 per repo", len(res), per)
	}
}

// The statement's shape must let the planner use the HNSW index, join and
// principal predicate included.
func TestKNNQueryUsesHNSWIndex(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	vecs := dbtest.ClusteredVectors(9, 3000, 30)
	dbtest.Seed(t, d, "r", "big", nil, vecs)
	if _, err := d.Pool().Exec(ctx, `ANALYZE search_chunks; ANALYZE search_documents`); err != nil {
		t.Fatal(err)
	}
	tx, err := d.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+search.KNNSQL, *search.HalfvecLiteral(vecs[0]), []string{"r"}, []string{"*"}, 200, 10)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "search_chunks_embedding_bq_idx") {
		t.Fatalf("plan does not use the HNSW index:\n%s", plan.String())
	}
}

package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"example.com/omni-plugin-search/internal/cache"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/search"
)

// fixedEmbedder answers every text with one vector.
type fixedEmbedder struct{ vec []float32 }

func (f fixedEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = f.vec
	}
	return out, nil
}

// The semantic arm asks Postgres once for every visible repo and returns the
// hits best-first across repos, cut to k — not in per-repo order.
func TestSemanticQueryOrdersAcrossRepos(t *testing.T) {
	d := dbtest.Open(t)
	vecs := dbtest.ClusteredVectors(21, 16, 2)
	// Interleave the two repos' chunks so no repo owns the whole top k.
	for i, v := range vecs {
		repo := "a"
		if (i/2)%2 == 1 {
			repo = "b"
		}
		dbtest.Seed(t, d, repo, "doc"+string(rune('a'+i)), nil, [][]float32{v})
	}
	qc, stop := cache.New(10, time.Minute, time.Minute)
	defer stop()
	s := &server{
		db:            d,
		pgSearch:      search.NewPGClient(d.Pool()),
		queryEmbedder: fixedEmbedder{vec: vecs[0]},
		qcache:        newQueryIDStore(qc),
	}
	body, _ := json.Marshal(map[string]any{"query": "anything", "mode": "semantic", "k": 6})
	out, err := s.query(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Results []struct {
			RepoID string  `json:"repo_id"`
			Score  float32 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 6 {
		t.Fatalf("%d results, want k=6", len(resp.Results))
	}
	repos := map[string]bool{}
	for i, r := range resp.Results {
		repos[r.RepoID] = true
		if i > 0 && r.Score > resp.Results[i-1].Score {
			t.Fatalf("result %d scores %v after %v: not in score order", i, r.Score, resp.Results[i-1].Score)
		}
	}
	if len(repos) != 2 {
		t.Fatalf("hits came from %v, want both repos", repos)
	}
}

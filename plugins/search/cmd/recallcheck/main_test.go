package main

import (
	"context"
	"testing"

	"example.com/omni-plugin-search/internal/dbtest"
)

// On clustered synthetic vectors the quantized HNSW candidates plus exact
// re-rank should find nearly all of the exact top 10, and the tool must leave
// the database as it found it.
func TestMeasureRecall(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	vecs := dbtest.ClusteredVectors(11, 400, 8)
	dbtest.Seed(t, d, "a", "d", nil, vecs[:250])
	dbtest.Seed(t, d, "b", "d", nil, vecs[250:])

	var before int
	count := func() int {
		var n int
		if err := d.Pool().QueryRow(ctx, `SELECT count(*) FROM search_chunks`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before = count()

	rep, err := measure(ctx, d.Pool(), 25)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Queries != 25 {
		t.Fatalf("queries = %d, want 25", rep.Queries)
	}
	if rep.Mean < 0.9 || rep.Mean > 1 {
		t.Fatalf("mean recall@10 = %v, want in [0.9, 1]", rep.Mean)
	}
	if rep.Worst > rep.Mean || rep.Worst < 0 || rep.WorstDoc == "" {
		t.Fatalf("worst = %+v inconsistent with mean %v", rep, rep.Mean)
	}
	if after := count(); after != before {
		t.Fatalf("chunk count changed %d -> %d", before, after)
	}
}

func TestMeasureEmpty(t *testing.T) {
	d := dbtest.Open(t)
	rep, err := measure(context.Background(), d.Pool(), 10)
	if err != nil || rep.Queries != 0 {
		t.Fatalf("rep=%+v err=%v, want an empty report", rep, err)
	}
}

func TestParseVecRoundTrip(t *testing.T) {
	v, err := parseVec("[1,0.5,-0.25]")
	if err != nil || len(v) != 3 || v[1] != 0.5 || formatVec(v) != "[1,0.5,-0.25]" {
		t.Fatalf("v=%v err=%v", v, err)
	}
}

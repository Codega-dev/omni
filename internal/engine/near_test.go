package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

const chunksDSL = `
table Chunks {
  id        uuid pk
  ordinal   int
  text      text
  embedding vector(768)
}
`

// TestBuildSelect_VectorNearEmitsOrderByDistance covers the SQL
// shape: ORDER BY <col> <=> $N LIMIT k, with the vector serialised
// as the pgvector text literal.
func TestBuildSelect_VectorNearEmitsOrderByDistance(t *testing.T) {
	tbl := table(t, chunksDSL, "Chunks")
	opt := ListOptions{
		VectorNear: &VectorNearOpt{
			Column: "embedding",
			Vector: []float64{0.1, 0.2, 0.3},
			K:      5,
		},
	}
	sql, args := BuildSelect(tbl, []string{"id", "text"}, opt)
	wants := []string{
		"SELECT id, text FROM chunks",
		"ORDER BY embedding <=> $1",
		"LIMIT 5",
	}
	for _, w := range wants {
		if !strings.Contains(sql, w) {
			t.Errorf("missing %q in:\n%s", w, sql)
		}
	}
	if len(args) != 1 || args[0] != "[0.1,0.2,0.3]" {
		t.Errorf("args = %v, want [\"[0.1,0.2,0.3]\"]", args)
	}
}

// TestBuildSelect_VectorNearOverridesOrderBy confirms a caller-supplied
// OrderBy / Limit / Offset is replaced when VectorNear is set —
// similarity ordering supersedes user ordering.
func TestBuildSelect_VectorNearOverridesOrderBy(t *testing.T) {
	tbl := table(t, chunksDSL, "Chunks")
	opt := ListOptions{
		OrderBy: []OrderClause{{Column: "ordinal", Desc: true}},
		Limit:   100,
		Offset:  20,
		VectorNear: &VectorNearOpt{
			Column: "embedding",
			Vector: []float64{1, 0, 0},
			K:      3,
		},
	}
	sql, _ := BuildSelect(tbl, []string{"id"}, opt)
	if strings.Contains(sql, "ordinal DESC") {
		t.Errorf("VectorNear should replace ordinal OrderBy:\n%s", sql)
	}
	if strings.Contains(sql, "OFFSET 20") {
		t.Errorf("VectorNear should drop OFFSET:\n%s", sql)
	}
	if !strings.Contains(sql, "LIMIT 3") {
		t.Errorf("VectorNear's K should be the effective LIMIT:\n%s", sql)
	}
}

// TestSchema_NearFilterRoundTrip exercises the GraphQL filter input
// path: a query with `filter: { embedding: { _near: { vector: [...],
// k: 2 } } }` runs through predicateFromFilterArgs + listOptionsFromArgs
// + the resolver's hand-off to the DataSource. The stubSource sees the
// VectorNear option set; without a fully wired pgx backend we just
// confirm the resolver path didn't reject the input shape.
func TestSchema_NearFilterRoundTrip(t *testing.T) {
	s := parseSchema(t, chunksDSL)
	src := &nearStubSource{
		stubSource: stubSource{rows: map[string][]map[string]any{
			"Chunks": {{"id": "c1", "text": "hello"}},
		}},
	}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `{ chunks(filter: {
			embedding: { _near: { vector: [0.1, 0.2], k: 2 } }
		}) { id text } }`,
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	if src.lastOpt == nil || src.lastOpt.VectorNear == nil {
		t.Fatal("ListOptions.VectorNear not set on the stub source")
	}
	if src.lastOpt.VectorNear.K != 2 {
		t.Errorf("K = %d, want 2", src.lastOpt.VectorNear.K)
	}
	if src.lastOpt.VectorNear.Column != "embedding" {
		t.Errorf("Column = %q", src.lastOpt.VectorNear.Column)
	}
	out, _ := json.Marshal(result.Data)
	if !strings.Contains(string(out), "hello") {
		t.Errorf("response missing chunk: %s", out)
	}
}

// nearStubSource records the ListOptions a query passed in so the
// test can assert VectorNear was extracted correctly.
type nearStubSource struct {
	stubSource
	lastOpt *ListOptions
}

func (s *nearStubSource) List(ctx context.Context, t ir.TableDef, cols []string, opt ListOptions) ([]map[string]any, error) {
	captured := opt
	s.lastOpt = &captured
	return s.stubSource.List(ctx, t, cols, opt)
}

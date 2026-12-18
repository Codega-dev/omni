//go:build integration

package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5"
)

// TestIntegration_WikiSignatures proves against Postgres what the wiki plugin
// relies on for records it cannot write atomically: the table's unique
// constraint stops a second row with one person's number, a batch that fails
// part way leaves its earlier rows behind and no later one, and the columns the
// plugin leaves out take their defaults. Skips without a live Postgres.
func TestIntegration_WikiSignatures(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), testDBURL())
	if err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	_ = conn.Close(context.Background())

	_, fragment := wikiMergedSchema(t)
	h := newHarness(t, fragment)
	_, docs, _ := wikiSignSource(t)
	const reqID = "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0001"
	insert := func(batch string, paths ...string) *graphql.Result {
		var in []any
		for _, p := range paths {
			in = append(in, map[string]any{
				"kind": "signed", "draft": "d", "requestId": reqID, "pagePath": p, "email": "ana@example.com",
				"seq": 1, "name": "Ana", "fingerprint": "v1:x", "batchId": batch, "batchSize": len(paths),
			})
		}
		return graphql.Do(graphql.Params{Schema: h.schema, RequestString: docs["signInsertDoc"],
			VariableValues: map[string]any{"input": in}, Context: context.Background()})
	}
	const one, two = "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f000a", "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f000b"
	if res := insert(one, "a.md", "b.md"); len(res.Errors) > 0 {
		t.Fatalf("first batch: %v", res.Errors)
	}
	res := insert(two, "new.md", "a.md", "later.md")
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Message, "unique violation on WikiSignatures") {
		t.Fatalf("a repeated row: %v", res.Errors)
	}
	rows := wikiDo(t, h.schema, docs["signRowsDoc"], map[string]any{
		"filter": map[string]any{"requestId": map[string]any{"_eq": reqID}}, "limit": 10, "offset": 0})
	if n := strings.Count(rows, two); n != 1 || strings.Contains(rows, "later.md") || strings.Count(rows, one) != 2 {
		t.Fatalf("rows after a batch that failed part way: %s", rows)
	}
	if !strings.Contains(rows, `"meaning":""`) || strings.Contains(rows, `"createdAt":null`) {
		t.Errorf("defaults: %s", rows)
	}
}

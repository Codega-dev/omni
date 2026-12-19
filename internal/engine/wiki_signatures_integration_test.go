//go:build integration

package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"
	"github.com/jackc/pgx/v5"
)

// TestIntegration_WikiSignatures proves against Postgres what the wiki plugin
// relies on for records it cannot write atomically: the table's unique
// constraint stops a second row with one person's number, a batch that fails
// part way leaves its earlier rows behind and no later one, the columns the
// plugin leaves out take their defaults, and the approvals of a lost signer and
// of a deletion are kept as they were made. Skips without a live Postgres.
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

	// A draft that takes a published page's signers off it, or deletes the page,
	// is approved by one of them. The table as it is holds both: the person need
	// not be on the page any more, and a deletion differs in its fingerprint
	// alone, so nobody can take the one row for the other.
	const drop = "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0002"
	deletion := "deletion-v1:" + strings.Repeat("ab", 32)
	row := func(kind, path, email, fingerprint, batch string, seq int, refersTo string) map[string]any {
		r := map[string]any{
			"kind": kind, "draft": "d", "requestId": drop, "pagePath": path, "email": email, "seq": seq, "name": "N",
			"meaning": "approved", "fingerprint": fingerprint, "batchId": batch, "batchSize": 1,
		}
		if refersTo != "" {
			r["refersTo"] = refersTo
		}
		return r
	}
	add := func(r map[string]any) (string, []gqlerrors.FormattedError) {
		res := graphql.Do(graphql.Params{Schema: h.schema, RequestString: docs["signInsertDoc"],
			VariableValues: map[string]any{"input": []any{r}}, Context: context.Background()})
		if len(res.Errors) > 0 {
			return "", res.Errors
		}
		got := res.Data.(map[string]any)["createWikiSignaturesBulk"].([]any)[0].(map[string]any)
		return fmt.Sprint(got["id"]), nil
	}
	mustAdd := func(r map[string]any) string {
		t.Helper()
		id, errs := add(r)
		if len(errs) > 0 {
			t.Fatalf("%v: %v", r, errs)
		}
		return id
	}
	batch := func(n int) string { return fmt.Sprintf("7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f01%02d", n) }
	const was, next, publisher = "was@example.com", "next@example.com", "cam@example.com"
	oldSigner := mustAdd(row("signed", "kept.md", was, "v1:kept", batch(1), 1, ""))
	newSigner := mustAdd(row("signed", "kept.md", next, "v1:kept", batch(2), 1, ""))
	gone := mustAdd(row("signed", "gone.md", was, deletion, batch(3), 1, ""))
	// The other of the two who could approve signs at the same moment.
	if _, errs := add(row("signed", "gone.md", next, deletion, batch(4), 1, "")); len(errs) > 0 {
		t.Errorf("a second approval of one deletion: %v", errs)
	}
	if _, errs := add(row("signed", "gone.md", was, deletion, batch(5), 1, "")); len(errs) == 0 || !strings.Contains(errs[0].Message, "unique violation on WikiSignatures") {
		t.Errorf("the same approval twice: %v", errs)
	}
	for i, of := range []struct{ path, fingerprint, id string }{{"kept.md", "v1:kept", oldSigner}, {"kept.md", "v1:kept", newSigner}, {"gone.md", deletion, gone}} {
		mustAdd(row("published", of.path, publisher, of.fingerprint, batch(6+i), 1+i, of.id))
	}
	mustAdd(row("withdrawn", "gone.md", was, deletion, batch(9), 2, gone))
	history := func(path string) string {
		return wikiDo(t, h.schema, docs["signNewestRowsDoc"], map[string]any{"filter": map[string]any{"pagePath": map[string]any{"_eq": path}}, "limit": 10})
	}
	if kept := history("kept.md"); strings.Count(kept, `"fingerprint":"v1:kept"`) != 4 || strings.Count(kept, `"email":"`+was+`"`) != 1 ||
		!strings.Contains(kept, `"refersTo":"`+oldSigner+`"`) || strings.Contains(kept, "deletion-v1:") {
		t.Errorf("a page that lost a signer: %s", kept)
	}
	if page := history("gone.md"); strings.Count(page, `"fingerprint":"`+deletion+`"`) != 4 || strings.Count(page, `"kind":"withdrawn"`) != 1 ||
		strings.Count(page, `"refersTo":"`+gone+`"`) != 2 {
		t.Errorf("a deleted page: %s", page)
	}
}

package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"github.com/graphql-go/graphql"
)

// Mutation idempotency keys: retried creates/updates with the same
// X-Idempotency-Key return the original result instead of re-applying.
// Keys scope per principal and expire after 24h; the ledger table is
// engine-written only.

const idemTestDSL = `
table Things {
  id   uuid pk default(gen_random_uuid())
  name text
}

table IdempotencyKeys {
  key        text pk
  user_id    uuid filter
  operation  text filter
  result     jsonb ?
  created_at timestamptz ?
}
`

func idemSchema(t *testing.T, rows map[string][]map[string]any) (graphql.Schema, *stubSource) {
	t.Helper()
	s := parseSchema(t, idemTestDSL)
	ds := &stubSource{rows: rows}
	gqlSchema, err := BuildGraphQLSchema(s, ds, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, ds
}

func idemCtx(user, key string) context.Context {
	ctx := auth.WithUser(context.Background(), auth.User{ID: user})
	return WithIdempotencyKey(ctx, key)
}

func doCreate(t *testing.T, gqlSchema graphql.Schema, ctx context.Context, name string) map[string]any {
	t.Helper()
	res := graphql.Do(graphql.Params{
		Schema:         gqlSchema,
		Context:        ctx,
		RequestString:  `mutation($n: String!) { createThings(input: {name: $n}) { id name } }`,
		VariableValues: map[string]any{"n": name},
	})
	if len(res.Errors) > 0 {
		t.Fatalf("createThings errors: %+v", res.Errors)
	}
	row, _ := res.Data.(map[string]any)["createThings"].(map[string]any)
	return row
}

func countLog(ds *stubSource, entry string) int {
	n := 0
	for _, e := range ds.log {
		if e == entry {
			n++
		}
	}
	return n
}

func TestIdempotency_CreateTwiceReplays(t *testing.T) {
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {}})
	ctx := idemCtx("u1", "k1")
	first := doCreate(t, gqlSchema, ctx, "a")
	second := doCreate(t, gqlSchema, ctx, "a")
	if countLog(ds, "insert Things") != 1 {
		t.Errorf("inserts = %d, want 1 (second create must replay)", countLog(ds, "insert Things"))
	}
	if first["id"] != second["id"] {
		t.Errorf("replay returned id %v, want original %v", second["id"], first["id"])
	}
}

func TestIdempotency_DifferentKeyExecutes(t *testing.T) {
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {}})
	a := doCreate(t, gqlSchema, idemCtx("u1", "k1"), "a")
	b := doCreate(t, gqlSchema, idemCtx("u1", "k2"), "b")
	if countLog(ds, "insert Things") != 2 {
		t.Errorf("inserts = %d, want 2", countLog(ds, "insert Things"))
	}
	if a["id"] == b["id"] {
		t.Errorf("distinct keys returned same id %v", a["id"])
	}
}

func TestIdempotency_ScopedPerUser(t *testing.T) {
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {}})
	doCreate(t, gqlSchema, idemCtx("u1", "k1"), "a")
	doCreate(t, gqlSchema, idemCtx("u2", "k1"), "a")
	if countLog(ds, "insert Things") != 2 {
		t.Error("same key across principals must not replay: keys never cross users")
	}
}

func TestIdempotency_ExpiredReexecutes(t *testing.T) {
	stale := map[string]any{
		"key": "u1\x00createThings\x00k1", "user_id": "u1", "operation": "createThings",
		"result": `{"id":"old","name":"a"}`, "created_at": time.Now().UTC().Add(-25 * time.Hour),
	}
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {stale}})
	row := doCreate(t, gqlSchema, idemCtx("u1", "k1"), "a")
	if countLog(ds, "insert Things") != 1 {
		t.Fatal("expired key must re-execute")
	}
	if row["id"] == "old" {
		t.Error("returned stale result, want the fresh row")
	}
}

func TestIdempotency_NoKeyNormal(t *testing.T) {
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {}})
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1"})
	doCreate(t, gqlSchema, ctx, "a")
	doCreate(t, gqlSchema, ctx, "a")
	if countLog(ds, "insert Things") != 2 {
		t.Error("keyless mutations must always execute")
	}
}

func TestIdempotency_UpdateTwiceReplays(t *testing.T) {
	rows := map[string][]map[string]any{
		"Things":          {{"id": "t1", "name": "old"}},
		"IdempotencyKeys": {},
	}
	gqlSchema, ds := idemSchema(t, rows)
	mut := `mutation { updateThings(id: "t1", input: {name: "new"}) { id name } }`
	run := func(key string) map[string]any {
		res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: idemCtx("u1", key), RequestString: mut})
		if len(res.Errors) > 0 {
			t.Fatalf("updateThings errors: %+v", res.Errors)
		}
		row, _ := res.Data.(map[string]any)["updateThings"].(map[string]any)
		return row
	}
	first := run("k9")
	second := run("k9")
	if countLog(ds, "update Things") != 1 {
		t.Errorf("updates = %d, want 1", countLog(ds, "update Things"))
	}
	if first["name"] != "new" || second["name"] != "new" {
		t.Errorf("rows = %v / %v, want new/new", first, second)
	}
}

func TestIdempotency_OverlongKeyIgnored(t *testing.T) {
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {}})
	ctx := idemCtx("u1", strings.Repeat("k", 200))
	doCreate(t, gqlSchema, ctx, "a")
	doCreate(t, gqlSchema, ctx, "a")
	if countLog(ds, "insert Things") != 2 {
		t.Error("overlong keys must ride through as unset")
	}
}

func TestIdempotency_UnparseableRowMisses(t *testing.T) {
	bad := map[string]any{
		"key": "u1\x00createThings\x00k1", "user_id": "u1", "operation": "createThings",
		"result": `{"id":"old"}`, "created_at": "garbage",
	}
	gqlSchema, ds := idemSchema(t, map[string][]map[string]any{"Things": {}, "IdempotencyKeys": {bad}})
	row := doCreate(t, gqlSchema, idemCtx("u1", "k1"), "a")
	if countLog(ds, "insert Things") != 1 {
		t.Fatal("unparseable row must miss")
	}
	if row["id"] == "old" {
		t.Error("returned corrupt result, want fresh execution")
	}
}

func TestIdempotency_GuardDeniesDirectWrites(t *testing.T) {
	s := parseSchema(t, idemTestDSL)
	h := NewHooks()
	RegisterBuiltinHooks(s, &stubSource{}, h)
	ctx := context.Background()
	tbl := s.Tables["IdempotencyKeys"]
	if err := h.RunBeforeCreate(ctx, tbl, map[string]any{"key": "x"}); err == nil {
		t.Error("direct create on ledger accepted, want denial")
	}
	if err := h.RunBeforeUpdate(ctx, tbl, "x", map[string]any{}); err == nil {
		t.Error("direct update on ledger accepted, want denial")
	}
	if err := h.RunBeforeDelete(ctx, tbl, "x"); err == nil {
		t.Error("direct delete on ledger accepted, want denial")
	}
}

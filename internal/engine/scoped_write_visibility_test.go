package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

// Scoped-write visibility tests (Epic 1187.1): an update or delete of a
// row whose group_id is outside the caller's Visible set must answer
// exactly like an id that does not exist — same result, same error text,
// nothing written, no event published.

const scopedWriteDSL = `
table Invoices {
  id       uuid pk
  group_id uuid ? ->Invoices.id
  amount   int
  @scoped
}
`

// scopedWriteUserCtx names a human caller; visibility is driven by the
// GroupResolver the schema is built with (static groups, as in the other
// scoped tests), so the ctx only carries identity.
func scopedWriteUserCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func newScopedWriteSchema(t *testing.T, groups GroupResolver, rows []map[string]any) (graphql.Schema, *stubSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedWriteDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Invoices": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, groups)
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, groups, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

func scopedWriteDo(t *testing.T, schema graphql.Schema, ctx context.Context, q string) *graphql.Result {
	t.Helper()
	return graphql.Do(graphql.Params{Schema: schema, RequestString: q, Context: ctx})
}

func scopedWriteErrText(res *graphql.Result) string {
	if len(res.Errors) == 0 {
		return ""
	}
	// A nil-row update errors on whichever non-nullable field
	// graphql-go resolves first (map order), so the field name is
	// unstable; the shape is what must match.
	msg := res.Errors[0].Message
	if i := len("Cannot return null for non-nullable field "); len(msg) > i && msg[:i] == "Cannot return null for non-nullable field " {
		if j := len(msg) - 1; msg[j] == '.' {
			msg = msg[:i] + "*" + msg[j:]
		}
	}
	return msg
}

func TestScopedUpdate_OutOfReachMatchesMissingID(t *testing.T) {
	rows := []map[string]any{
		{"id": "hidden", "group_id": "gB", "amount": 1},
	}
	gqlSchema, src := newScopedWriteSchema(t, staticGroups("gA"), rows)
	ctx := scopedWriteUserCtx("u-a")

	hidden := scopedWriteDo(t, gqlSchema, ctx,
		`mutation { updateInvoices(id: "hidden", input: { amount: 99 }) { id amount } }`)
	missing := scopedWriteDo(t, gqlSchema, ctx,
		`mutation { updateInvoices(id: "no-such-id", input: { amount: 99 }) { id amount } }`)

	if scopedWriteErrText(hidden) != scopedWriteErrText(missing) {
		t.Fatalf("hidden error %q != missing error %q", scopedWriteErrText(hidden), scopedWriteErrText(missing))
	}
	hb, _ := json.Marshal(hidden.Data)
	mb, _ := json.Marshal(missing.Data)
	if string(hb) != string(mb) {
		t.Fatalf("hidden data %s != missing data %s", hb, mb)
	}
	if len(src.rows["Invoices"]) != 1 || src.rows["Invoices"][0]["amount"] != 1 {
		t.Fatalf("hidden row changed: %+v", src.rows["Invoices"])
	}
}

func TestScopedDelete_OutOfReachMatchesMissingID(t *testing.T) {
	rows := []map[string]any{
		{"id": "hidden", "group_id": "gB", "amount": 1},
	}
	gqlSchema, src := newScopedWriteSchema(t, staticGroups("gA"), rows)
	ctx := scopedWriteUserCtx("u-a")

	hidden := scopedWriteDo(t, gqlSchema, ctx, `mutation { deleteInvoices(id: "hidden") }`)
	missing := scopedWriteDo(t, gqlSchema, ctx, `mutation { deleteInvoices(id: "no-such-id") }`)

	if scopedWriteErrText(hidden) != scopedWriteErrText(missing) {
		t.Fatalf("hidden error %q != missing error %q", scopedWriteErrText(hidden), scopedWriteErrText(missing))
	}
	hb, _ := json.Marshal(hidden.Data)
	mb, _ := json.Marshal(missing.Data)
	if string(hb) != string(mb) {
		t.Fatalf("hidden data %s != missing data %s", hb, mb)
	}
	if len(src.rows["Invoices"]) != 1 {
		t.Fatalf("hidden row was deleted: %+v", src.rows["Invoices"])
	}
}

func TestScopedUpdate_InReachChildGroupSucceeds(t *testing.T) {
	rows := []map[string]any{
		{"id": "child", "group_id": "gA.child", "amount": 1},
	}
	gqlSchema, src := newScopedWriteSchema(t,
		staticSubtree([]string{"gA"}, []string{"gA", "gA.child"}), rows)
	res := scopedWriteDo(t, gqlSchema, scopedWriteUserCtx("u-a"),
		`mutation { updateInvoices(id: "child", input: { amount: 2 }) { id amount } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("child-group update refused: %v", res.Errors)
	}
	if src.rows["Invoices"][0]["amount"] != 2 {
		t.Fatalf("row not updated: %+v", src.rows["Invoices"])
	}
}

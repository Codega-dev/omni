package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

// Ticket write visibility (Epic 1187.1): a ticket kind update and a
// generic tickets update of a row in a group outside the caller's
// Visible set answer exactly like an id that does not exist.

const scopedTicketDSL = `
table Groups {
  id   uuid pk
  name text
}

table Tickets {
  id         uuid pk
  group_id   uuid ? ->Groups.id
  kind       text default('ticket')
  path       ltree ?
  parent_id  uuid ? ->Tickets.id
  title      text
  state_id   uuid ?
  assignee_id uuid ?
  @scoped
}

ticket Bugs {
  note text ?
}
`

func newScopedTicketSchema(t *testing.T, groups GroupResolver, rows map[string][]map[string]any) (graphql.Schema, *stubSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedTicketDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: rows}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, groups)
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, groups, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

func scopedTicketDo(t *testing.T, schema graphql.Schema, ctx context.Context, q string) *graphql.Result {
	t.Helper()
	return graphql.Do(graphql.Params{Schema: schema, RequestString: q, Context: ctx})
}

func TestScopedTicketKindUpdate_OutOfReachMatchesMissingID(t *testing.T) {
	rows := map[string][]map[string]any{
		"Tickets": {
			{"id": "b1", "group_id": "gB", "kind": "bugs", "title": "hidden", "path": "b1"},
		},
		"Bugs": {
			{"id": "b1", "group_id": "gB", "kind": "bugs", "title": "hidden", "path": "b1", "note": "hidden"},
		},
	}
	gqlSchema, src := newScopedTicketSchema(t, staticGroups("gA"), rows)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-a", Kind: "human"})

	hidden := scopedTicketDo(t, gqlSchema, ctx,
		`mutation { updateBugs(id: "b1", input: { title: "changed" }) { id title } }`)
	missing := scopedTicketDo(t, gqlSchema, ctx,
		`mutation { updateBugs(id: "no-such-id", input: { title: "changed" }) { id title } }`)

	if scopedWriteErrText(hidden) != scopedWriteErrText(missing) {
		t.Fatalf("hidden error %q != missing error %q", scopedWriteErrText(hidden), scopedWriteErrText(missing))
	}
	hb, _ := json.Marshal(hidden.Data)
	mb, _ := json.Marshal(missing.Data)
	if string(hb) != string(mb) {
		t.Fatalf("hidden data %s != missing data %s", hb, mb)
	}
	if src.rows["Tickets"][0]["title"] != "hidden" {
		t.Fatalf("hidden anchor row changed: %+v", src.rows["Tickets"])
	}
}

func TestScopedTicketsUpdate_OutOfReachMatchesMissingID(t *testing.T) {
	rows := map[string][]map[string]any{
		"Tickets": {
			{"id": "t1", "group_id": "gB", "kind": "ticket", "title": "hidden", "path": "t1"},
		},
	}
	gqlSchema, src := newScopedTicketSchema(t, staticGroups("gA"), rows)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-a", Kind: "human"})

	hidden := scopedTicketDo(t, gqlSchema, ctx,
		`mutation { updateTickets(id: "t1", input: { title: "changed" }) { id title } }`)
	missing := scopedTicketDo(t, gqlSchema, ctx,
		`mutation { updateTickets(id: "no-such-id", input: { title: "changed" }) { id title } }`)

	if scopedWriteErrText(hidden) != scopedWriteErrText(missing) {
		t.Fatalf("hidden error %q != missing error %q", scopedWriteErrText(hidden), scopedWriteErrText(missing))
	}
	hb, _ := json.Marshal(hidden.Data)
	mb, _ := json.Marshal(missing.Data)
	if string(hb) != string(mb) {
		t.Fatalf("hidden data %s != missing data %s", hb, mb)
	}
	if src.rows["Tickets"][0]["title"] != "hidden" {
		t.Fatalf("hidden row changed: %+v", src.rows["Tickets"])
	}
}

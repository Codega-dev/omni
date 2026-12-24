package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// Hidden-vs-missing through the real permission path (Epic 1187.2):
// RegisterPermissionHooks and a real permissions engine, with a
// WriteScope matching the fixed cmd/omni writeScope — a missing stored
// row adds no anchor, an existing row anchors at its group's path.
// A caller whose only write grant is in A must get the same result and
// error text for a hidden B row as for a missing id, on plain update
// and delete, on a ticket kind's update and on the generic tickets
// update; likewise for a caller with no write grant at all. The B row
// is unchanged and no event is published.

type captureSource struct {
	stubSource
	events []eventbus.Event
}

func (s *captureSource) Publish(_ context.Context, e eventbus.Event) error {
	s.events = append(s.events, e)
	return nil
}

// hiddenScope anchors an existing row at its group's path and a
// patch-named group at that path; a missing row adds no anchor (the
// table-level check decides), exactly like the fixed writeScope.
type hiddenScope struct {
	rowPath map[string]string
}

func (s hiddenScope) TargetPaths(_ context.Context, _ string, id any, values map[string]any) ([]string, error) {
	if id != nil {
		if p, ok := s.rowPath[id.(string)]; ok {
			return []string{p}, nil
		}
	}
	if g, ok := values["group_id"].(string); ok && g != "" {
		return []string{g}, nil
	}
	return nil, nil
}

// hiddenPerms grants write/delete only for the caller's granted roots:
// a grant in A reaches A and its subtree, and a table-level check
// (TargetPath "") is satisfied by any grant in A. Callers with no
// grant get nothing, including the table-level check.
func hiddenPerms(roots ...string) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if q.Action != "write" && q.Action != "delete" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		if q.TargetPath == "" {
			if len(roots) == 0 {
				return nil, nil
			}
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		for _, r := range roots {
			if q.TargetPath == r || len(q.TargetPath) > len(r) && q.TargetPath[:len(r)+1] == r+"." {
				return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
			}
		}
		return nil, nil
	})
}

func hiddenPlainSchema(t *testing.T, eng *permissions.Engine, scope hiddenScope, rows []map[string]any) (graphql.Schema, *captureSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedWriteDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &captureSource{stubSource: stubSource{rows: map[string][]map[string]any{"Invoices": rows}}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, staticGroups("system.a"))
	RegisterPermissionHooks(hooks, eng, nil, scope, src, s)
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, staticGroups("system.a"), nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

func hiddenTicketSchema(t *testing.T, eng *permissions.Engine, scope hiddenScope, rows map[string][]map[string]any) (graphql.Schema, *captureSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedTicketDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &captureSource{stubSource: stubSource{rows: rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, staticGroups("system.a"))
	RegisterPermissionHooks(hooks, eng, nil, scope, src, s)
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, staticGroups("system.a"), nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

func hiddenSameAnswer(t *testing.T, schema graphql.Schema, src *captureSource, ctx context.Context, hiddenQ, missingQ string) {
	t.Helper()
	src.events = nil
	hidden := scopedWriteDo(t, schema, ctx, hiddenQ)
	if len(src.events) != 0 {
		t.Fatalf("hidden write published events: %+v", src.events)
	}
	missing := scopedWriteDo(t, schema, ctx, missingQ)
	if scopedWriteErrText(hidden) != scopedWriteErrText(missing) {
		t.Fatalf("hidden error %q != missing error %q", scopedWriteErrText(hidden), scopedWriteErrText(missing))
	}
	hb, _ := json.Marshal(hidden.Data)
	mb, _ := json.Marshal(missing.Data)
	if string(hb) != string(mb) {
		t.Fatalf("hidden data %s != missing data %s", hb, mb)
	}
}

func hiddenUserCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func TestHiddenVsMissing_PlainUpdate_Delete_AOnlyGrant(t *testing.T) {
	scope := hiddenScope{rowPath: map[string]string{"hidden": "system.b"}}
	rows := []map[string]any{{"id": "hidden", "group_id": "system.b", "amount": 1}}
	schema, src := hiddenPlainSchema(t, hiddenPerms("system.a"), scope, rows)
	ctx := hiddenUserCtx("u-a")

	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateInvoices(id: "hidden", input: { amount: 99 }) { id amount } }`,
		`mutation { updateInvoices(id: "no-such-id", input: { amount: 99 }) { id amount } }`)
	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { deleteInvoices(id: "hidden") }`,
		`mutation { deleteInvoices(id: "no-such-id") }`)

	if len(src.rows["Invoices"]) != 1 || src.rows["Invoices"][0]["amount"] != 1 {
		t.Fatalf("B row changed: %+v", src.rows["Invoices"])
	}
	// (Events from the missing-id delete are pre-existing behaviour;
	// hiddenSameAnswer already asserted the hidden writes published none.)
}

func TestHiddenVsMissing_PlainUpdate_Delete_NoWriteGrant(t *testing.T) {
	scope := hiddenScope{rowPath: map[string]string{"hidden": "system.b"}}
	rows := []map[string]any{{"id": "hidden", "group_id": "system.b", "amount": 1}}
	schema, src := hiddenPlainSchema(t, hiddenPerms(), scope, rows)
	ctx := hiddenUserCtx("u-none")

	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateInvoices(id: "hidden", input: { amount: 99 }) { id amount } }`,
		`mutation { updateInvoices(id: "no-such-id", input: { amount: 99 }) { id amount } }`)
	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { deleteInvoices(id: "hidden") }`,
		`mutation { deleteInvoices(id: "no-such-id") }`)

	if len(src.rows["Invoices"]) != 1 || src.rows["Invoices"][0]["amount"] != 1 {
		t.Fatalf("B row changed: %+v", src.rows["Invoices"])
	}
}

func TestHiddenVsMissing_TicketKindAndTickets_AOnlyGrant(t *testing.T) {
	scope := hiddenScope{rowPath: map[string]string{"b1": "system.b", "t1": "system.b"}}
	rows := map[string][]map[string]any{
		"Tickets": {
			{"id": "b1", "group_id": "system.b", "kind": "bugs", "title": "hidden", "path": "b1"},
			{"id": "t1", "group_id": "system.b", "kind": "ticket", "title": "hidden", "path": "t1"},
		},
		"Bugs": {
			{"id": "b1", "group_id": "system.b", "kind": "bugs", "title": "hidden", "path": "b1", "note": "hidden"},
		},
	}
	schema, src := hiddenTicketSchema(t, hiddenPerms("system.a"), scope, rows)
	ctx := hiddenUserCtx("u-a")

	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateBugs(id: "b1", input: { title: "changed" }) { id title } }`,
		`mutation { updateBugs(id: "no-such-id", input: { title: "changed" }) { id title } }`)
	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateTickets(id: "t1", input: { title: "changed" }) { id title } }`,
		`mutation { updateTickets(id: "no-such-id", input: { title: "changed" }) { id title } }`)

	if src.rows["Tickets"][0]["title"] != "hidden" || src.rows["Tickets"][1]["title"] != "hidden" {
		t.Fatalf("B rows changed: %+v", src.rows["Tickets"])
	}
}

func TestHiddenVsMissing_TicketKindAndTickets_NoWriteGrant(t *testing.T) {
	scope := hiddenScope{rowPath: map[string]string{"b1": "system.b", "t1": "system.b"}}
	rows := map[string][]map[string]any{
		"Tickets": {
			{"id": "b1", "group_id": "system.b", "kind": "bugs", "title": "hidden", "path": "b1"},
			{"id": "t1", "group_id": "system.b", "kind": "ticket", "title": "hidden", "path": "t1"},
		},
		"Bugs": {
			{"id": "b1", "group_id": "system.b", "kind": "bugs", "title": "hidden", "path": "b1", "note": "hidden"},
		},
	}
	schema, src := hiddenTicketSchema(t, hiddenPerms(), scope, rows)
	ctx := hiddenUserCtx("u-none")

	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateBugs(id: "b1", input: { title: "changed" }) { id title } }`,
		`mutation { updateBugs(id: "no-such-id", input: { title: "changed" }) { id title } }`)
	hiddenSameAnswer(t, schema, src, ctx,
		`mutation { updateTickets(id: "t1", input: { title: "changed" }) { id title } }`,
		`mutation { updateTickets(id: "no-such-id", input: { title: "changed" }) { id title } }`)

	if src.rows["Tickets"][0]["title"] != "hidden" || src.rows["Tickets"][1]["title"] != "hidden" {
		t.Fatalf("B rows changed: %+v", src.rows["Tickets"])
	}
}

// A datasource or group-resolver error in scopeHidden fails closed: the
// write is refused with that error, not treated as "not hidden".
func TestScopeHidden_FailsClosed(t *testing.T) {
	errBoom := errors.New("boom")

	// Group-resolver error: build with a resolver that errors.
	s, err := parser.Parse("t.dsl", []byte(scopedWriteDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &captureSource{stubSource: stubSource{rows: map[string][]map[string]any{
		"Invoices": {{"id": "hidden", "group_id": "system.b", "amount": 1}},
	}}}
	groups := func(context.Context) (GroupSet, error) { return GroupSet{}, errBoom }
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, groups)
	RegisterPermissionHooks(hooks, hiddenPerms("system.a"), nil, hiddenScope{rowPath: map[string]string{"hidden": "system.b"}}, src, s)
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, groups, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := scopedWriteDo(t, gqlSchema, hiddenUserCtx("u-a"),
		`mutation { updateInvoices(id: "hidden", input: { amount: 99 }) { id amount } }`)
	if len(res.Errors) == 0 || res.Errors[0].Message != errBoom.Error() {
		t.Fatalf("group-resolver error must fail closed: %v", res.Errors)
	}
	if src.rows["Invoices"][0]["amount"] != 1 {
		t.Fatalf("row changed on failed-closed write: %+v", src.rows["Invoices"])
	}
}

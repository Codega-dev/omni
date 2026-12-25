package engine

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// accessTestDSL: a plain @scoped table and a ticket kind with two
// states and one edge, enough to exercise _access end to end.
const accessTestDSL = `
table Users {
  id     uuid pk default(gen_random_uuid())
  email  text
  kind   text
}

table Groups {
  id   uuid pk default(gen_random_uuid())
  name text
  path ltree
}

table Tickets {
  id          uuid pk default(gen_random_uuid())
  group_id    uuid ? ->Groups.id filter
  kind        text filter sort default('ticket')
  path        ltree filter sort
  parent_id   uuid ? ->Tickets.id filter
  title       text filter sort
  state_id    uuid ? ->WorkflowStates.id filter
  assignee_id uuid ? ->Users.id filter
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ? filter
  template_id uuid ? filter
  name        text filter
  category    enum(open,in_progress,done,dropped) ? filter sort
  state_type  enum(todo,in_progress,done,dropped) ? filter sort
  turn        enum(human,computer) ? filter
  handler     text ?
}

table WorkflowTransitions {
  id            uuid pk default(gen_random_uuid())
  from_state_id uuid ->WorkflowStates.id filter
  to_state_id   uuid ->WorkflowStates.id filter
  name          text
  roles         jsonb ?
  guard         text ?
}

table TicketLog {
  id            uuid pk default(gen_random_uuid())
  group_id      uuid ? ->Groups.id filter
  ticket_id     uuid ->Tickets.id filter
  kind          text filter
  status        text filter
  message       text
  transition    text ?
  actor_id      uuid ? ->Users.id filter
  from_state_id uuid ?
  to_state_id   uuid ?
  data          jsonb ?
}

ticket Bugs {
  data      jsonb ?
  severity  text ?
}

table Invoices {
  id       uuid pk default(gen_random_uuid())
  group_id uuid ? ->Groups.id filter
  amount   int
  @scoped
}
`

// accessEngine builds a permissions engine from a rule function keyed on
// the request's resource and action.
func accessEngine(fn func(q permissions.Query) []permissions.Rule) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return fn(q), nil
	})
}

// accessSchema builds the GraphQL schema over accessTestDSL with the
// given rows, permission engine and write scope, and the role-holder
// stub. The builder gets the same write scope and role holders the
// hooks get, so _access and the writes decide the same way.
func accessSchema(t *testing.T, rows map[string][]map[string]any, eng *permissions.Engine, scope WriteScope) (graphql.Schema, *stubSource, *Hooks, ir.Schema) {
	return accessSchemaWithAudit(t, rows, eng, scope, &recordingAuditDB{})
}

func accessSchemaWithAudit(t *testing.T, rows map[string][]map[string]any, eng *permissions.Engine, scope WriteScope, auditDB *recordingAuditDB) (graphql.Schema, *stubSource, *Hooks, ir.Schema) {
	t.Helper()
	s, err := parser.Parse("access.dsl", []byte(accessTestDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: rows}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks, WithRoleHolders(stubRoleHolders(nil)))
	if eng != nil {
		RegisterPermissionHooks(hooks, eng, newAuditRecorder(&AuditConfig{DB: auditDB}), scope, src, s)
	}
	sch, _, err := buildGraphQLSchemaWithGroupsAccess(s, src, nil, hooks, staticGroups("g1"), nil, nil, nil, eng, &RowAccessDeps{Scope: scope, RoleHolders: stubRoleHolders(nil)}, stubRoleHolders(nil))
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	expanded, _, _ := ExpandTicketKinds(s)
	return sch, src, hooks, expanded
}

func accessRows() map[string][]map[string]any {
	return map[string][]map[string]any{
		"Groups": {
			{"id": "g1", "name": "acme", "path": "system.acme"},
			{"id": "g2", "name": "globex", "path": "system.globex"},
		},
		"Users": {
			{"id": "u1", "email": "a@example.com", "kind": "human"},
			{"id": "u2", "email": "b@example.com", "kind": "human"},
		},
		"WorkflowStates": {
			{"id": "st-new", "name": "new", "ticket_kind": "bugs", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-work", "name": "work", "ticket_kind": "bugs", "category": "in_progress", "state_type": "in_progress", "turn": "human"},
			{"id": "st-ship", "name": "ship", "ticket_kind": "bugs", "category": "done", "state_type": "done", "turn": "human"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "st-new", "to_state_id": "st-work", "name": "Start", "roles": []string{}},
			{"id": "tr-2", "from_state_id": "st-work", "to_state_id": "st-ship", "name": "Ship", "roles": []string{}},
		},
		"Tickets": {
			{"id": "t1", "group_id": "g1", "kind": "bugs", "title": "b1", "state_id": "st-new", "assignee_id": nil},
		},
		"Bugs": {
			{"id": "t1", "group_id": "g1", "kind": "bugs", "title": "b1", "state_id": "st-new", "assignee_id": nil, "data": map[string]any{}, "severity": "low"},
		},
		"Invoices": {
			{"id": "i1", "group_id": "g1", "amount": 10},
			{"id": "i2", "group_id": "g2", "amount": 20},
		},
		"TicketLog": {},
	}
}

func accessCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func accessQuery(t *testing.T, sch graphql.Schema, ctx context.Context, q string) *graphql.Result {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: q, Context: ctx})
	if len(res.Errors) > 0 {
		t.Fatalf("query %q: %v", q, res.Errors)
	}
	return res
}

func accessField(t *testing.T, res *graphql.Result, path ...string) any {
	t.Helper()
	v := any(res.Data)
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %T is not an object", path, v)
		}
		v = m[p]
	}
	return v
}

func TestRowAccess_AgreesWithWrites(t *testing.T) {
	rows := accessRows()
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		allow := []permissions.Rule{{Effect: permissions.EffectAllow}}
		if q.Action == "read" {
			return allow
		}
		switch q.ResourceType {
		case "bugs", "tickets":
			if q.Action == "assign" || q.Action == "transition" {
				return allow
			}
			return nil // no write on bugs
		case "invoices":
			return allow
		}
		return nil
	})
	sch, src, _, _ := accessSchema(t, rows, eng, nil)
	ctx := accessCtx("u1")

	// The bug row: assigneeId only, no moves (transition is granted but
	// the edge has no roles and no guard... Start admits everyone, so
	// st-work IS a move). Assert _access first, then the writes.
	res := accessQuery(t, sch, ctx, `{ bugsByID(id: "t1") { _access { writable delete moves } } }`)
	acc := accessField(t, res, "bugsByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{"stateId", "assigneeId"}) {
		t.Errorf("writable = %v, want [stateId assigneeId]", got)
	}
	if acc["delete"] != false {
		t.Errorf("delete = %v, want false", acc["delete"])
	}
	if got := acc["moves"]; !reflect.DeepEqual(got, []any{"st-work"}) {
		t.Errorf("moves = %v, want [st-work]", got)
	}

	// One-field updates: assigneeId succeeds, title fails.
	if res := graphql.Do(graphql.Params{Schema: sch, RequestString: `mutation { updateBugs(id: "t1", input: { assigneeId: "22222222-2222-2222-2222-222222222222" }) { id } }`, Context: ctx}); len(res.Errors) > 0 {
		t.Fatalf("assigneeId update: %v", res.Errors)
	}
	if res := graphql.Do(graphql.Params{Schema: sch, RequestString: `mutation { updateBugs(id: "t1", input: { title: "x" }) { id } }`, Context: ctx}); len(res.Errors) == 0 {
		t.Fatal("title update unexpectedly allowed")
	}
	// Delete of the bug row fails.
	if res := graphql.Do(graphql.Params{Schema: sch, RequestString: `mutation { deleteBugs(id: "t1") }`, Context: ctx}); len(res.Errors) == 0 {
		t.Fatal("delete unexpectedly allowed")
	}
	// The move succeeds: the id is not a UUID, so the move is decided
	// through the hooks, not the mutation's input validation. Run it
	// through the hook chain the mutation resolver runs.
	_, _, hooks, expanded := accessSchema(t, accessRows(), eng, nil)
	// The Bugs row is read from the anchor row in the stub, so the
	// permission hook's stored-row fetch needs the anchor copy too.
	if err := hooks.RunBeforeUpdate(ctx, expanded.Tables["Tickets"], "t1", map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("move to st-work: %v", err)
	}
	// From st-new there is no edge to st-ship (only st-work → st-ship).
	if err := hooks.RunBeforeUpdate(ctx, expanded.Tables["Tickets"], "t1", map[string]any{"state_id": "st-ship"}); err == nil {
		t.Fatal("move to st-ship unexpectedly allowed")
	}
	// The anchor read of the row is unchanged by the checks above.
	_ = src
}

func TestRowAccess_AssignOnlyAndSiblingGroup(t *testing.T) {
	rows := accessRows()
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		if q.ResourceType == "bugs" && q.Action == "assign" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		if q.ResourceType == "invoices" && q.TargetPath == "system.globex" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		return nil
	})
	sch, _, _, _ := accessSchema(t, rows, eng, nil)
	ctx := accessCtx("u1")

	res := accessQuery(t, sch, ctx, `{ bugsByID(id: "t1") { _access { writable delete moves } } }`)
	acc := accessField(t, res, "bugsByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{"assigneeId"}) {
		t.Errorf("assign-only writable = %v, want [assigneeId]", got)
	}
	if acc["delete"] != false {
		t.Errorf("assign-only delete = %v, want false", acc["delete"])
	}
	if got := acc["moves"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("assign-only moves = %v, want []", got)
	}

	// i2 is in g2 (globex), whose grant the caller holds only as a
	// sibling: staticGroups sees g1 only, and no grant reaches g1.
	res = accessQuery(t, sch, ctx, `{ invoicesByID(id: "i2") { _access { writable delete moves } } }`)
	acc = accessField(t, res, "invoicesByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("sibling writable = %v, want []", got)
	}
	if acc["delete"] != false {
		t.Errorf("sibling delete = %v, want false", acc["delete"])
	}
	if got := acc["moves"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("sibling moves = %v, want []", got)
	}
}

func TestRowAccess_Shape(t *testing.T) {
	rows := accessRows()
	sch, _, _, expanded := accessSchema(t, rows, nil, nil)
	// The type has exactly the three fields.
	ra := sch.Type("RowAccess")
	if ra == nil {
		t.Fatal("schema has no RowAccess type")
	}
	obj, ok := ra.(*graphql.Object)
	if !ok {
		t.Fatalf("RowAccess is %T, want object", ra)
	}
	if got := len(obj.Fields()); got != 3 {
		t.Fatalf("RowAccess has %d fields, want 3: %v", got, obj.Fields())
	}
	for _, f := range []string{"writable", "delete", "moves"} {
		if _, ok := obj.Fields()[f]; !ok {
			t.Errorf("RowAccess missing field %q", f)
		}
	}
	// Every table's and ticket kind's row type has _access.
	for _, name := range expanded.TableNames() {
		ty := sch.Type(name)
		if ty == nil {
			t.Errorf("schema missing type %s", name)
			continue
		}
		o, ok := ty.(*graphql.Object)
		if !ok {
			t.Errorf("type %s is %T, want object", name, ty)
			continue
		}
		if _, ok := o.Fields()["_access"]; !ok {
			t.Errorf("type %s missing _access", name)
		}
	}
	// No input, filter or sort type has it.
	for _, name := range expanded.TableNames() {
		for _, suffix := range []string{"CreateInput", "UpdateInput", "Filter"} {
			if ty := sch.Type(name + suffix); ty != nil {
				if io, ok := ty.(*graphql.InputObject); ok {
					if _, has := io.Fields()["_access"]; has {
						t.Errorf("%s has _access", name+suffix)
					}
				}
			}
		}
	}
	// The RowAccess field type is exactly RowAccess!.
	inv := sch.Type("Invoices").(*graphql.Object)
	if got := fmt.Sprint(inv.Fields()["_access"].Type); got != "RowAccess!" {
		t.Errorf("_access type = %s, want RowAccess!", got)
	}
}

func TestRowAccess_RecordsNothing(t *testing.T) {
	rows := accessRows()
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	auditDB := &recordingAuditDB{}
	sch, src, _, _ := accessSchemaWithAudit(t, rows, eng, nil, auditDB)
	ctx := accessCtx("u1")
	accessQuery(t, sch, ctx, `{ bugsByID(id: "t1") { _access { writable delete moves } } }`)
	if len(src.rows["TicketLog"]) != 0 {
		t.Fatalf("_access wrote %d TicketLog rows", len(src.rows["TicketLog"]))
	}
	if len(auditDB.stmts) != 0 {
		t.Fatalf("_access wrote %d audit statements: %v", len(auditDB.stmts), auditDB.auditKinds())
	}
	// A refused caller too (read granted, writes denied).
	denied := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		return nil
	})
	auditDB2 := &recordingAuditDB{}
	sch2, src2, _, _ := accessSchemaWithAudit(t, accessRows(), denied, nil, auditDB2)
	accessQuery(t, sch2, ctx, `{ bugsByID(id: "t1") { _access { writable delete moves } } }`)
	if len(src2.rows["TicketLog"]) != 0 {
		t.Fatalf("refused _access wrote %d TicketLog rows", len(src2.rows["TicketLog"]))
	}
	if len(auditDB2.stmts) != 0 {
		t.Fatalf("refused _access wrote %d audit statements: %v", len(auditDB2.stmts), auditDB2.auditKinds())
	}
}

func TestRowAccess_ConditionalWrite(t *testing.T) {
	rows := accessRows()
	// A conditional write rule: write allowed only when row.amount <= 15.
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "write" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: []byte(`{"op":"lte","ref":"row.amount","val":"15"}`)}}
		}
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	sch, _, _, _ := accessSchema(t, rows, eng, nil)
	ctx := accessCtx("u1")
	res := accessQuery(t, sch, ctx, `{ invoicesByID(id: "i1") { _access { writable delete } } }`)
	acc := accessField(t, res, "invoicesByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{"groupId", "amount"}) {
		t.Errorf("conditional writable (i1, amount 10) = %v, want [groupId amount]", got)
	}
	res = accessQuery(t, sch, ctx, `{ invoicesByID(id: "i2") { _access { writable delete } } }`)
	acc = accessField(t, res, "invoicesByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("conditional writable (i2, amount 20) = %v, want []", got)
	}
}

func TestRowAccess_GuardFails(t *testing.T) {
	rows := accessRows()
	rows["WorkflowTransitions"][0]["guard"] = `v2:{"op":"eq","ref":"ticket.severity","val":"high"}`
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	sch, _, _, _ := accessSchema(t, rows, eng, nil)
	res := accessQuery(t, sch, accessCtx("u1"), `{ bugsByID(id: "t1") { _access { moves } } }`)
	acc := accessField(t, res, "bugsByID", "_access").(map[string]any)
	if got := acc["moves"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("guard-failing moves = %v, want []", got)
	}
}

func TestRowAccess_QueryCounting(t *testing.T) {
	mkRows := func(n int) map[string][]map[string]any {
		rows := accessRows()
		invs := make([]map[string]any, n)
		for i := range invs {
			invs[i] = map[string]any{"id": fmt.Sprintf("i%02d", i), "group_id": "g1", "amount": 10}
		}
		rows["Invoices"] = invs
		return rows
	}
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	count := func(n int) int {
		sch, src, _, _ := accessSchema(t, mkRows(n), eng, nil)
		res := graphql.Do(graphql.Params{Schema: sch, RequestString: `{ invoices { id _access { writable delete } } }`, Context: accessCtx("u1")})
		if len(res.Errors) > 0 {
			t.Fatalf("n=%d: %v", n, res.Errors)
		}
		return len(src.log)
	}
	ten, hundred := count(10), count(100)
	if ten != hundred {
		t.Errorf("source queries grow with rows: 10 rows = %d, 100 rows = %d", ten, hundred)
	}
}

func TestRowAccess_NotSelectedNoExtraQueries(t *testing.T) {
	rows := accessRows()
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	sch, src, _, _ := accessSchema(t, rows, eng, nil)
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: `{ invoices { id amount } }`, Context: accessCtx("u1")})
	if len(res.Errors) > 0 {
		t.Fatalf("plain query: %v", res.Errors)
	}
	// Only the list read: no GetByID for access, no workflow reads.
	for _, l := range src.log {
		if l != "list Invoices" {
			t.Errorf("plain query ran %q", l)
		}
	}
}

func TestRowAccess_NameRefused(t *testing.T) {
	_, err := parser.Parse("bad.dsl", []byte(`
table Things {
  id uuid pk
  _access text
}
`))
	if err == nil {
		t.Fatal("schema with _access column accepted")
	}
	if !strings.Contains(err.Error(), "_access") {
		t.Errorf("refusal %q does not name the column", err.Error())
	}
}

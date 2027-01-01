package engine

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// accessTestDSL: a plain @scoped table, a @personal table and a ticket
// kind with two states and one edge, enough to exercise _access end to end.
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

table Notes {
  id         uuid pk default(gen_random_uuid())
  user_id    uuid ->Users.id filter
  body       text
  @personal(user_id)
}

table Notices {
  id         uuid pk default(gen_random_uuid())
  user_id    uuid ->Users.id filter
  group_id   uuid ? ->Groups.id filter
  title      text
  body       text ?
  @personal(user_id)
}
`

// accessEngine builds a permissions engine from a rule function keyed on
// the request's resource and action.
func accessEngine(fn func(q permissions.Query) []permissions.Rule) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return fn(q), nil
	})
}

// countingAccessEngineBuild is accessEngine with a resolve counter, so
// a test can count permission (rule-resolution) queries.
func countingAccessEngineBuild(fn func(q permissions.Query) []permissions.Rule, resolves *int) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		*resolves++
		return fn(q), nil
	})
}

// accessGroupScope is a non-nil WriteScope for _access tests: it
// anchors every table at the path of the row's group (system.acme
// for g1, system.globex for g2), exactly the anchoring production
// wires in cmd/omni, so the count and sibling-group tests exercise
// the scoped path. It counts calls so the count test can assert the
// anchor lookup does not grow with the rows.
type accessGroupScope struct {
	ds *stubSource
	n  *int
}

func (s accessGroupScope) TargetPaths(ctx context.Context, table string, id any, values map[string]any) ([]string, error) {
	if s.n != nil {
		*s.n++
	}
	if id != nil && s.ds != nil {
		for _, t := range []string{"Invoices", "Bugs", "Tickets", "Groups", "Notices"} {
			for _, row := range s.ds.rows[t] {
				if fmt.Sprint(row["id"]) == fmt.Sprint(id) {
					switch row["group_id"] {
					case "g1":
						return []string{"system.acme"}, nil
					case "g2":
						return []string{"system.globex"}, nil
					}
					return []string{"system"}, nil
				}
			}
		}
	}
	if g, ok := values["group_id"]; ok && g != nil {
		switch fmt.Sprint(g) {
		case "g1":
			return []string{"system.acme"}, nil
		case "g2":
			return []string{"system.globex"}, nil
		}
	}
	return nil, nil
}

// accessUpdateInputNames returns the field names of the update input
// for the given GraphQL input type name, parsed from the schema's
// printed form through the AST of a selection over it.
func accessUpdateInputNames(t *testing.T, sch graphql.Schema, inputName string) []string {
	t.Helper()
	ty := sch.Type(inputName)
	if ty == nil {
		t.Fatalf("schema has no input type %s", inputName)
	}
	io, ok := ty.(*graphql.InputObject)
	if !ok {
		t.Fatalf("%s is %T, want input object", inputName, ty)
	}
	names := make([]string, 0, len(io.Fields()))
	for n := range io.Fields() {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// accessLiteral renders a GraphQL literal for a probe value of the
// column's type: a marker string for text/enum/ltree, a nil UUID id
// for uuid, 1 for numbers, a flipped bool, a timestamp for
// timestamptz, and a JSON object for jsonb.
func accessLiteral(f ir.FieldDef, stored any) string {
	switch f.Type.Base {
	case "bool":
		b, _ := stored.(bool)
		return fmt.Sprint(!b)
	case "int", "bigint":
		return fmt.Sprint(toInt64(stored) + 1)
	case "float", "numeric":
		return "1"
	case "uuid":
		return `"00000000-0000-0000-0000-000000000000"`
	case "timestamptz":
		return `"2000-01-01T00:00:00Z"`
	case "jsonb":
		return `{}`
	default:
		return `"__rowaccess_probe__"`
	}
}

// accessFieldDef finds the field def for a GraphQL field name on t.
func accessFieldDef(t ir.TableDef, gqlName string) ir.FieldDef {
	for _, f := range t.Fields {
		if fieldGQLName(f.Name) == gqlName {
			return f
		}
	}
	return ir.FieldDef{}
}

// accessInputFieldNames lists the update-input field names for a
// table, the same columns updateInputColumns lists, in DSL order.
func accessInputFieldNames(t ir.TableDef) []string {
	var out []string
	for _, f := range updateInputColumns(t) {
		out = append(out, fieldGQLName(f.Name))
	}
	return out
}

// accessDo runs a mutation and reports whether it succeeded (no
// errors). The stub source mutates in place, so each case builds a
// fresh fixture.
func accessDo(sch graphql.Schema, ctx context.Context, q string) bool {
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: q, Context: withAccessState(ctx)})
	return len(res.Errors) == 0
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
	if scope == nil {
		// Default to the group-anchored scope production wires, so
		// _access and the writes decide at the row's group unless a
		// case passes its own scope. A nil-scope case passes a
		// non-nil empty scope explicitly.
		scope = accessGroupScope{ds: src}
	}
	hooks := NewHooks()
	// Hooks register against the expanded schema, as in production:
	// the move hook then fires on typed updates too, so the mutation
	// and _access decide the same way.
	expanded, _, _ := ExpandTicketKinds(s)
	RegisterBuiltinHooks(expanded, src, hooks, WithRoleHolders(stubRoleHolders(nil)))
	RegisterPersonalHooks(expanded, hooks, src)
	if eng != nil {
		RegisterPermissionHooks(hooks, eng, newAuditRecorder(&AuditConfig{DB: auditDB}), scope, src, expanded)
	}
	sch, _, err := buildGraphQLSchemaWithGroupsAccess(s, src, nil, hooks, staticGroups("g1"), nil, nil, nil, eng, &RowAccessDeps{Scope: scope, RoleHolders: stubRoleHolders(nil)}, stubRoleHolders(nil))
	if err != nil {
		t.Fatalf("build: %v", err)
	}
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
			{"id": "00000000-0000-4000-8000-000000000001", "name": "new", "ticket_kind": "bugs", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "00000000-0000-4000-8000-000000000002", "name": "work", "ticket_kind": "bugs", "category": "in_progress", "state_type": "in_progress", "turn": "human"},
			{"id": "00000000-0000-4000-8000-000000000003", "name": "ship", "ticket_kind": "bugs", "category": "done", "state_type": "done", "turn": "human"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "00000000-0000-4000-8000-000000000001", "to_state_id": "00000000-0000-4000-8000-000000000002", "name": "Start", "roles": []string{}},
			{"id": "tr-2", "from_state_id": "00000000-0000-4000-8000-000000000002", "to_state_id": "00000000-0000-4000-8000-000000000003", "name": "Ship", "roles": []string{}},
		},
		"Tickets": {
			{"id": "t1", "group_id": "g1", "kind": "bugs", "title": "b1", "state_id": "00000000-0000-4000-8000-000000000001", "assignee_id": nil},
		},
		"Bugs": {
			{"id": "t1", "group_id": "g1", "kind": "bugs", "title": "b1", "state_id": "00000000-0000-4000-8000-000000000001", "assignee_id": nil, "data": map[string]any{}, "severity": "low"},
		},
		"Invoices": {
			{"id": "i1", "group_id": "g1", "amount": 10},
			{"id": "i2", "group_id": "g2", "amount": 20},
		},
		"Notes": {
			{"id": "n1", "user_id": "u1", "body": "mine"},
			{"id": "n2", "user_id": "u2", "body": "theirs"},
		},
		"TicketLog": {},
	}
}

func accessCtx(id string) context.Context {
	return withAccessState(auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"}))
}

func accessQuery(t *testing.T, sch graphql.Schema, ctx context.Context, q string) *graphql.Result {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: q, Context: withAccessState(ctx)})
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

// TestRowAccess_AgreesWithWrites is the agreement test of step 9:
// for every case and every field of the update input, membership in
// writable is compared with the outcome of the real one-field update
// run against a fresh fixture; the same for delete and for every
// state id of the workflow against moves. The cases cover a @scoped
// table, a @personal table (the caller's own row and another user's
// row), a ticket kind, a caller with no grant, a caller with write
// only on the ticket kind, a grant held only in a sibling group, a
// conditional write rule holding for one stored row and failing for
// another, a caller with assign and no write, and a ticket in a state
// with one edge whose guard fails.
func TestRowAccess_AgreesWithWrites(t *testing.T) {
	allow := []permissions.Rule{{Effect: permissions.EffectAllow}}

	// checkRow fetches _access for one row, then for every field of
	// the update input runs the one-field update against a fresh
	// fixture and compares; then delete and every state id.
	checkRow := func(t *testing.T, name string, rowsFn func() map[string][]map[string]any, eng *permissions.Engine, query, root, id, updateMut, deleteMut, defName string) {
		t.Helper()
		// The write scope is non-nil, as in production, so a grant
		// held only in a sibling group is really tested against the
		// row's anchored group.
		scope := func(rows map[string][]map[string]any) WriteScope {
			sch, src, _, _ := accessSchema(t, rows, eng, nil)
			_ = sch
			return accessGroupScope{ds: src}
		}
		sch, _, _, expanded := accessSchema(t, rowsFn(), eng, scope(rowsFn()))
		ctx := accessCtx("u1")
		res := graphql.Do(graphql.Params{Schema: sch, RequestString: query, Context: withAccessState(ctx)})
		var acc map[string]any
		if len(res.Errors) > 0 {
			// A @personal row owned by another user is hidden by the
			// read hook before _access ever resolves: the row reports
			// nothing, so every real write must fail too.
			if defName != "Notes" {
				t.Fatalf("%s: query %q: %v", name, query, res.Errors)
			}
			acc = map[string]any{"writable": []any{}, "delete": false, "moves": []any{}}
		} else {
			acc = accessField(t, res, root, "_access").(map[string]any)
		}
		writable := map[string]bool{}
		for _, v := range acc["writable"].([]any) {
			writable[fmt.Sprint(v)] = true
		}
		def := expanded.Tables[defName]
		fields := accessInputFieldNames(def)
		if got := accessUpdateInputNames(t, sch, defName+"UpdateInput"); !reflect.DeepEqual(got, sortedStrings(fields)) {
			t.Fatalf("%s: update-input field set %v, want %v", name, got, fields)
		}
		// One-field updates against fresh fixtures.
		for _, fname := range fields {
			fd := accessFieldDef(def, fname)
			stored := map[string]any{}
			if rows, ok := rowsFn()[defName]; ok {
				for _, r := range rows {
					if fmt.Sprint(r["id"]) == id {
						stored = r
					}
				}
			}
			if fname == "stateId" {
				// stateId is writable exactly when the real
				// mutation to some other state id succeeds.
				ok := false
				for _, st := range rowsFn()["WorkflowStates"] {
					sid := fmt.Sprint(st["id"])
					if sid == fmt.Sprint(stored["state_id"]) {
						continue
					}
					sch2, _, _, _ := accessSchema(t, rowsFn(), eng, scope(rowsFn()))
					if accessDo(sch2, ctx, fmt.Sprintf(`mutation { %s(id: %q, input: { stateId: %q }) { id } }`, updateMut, id, sid)) {
						ok = true
						break
					}
				}
				if ok != writable[fname] {
					t.Errorf("%s: field %s: writable=%v, one-field update succeeded=%v", name, fname, writable[fname], ok)
				}
				continue
			}
			lit := accessLiteral(fd, stored[fd.Name])
			q := fmt.Sprintf(`mutation { %s(id: %q, input: { %s: %s }) { id } }`, updateMut, id, fname, lit)
			sch2, _, _, _ := accessSchema(t, rowsFn(), eng, scope(rowsFn()))
			ok := accessDo(sch2, ctx, q)
			if ok != writable[fname] {
				t.Errorf("%s: field %s: writable=%v, one-field update succeeded=%v", name, fname, writable[fname], ok)
			}
		}
		// Delete against a fresh fixture.
		sch3, _, _, _ := accessSchema(t, rowsFn(), eng, scope(rowsFn()))
		if ok := accessDo(sch3, ctx, fmt.Sprintf(`mutation { %s(id: %q) }`, deleteMut, id)); ok != (acc["delete"] == true) {
			t.Errorf("%s: delete=%v, real delete succeeded=%v", name, acc["delete"], ok)
		}
		// Every state id of the workflow against moves.
		if defName == "Bugs" || defName == "Tickets" {
			moves := map[string]bool{}
			for _, v := range acc["moves"].([]any) {
				moves[fmt.Sprint(v)] = true
			}
			for _, st := range rowsFn()["WorkflowStates"] {
				sid := fmt.Sprint(st["id"])
				if sid == fmt.Sprint(rowsFn()[defName][0]["state_id"]) {
					continue // staying in the current state is not a move
				}
				sch4, _, _, _ := accessSchema(t, rowsFn(), eng, scope(rowsFn()))
				ok := accessDo(sch4, ctx, fmt.Sprintf(`mutation { %s(id: %q, input: { stateId: %q }) { id } }`, updateMut, id, sid))
				if ok != moves[sid] {
					t.Errorf("%s: state %s: moves=%v, real move succeeded=%v", name, sid, moves[sid], ok)
				}
			}
		}
	}

	// Case 0a: no grant — read only, on all three tables. The rule
	// function returns allow only for read and nothing for any other
	// action or path, so _access must report nothing writable or
	// deletable, and no moves.
	engNoGrant := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return allow
		}
		return nil
	})
	checkRow(t, "no grant invoice", func() map[string][]map[string]any { return accessRows() }, engNoGrant,
		`{ invoicesByID(id: "i1") { _access { writable delete moves } } }`, "invoicesByID", "i1", "updateInvoices", "deleteInvoices", "Invoices")
	checkRow(t, "no grant bug", func() map[string][]map[string]any { return accessRows() }, engNoGrant,
		`{ bugsByID(id: "t1") { _access { writable delete moves } } }`, "bugsByID", "t1", "updateBugs", "deleteBugs", "Bugs")
	checkRow(t, "no grant own note", func() map[string][]map[string]any { return accessRows() }, engNoGrant,
		`{ notesByID(id: "n1") { _access { writable delete moves } } }`, "notesByID", "n1", "updateNotes", "deleteNotes", "Notes")
	checkRow(t, "no grant other note", func() map[string][]map[string]any { return accessRows() }, engNoGrant,
		`{ notesByID(id: "n2") { _access { writable delete moves } } }`, "notesByID", "n2", "updateNotes", "deleteNotes", "Notes")

	// Case 0b: write only on the ticket kind — allow write (and
	// read) on bugs/tickets, nothing for assign, transition or
	// change_owner. Title-like fields are writable, assigneeId and
	// ownerId (if present) are not, and moves is empty.
	engWriteOnly := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" || q.Action == "write" {
			return allow
		}
		return nil
	})
	checkRow(t, "write only bug", func() map[string][]map[string]any { return accessRows() }, engWriteOnly,
		`{ bugsByID(id: "t1") { _access { writable delete moves } } }`, "bugsByID", "t1", "updateBugs", "deleteBugs", "Bugs")
	{
		// The agreement above covers every field; pin the explicit
		// expectations for the ticket-action columns.
		sch, _, _, _ := accessSchema(t, accessRows(), engWriteOnly, nil)
		res := accessQuery(t, sch, accessCtx("u1"), `{ bugsByID(id: "t1") { _access { writable delete moves } } }`)
		acc := accessField(t, res, "bugsByID", "_access").(map[string]any)
		writable := map[string]bool{}
		for _, v := range acc["writable"].([]any) {
			writable[fmt.Sprint(v)] = true
		}
		if !writable["title"] {
			t.Errorf("write-only: title not writable, want writable: %v", acc["writable"])
		}
		if writable["assigneeId"] {
			t.Errorf("write-only: assigneeId writable, want not writable: %v", acc["writable"])
		}
		if writable["ownerId"] {
			t.Errorf("write-only: ownerId writable, want not writable: %v", acc["writable"])
		}
		if writable["stateId"] {
			t.Errorf("write-only: stateId writable, want not writable: %v", acc["writable"])
		}
		if got := acc["moves"]; !reflect.DeepEqual(got, []any{}) {
			t.Errorf("write-only: moves = %v, want []", got)
		}
	}

	// Case 1: assign + transition on bugs, no write; invoices allowed.
	eng1 := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return allow
		}
		switch q.ResourceType {
		case "bugs", "tickets":
			if q.Action == "assign" || q.Action == "transition" {
				return allow
			}
			return nil
		case "invoices":
			return allow
		}
		return nil
	})
	checkRow(t, "assign+transition bugs", func() map[string][]map[string]any { return accessRows() }, eng1,
		`{ bugsByID(id: "t1") { _access { writable delete moves } } }`, "bugsByID", "t1", "updateBugs", "deleteBugs", "Bugs")
	checkRow(t, "invoices allowed", func() map[string][]map[string]any { return accessRows() }, eng1,
		`{ invoicesByID(id: "i1") { _access { writable delete moves } } }`, "invoicesByID", "i1", "updateInvoices", "deleteInvoices", "Invoices")
	// The @personal rows go through checkRow too: n1 is the caller's
	// own row (the owner check and the owner-column refusal), n2 is
	// another user's row (visible() refuses it).
	checkRow(t, "assign+transition own note", func() map[string][]map[string]any { return accessRows() }, eng1,
		`{ notesByID(id: "n1") { _access { writable delete moves } } }`, "notesByID", "n1", "updateNotes", "deleteNotes", "Notes")
	checkRow(t, "assign+transition other note", func() map[string][]map[string]any { return accessRows() }, eng1,
		`{ notesByID(id: "n2") { _access { writable delete moves } } }`, "notesByID", "n2", "updateNotes", "deleteNotes", "Notes")

	// Case 2: grant held only in a sibling group (globex / g2).
	eng2 := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return allow
		}
		if q.ResourceType == "invoices" && q.TargetPath == "system.globex" {
			return allow
		}
		return nil
	})
	checkRow(t, "sibling group invoice", func() map[string][]map[string]any { return accessRows() }, eng2,
		`{ invoicesByID(id: "i2") { _access { writable delete moves } } }`, "invoicesByID", "i2", "updateInvoices", "deleteInvoices", "Invoices")

	// Case 3: conditional write (amount <= 15) — holds for i1, fails
	// for i2. Delete carries the same condition so delete also
	// disagrees with the unconditional allow on i2.
	eng3 := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "write" || q.Action == "delete" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: []byte(`{"op":"lte","ref":"row.amount","val":"15"}`)}}
		}
		return allow
	})
	checkRow(t, "conditional holds", func() map[string][]map[string]any { return accessRows() }, eng3,
		`{ invoicesByID(id: "i1") { _access { writable delete moves } } }`, "invoicesByID", "i1", "updateInvoices", "deleteInvoices", "Invoices")
	checkRow(t, "conditional fails", func() map[string][]map[string]any { return accessRows() }, eng3,
		`{ invoicesByID(id: "i2") { _access { writable delete moves } } }`, "invoicesByID", "i2", "updateInvoices", "deleteInvoices", "Invoices")

	// Case 4: assign only, no write, no transition.
	eng4 := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return allow
		}
		if q.ResourceType == "bugs" && q.Action == "assign" {
			return allow
		}
		return nil
	})
	checkRow(t, "assign only", func() map[string][]map[string]any { return accessRows() }, eng4,
		`{ bugsByID(id: "t1") { _access { writable delete moves } } }`, "bugsByID", "t1", "updateBugs", "deleteBugs", "Bugs")

	// Case 5: one edge whose guard fails (severity must be high).
	guardRows := func() map[string][]map[string]any {
		r := accessRows()
		r["WorkflowTransitions"][0]["guard"] = `v2:{"op":"eq","ref":"ticket.severity","val":"high"}`
		return r
	}
	eng5 := accessEngine(func(q permissions.Query) []permissions.Rule { return allow })
	checkRow(t, "guard fails", guardRows, eng5,
		`{ bugsByID(id: "t1") { _access { writable delete moves } } }`, "bugsByID", "t1", "updateBugs", "deleteBugs", "Bugs")
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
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

func TestRowAccess_SiblingGrantAnchored(t *testing.T) {
	// The globex grant exists, but only at system.globex: with the
	// group-anchored scope the write path anchors i2 at
	// system.globex, so the grant matches the anchor — and _access
	// must still refuse, because the caller is not in g2's Visible
	// set. Without the scope the anchor is empty and the grant
	// never matches, so this case would pass trivially; here the
	// scope is non-nil and the grant really reaches the anchor.
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		if q.ResourceType == "invoices" && q.TargetPath == "system.globex" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		return nil
	})
	sch, _, _, _ := accessSchema(t, accessRows(), eng, nil)
	ctx := accessCtx("u1")
	res := accessQuery(t, sch, ctx, `{ invoicesByID(id: "i2") { _access { writable delete moves } } }`)
	acc := accessField(t, res, "invoicesByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("sibling-anchored writable = %v, want []", got)
	}
	if acc["delete"] != false {
		t.Errorf("sibling-anchored delete = %v, want false", acc["delete"])
	}
	if got := acc["moves"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("sibling-anchored moves = %v, want []", got)
	}
	// The real one-field update of i2 is refused too (the hook
	// chain anchors at system.globex and the caller is not in g2).
	sch2, _, _, _ := accessSchema(t, accessRows(), eng, nil)
	if accessDo(sch2, ctx, `mutation { updateInvoices(id: "i2", input: { amount: 21 }) { id } }`) {
		t.Error("one-field update of sibling-group row succeeded, want refused")
	}
	// And a grant at the caller's own group would allow i1, proving
	// the anchor distinguishes groups rather than denying all.
	engOwn := accessEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "read" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		if q.ResourceType == "invoices" && q.TargetPath == "system.acme" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}
		return nil
	})
	sch3, _, _, _ := accessSchema(t, accessRows(), engOwn, nil)
	res = accessQuery(t, sch3, ctx, `{ invoicesByID(id: "i1") { _access { writable delete } } }`)
	acc = accessField(t, res, "invoicesByID", "_access").(map[string]any)
	if got := acc["writable"]; !reflect.DeepEqual(got, []any{"groupId", "amount"}) {
		t.Errorf("own-group writable = %v, want [groupId amount]", got)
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
	t.Run("rows of one group", func(t *testing.T) {
		rowAccessQueryCounting(t, "Invoices", "invoices", map[string]any{"group_id": "g1", "amount": 10})
	})
	// A person's notifications: each row is theirs and names no group.
	t.Run("rows of no group", func(t *testing.T) {
		rowAccessQueryCounting(t, "Notices", "notices", map[string]any{"group_id": nil, "user_id": "u1", "title": "t", "body": nil})
	})
}

// rowAccessQueryCounting compares a list of 10 rows of table with one of 100,
// every row carrying row's values.
func rowAccessQueryCounting(t *testing.T, table, field string, row map[string]any) {
	t.Helper()
	mkRows := func(n int) map[string][]map[string]any {
		rows := accessRows()
		invs := make([]map[string]any, n)
		for i := range invs {
			invs[i] = map[string]any{"id": fmt.Sprintf("i%02d", i)}
			maps.Copy(invs[i], row)
		}
		rows[table] = invs
		return rows
	}
	// Count permission (rule-resolution) queries, membership
	// lookups and anchor (TargetPaths) calls: a list of rows of one
	// group selecting writable and delete costs the same number of
	// each for 10 rows as for 100 when no rule is conditional. The
	// scope is non-nil, as production wires it, so the anchor
	// lookup is exercised, not skipped.
	type counts struct{ resolves, groups, src, anchors int }
	count := func(n int) counts {
		var resolves, groups, anchors int
		eng := countingAccessEngineBuild(func(q permissions.Query) []permissions.Rule {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		}, &resolves)
		s, err := parser.Parse("access.dsl", []byte(accessTestDSL))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		src := &stubSource{rows: mkRows(n)}
		scope := accessGroupScope{ds: src, n: &anchors}
		hooks := NewHooks()
		RegisterBuiltinHooks(s, src, hooks, WithRoleHolders(stubRoleHolders(nil)))
		RegisterPermissionHooks(hooks, eng, newAuditRecorder(&AuditConfig{DB: &recordingAuditDB{}}), scope, src, s)
		groupsFn := func(_ context.Context) (GroupSet, error) {
			groups++
			return GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
		}
		sch, _, err := buildGraphQLSchemaWithGroupsAccess(s, src, nil, hooks, groupsFn, nil, nil, nil, eng, &RowAccessDeps{Scope: scope, RoleHolders: stubRoleHolders(nil)}, stubRoleHolders(nil))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		res := graphql.Do(graphql.Params{Schema: sch, RequestString: `{ ` + field + ` { id _access { writable delete } } }`, Context: withAccessState(accessCtx("u1"))})
		if len(res.Errors) > 0 {
			t.Fatalf("n=%d: %v", n, res.Errors)
		}
		return counts{resolves: resolves, groups: groups, src: len(src.log), anchors: anchors}
	}
	ten, hundred := count(10), count(100)
	if ten.resolves != hundred.resolves {
		t.Errorf("permission queries grow with rows: 10 rows = %d resolves, 100 rows = %d", ten.resolves, hundred.resolves)
	}
	if ten.groups != hundred.groups {
		t.Errorf("membership queries grow with rows: 10 rows = %d, 100 rows = %d", ten.groups, hundred.groups)
	}
	if ten.src != hundred.src {
		t.Errorf("source queries grow with rows: 10 rows = %d, 100 rows = %d", ten.src, hundred.src)
	}
	if ten.anchors != hundred.anchors {
		t.Errorf("anchor (TargetPaths) queries grow with rows: 10 rows = %d, 100 rows = %d", ten.anchors, hundred.anchors)
	}
}

func TestRowAccess_NotSelectedNoExtraQueries(t *testing.T) {
	rows := accessRows()
	eng := accessEngine(func(q permissions.Query) []permissions.Rule {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}
	})
	sch, src, _, _ := accessSchema(t, rows, eng, nil)
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: `{ invoices { id amount } }`, Context: withAccessState(accessCtx("u1"))})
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

func TestRowAccess_SubscriptionRefused(t *testing.T) {
	// _access is left out of subscription payloads: selecting it in a
	// subscription is a clear error, and a subscription without it is
	// unaffected.
	q := `subscription { invoicesEvents { eventType resourceType } }`
	if subscriptionSelectsAccess(q, "") {
		t.Errorf("plain subscription flagged as selecting _access")
	}
	if subscriptionSelectsAccess(`subscription { invoicesEvents { _access { writable } } }`, "") != true {
		t.Errorf("_access in a subscription not detected")
	}
	if subscriptionSelectsAccess(`query { invoices { _access { writable } } }`, "") {
		t.Errorf("a query selecting _access flagged as a subscription")
	}
	// A named operation is checked only when selected.
	doc := `query A { invoices { _access { writable } } } subscription B { invoicesEvents { eventType } }`
	if subscriptionSelectsAccess(doc, "A") {
		t.Errorf("query operation flagged for _access")
	}
	if subscriptionSelectsAccess(doc, "B") {
		t.Errorf("subscription B flagged for _access it does not select")
	}
	if !strings.Contains(errAccessInSubscription.Error(), "_access") {
		t.Errorf("subscription refusal %q does not name _access", errAccessInSubscription)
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

func TestAccessState_SharedAcrossSiblingRows(t *testing.T) {
	// State installed once on the request context is shared by
	// every row of one document: sibling _access fields deriving
	// from that context resolve to the same accessState, so the
	// second row reuses the first row's decision cache.
	req := withAccessState(accessCtx("u1"))
	if accessStateFrom(req) == nil {
		t.Fatal("withAccessState installed no state on the request context")
	}
	a := accessCacheFor(req)
	b := accessCacheFor(req)
	if accessStateFrom(a) == nil || accessStateFrom(b) == nil {
		t.Fatal("accessCacheFor dropped the installed state")
	}
	if accessStateFrom(a) != accessStateFrom(req) || accessStateFrom(b) != accessStateFrom(req) {
		t.Error("sibling _access fields got a different accessState from the request context")
	}
	// Installing again on the same context is a no-op: the state
	// stays the one the document started with.
	if got := withAccessState(req); accessStateFrom(got) != accessStateFrom(req) {
		t.Error("reinstalling state on a request replaced it")
	}
	// Two separate requests never share state, even for the same
	// caller: each root context gets its own fresh state.
	other := withAccessState(accessCtx("u1"))
	if accessStateFrom(other) == accessStateFrom(req) {
		t.Error("two separate requests share an accessState")
	}
	if accessStateFrom(other) == nil || accessStateFrom(other).cache == nil || accessStateFrom(other).cache == accessStateFrom(req).cache {
		t.Error("separate request state is not a fresh cache")
	}
	// With no state installed, a row falls back to a fresh state
	// of its own, correct but not shared with any sibling.
	fresh := accessCacheFor(accessCtx("u1"))
	if accessStateFrom(fresh) == nil {
		t.Fatal("accessCacheFor installed no fallback state")
	}
	if accessStateFrom(fresh) == accessStateFrom(req) || accessStateFrom(fresh) == accessStateFrom(other) {
		t.Error("fallback state is shared with a request state")
	}
}

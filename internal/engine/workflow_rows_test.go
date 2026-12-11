package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/workflow"
)

const workflowRowsDSL = `
table TicketTemplates {
  id                uuid  pk
  name              text
  initial_state_id  uuid  ?   ->WorkflowStates.id
}
table WorkflowStates {
  id             uuid  pk
  template_id    uuid  ?   ->TicketTemplates.id
  ticket_kind    text  ?
  name           text
  outcome_routes jsonb ?
  is_initial     bool  ?
}
table WorkflowTransitions {
  id             uuid  pk
  from_state_id  uuid  ->WorkflowStates.id
  to_state_id    uuid  ->WorkflowStates.id
  name           text
  roles          jsonb ?
  guard          text  ?
}
`

func workflowRowsFixture(t *testing.T) (ir.Schema, *stubSource, *Hooks) {
	t.Helper()
	s := parseSchema(t, workflowRowsDSL)
	ds := &stubSource{rows: map[string][]map[string]any{
		"WorkflowStates": {
			{"id": "s-bug-1", "ticket_kind": "bugs", "name": "Open"},
			{"id": "s-bug-2", "ticket_kind": "bugs", "name": "Fixed"},
			{"id": "s-feat-1", "ticket_kind": "feats", "name": "Open"},
			{"id": "s-tpl-1", "template_id": "t1", "name": "Todo"},
			{"id": "s-tpl-2", "template_id": "t2", "name": "Todo"},
		},
		"WorkflowTransitions": {
			{"id": "e1", "from_state_id": "s-bug-1", "to_state_id": "s-bug-2", "name": "Fix"},
		},
		"TicketTemplates": {{"id": "t1", "name": "one"}},
	}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)
	return s, ds, h
}

func wantRowErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error containing %q, got nil", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Fatalf("error %q does not contain %q", err, p)
		}
	}
}

func TestWorkflowRows_NotRegisteredWithoutTables(t *testing.T) {
	s := parseSchema(t, "table Docs {\n  id uuid pk\n}\n")
	h := NewHooks()
	RegisterBuiltinHooks(s, &stubSource{}, h)
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Docs"], map[string]any{}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowTransition_Endpoints(t *testing.T) {
	s, _, h := workflowRowsFixture(t)
	tr := s.Tables["WorkflowTransitions"]
	ctx := context.Background()

	ok := map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-bug-2", "name": "x"}
	if err := h.RunBeforeCreate(ctx, tr, ok); err != nil {
		t.Fatalf("same kind: %v", err)
	}
	self := map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-bug-1", "name": "x"}
	if err := h.RunBeforeCreate(ctx, tr, self); err != nil {
		t.Fatalf("self edge: %v", err)
	}
	tpl := map[string]any{"from_state_id": "s-tpl-1", "to_state_id": "s-tpl-1", "name": "x"}
	if err := h.RunBeforeCreate(ctx, tr, tpl); err != nil {
		t.Fatalf("same template: %v", err)
	}
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-feat-1", "name": "x"}), "WorkflowTransitions", "same workflow")
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": "s-tpl-1", "to_state_id": "s-tpl-2", "name": "x"}), "same workflow")
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-tpl-1", "name": "x"}), "same workflow")
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": "s-bug-1", "to_state_id": "nope", "name": "x"}), "must exist", "nope")
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": "s-bug-1", "name": "x"}), "required")

	// Partial update: only one endpoint carried, the other comes from the row.
	if err := h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"to_state_id": "s-bug-1"}); err != nil {
		t.Fatalf("partial ok: %v", err)
	}
	wantRowErr(t, h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"to_state_id": "s-feat-1"}), "same workflow")
	wantRowErr(t, h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"from_state_id": "s-tpl-1"}), "same workflow")
	// A name-only patch checks nothing.
	if err := h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"name": "renamed"}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowTransition_LeavingDoneIsAllowed(t *testing.T) {
	// "Fixed" stands in for a done state: nothing refuses an edge out of it.
	s, _, h := workflowRowsFixture(t)
	in := map[string]any{"from_state_id": "s-bug-2", "to_state_id": "s-bug-1", "name": "Reopen"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["WorkflowTransitions"], in); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowTransition_Guard(t *testing.T) {
	s, _, h := workflowRowsFixture(t)
	tr := s.Tables["WorkflowTransitions"]
	ctx := context.Background()
	base := func() map[string]any {
		return map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-bug-2", "name": "x"}
	}

	in := base()
	in["guard"] = "not a guard"
	wantRowErr(t, h.RunBeforeCreate(ctx, tr, in), "WorkflowTransitions", "guard")
	wantRowErr(t, h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"guard": "not a guard"}), "guard")

	in = base()
	in["guard"] = ""
	if err := h.RunBeforeCreate(ctx, tr, in); err != nil || in["guard"] != "" {
		t.Fatalf("empty guard: %v %v", err, in["guard"])
	}

	// A valid guard is stored in canonical form.
	raw := `v2:{"op":"eq","ref":"ticket.a","val":"1"}`
	canon, err := workflow.ParseGuard("  " + raw + "  ")
	if err != nil {
		t.Fatalf("sample guard: %v", err)
	}
	in = base()
	in["guard"] = "  " + raw + "  "
	if err := h.RunBeforeCreate(ctx, tr, in); err != nil {
		t.Fatal(err)
	}
	if in["guard"] != canon {
		t.Fatalf("guard = %v, want canonical %v", in["guard"], canon)
	}
}

func TestWorkflowTransition_Roles(t *testing.T) {
	s, _, h := workflowRowsFixture(t)
	tr := s.Tables["WorkflowTransitions"]
	ctx := context.Background()
	base := func() map[string]any {
		return map[string]any{"from_state_id": "s-bug-1", "to_state_id": "s-bug-2", "name": "x"}
	}

	// Invalid lists are refused.
	for _, bad := range []any{[]any{"kind:robot"}, []any{"a", "a"}, []any{""}, []any{" a"}, "not json", []any{1}, map[string]any{}} {
		in := base()
		in["roles"] = bad
		wantRowErr(t, h.RunBeforeCreate(ctx, tr, in), "WorkflowTransitions", "roles")
	}
	wantRowErr(t, h.RunBeforeUpdate(ctx, tr, "e1", map[string]any{"roles": []any{"kind:robot"}}), "roles")

	// Carried roles are stored as given.
	in := base()
	in["roles"] = []any{"approver"}
	if err := h.RunBeforeCreate(ctx, tr, in); err != nil || !reflect.DeepEqual(in["roles"], []any{"approver"}) {
		t.Fatalf("carried roles: %v %v", err, in["roles"])
	}
	// An empty list is valid and stays empty (anyone).
	in = base()
	in["roles"] = []any{}
	if err := h.RunBeforeCreate(ctx, tr, in); err != nil || !reflect.DeepEqual(in["roles"], []any{}) {
		t.Fatalf("empty roles: %v %v", err, in["roles"])
	}

	// A create without roles stores the empty list. Stale writers that
	// still name the dropped columns get the same default — nothing
	// derives from them anymore.
	for _, extra := range []map[string]any{{}, {"actor_kind": "plugin"}, {"actor_kind": "human", "auto_fire": true}} {
		in := base()
		for k, v := range extra {
			in[k] = v
		}
		if err := h.RunBeforeCreate(ctx, tr, in); err != nil || !reflect.DeepEqual(in["roles"], []string{}) {
			t.Fatalf("default roles with %v: %v %v", extra, err, in["roles"])
		}
	}

	// Updates that name only dropped columns leave roles unset; an
	// update that carries roles validates them.
	for _, up := range []map[string]any{{"auto_fire": true}, {"actor_kind": "plugin"}, {"actor_kind": "plugin", "auto_fire": false}} {
		if err := h.RunBeforeUpdate(ctx, tr, "e1", up); err != nil {
			t.Fatalf("update %v: %v", up, err)
		}
		if _, ok := up["roles"]; ok {
			t.Fatalf("update %v derived roles: %v", up, up["roles"])
		}
	}
	// An update touching neither leaves roles unset.
	up := map[string]any{"name": "n"}
	if err := h.RunBeforeUpdate(ctx, tr, "e1", up); err != nil {
		t.Fatal(err)
	}
	if _, has := up["roles"]; has {
		t.Fatalf("roles set on unrelated update: %v", up["roles"])
	}
	// A role no group has yet is fine.
	in = base()
	in["roles"] = []any{"plugin:not-yet-created"}
	if err := h.RunBeforeCreate(ctx, tr, in); err != nil {
		t.Fatalf("unknown role name must be accepted: %v", err)
	}
}

func TestWorkflowState_OutcomeRoutes(t *testing.T) {
	s, _, h := workflowRowsFixture(t)
	ws := s.Tables["WorkflowStates"]
	ctx := context.Background()
	mk := func(routes any) map[string]any {
		return map[string]any{"ticket_kind": "bugs", "name": "Fixing", "outcome_routes": routes}
	}

	for _, good := range []any{
		map[string]any{"ok": "Fixed"},                  // by name
		map[string]any{"ok": "s-bug-2", "bad": "Open"}, // by id and name
		map[string]any{"again": "Fixing"},              // self by name
		map[string]any{},                               // empty
		`{"ok":"Fixed"}`,                               // JSON text
	} {
		if err := h.RunBeforeCreate(ctx, ws, mk(good)); err != nil {
			t.Fatalf("%v: %v", good, err)
		}
	}
	for _, bad := range []any{
		map[string]any{"ok": "Nowhere"},
		map[string]any{"ok": "s-feat-1"}, // another kind's state, by id
		map[string]any{"ok": "s-tpl-1"},  // a template's state
		map[string]any{"": "Fixed"},      // empty key
		map[string]any{"ok": ""},         // empty value
		map[string]any{"ok": 3},          // not a string
		[]any{"Fixed"},                   // not an object
	} {
		wantRowErr(t, h.RunBeforeCreate(ctx, ws, mk(bad)), "WorkflowStates", "outcome_routes")
	}
	// A state without a workflow cannot carry routes.
	wantRowErr(t, h.RunBeforeCreate(ctx, ws, map[string]any{"name": "x", "outcome_routes": map[string]any{"ok": "Fixed"}}), "outcome_routes")

	// Partial update fills the workflow from the stored row.
	if err := h.RunBeforeUpdate(ctx, ws, "s-bug-1", map[string]any{"outcome_routes": map[string]any{"ok": "Fixed", "self": "Open"}}); err != nil {
		t.Fatal(err)
	}
	wantRowErr(t, h.RunBeforeUpdate(ctx, ws, "s-bug-1", map[string]any{"outcome_routes": map[string]any{"ok": "Todo"}}), "outcome_routes", "Todo")
	// Template-owned state routes within its template.
	if err := h.RunBeforeUpdate(ctx, ws, "s-tpl-1", map[string]any{"outcome_routes": map[string]any{"ok": "Todo"}}); err != nil {
		t.Fatal(err)
	}
	// Updates without routes check nothing.
	if err := h.RunBeforeUpdate(ctx, ws, "s-bug-1", map[string]any{"name": "Opened"}); err != nil {
		t.Fatal(err)
	}
}

func TestTicketTemplate_InitialState(t *testing.T) {
	s, _, h := workflowRowsFixture(t)
	tt := s.Tables["TicketTemplates"]
	ctx := context.Background()

	if err := h.RunBeforeCreate(ctx, tt, map[string]any{"id": "t1", "name": "n", "initial_state_id": "s-tpl-1"}); err != nil {
		t.Fatal(err)
	}
	if err := h.RunBeforeCreate(ctx, tt, map[string]any{"name": "n"}); err != nil {
		t.Fatalf("unset initial state: %v", err)
	}
	wantRowErr(t, h.RunBeforeCreate(ctx, tt, map[string]any{"id": "t1", "name": "n", "initial_state_id": "s-tpl-2"}), "TicketTemplates", "initial_state_id")
	wantRowErr(t, h.RunBeforeCreate(ctx, tt, map[string]any{"id": "t1", "name": "n", "initial_state_id": "s-bug-1"}), "initial_state_id")
	wantRowErr(t, h.RunBeforeCreate(ctx, tt, map[string]any{"id": "t1", "name": "n", "initial_state_id": "missing"}), "initial_state_id")
	wantRowErr(t, h.RunBeforeCreate(ctx, tt, map[string]any{"name": "n", "initial_state_id": "s-tpl-1"}), "initial_state_id")

	if err := h.RunBeforeUpdate(ctx, tt, "t1", map[string]any{"initial_state_id": "s-tpl-1"}); err != nil {
		t.Fatal(err)
	}
	wantRowErr(t, h.RunBeforeUpdate(ctx, tt, "t1", map[string]any{"initial_state_id": "s-tpl-2"}), "initial_state_id")
	if err := h.RunBeforeUpdate(ctx, tt, "t1", map[string]any{"name": "renamed"}); err != nil {
		t.Fatal(err)
	}
}

// kindInitialFixture is the workflow-rows fixture with one marked
// default: s-bug-1 is the bugs kind's default state.
func kindInitialFixture(t *testing.T) (ir.TableDef, *stubSource, *Hooks) {
	t.Helper()
	s, ds, h := workflowRowsFixture(t)
	ds.rows["WorkflowStates"] = append(ds.rows["WorkflowStates"],
		map[string]any{"id": "s-bug-0", "ticket_kind": "bugs", "name": "Detected", "is_initial": true})
	return s.Tables["WorkflowStates"], ds, h
}

// TestWorkflowState_KindInitialSecondRefused: a second marked state of
// the same kind is refused, naming the state that holds the mark — on
// create and on update.
func TestWorkflowState_KindInitialSecondRefused(t *testing.T) {
	ws, _, h := kindInitialFixture(t)
	ctx := context.Background()

	in := map[string]any{"ticket_kind": "bugs", "name": "New", "is_initial": true}
	wantRowErr(t, h.RunBeforeCreate(ctx, ws, in), "WorkflowStates", "Detected")

	wantRowErr(t, h.RunBeforeUpdate(ctx, ws, "s-bug-1",
		map[string]any{"is_initial": true}), "WorkflowStates", "Detected")
}

// TestWorkflowState_KindInitialTemplateOwnedRefused: a template-owned
// state may never carry the mark — a template's default lives in
// TicketTemplates.initial_state_id.
func TestWorkflowState_KindInitialTemplateOwnedRefused(t *testing.T) {
	ws, _, h := kindInitialFixture(t)
	ctx := context.Background()

	wantRowErr(t, h.RunBeforeCreate(ctx, ws,
		map[string]any{"template_id": "t1", "name": "New", "is_initial": true}),
		"WorkflowStates", "TicketTemplates.initial_state_id")
	wantRowErr(t, h.RunBeforeUpdate(ctx, ws, "s-tpl-1",
		map[string]any{"is_initial": true}),
		"WorkflowStates", "TicketTemplates.initial_state_id")
}

// TestWorkflowState_KindInitialClearThenMark: clearing the mark is
// always allowed, and marking is allowed once no other row of the kind
// holds it — the order a converge that moves the default writes in.
func TestWorkflowState_KindInitialClearThenMark(t *testing.T) {
	ws, ds, h := kindInitialFixture(t)
	ctx := context.Background()

	// Clearing the only mark is allowed.
	if err := h.RunBeforeUpdate(ctx, ws, "s-bug-0", map[string]any{"is_initial": false}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	// A null mark is the same as false.
	if err := h.RunBeforeUpdate(ctx, ws, "s-bug-0", map[string]any{"is_initial": nil}); err != nil {
		t.Fatalf("null clear: %v", err)
	}
	// First mark of a kind with none is allowed.
	s, _, h2 := workflowRowsFixture(t)
	if err := h2.RunBeforeUpdate(ctx, s.Tables["WorkflowStates"], "s-bug-1", map[string]any{"is_initial": true}); err != nil {
		t.Fatalf("first mark: %v", err)
	}
	// After the old row is cleared (as the API would persist it), the
	// new row marks cleanly.
	for _, r := range ds.rows["WorkflowStates"] {
		if r["id"] == "s-bug-0" {
			r["is_initial"] = false
		}
	}
	if err := h.RunBeforeUpdate(ctx, ws, "s-bug-1", map[string]any{"is_initial": true}); err != nil {
		t.Fatalf("mark after clear: %v", err)
	}
}

// TestWorkflowState_KindInitialSkippedWithoutColumn: a schema whose
// WorkflowStates has no is_initial column registers no guard —
// writes carrying the key pass through untouched.
func TestWorkflowState_KindInitialSkippedWithoutColumn(t *testing.T) {
	s := parseSchema(t, `
table TicketTemplates {
  id                uuid  pk
  name              text
  initial_state_id  uuid  ?   ->WorkflowStates.id
}
table WorkflowStates {
  id             uuid  pk
  template_id    uuid  ?   ->TicketTemplates.id
  ticket_kind    text  ?
  name           text
  outcome_routes jsonb ?
}
table WorkflowTransitions {
  id             uuid  pk
  from_state_id  uuid  ->WorkflowStates.id
  to_state_id    uuid  ->WorkflowStates.id
  name           text
  roles          jsonb ?
  guard          text  ?
}
`)
	ds := &stubSource{rows: map[string][]map[string]any{}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	ws := s.Tables["WorkflowStates"]
	ctx := context.Background()
	if err := h.RunBeforeCreate(ctx, ws,
		map[string]any{"ticket_kind": "bugs", "name": "Open", "is_initial": true}); err != nil {
		t.Fatalf("column-less schema refused the mark: %v", err)
	}
	if err := h.RunBeforeUpdate(ctx, ws, "s-1",
		map[string]any{"is_initial": true}); err != nil {
		t.Fatalf("column-less schema refused the mark on update: %v", err)
	}
}

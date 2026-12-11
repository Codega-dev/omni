//go:build integration

package engine

import (
	"context"
	"reflect"
	"testing"

	"example.com/omni/gen/parser"
)

// TestIntegration_WorkflowRowRules runs each workflow row rule against real
// Postgres rows through the built-in hook and the pgx data source.
func TestIntegration_WorkflowRowRules(t *testing.T) {
	const dsl = `
table TicketTemplates {
  id                uuid  pk default(gen_random_uuid())
  name              text
  initial_state_id  uuid  ?   ->WorkflowStates.id
}
table WorkflowStates {
  id             uuid  pk default(gen_random_uuid())
  template_id    uuid  ?   ->TicketTemplates.id
  ticket_kind    text  ?
  name           text
  outcome_routes jsonb ?
  @unique(ticket_kind, name)
  @unique(template_id, name)
}
table WorkflowTransitions {
  id             uuid  pk default(gen_random_uuid())
  from_state_id  uuid  ->WorkflowStates.id
  to_state_id    uuid  ->WorkflowStates.id
  name           text
  roles          jsonb ?
  guard          text  ?
  @unique(from_state_id, to_state_id, name)
}
`
	h := newHarness(t, dsl)
	ctx := context.Background()
	s, err := parser.Parse("test.dsl", []byte(dsl))
	if err != nil {
		t.Fatal(err)
	}
	ds := NewPgxSource(h.pool)
	hooks := NewHooks()
	RegisterBuiltinHooks(s, ds, hooks)

	id := func(q string, args ...any) string {
		var out string
		if err := h.pool.QueryRow(ctx, q, args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return out
	}
	tpl1 := id(`INSERT INTO tickettemplates (name) VALUES ('one') RETURNING id::text`)
	tpl2 := id(`INSERT INTO tickettemplates (name) VALUES ('two') RETURNING id::text`)
	open := id(`INSERT INTO workflowstates (ticket_kind, name) VALUES ('bugs','Open') RETURNING id::text`)
	fixed := id(`INSERT INTO workflowstates (ticket_kind, name) VALUES ('bugs','Fixed') RETURNING id::text`)
	other := id(`INSERT INTO workflowstates (ticket_kind, name) VALUES ('feats','Open') RETURNING id::text`)
	todo1 := id(`INSERT INTO workflowstates (template_id, name) VALUES ($1,'Todo') RETURNING id::text`, tpl1)
	todo2 := id(`INSERT INTO workflowstates (template_id, name) VALUES ($1,'Todo') RETURNING id::text`, tpl2)

	// Endpoints across workflows.
	tr := s.Tables["WorkflowTransitions"]
	if err := hooks.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": open, "to_state_id": other, "name": "x"}); err == nil {
		t.Error("cross-workflow transition accepted")
	}
	in := map[string]any{"from_state_id": open, "to_state_id": fixed, "name": "Fix", "guard": `v2:{"op":"eq","ref":"ticket.a","val":"1"}`}
	if err := hooks.RunBeforeCreate(ctx, tr, in); err != nil {
		t.Fatalf("valid transition: %v", err)
	}
	if !reflect.DeepEqual(in["roles"], []string{}) {
		t.Errorf("roles = %v, want the empty default", in["roles"])
	}
	// The derived roles are storable in the jsonb column.
	if _, err := ds.Insert(ctx, tr, mergeMaps(in, map[string]any{"name": "Fix"}), []string{"id"}); err != nil {
		t.Fatalf("insert with derived roles: %v", err)
	}
	// Unique (from, to, name) on the real table.
	if _, err := h.pool.Exec(ctx, `INSERT INTO workflowtransitions (from_state_id, to_state_id, name) VALUES ($1,$2,'Fix')`, open, fixed); err == nil {
		t.Error("duplicate transition accepted by the unique index")
	}

	// Guard that does not parse.
	if err := hooks.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": open, "to_state_id": fixed, "name": "G", "guard": "garbage"}); err == nil {
		t.Error("unparseable guard accepted")
	}
	// Invalid roles.
	if err := hooks.RunBeforeCreate(ctx, tr, map[string]any{"from_state_id": open, "to_state_id": fixed, "name": "R", "roles": []any{"kind:robot"}}); err == nil {
		t.Error("invalid roles accepted")
	}
	// Partial update against the stored row.
	var edge string
	if err := h.pool.QueryRow(ctx, `SELECT id::text FROM workflowtransitions LIMIT 1`).Scan(&edge); err != nil {
		t.Fatal(err)
	}
	if err := hooks.RunBeforeUpdate(ctx, tr, edge, map[string]any{"to_state_id": other}); err == nil {
		t.Error("partial update across workflows accepted")
	}
	up := map[string]any{"guard": ""}
	if err := hooks.RunBeforeUpdate(ctx, tr, edge, up); err != nil {
		t.Fatalf("update guard: %v", err)
	}
	if _, ok := up["roles"]; ok {
		t.Errorf("unrelated update wrote roles=%v", up["roles"])
	}

	// Outcome routes.
	ws := s.Tables["WorkflowStates"]
	if err := hooks.RunBeforeUpdate(ctx, ws, open, map[string]any{"outcome_routes": map[string]any{"ok": "Fixed", "id": fixed}}); err != nil {
		t.Errorf("valid routes: %v", err)
	}
	if err := hooks.RunBeforeUpdate(ctx, ws, open, map[string]any{"outcome_routes": map[string]any{"ok": other}}); err == nil {
		t.Error("route to another workflow's state accepted")
	}
	if err := hooks.RunBeforeCreate(ctx, ws, map[string]any{"ticket_kind": "bugs", "name": "New", "outcome_routes": map[string]any{"ok": "Missing"}}); err == nil {
		t.Error("route to a missing state accepted")
	}

	// Template entry state.
	tt := s.Tables["TicketTemplates"]
	if err := hooks.RunBeforeUpdate(ctx, tt, tpl1, map[string]any{"initial_state_id": todo1}); err != nil {
		t.Errorf("own entry state: %v", err)
	}
	if err := hooks.RunBeforeUpdate(ctx, tt, tpl1, map[string]any{"initial_state_id": todo2}); err == nil {
		t.Error("another template's state accepted as entry")
	}

	// Unique state names on the real table.
	if _, err := h.pool.Exec(ctx, `INSERT INTO workflowstates (ticket_kind, name) VALUES ('bugs','Open')`); err == nil {
		t.Error("duplicate (ticket_kind, name) accepted")
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO workflowstates (template_id, name) VALUES ($1,'Todo')`, tpl1); err == nil {
		t.Error("duplicate (template_id, name) accepted")
	}
}

func mergeMaps(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

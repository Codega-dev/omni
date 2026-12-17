//go:build integration

// TestConvergeConversationsWorkflow converges the Conversations workflow
// through a real PgxSource on a fresh database: exactly the three states
// exist, idle carries is_initial and the others do not, the five named
// edges carry the definition's roles, a database holding only the three
// older edges gains Reset and Reopen at its next start, a further
// converge inserts nothing, and a Conversations ticket created without
// a state starts in idle.
//
//	go test -tags integration ./internal/engine/ -run TestConvergeConversationsWorkflow -v
package engine

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"example.com/omni/gen/parser"
)

// conversationsConvergeDSL is workflowConvergeDSL with the is_initial
// mark on WorkflowStates, the ltree shape on the anchor (the id-generation
// hook rides path + parent_id), and a Conversations kind block: the
// converge writes the mark on insert, and the kind's create path
// resolves the entry state through it.
const conversationsConvergeDSL = `table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter sort default('ticket')
  path   ltree     filter sort
  parent_id  uuid  ?   ->Tickets.id  filter
  title  text      filter sort
  state_id  uuid  ?   ->WorkflowStates.id  filter
}
table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  name         text      filter
  category     enum(open,in_progress,done,dropped)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
  is_initial   bool  ?   filter
  description  text  ?
}
table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb     default('[]')
}
ticket Conversations {
}
`

func TestConvergeConversationsWorkflow(t *testing.T) {
	h := newHarness(t, conversationsConvergeDSL)
	ctx := context.Background()
	s, err := parser.Parse("conversations_converge.dsl", []byte(conversationsConvergeDSL))
	if err != nil {
		t.Fatalf("parse DSL: %v", err)
	}
	ds := NewPgxSource(h.pool)

	if err := ConvergeConversationsWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("ConvergeConversationsWorkflow: %v", err)
	}

	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		t.Fatal("schema has no WorkflowStates")
	}
	tr, ok := s.Tables["WorkflowTransitions"]
	if !ok {
		t.Fatal("schema has no WorkflowTransitions")
	}
	tk, ok := s.Tables["Tickets"]
	if !ok {
		t.Fatal("schema has no Tickets")
	}

	// Exactly the three states; idle carries is_initial, the others do not.
	stateRows, err := ds.List(ctx, ws, []string{"id", "name", "is_initial"}, ListOptions{Predicate: &Predicate{Op: OpEq, Column: "ticket_kind", Value: ConversationsKind}})
	if err != nil {
		t.Fatalf("list states: %v", err)
	}
	if len(stateRows) != len(ConversationsStates()) {
		t.Fatalf("converged %d states, want %d", len(stateRows), len(ConversationsStates()))
	}
	stateID := map[string]string{}
	byName := map[string]map[string]any{}
	for _, r := range stateRows {
		name, _ := r["name"].(string)
		byName[name] = r
		stateID[name] = fmt.Sprint(r["id"])
	}
	for _, name := range ConversationsStates() {
		r, ok := byName[name]
		if !ok {
			t.Errorf("state %q missing after converge", name)
			continue
		}
		if got := isInitialTrue(r["is_initial"]); got != (name == ConversationsIdle) {
			t.Errorf("state %q is_initial = %v, want %v", name, r["is_initial"], name == ConversationsIdle)
		}
	}

	def := conversationsDefinition()
	// checkEdges asserts every edge of the definition exists with the
	// definition's roles, and returns the transition row count.
	checkEdges := func() int {
		edgeRows, err := ds.List(ctx, tr, []string{"from_state_id", "to_state_id", "name", "roles"}, ListOptions{})
		if err != nil {
			t.Fatalf("list transitions: %v", err)
		}
		have := map[string]map[string]any{}
		for _, e := range edgeRows {
			key := fmt.Sprint(e["from_state_id"]) + "->" + fmt.Sprint(e["to_state_id"]) + "|" + fmt.Sprint(e["name"])
			have[key] = e
		}
		for _, e := range def.transitions {
			from, to := stateID[e.from], stateID[e.to]
			if from == "" || to == "" {
				t.Fatalf("missing state for edge %q (%s->%s)", e.name, e.from, e.to)
			}
			row, ok := have[from+"->"+to+"|"+e.name]
			if !ok {
				t.Errorf("named edge %q (%s->%s) missing from workflow_transitions", e.name, e.from, e.to)
				continue
			}
			got, err := roleList(row["roles"])
			if err != nil {
				t.Errorf("edge %q roles unreadable: %v", e.name, err)
				continue
			}
			if !slices.Equal(got, e.roles) {
				t.Errorf("edge %q roles = %v, want %v", e.name, got, e.roles)
			}
		}
		return len(edgeRows)
	}
	nEdges := checkEdges()

	// Upgrade path: a server that already ran with the three older edges
	// (Start turn, End turn, Archive) gains Reset and Reopen at its next
	// start. Drop the two new edges to simulate the older database, then
	// converge again: the two come back with the definition's roles.
	if _, err := h.pool.Exec(ctx, `DELETE FROM workflowtransitions WHERE name IN ('Reset', 'Reopen')`); err != nil {
		t.Fatalf("drop the new edges: %v", err)
	}
	stale, err := ds.List(ctx, tr, []string{"id"}, ListOptions{})
	if err != nil {
		t.Fatalf("list stale transitions: %v", err)
	}
	if len(stale) != len(def.transitions)-2 {
		t.Fatalf("stale database holds %d edges, want %d", len(stale), len(def.transitions)-2)
	}
	if err := ConvergeConversationsWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("converge the upgraded database: %v", err)
	}
	if got := checkEdges(); got != nEdges {
		t.Errorf("upgrade converge left %d edges, want %d", got, nEdges)
	}

	// Idempotent: a further converge inserts nothing.
	nStates := len(stateRows)
	if err := ConvergeConversationsWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("re-converge conversations: %v", err)
	}
	stateRows2, err := ds.List(ctx, ws, []string{"id"}, ListOptions{})
	if err != nil {
		t.Fatalf("re-list states: %v", err)
	}
	edgeRows2, err := ds.List(ctx, tr, []string{"id"}, ListOptions{})
	if err != nil {
		t.Fatalf("re-list transitions: %v", err)
	}
	if len(stateRows2) != nStates || len(edgeRows2) != nEdges {
		t.Errorf("re-converge added rows: states %d→%d, edges %d→%d",
			nStates, len(stateRows2), nEdges, len(edgeRows2))
	}

	// A Conversations ticket created without a state starts in idle.
	data, res := h.query(`mutation { createConversations(input: {title: "first chat"}) { id } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("createConversations: %v", res.Errors)
	}
	id := jsonField(t, data, "createConversations", "id")
	rows, err := ds.List(ctx, tk, []string{"state_id", "kind"}, ListOptions{Predicate: &Predicate{Op: OpEq, Column: "id", Value: id}})
	if err != nil {
		t.Fatalf("list created ticket: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("created ticket not found (rows = %d)", len(rows))
	}
	if kind, _ := rows[0]["kind"].(string); kind != ConversationsKind {
		t.Errorf("created ticket kind = %q, want %q", kind, ConversationsKind)
	}
	if got := fmt.Sprint(rows[0]["state_id"]); got != stateID[ConversationsIdle] {
		t.Errorf("created ticket state_id = %q, want the idle state %q", got, stateID[ConversationsIdle])
	}
}

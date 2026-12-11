//go:build integration

// Cross-component regression test for Plan 370: pgx v5 returns uuid
// columns as [16]byte, and before normalizeValue converted them at the
// source, convergeWorkflowDefinition wrote fmt.Sprint ids ("[123 22 …]")
// into workflow_transitions and Postgres rejected the insert. The fake
// DataSource (string ids) hid it, so this test runs both converges
// through a real PgxSource.
//
//	go test -tags integration ./internal/engine/ -run WorkflowConverge -v
package engine

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"example.com/omni/gen/parser"
)

// workflowConvergeDSL is ticketConvergeDSL widened with the
// accessrequests kind: category/state_type enums include dropped so the
// requested→approved|denied edges fit, and WorkflowTransitions carries
// the roles column the converge insert writes.
const workflowConvergeDSL = `table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter sort default('ticket')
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
  description  text  ?
}
table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb     default('[]')
}
`

// TestWorkflowConverge_Integration converges both workflows through a
// real PgxSource on a fresh database: both converges return nil, every
// named edge of ticketWorkflowDefinition and accessRequestsDefinition
// exists with uuid endpoints, a second run adds no rows, and ids read
// back as Go strings.
func TestWorkflowConverge_Integration(t *testing.T) {
	h := newHarness(t, workflowConvergeDSL)
	ctx := context.Background()
	s, err := parser.Parse("converge.dsl", []byte(workflowConvergeDSL))
	if err != nil {
		t.Fatalf("parse DSL: %v", err)
	}
	ds := NewPgxSource(h.pool)

	if err := ConvergeTicketWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("ConvergeTicketWorkflow: %v", err)
	}
	if err := ConvergeAccessRequestsWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("ConvergeAccessRequestsWorkflow: %v", err)
	}

	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		t.Fatal("schema has no WorkflowStates")
	}
	tr, ok := s.Tables["WorkflowTransitions"]
	if !ok {
		t.Fatal("schema has no WorkflowTransitions")
	}

	// Index states by kind+name to resolve each definition's edges.
	stateRows, err := ds.List(ctx, ws, []string{"id", "ticket_kind", "name"}, ListOptions{})
	if err != nil {
		t.Fatalf("list states: %v", err)
	}
	for _, r := range stateRows {
		id, ok := r["id"].(string)
		if !ok {
			t.Fatalf("state id has Go type %T, want string (value %v)", r["id"], r["id"])
		}
		if _, err := uuid.Parse(id); err != nil {
			t.Fatalf("state id %q is not a uuid: %v", id, err)
		}
	}
	stateID := map[string]string{}
	for _, r := range stateRows {
		kind, _ := r["ticket_kind"].(string)
		name, _ := r["name"].(string)
		id, _ := r["id"].(string)
		stateID[kind+"\x00"+name] = id
	}

	edgeRows, err := ds.List(ctx, tr, []string{"from_state_id", "to_state_id", "name"}, ListOptions{})
	if err != nil {
		t.Fatalf("list transitions: %v", err)
	}
	have := map[string]bool{}
	for _, e := range edgeRows {
		from, fromOK := e["from_state_id"].(string)
		to, toOK := e["to_state_id"].(string)
		name, _ := e["name"].(string)
		if !fromOK || !toOK {
			t.Fatalf("transition %q endpoints have Go types %T/%T, want string/string", name, e["from_state_id"], e["to_state_id"])
		}
		if _, err := uuid.Parse(from); err != nil {
			t.Fatalf("transition %q from_state_id %q is not a uuid: %v", name, from, err)
		}
		if _, err := uuid.Parse(to); err != nil {
			t.Fatalf("transition %q to_state_id %q is not a uuid: %v", name, to, err)
		}
		have[from+"->"+to+"|"+name] = true
	}
	for _, def := range []workflowDefinition{ticketWorkflowDefinition(), accessRequestsDefinition()} {
		for _, e := range def.transitions {
			from, to := stateID[def.kind+"\x00"+e.from], stateID[def.kind+"\x00"+e.to]
			if from == "" || to == "" {
				t.Fatalf("kind %q: missing state for edge %q (%s->%s)", def.kind, e.name, e.from, e.to)
			}
			if !have[from+"->"+to+"|"+e.name] {
				t.Errorf("kind %q: named edge %q (%s->%s) missing from workflow_transitions", def.kind, e.name, e.from, e.to)
			}
		}
	}

	// Idempotent: converging both again returns nil and adds no rows.
	nStates, nEdges := len(stateRows), len(edgeRows)
	if err := ConvergeTicketWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("re-converge ticket: %v", err)
	}
	if err := ConvergeAccessRequestsWorkflow(ctx, s, ds); err != nil {
		t.Fatalf("re-converge accessrequests: %v", err)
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

	// RETURNING rows carry uuid columns as strings too.
	tickets, ok := s.Tables["Tickets"]
	if !ok {
		t.Fatal("schema has no Tickets")
	}
	inserted, err := ds.Insert(ctx, tickets, map[string]any{
		"kind":  "ticket",
		"title": "converge probe",
	}, []string{"id"})
	if err != nil {
		t.Fatalf("insert ticket: %v", err)
	}
	if _, ok := inserted["id"].(string); !ok {
		t.Fatalf("INSERT RETURNING id has Go type %T, want string (value %v)", inserted["id"], inserted["id"])
	}
	if _, err := uuid.Parse(inserted["id"].(string)); err != nil {
		t.Fatalf("INSERT RETURNING id %q is not a uuid: %v", inserted["id"], err)
	}
	listed, err := ds.List(ctx, tickets, []string{"id"}, ListOptions{})
	if err != nil {
		t.Fatalf("list tickets: %v", err)
	}
	if len(listed) == 0 {
		t.Fatal("ticket list is empty after insert")
	}
	for _, r := range listed {
		if _, ok := r["id"].(string); !ok {
			t.Fatalf("listed ticket id has Go type %T, want string (value %v)", r["id"], r["id"])
		}
	}
}

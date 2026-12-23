package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// arMovesTestDSL is the access-request move fixture: the Tickets anchor,
// the workflow tables, the log table, and one typed ticket kind
// (AccessRequests) exactly as schema/core-auth.dsl declares it. The
// AccessRequests workflow is the server-converged one — requested →
// approved | denied, every edge admitted to kind:human.
const arMovesTestDSL = `
table Users {
  id     uuid  pk  default(gen_random_uuid())
  email  text
  kind   text
}

table Groups {
  id    uuid  pk  default(gen_random_uuid())
  name  text
  path  ltree
}

table Tickets {
  id           uuid  pk  default(gen_random_uuid())
  group_id     uuid  ?   ->Groups.id  filter
  kind         text      filter sort default('ticket')
  path         ltree     filter sort
  parent_id    uuid  ?   ->Tickets.id  filter
  title        text      filter sort
  state_id     uuid  ?   ->WorkflowStates.id  filter
  assignee_id  uuid  ?   ->Users.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   filter
  name         text      filter
  category     enum(open,in_progress,done,dropped)  ?  filter sort
  state_type   enum(todo,in_progress,done,dropped)   ?  filter sort
  turn         enum(human,computer)  ?  filter
  handler      text  ?
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb ?
  guard           text  ?
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?   ->Groups.id  filter
  ticket_id     uuid      ->Tickets.id  filter
  kind          text      filter
  status        text      filter
  message       text
  transition    text  ?
  actor_id      uuid  ?   ->Users.id  filter
  from_state_id uuid  ?
  to_state_id   uuid  ?
  data          jsonb ?
}

table GroupRoles {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid  ?   ->Groups.id  filter
  name      text      filter
}

ticket AccessRequests {
  principal_id   uuid      ->Users.id  filter
  group_role_id  uuid  ?   ->GroupRoles.id  filter
  grants         jsonb ?
  origin         enum(human,plugin)  filter
}
`

// arMovesSchema is the fixture expanded the way the engine expands a
// schema: the ticket kind's def becomes the anchor∪extension row the
// typed mutation reads.
func arMovesSchema(t *testing.T) ir.Schema {
	t.Helper()
	s, err := parser.Parse("ar.dsl", []byte(arMovesTestDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	return out
}

// arMovesRows seeds the converged accessrequests workflow (requested →
// approved | denied, both edges for kind:human) beside one plain ticket
// workflow, one request in requested, and one ordinary ticket.
func arMovesRows() map[string][]map[string]any {
	rows := map[string][]map[string]any{
		"Groups": {
			{"id": "g-team", "name": "team", "path": "system.acme.team"},
		},
		"Users": {
			{"id": "u-human", "email": "human@example.com", "kind": "human"},
			{"id": "u-approver", "email": "approver@example.com", "kind": "human"},
		},
		"WorkflowStates": {
			{"id": "st-open", "name": "open", "ticket_kind": "ticket", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-done", "name": "done", "ticket_kind": "ticket", "category": "done", "state_type": "done", "turn": "human"},
			{"id": "st-req", "name": "requested", "ticket_kind": "accessrequests", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-appr", "name": "approved", "ticket_kind": "accessrequests", "category": "done", "state_type": "done", "turn": "human"},
			{"id": "st-deni", "name": "denied", "ticket_kind": "accessrequests", "category": "dropped", "state_type": "dropped", "turn": "human"},
		},
		"WorkflowTransitions": {
			{"id": "tr-a", "from_state_id": "st-open", "to_state_id": "st-done", "name": "Finish", "roles": []string{}},
			{"id": "tr-ar-appr", "from_state_id": "st-req", "to_state_id": "st-appr", "name": "requested to approved", "roles": []string{"kind:human"}},
			{"id": "tr-ar-deni", "from_state_id": "st-req", "to_state_id": "st-deni", "name": "requested to denied", "roles": []string{"kind:human"}},
		},
		"Tickets": {
			{"id": "t-req", "group_id": "g-team", "kind": "accessrequests", "title": "access for a member", "state_id": "st-req"},
			{"id": "t-ticket", "group_id": "g-team", "kind": "ticket", "title": "an ordinary ticket", "state_id": "st-open"},
		},
	}
	// The stub has no anchor⋈extension view: serve the typed kind's read
	// from the same row map production merges.
	req := copyRow(rows["Tickets"][0])
	req["principal_id"] = "u-human"
	req["group_role_id"] = "role-editor"
	req["origin"] = "human"
	rows["AccessRequests"] = []map[string]any{req}
	rows["GroupRoles"] = []map[string]any{{"id": "role-editor", "group_id": "g-team", "name": "Editor"}}
	rows["TicketLog"] = []map[string]any{}
	return rows
}

// arHooks wires the builtin hooks the way production does, with the
// caller holding the transition permission on the kind (the coarse gate
// runs ahead of these rules; the rules below never grant it).
func arHooks(s ir.Schema, ds DataSource) *Hooks {
	return moveHooks(s, ds, stubRoleHolders(map[string][]string{
		"u-human":    {AccessRequestsKind},
		"u-approver": {AccessRequestsKind},
	}))
}

// arStoredState reports the stored state id of one request, read back
// through the anchor as the update path does.
func arStoredState(t *testing.T, ds *stubSource, id string) string {
	t.Helper()
	s := arMovesSchema(t)
	row, err := ds.GetByID(context.Background(), s.Tables["Tickets"], []string{"id", "state_id"}, id)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if row == nil {
		t.Fatalf("row Tickets/%s not found", id)
	}
	return canonicalTicketValue(row["state_id"])
}

// TestAccessRequestMoves_TypedMutationRefused pins the rule through the
// typed mutation: a human holding the transition permission on the kind
// may not move a request to approved, and the stored state stays where
// it was. Without the rule this move is an ordinary allowed transition.
func TestAccessRequestMoves_TypedMutationRefused(t *testing.T) {
	for _, target := range []struct{ state, label string }{
		{"st-appr", "approved"},
		{"st-deni", "denied"},
	} {
		t.Run(target.label, func(t *testing.T) {
			s := arMovesSchema(t)
			ds := &stubSource{rows: arMovesRows()}
			h := arHooks(s, ds)

			err := runMoveUpdate(t, h, s, "AccessRequests", "t-req", moveCtx("human"),
				map[string]any{"state_id": target.state})
			if err == nil {
				t.Fatalf("move to %s accepted: the approval routes decide a request", target.label)
			}
			if !strings.Contains(err.Error(), "/accessrequests/approve") || !strings.Contains(err.Error(), "/accessrequests/deny") {
				t.Errorf("message = %q, want the approval routes named", err.Error())
			}
			if got := arStoredState(t, ds, "t-req"); got != "st-req" {
				t.Errorf("stored state = %q, want st-req unchanged", got)
			}
			if logCount(ds) != 1 {
				t.Fatalf("TicketLog rows = %d, want 1 denied row", logCount(ds))
			}
			got := lastTicketLog(t, ds)
			if got["status"] != "denied" || got["ticket_id"] != "t-req" || got["from_state_id"] != "st-req" || got["to_state_id"] != target.state {
				t.Errorf("log row = %v, want the denied transition row", got)
			}
			if msg, _ := got["message"].(string); !strings.Contains(msg, "/accessrequests/approve") {
				t.Errorf("log message = %q, want the refusal", msg)
			}
		})
	}
}

// TestAccessRequestMoves_AnchorMutationRefused pins the same rule through
// the generic anchor mutation: updateTickets carries no kind of its own,
// so the kind comes from the stored row.
func TestAccessRequestMoves_AnchorMutationRefused(t *testing.T) {
	s := arMovesSchema(t)
	ds := &stubSource{rows: arMovesRows()}
	h := arHooks(s, ds)

	err := runMoveUpdate(t, h, s, "Tickets", "t-req", moveCtx("human"), map[string]any{"state_id": "st-appr"})
	if err == nil {
		t.Fatal("anchor move of a request accepted: the approval routes decide a request")
	}
	if !strings.Contains(err.Error(), "/accessrequests/approve") {
		t.Errorf("message = %q, want the approval routes named", err.Error())
	}
	if got := arStoredState(t, ds, "t-req"); got != "st-req" {
		t.Errorf("stored state = %q, want st-req unchanged", got)
	}
	if logCount(ds) != 1 {
		t.Fatalf("TicketLog rows = %d, want 1 denied row", logCount(ds))
	}
}

// TestAccessRequestMoves_OtherFieldsAllowed pins that the rule is about
// the state alone: a request's other fields are ordinary updates, and a
// move of another kind still crosses its own edge.
func TestAccessRequestMoves_OtherFieldsAllowed(t *testing.T) {
	s := arMovesSchema(t)
	ds := &stubSource{rows: arMovesRows()}
	h := arHooks(s, ds)

	if err := runMoveUpdate(t, h, s, "AccessRequests", "t-req", moveCtx("human"), map[string]any{"title": "renamed"}); err != nil {
		t.Errorf("title update refused: %v", err)
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-ticket", moveCtx("human"), map[string]any{"state_id": "st-done"}); err != nil {
		t.Errorf("ordinary ticket move refused: %v", err)
	}
	if logCount(ds) != 0 {
		t.Errorf("TicketLog rows = %d, want none: neither write is a decided access-request move", logCount(ds))
	}
}

// TestAccessRequestMoves_NamingStoredStateAllowed pins that a patch
// carrying the stored state is not a change: the rule refuses a state
// change, never a write that leaves the request where it is.
func TestAccessRequestMoves_NamingStoredStateAllowed(t *testing.T) {
	s := arMovesSchema(t)
	ds := &stubSource{rows: arMovesRows()}
	h := arHooks(s, ds)

	for _, table := range []string{"AccessRequests", "Tickets"} {
		patch := map[string]any{"state_id": "st-req", "title": "still open"}
		if err := runMoveUpdate(t, h, s, table, "t-req", moveCtx("human"), patch); err != nil {
			t.Errorf("%s: naming the stored state refused: %v", table, err)
		}
	}
	if logCount(ds) != 0 {
		t.Errorf("TicketLog rows = %d, want none: no state changed", logCount(ds))
	}
}

// TestAccessRequestMoves_CreateRefusedOutsideRequested pins the create
// rule on every path the engine serves: the typed mutation, and the
// generic anchor mutation (a create that claims the kind's
// discriminator — refused by the anchor guard, and refused here first
// when it names a decided state).
func TestAccessRequestMoves_CreateRefusedOutsideRequested(t *testing.T) {
	s := arMovesSchema(t)
	ctx := moveCtx("human")

	for _, c := range []struct {
		table string
		input map[string]any
	}{
		{"AccessRequests", map[string]any{"id": "t-new", "group_id": "g-team", "title": "ask", "state_id": "st-appr", "principal_id": "u-human", "group_role_id": "role-editor"}},
		{"AccessRequests", map[string]any{"id": "t-new", "group_id": "g-team", "title": "ask", "state_id": "st-deni", "principal_id": "u-human", "group_role_id": "role-editor"}},
	} {
		ds := &stubSource{rows: arMovesRows()}
		h := arHooks(s, ds)
		input := copyRow(c.input)
		err := h.RunBeforeCreate(ctx, s.Tables[c.table], input)
		if err == nil {
			t.Fatalf("%s create in %v accepted", c.table, c.input["state_id"])
		}
		if !strings.Contains(err.Error(), "/accessrequests/approve") {
			t.Errorf("%s create message = %q, want the approval routes named", c.table, err.Error())
		}
		if logCount(ds) != 1 {
			t.Fatalf("%s: TicketLog rows = %d, want 1 denied row", c.table, logCount(ds))
		}
	}

	// The anchor path refuses the same create earlier: a typed kind's
	// rows are managed through their own mutation, so a createTickets
	// that claims the discriminator never reaches the workflow rules.
	// Either way the request is not filed in a decided state.
	for _, state := range []string{"st-appr", "st-deni"} {
		ds := &stubSource{rows: arMovesRows()}
		h := arHooks(s, ds)
		err := h.RunBeforeCreate(ctx, s.Tables["Tickets"], map[string]any{
			"id": "t-new", "group_id": "g-team", "kind": "accessrequests", "title": "ask", "state_id": state})
		if err == nil {
			t.Fatalf("anchor create in %s accepted", state)
		}
	}
}

// TestAccessRequestMoves_CreateWithoutStateGetsRequested pins the
// default the create leaves alone: a request filed without a state is
// stamped into the converged workflow's entry, requested.
func TestAccessRequestMoves_CreateWithoutStateGetsRequested(t *testing.T) {
	s := arMovesSchema(t)
	ds := &stubSource{rows: arMovesRows()}
	h := arHooks(s, ds)

	input := map[string]any{"id": "t-new", "group_id": "g-team", "title": "ask", "principal_id": "u-human", "group_role_id": "role-editor"}
	if err := h.RunBeforeCreate(moveCtx("human"), s.Tables["AccessRequests"], input); err != nil {
		t.Fatalf("create without a state refused: %v", err)
	}
	if got := canonicalTicketValue(input["state_id"]); got != "st-req" {
		t.Errorf("state_id = %q, want st-req (requested)", got)
	}
	if logCount(ds) != 0 {
		t.Errorf("TicketLog rows = %d, want none: filing a request is not a move", logCount(ds))
	}
}

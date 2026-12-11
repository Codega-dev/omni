package engine

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// stateTestDSL is a Tickets anchor plus a WorkflowStates table, the
// template pointer table, and the transition edges — the minimal shape
// the entry-state stamp enforces. No ticket blocks: the anchor path
// (bare tickets) is what this exercises. WorkflowStates carries no kind
// column: the entry is structural (the state nothing leads into), and
// templates declare theirs outright.
const stateTestDSL = `
table Tickets {
  id        uuid  pk  default(gen_random_uuid())
  kind      text      filter sort default('ticket')
  title     text      filter sort
  state_id  uuid  ?   ->WorkflowStates.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
  is_initial   bool  ?   filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}
`

func stateTestSchema(t *testing.T) ir.Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(stateTestDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

func stateStub(rows map[string][]map[string]any) *stubSource {
	return &stubSource{rows: rows}
}

func stateRows(rows ...map[string]any) map[string][]map[string]any {
	return map[string][]map[string]any{"WorkflowStates": rows}
}

// TestTicketStateDefault_BareStamped: a bare anchor create without state_id
// is stamped into the ticket kind's entry state — the one no transition
// leads into.
func TestTicketStateDefault_BareStamped(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "st-open", "name": "open", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
		map[string]any{"id": "st-doing", "name": "doing", "state_type": "in_progress", "turn": "human", "ticket_kind": "ticket"},
	))
	ds.rows["WorkflowTransitions"] = []map[string]any{
		{"id": "tr-1", "from_state_id": "st-open", "to_state_id": "st-doing", "name": "Start"},
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	in := map[string]any{"title": "bare"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-open" {
		t.Errorf("state_id = %v, want st-open", in["state_id"])
	}
}

// TestTicketStateDefault_ExplicitRespected: a caller-named state is left
// untouched. The named state belongs to the ticket kind's own workflow —
// the move rules refuse a starting state from any other.
func TestTicketStateDefault_ExplicitRespected(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "st-open", "name": "open", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
		map[string]any{"id": "st-other", "name": "other", "state_type": "in_progress", "turn": "human", "ticket_kind": "ticket"},
	))
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	in := map[string]any{"title": "bare", "state_id": "st-other"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-other" {
		t.Errorf("state_id = %v, want st-other (explicit)", in["state_id"])
	}
}

// TestTicketStateDefault_MissingWorkflow: with no converged workflow for
// the kind, creation fails instead of filing a stateless ticket.
func TestTicketStateDefault_MissingWorkflow(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows())
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], map[string]any{"title": "bare"})
	if err == nil || !strings.Contains(err.Error(), "no workflow") {
		t.Errorf("expected no-workflow error, got %v", err)
	}
}

// TestTicketStateDefault_AmbiguousEntry: two states nothing leads into
// fail instead of picking an arbitrary default.
func TestTicketStateDefault_AmbiguousEntry(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "a", "name": "detected", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
		map[string]any{"id": "b", "name": "filed", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
	))
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], map[string]any{"title": "bare"})
	if err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Errorf("expected ambiguity error, got %v", err)
	}
}

// TestTicketStateDefault_CyclicWorkflow: when every state has an
// incoming transition and no state is marked, there is no entry — the
// error names the way out (mark the kind's default) instead of filing
// a stateless ticket.
func TestTicketStateDefault_CyclicWorkflow(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "a", "name": "spec", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
		map[string]any{"id": "b", "name": "baseline", "state_type": "in_progress", "turn": "computer", "ticket_kind": "ticket"},
	))
	ds.rows["WorkflowTransitions"] = []map[string]any{
		{"id": "tr-1", "from_state_id": "a", "to_state_id": "b", "name": "Accept"},
		{"id": "tr-2", "from_state_id": "b", "to_state_id": "a", "name": "Restratify"},
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], map[string]any{"title": "bare"})
	if err == nil || !strings.Contains(err.Error(), "no entry state") {
		t.Errorf("expected no-entry error, got %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "is_initial") {
		t.Errorf("expected the error to name is_initial as the way out, got %v", err)
	}
}

// TestTicketStateDefault_ClearRejected: updates may omit state_id but may
// not empty it.
func TestTicketStateDefault_ClearRejected(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "st-open", "name": "open", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
	))
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	if err := h.RunBeforeUpdate(context.Background(), s.Tables["Tickets"], "id-1", map[string]any{"title": "x"}); err != nil {
		t.Errorf("patch without state_id rejected: %v", err)
	}
	err := h.RunBeforeUpdate(context.Background(), s.Tables["Tickets"], "id-1", map[string]any{"state_id": ""})
	if err == nil || !strings.Contains(err.Error(), "clearing state_id") {
		t.Errorf("expected clear rejection, got %v", err)
	}
}

// TestTicketStateDefault_FlatKindStamped: a typed-kind create through its
// flattened def is stamped from its ticket_kind workflow's entry state.
func TestTicketStateDefault_FlatKindStamped(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id         uuid  pk  default(gen_random_uuid())
  kind       text      filter sort default('ticket')
  path       ltree     filter sort
  parent_id  uuid  ?   ->Tickets.id  filter
  title      text      filter sort
  state_id   uuid  ?   ->WorkflowStates.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}

ticket Bugs {
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	ds := stateStub(map[string][]map[string]any{
		"WorkflowStates": {
			{"id": "st-det", "name": "detected", "state_type": "todo", "turn": "human", "ticket_kind": "bugs"},
			{"id": "st-con", "name": "confirmed", "state_type": "in_progress", "turn": "computer", "ticket_kind": "bugs"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "st-det", "to_state_id": "st-con", "name": "Confirm"},
		},
	})
	h := NewHooks()
	RegisterBuiltinHooks(out, ds, h)

	in := map[string]any{"title": "b"}
	if err := h.RunBeforeCreate(context.Background(), out.Tables["Bugs"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-det" {
		t.Errorf("state_id = %v, want st-det", in["state_id"])
	}
	if in["path"] == "" {
		t.Error("ltree path not computed alongside the state default")
	}
}

// TestTicketStateDefault_TemplateUsesDeclaredEntry: a templated ticket is
// stamped from the template's own entry pointer — even when the entry is
// re-entrant and the structural rule could not elect it.
func TestTicketStateDefault_TemplateUsesDeclaredEntry(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id           uuid  pk  default(gen_random_uuid())
  kind         text      filter sort default('ticket')
  path         ltree     filter sort
  parent_id    uuid  ?   ->Tickets.id  filter
  title        text      filter sort
  state_id     uuid  ?   ->WorkflowStates.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   ->TicketTemplates.id  filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}

ticket TemplateTickets {
  template_id  uuid  ?  ->TicketTemplates.id  filter
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	ds := stateStub(map[string][]map[string]any{
		"TicketTemplates": {
			{"id": "tmpl-chat", "name": "Chat", "initial_state_id": "st-idle"},
		},
		"WorkflowStates": {
			{"id": "st-idle", "name": "idle", "state_type": "in_progress", "turn": "human", "template_id": "tmpl-chat"},
			{"id": "st-run", "name": "running", "state_type": "in_progress", "turn": "computer", "template_id": "tmpl-chat"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "st-idle", "to_state_id": "st-run", "name": "Turn"},
			{"id": "tr-2", "from_state_id": "st-run", "to_state_id": "st-idle", "name": "Done"},
		},
	})
	h := NewHooks()
	RegisterBuiltinHooks(out, ds, h)

	in := map[string]any{"title": "t", "template_id": "tmpl-chat"}
	if err := h.RunBeforeCreate(context.Background(), out.Tables["TemplateTickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-idle" {
		t.Errorf("state_id = %v, want st-idle (the template's declared entry)", in["state_id"])
	}
}

// TestTicketStateDefault_TemplateFallsBackToStructure: a template with no
// declared entry still stamps when the workflow has a single structural
// entry — legacy rows converge without a flag day.
func TestTicketStateDefault_TemplateFallsBackToStructure(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id           uuid  pk  default(gen_random_uuid())
  kind         text      filter sort default('ticket')
  path         ltree     filter sort
  parent_id    uuid  ?   ->Tickets.id  filter
  title        text      filter sort
  state_id     uuid  ?   ->WorkflowStates.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   ->TicketTemplates.id  filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}

ticket TemplateTickets {
  template_id  uuid  ?  ->TicketTemplates.id  filter
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	ds := stateStub(map[string][]map[string]any{
		"TicketTemplates": {
			{"id": "tmpl-feat", "name": "Feature"},
		},
		"WorkflowStates": {
			{"id": "st-prop", "name": "proposed", "state_type": "todo", "turn": "human", "template_id": "tmpl-feat"},
			{"id": "st-acc", "name": "accepted", "state_type": "todo", "turn": "human", "template_id": "tmpl-feat"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "st-prop", "to_state_id": "st-acc", "name": "Accept"},
		},
	})
	h := NewHooks()
	RegisterBuiltinHooks(out, ds, h)

	in := map[string]any{"title": "t", "template_id": "tmpl-feat"}
	if err := h.RunBeforeCreate(context.Background(), out.Tables["TemplateTickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-prop" {
		t.Errorf("state_id = %v, want st-prop", in["state_id"])
	}
}

// TestTicketStateDefault_KindMarkedEntryStamped: a typed kind with a
// re-entrant workflow and one marked default stamps creates with the
// marked state — the mark, not the structural rule, decides. (Without
// the mark this workflow errors: every state has an incoming edge.)
func TestTicketStateDefault_KindMarkedEntryStamped(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id         uuid  pk  default(gen_random_uuid())
  kind       text      filter sort default('ticket')
  path       ltree     filter sort
  parent_id  uuid  ?   ->Tickets.id  filter
  title      text      filter sort
  state_id   uuid  ?   ->WorkflowStates.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
  is_initial   bool  ?   filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}

ticket Bugs {
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	ds := stateStub(map[string][]map[string]any{
		"WorkflowStates": {
			{"id": "st-det", "name": "detected", "state_type": "todo", "turn": "human", "ticket_kind": "bugs", "is_initial": true},
			{"id": "st-con", "name": "confirmed", "state_type": "in_progress", "turn": "computer", "ticket_kind": "bugs"},
		},
		"WorkflowTransitions": {
			{"id": "tr-1", "from_state_id": "st-det", "to_state_id": "st-con", "name": "Confirm"},
			{"id": "tr-2", "from_state_id": "st-con", "to_state_id": "st-det", "name": "Reopen"},
		},
	})
	h := NewHooks()
	RegisterBuiltinHooks(out, ds, h)

	in := map[string]any{"title": "b"}
	if err := h.RunBeforeCreate(context.Background(), out.Tables["Bugs"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "st-det" {
		t.Errorf("state_id = %v, want st-det (the kind's marked default)", in["state_id"])
	}
}

// TestTicketStateDefault_BareMarkedEntryStamped: the bare anchor kind
// (ticket) stamps a re-entrant workflow the same way when its default
// is marked.
func TestTicketStateDefault_BareMarkedEntryStamped(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "a", "name": "spec", "state_type": "todo", "turn": "human", "ticket_kind": "ticket", "is_initial": true},
		map[string]any{"id": "b", "name": "baseline", "state_type": "in_progress", "turn": "computer", "ticket_kind": "ticket"},
	))
	ds.rows["WorkflowTransitions"] = []map[string]any{
		{"id": "tr-1", "from_state_id": "a", "to_state_id": "b", "name": "Accept"},
		{"id": "tr-2", "from_state_id": "b", "to_state_id": "a", "name": "Restratify"},
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	in := map[string]any{"title": "bare"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "a" {
		t.Errorf("state_id = %v, want a (the kind's marked default)", in["state_id"])
	}
}

// TestTicketStateDefault_MarkedBeatsStructural: a marked state wins
// over a different structural entry — the mark is the declaration, the
// structure the fallback.
func TestTicketStateDefault_MarkedBeatsStructural(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "a", "name": "open", "state_type": "todo", "turn": "human", "ticket_kind": "ticket"},
		map[string]any{"id": "b", "name": "doing", "state_type": "in_progress", "turn": "human", "ticket_kind": "ticket", "is_initial": true},
	))
	ds.rows["WorkflowTransitions"] = []map[string]any{
		{"id": "tr-1", "from_state_id": "a", "to_state_id": "b", "name": "Start"},
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	in := map[string]any{"title": "bare"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["state_id"] != "b" {
		t.Errorf("state_id = %v, want b (the mark beats the structural entry a)", in["state_id"])
	}
}

// TestTicketStateDefault_TwoMarkedErrors: two marked states of one kind
// fail instead of filing into an arbitrary default.
func TestTicketStateDefault_TwoMarkedErrors(t *testing.T) {
	s := stateTestSchema(t)
	ds := stateStub(stateRows(
		map[string]any{"id": "a", "name": "open", "state_type": "todo", "turn": "human", "ticket_kind": "ticket", "is_initial": true},
		map[string]any{"id": "b", "name": "doing", "state_type": "in_progress", "turn": "human", "ticket_kind": "ticket", "is_initial": true},
	))
	ds.rows["WorkflowTransitions"] = []map[string]any{
		{"id": "tr-1", "from_state_id": "a", "to_state_id": "b", "name": "Start"},
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], map[string]any{"title": "bare"})
	if err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Errorf("expected ambiguity error, got %v", err)
	}
}

// TestTicketStateDefault_NoWorkflowTable: schemas without a WorkflowStates
// table skip enforcement (they model no workflow at all).
func TestTicketStateDefault_NoWorkflowTable(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter
  title  text      filter sort
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, &stubSource{}, h)

	in := map[string]any{"title": "bare"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Errorf("workflow-less schema rejected: %v", err)
	}
	if _, present := in["state_id"]; present {
		t.Errorf("state_id stamped without a workflow table: %v", in["state_id"])
	}
}

// TestAccessRequests_CreateShape pins the create hook: exactly one of
// group_role_id and grants must be set; anything else is rejected.
func TestAccessRequests_CreateShape(t *testing.T) {
	if err := ValidateAccessRequestCreate(map[string]any{"group_role_id": "r1", "origin": "human"}); err != nil {
		t.Errorf("role request rejected: %v", err)
	}
	if err := ValidateAccessRequestCreate(map[string]any{"grants": `[{"resource":"invoices","action":"read"}]`, "origin": "human"}); err != nil {
		t.Errorf("grants request rejected: %v", err)
	}
	for _, vals := range []map[string]any{
		{"origin": "human"},
		{"group_role_id": "r1", "grants": `[]`, "origin": "human"},
		{"group_role_id": "r1", "grants": `[{"resource":"x","action":"read"}]`, "origin": "human"},
		{"group_role_id": "r1", "origin": "bot"},
	} {
		if err := ValidateAccessRequestCreate(vals); err == nil {
			t.Errorf("invalid create accepted: %v", vals)
		}
	}
}

// TestAccessRequests_TransitionModes pins the mode-against-shape rule:
// membership only for role requests, extend_role/new_role only for
// grants requests, and a plugin request only as extend_role.
func TestAccessRequests_TransitionModes(t *testing.T) {
	role := map[string]any{"group_role_id": "r1", "origin": "human"}
	grants := map[string]any{"grants": `[{"resource":"invoices","action":"read"}]`, "origin": "human"}
	plug := map[string]any{"grants": `[{"resource":"tickets","action":"read"}]`, "origin": "plugin"}
	if err := ValidateAccessRequestTransition(role, "membership", ""); err != nil {
		t.Errorf("role+membership rejected: %v", err)
	}
	if err := ValidateAccessRequestTransition(grants, "extend_role", "role-1"); err != nil {
		t.Errorf("grants+extend_role rejected: %v", err)
	}
	if err := ValidateAccessRequestTransition(grants, "new_role", ""); err != nil {
		t.Errorf("grants+new_role rejected: %v", err)
	}
	for _, tc := range []struct {
		row  map[string]any
		mode string
	}{
		{role, "extend_role"},
		{role, "new_role"},
		{grants, "membership"},
		{grants, "extend_role"},
		{plug, "membership"},
		{plug, "new_role"},
		{grants, "bogus"},
	} {
		roleID := ""
		if tc.mode == "extend_role" && AccessRequestShape(tc.row) == "grants" && tc.row["origin"] != "plugin" {
			// missing role_id must fail even on the right shape
		} else if tc.mode == "extend_role" {
			roleID = "role-1"
		}
		if err := ValidateAccessRequestTransition(tc.row, tc.mode, roleID); err == nil {
			t.Errorf("invalid mode-shape pair accepted: %v + %q", tc.row, tc.mode)
		}
	}
	if err := ValidateAccessRequestTransition(plug, "extend_role", "role-plugin"); err != nil {
		t.Errorf("plugin+extend_role rejected: %v", err)
	}
}

// TestAccessRequests_Converge pins the converged workflow: requested
// (entry) → approved | denied, converged idempotently.
func TestAccessRequests_Converge(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter
  title  text      filter sort
}
table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
}
table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ds := &stubSource{rows: map[string][]map[string]any{}}
	if err := ConvergeAccessRequestsWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("converge: %v", err)
	}
	names := map[string]bool{}
	for _, r := range ds.rows["WorkflowStates"] {
		names[r["name"].(string)] = true
		if r["ticket_kind"] != AccessRequestsKind {
			t.Errorf("state ticket_kind = %v, want accessrequests", r["ticket_kind"])
		}
	}
	for _, want := range []string{"requested", "approved", "denied"} {
		if !names[want] {
			t.Errorf("converged states missing %q: %v", want, names)
		}
	}
	if len(ds.rows["WorkflowTransitions"]) != 2 {
		t.Errorf("transitions = %d, want 2 (requested→approved|denied)", len(ds.rows["WorkflowTransitions"]))
	}
	for _, e := range ds.rows["WorkflowTransitions"] {
		if !reflect.DeepEqual(e["roles"], []string{"kind:human"}) {
			t.Errorf("transition %v roles = %v, want [kind:human]", e["name"], e["roles"])
		}
	}
	// Idempotent: converging again adds no new states.
	n := len(ds.rows["WorkflowStates"])
	if err := ConvergeAccessRequestsWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("re-converge: %v", err)
	}
	if len(ds.rows["WorkflowStates"]) != n {
		t.Errorf("re-converge added states: %d → %d", n, len(ds.rows["WorkflowStates"]))
	}
}

// ticketConvergeDSL is a Tickets anchor plus WorkflowStates (with the
// optional description column) and transition edges — the shape the
// plain ticket converge seeds.
const ticketConvergeDSL = `table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter sort default('ticket')
  title  text      filter sort
  state_id  uuid  ?   ->WorkflowStates.id  filter
}
table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  name         text      filter
  category     enum(open,in_progress,done)  filter sort
  state_type   enum(todo,in_progress,done,dropped)  ?  filter sort
  turn         enum(human,computer)  ?  filter
  description  text  ?
}
table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
}
`

func ticketConvergeSchema(t *testing.T) ir.Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(ticketConvergeDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

// TestTicket_Converge pins the converged plain ticket workflow: todo →
// in_progress → done with the named Start and Finish edges, converged
// idempotently. No mci involvement.
func TestTicket_Converge(t *testing.T) {
	s := ticketConvergeSchema(t)
	ds := &stubSource{rows: map[string][]map[string]any{}}
	if err := ConvergeTicketWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("converge: %v", err)
	}
	if len(ds.rows["WorkflowStates"]) != 3 {
		t.Fatalf("states = %d, want 3 (todo, in_progress, done)", len(ds.rows["WorkflowStates"]))
	}
	wantStates := map[string]map[string]string{
		"todo":        {"category": "open", "state_type": "todo", "turn": "human", "description": "Filed without a specialized kind; needs triage"},
		"in_progress": {"category": "open", "state_type": "in_progress", "turn": "human", "description": "Being worked"},
		"done":        {"category": "done", "state_type": "done", "turn": "human", "description": "Closed"},
	}
	byName := map[string]string{}
	for _, r := range ds.rows["WorkflowStates"] {
		name, _ := r["name"].(string)
		want, ok := wantStates[name]
		if !ok {
			t.Errorf("unexpected state %q", name)
			continue
		}
		if r["ticket_kind"] != "ticket" {
			t.Errorf("state %q ticket_kind = %v, want ticket", name, r["ticket_kind"])
		}
		for col, wantVal := range want {
			if fmt.Sprint(r[col]) != wantVal {
				t.Errorf("state %q %s = %v, want %q", name, col, r[col], wantVal)
			}
		}
		byName[name] = fmt.Sprint(r["id"])
	}
	for name := range wantStates {
		if byName[name] == "" {
			t.Errorf("converged states missing %q", name)
		}
	}
	if len(ds.rows["WorkflowTransitions"]) != 2 {
		t.Fatalf("transitions = %d, want 2 (Start, Finish)", len(ds.rows["WorkflowTransitions"]))
	}
	wantEdges := map[string][2]string{
		"Start":  {"todo", "in_progress"},
		"Finish": {"in_progress", "done"},
	}
	for _, e := range ds.rows["WorkflowTransitions"] {
		name, _ := e["name"].(string)
		want, ok := wantEdges[name]
		if !ok {
			t.Errorf("unexpected transition %q", name)
			continue
		}
		if fmt.Sprint(e["from_state_id"]) != byName[want[0]] || fmt.Sprint(e["to_state_id"]) != byName[want[1]] {
			t.Errorf("transition %q links %v→%v, want %s→%s", name, e["from_state_id"], e["to_state_id"], want[0], want[1])
		}
		if !reflect.DeepEqual(e["roles"], []string{"kind:human"}) {
			t.Errorf("transition %q roles = %v, want [kind:human]", name, e["roles"])
		}
	}
	// Idempotent: converging again inserts nothing.
	nStates, nEdges := len(ds.rows["WorkflowStates"]), len(ds.rows["WorkflowTransitions"])
	if err := ConvergeTicketWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("re-converge: %v", err)
	}
	if len(ds.rows["WorkflowStates"]) != nStates || len(ds.rows["WorkflowTransitions"]) != nEdges {
		t.Errorf("re-converge inserted rows: states %d→%d, edges %d→%d",
			nStates, len(ds.rows["WorkflowStates"]), nEdges, len(ds.rows["WorkflowTransitions"]))
	}
}

// TestTicket_ConvergeLeavesMciRowsUntouched: a stub that already holds
// mci's rows (same natural keys) gains nothing — the converge matches,
// never updates, never deletes.
func TestTicket_ConvergeLeavesMciRowsUntouched(t *testing.T) {
	s := ticketConvergeSchema(t)
	ds := &stubSource{rows: map[string][]map[string]any{
		"WorkflowStates": {
			{"id": "mci-todo", "ticket_kind": "ticket", "name": "todo", "category": "open", "state_type": "todo", "turn": "human", "description": "Filed without a specialized kind; needs triage"},
			{"id": "mci-doing", "ticket_kind": "ticket", "name": "in_progress", "category": "open", "state_type": "in_progress", "turn": "human", "description": "Being worked"},
			{"id": "mci-done", "ticket_kind": "ticket", "name": "done", "category": "done", "state_type": "done", "turn": "human", "description": "Closed"},
		},
		"WorkflowTransitions": {
			{"id": "mci-start", "from_state_id": "mci-todo", "to_state_id": "mci-doing", "name": "Start", "roles": []string{"kind:human"}},
			{"id": "mci-finish", "from_state_id": "mci-doing", "to_state_id": "mci-done", "name": "Finish", "roles": []string{"kind:human"}},
		},
	}}
	if err := ConvergeTicketWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("converge: %v", err)
	}
	if len(ds.rows["WorkflowStates"]) != 3 {
		t.Errorf("states = %d, want 3 (mci rows untouched)", len(ds.rows["WorkflowStates"]))
	}
	if len(ds.rows["WorkflowTransitions"]) != 2 {
		t.Errorf("transitions = %d, want 2 (mci rows untouched)", len(ds.rows["WorkflowTransitions"]))
	}
	for _, r := range ds.rows["WorkflowStates"] {
		if !strings.HasPrefix(fmt.Sprint(r["id"]), "mci-") {
			t.Errorf("state %v has non-mci id %v — converge inserted instead of matching", r["name"], r["id"])
		}
	}
	for _, e := range ds.rows["WorkflowTransitions"] {
		if !strings.HasPrefix(fmt.Sprint(e["id"]), "mci-") {
			t.Errorf("transition %v has non-mci id %v — converge inserted instead of matching", e["name"], e["id"])
		}
	}
}

// TestTicket_ConvergeStampsTodo: after the converge, the bare-ticket
// create hook stamps todo with no mci involvement.
func TestTicket_ConvergeStampsTodo(t *testing.T) {
	s := ticketConvergeSchema(t)
	ds := &stubSource{rows: map[string][]map[string]any{}}
	if err := ConvergeTicketWorkflow(context.Background(), s, ds); err != nil {
		t.Fatalf("converge: %v", err)
	}
	var todoID string
	for _, r := range ds.rows["WorkflowStates"] {
		if r["name"] == "todo" {
			todoID = fmt.Sprint(r["id"])
		}
	}
	if todoID == "" {
		t.Fatalf("converged workflow has no todo state")
	}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)
	in := map[string]any{"title": "bare"}
	if err := h.RunBeforeCreate(context.Background(), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if fmt.Sprint(in["state_id"]) != todoID {
		t.Errorf("state_id = %v, want converged todo %v", in["state_id"], todoID)
	}
}

// TestDecodeRegisterRoles_CarriesTemplates pins the frame half of role
// templates: the "roles" section of a register_handlers frame decodes to
// the manifest the store records. (Placed here because the registry test
// file is outside this plan's surface; the store half is pinned in
// cmd/omni/plugins_store_test.go.)
func TestDecodeRegisterRoles_CarriesTemplates(t *testing.T) {
	roles := decodeRegisterRoles([]byte(`{"name":"git","roles":[{"name":"git_reader","grants":[{"resource":"handler:git.read","action":"invoke"}]}]}`))
	if len(roles) != 1 || roles[0].Name != "git_reader" || len(roles[0].Grants) != 1 {
		t.Fatalf("roles = %+v", roles)
	}
	if got := decodeRegisterRoles([]byte(`{"name":"git"}`)); got != nil {
		t.Errorf("roles = %+v, want nil", got)
	}
	if got := decodeRegisterRoles([]byte(`{broken`)); got != nil {
		t.Errorf("malformed roles = %+v, want nil", got)
	}
}

// TestAccessRequests_DenyWarningComment pins the deny warning: a fresh
// role request for a role that carries deny rules gets a comment on the
// ticket naming them; a role without denies (or a grants request) gets
// no comment.
func TestAccessRequests_DenyWarningComment(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter
  title  text      filter sort
}
table RolePermissions {
  id             uuid  pk  default(gen_random_uuid())
  group_role_id  uuid      filter
  resource       text      filter
  action         text      filter
  effect         text
}
table TicketComments {
  id         uuid  pk  default(gen_random_uuid())
  group_id   uuid      filter
  ticket_id  uuid      filter
  author_id  uuid  ?   filter
  body       text
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ds := stateStub(map[string][]map[string]any{
		"RolePermissions": {
			{"id": "rp-1", "group_role_id": "role-deny", "resource": "invoices", "action": "delete", "effect": "deny"},
			{"id": "rp-2", "group_role_id": "role-deny", "resource": "invoices", "action": "read", "effect": "allow"},
		},
	})
	row := map[string]any{"id": "t1", "group_id": "g1", "group_role_id": "role-deny", "owner_user_id": "u1"}
	if err := warnAccessRequestDenyRules(context.Background(), s, ds, row); err != nil {
		t.Fatalf("warn: %v", err)
	}
	if len(ds.rows["TicketComments"]) != 1 {
		t.Fatalf("comments = %d, want 1", len(ds.rows["TicketComments"]))
	}
	if body, _ := ds.rows["TicketComments"][0]["body"].(string); !strings.Contains(body, "deny") || !strings.Contains(body, "invoices") {
		t.Errorf("comment body = %q, want the deny rules named", body)
	}
	// No denies: no comment. Grants request (no role): no comment.
	ds2 := stateStub(map[string][]map[string]any{
		"RolePermissions": {
			{"id": "rp-2", "group_role_id": "role-clean", "resource": "invoices", "action": "read", "effect": "allow"},
		},
	})
	if err := warnAccessRequestDenyRules(context.Background(), s, ds2,
		map[string]any{"id": "t2", "group_id": "g1", "group_role_id": "role-clean"}); err != nil {
		t.Fatalf("warn clean: %v", err)
	}
	if err := warnAccessRequestDenyRules(context.Background(), s, ds2,
		map[string]any{"id": "t3", "group_id": "g1", "grants": `[{"resource":"x","action":"read"}]`}); err != nil {
		t.Fatalf("warn grants: %v", err)
	}
	if len(ds2.rows["TicketComments"]) != 0 {
		t.Errorf("comments = %d, want 0", len(ds2.rows["TicketComments"]))
	}
}

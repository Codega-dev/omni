package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"

	"github.com/graphql-go/graphql"
)

// moveTestDSL is the move hook's fixture: an anchor with group and
// assignee, links, users, groups, the workflow tables, a template
// table, one typed kind with a data column (Bugs) and one templated
// kind keyed by template_id (Chores).
const moveTestDSL = `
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

table TicketLinks {
  id              uuid  pk  default(gen_random_uuid())
  from_ticket_id  uuid      ->Tickets.id  filter
  to_ticket_id    uuid      ->Tickets.id  filter
  kind            text      filter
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

ticket Bugs {
  data       jsonb ?
  component  text  ?
  source     text  ?
  file_path  text  ?
}

ticket Chores {
  template_id  uuid  ?  ->TicketTemplates.id  filter
  note         text  ?
}
`

func moveTestSchema(t *testing.T) ir.Schema {
	t.Helper()
	s, err := parser.Parse("moves.dsl", []byte(moveTestDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	return out
}

// moveRows seeds one anchor workflow (kind ticket: st-open → st-done),
// one typed workflow (kind bugs: st-new → st-work → st-ship), and one
// template workflow (tmpl-x: st-t1 → st-t2).
func moveRows() map[string][]map[string]any {
	rows := map[string][]map[string]any{
		"Groups": {
			{"id": "g-team", "name": "team", "path": "system.acme.team"},
			{"id": "g-acme", "name": "acme", "path": "system.acme"},
		},
		"Users": {
			{"id": "u-human", "email": "human@example.com", "kind": "human"},
			{"id": "u-plugin", "email": "plug@localhost", "kind": "plugin"},
		},
		"WorkflowStates": {
			{"id": "st-open", "name": "open", "ticket_kind": "ticket", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-done", "name": "done", "ticket_kind": "ticket", "category": "done", "state_type": "done", "turn": "human"},
			{"id": "st-new", "name": "new", "ticket_kind": "bugs", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-work", "name": "work", "ticket_kind": "bugs", "category": "in_progress", "state_type": "in_progress", "turn": "human"},
			{"id": "st-ship", "name": "ship", "ticket_kind": "bugs", "category": "done", "state_type": "done", "turn": "human"},
			{"id": "st-t1", "name": "t1", "template_id": "tmpl-x", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": "st-t2", "name": "t2", "template_id": "tmpl-x", "category": "done", "state_type": "done", "turn": "human"},
		},
		"WorkflowTransitions": {
			{"id": "tr-a", "from_state_id": "st-open", "to_state_id": "st-done", "name": "Finish", "roles": []string{}},
			{"id": "tr-b", "from_state_id": "st-new", "to_state_id": "st-work", "name": "Start", "roles": []string{}},
			{"id": "tr-c", "from_state_id": "st-work", "to_state_id": "st-ship", "name": "Ship", "roles": []string{}},
			{"id": "tr-t", "from_state_id": "st-t1", "to_state_id": "st-t2", "name": "Close", "roles": []string{}},
		},
		"Tickets": {
			{"id": "t-anchor", "group_id": "g-team", "kind": "ticket", "title": "a", "state_id": "st-open"},
			{"id": "t-bug", "group_id": "g-team", "kind": "bugs", "title": "b", "state_id": "st-new", "data": map[string]any{"sev": "high"}},
			{"id": "t-chore", "group_id": "g-team", "kind": "chores", "title": "c", "state_id": "st-t1", "template_id": "tmpl-x"},
		},
	}
	// The stub has no anchor⋈extension views: serve the flattened kind
	// reads from the same row maps production would merge in the view.
	for _, r := range rows["Tickets"] {
		id, _ := r["id"].(string)
		switch id {
		case "t-bug":
			// A separate copy: the Tickets anchor row carries neither
			// the typed columns nor data, as in production.
			b := copyRow(r)
			b["data"] = map[string]any{"sev": "high"}
			b["component"], b["source"], b["file_path"] = "core", "scan", "a.go"
			rows["Bugs"] = []map[string]any{b}
			delete(r, "data")
		case "t-chore":
			c := copyRow(r)
			c["note"] = "n"
			rows["Chores"] = []map[string]any{c}
		}
	}
	rows["TicketLog"] = []map[string]any{}
	return rows
}

func copyRow(r map[string]any) map[string]any {
	out := make(map[string]any, len(r))
	for k, v := range r {
		out[k] = v
	}
	return out
}

// stubRoleHolders holds names per user, ignoring the path (reach is
// integration-tested against the real query in cmd/omni).
func stubRoleHolders(held map[string][]string) RoleHolderFunc {
	return func(_ context.Context, userID string, names []string, _ string) ([]string, error) {
		have := map[string]bool{}
		for _, h := range held[userID] {
			have[h] = true
		}
		var out []string
		for _, n := range names {
			if have[n] {
				out = append(out, n)
			}
		}
		return out, nil
	}
}

func moveCtx(kind string) context.Context {
	switch kind {
	case "human":
		return auth.WithUser(context.Background(), auth.User{ID: "u-human", Kind: "human"})
	case "operator":
		return operatorCtx()
	case "plugin":
		return auth.WithUser(context.Background(), auth.User{ID: "u-plugin", Kind: "plugin"})
	default:
		return context.Background()
	}
}

func moveHooks(s ir.Schema, ds DataSource, rh RoleHolderFunc) *Hooks {
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h, WithRoleHolders(rh))
	return h
}

func runMoveUpdate(t *testing.T, h *Hooks, s ir.Schema, table, id string, ctx context.Context, patch map[string]any) error {
	t.Helper()
	return h.RunBeforeUpdate(ctx, s.Tables[table], id, patch)
}

func TestTicketMoves_Rule1_WrongWorkflow(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// st-new belongs to kind bugs, not to the anchor ticket's kind ticket.
	err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-new"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial, got %v", err)
	}
}

func TestTicketMoves_Rule2_NoEdge(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// st-open has no edge back from st-done... move open → open is not a
	// change, so first move to done, then attempt done → open (no edge).
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"}); err != nil {
		t.Fatalf("open → done rejected: %v", err)
	}
	for _, r := range ds.rows["Tickets"] {
		if r["id"] == "t-anchor" {
			r["state_id"] = "st-done"
		}
	}
	err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-open"})
	if err == nil || !strings.Contains(err.Error(), "rule 2") {
		t.Fatalf("expected rule 2 denial, got %v", err)
	}
}

func TestTicketMoves_Rule3_DeniedNamesTransitionAndRoles(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"], map[string]any{
		"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
		"name": "Approve", "roles": []string{"approver", "kind:plugin"},
	})
	// Remove the open tr-a edge so only the guarded one remains.
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-a" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = kept
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"})
	if err == nil {
		t.Fatal("expected rule 3 denial, got nil")
	}
	if !strings.Contains(err.Error(), "rule 3") {
		t.Fatalf("denial does not name rule 3: %v", err)
	}
	want := `transition "Approve" needs one of: approver, kind:plugin`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("denial = %q, want it to contain %q", err.Error(), want)
	}
}

func TestTicketMoves_Rule3_EmptyAdmitsNoUser(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("none"), map[string]any{"state_id": "st-done"}); err != nil {
		t.Fatalf("empty roles must admit even without a user: %v", err)
	}
}

func TestTicketMoves_Rule3_KindEntries(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-a" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
		"name": "Approve", "roles": []string{"kind:human"},
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"}); err != nil {
		t.Fatalf("kind:human must admit a human: %v", err)
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("plugin"), map[string]any{"state_id": "st-done"}); err == nil {
		t.Fatal("kind:human must not admit a plugin")
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("none"), map[string]any{"state_id": "st-done"}); err == nil {
		t.Fatal("kind:human must not admit a caller with no user")
	}
}

func TestTicketMoves_Rule3_NamedRoleHeld(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-a" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
		"name": "Approve", "roles": []string{"approver"},
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(map[string][]string{"u-human": {"approver"}}))

	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"}); err != nil {
		t.Fatalf("held named role must admit: %v", err)
	}
}

func TestTicketMoves_Rule3_UnwiredHoldsNothing(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-a" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
		"name": "Approve", "roles": []string{"approver"},
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, nil) // no function wired

	err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"})
	if err == nil || !strings.Contains(err.Error(), "rule 3") {
		t.Fatalf("expected rule 3 denial without a wired holder, got %v", err)
	}
}

func TestTicketMoves_Rule4_GuardDeniesAndPasses(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{},
		"guard": `v2:{"op":"eq","ref":"ticket.assigneeId","val":"u-human"}`,
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// Stored row has no assignee: the guard denies with its message.
	err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("expected rule 4 denial, got %v", err)
	}
	// The patch overlays the stored row: naming the assignee passes.
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"),
		map[string]any{"state_id": "st-work", "assignee_id": "u-human"}); err != nil {
		t.Fatalf("guard must see the patched assignee: %v", err)
	}
}

func TestTicketMoves_GuardComparesAssigneeWithActor(t *testing.T) {
	s := moveTestSchema(t)
	setup := func(assignee any) (*Hooks, *stubSource) {
		rows := moveRows()
		rows["Users"] = append(rows["Users"], map[string]any{"id": "u-other", "email": "other@example.com", "kind": "human"})
		var kept []map[string]any
		for _, e := range rows["WorkflowTransitions"] {
			if e["id"] != "tr-b" {
				kept = append(kept, e)
			}
		}
		rows["WorkflowTransitions"] = append(kept, map[string]any{
			"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Start", "roles": []string{"reviewer"},
			"guard": `v3:{"op":"eq","ref":"ticket.assigneeId","val_ref":"actor.id"}`,
		})
		for _, r := range rows["Bugs"] {
			if r["id"] != "t-bug" {
				continue
			}
			if assignee == nil {
				delete(r, "assignee_id")
			} else {
				r["assignee_id"] = assignee
			}
		}
		ds := &stubSource{rows: rows}
		h := moveHooks(s, ds, stubRoleHolders(map[string][]string{
			"u-human": {"reviewer"},
			"u-other": {"reviewer"},
		}))
		return h, ds
	}
	otherCtx := auth.WithUser(context.Background(), auth.User{ID: "u-other", Kind: "human"})

	// The ticket's assignee crosses it.
	h, _ := setup("u-human")
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("assignee matching actor must cross: %v", err)
	}

	// Another user holding the edge's role is refused under rule 4.
	h, _ = setup("u-human")
	err := runMoveUpdate(t, h, s, "Bugs", "t-bug", otherCtx, map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("another user must be refused under rule 4, got %v", err)
	}

	// A ticket with no assignee is refused.
	h, _ = setup(nil)
	err = runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("unassigned ticket must be refused under rule 4, got %v", err)
	}

	// Assigning the caller and moving in one mutation crosses it.
	h, _ = setup(nil)
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"),
		map[string]any{"state_id": "st-work", "assignee_id": "u-human"}); err != nil {
		t.Fatalf("assigning the caller and moving must cross: %v", err)
	}
}

func TestTicketMoves_Rule4_GuardReadsData(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{},
		"guard": `v2:{"op":"eq","ref":"data.sev","val":"high"}`,
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("data.sev=high must pass: %v", err)
	}
}

func TestTicketMoves_Rule4_GuardActorEmail(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{},
		"guard": `v2:{"op":"eq","ref":"actor.email","val":"human@example.com"}`,
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("actor.email must resolve from Users: %v", err)
	}
}

func TestTicketMoves_Rule4_GuardLinks(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{},
		"guard": `v2:{"op":"gt","ref":"links.blocked_by_open","val":"0"}`,
	})
	rows["Tickets"] = append(rows["Tickets"],
		map[string]any{"id": "t-blocker", "group_id": "g-team", "kind": "bugs", "title": "x", "state_id": "st-new"},
	)
	rows["TicketLinks"] = []map[string]any{
		{"id": "l-1", "from_ticket_id": "t-blocker", "to_ticket_id": "t-bug", "kind": "blocks"},
	}
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// The blocker sits in st-new (category open): the guard passes.
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("open blocker must keep blocked_by_open > 0: %v", err)
	}
	// Resolve the blocker into a done state: the guard denies.
	for _, r := range ds.rows["Tickets"] {
		if r["id"] == "t-blocker" {
			r["state_id"] = "st-ship"
		}
	}
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err == nil {
		t.Fatal("expected rule 4 denial once the blocker resolved")
	}
}

func TestTicketMoves_Rule4_GuardHistoryDenies(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{},
		"guard": `v2:{"op":"not_empty","ref":"history"}`,
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("a guard on history must deny on empty history, got %v", err)
	}
}

func TestTicketMoves_Rule5_Trap(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["WorkflowStates"] = append(rows["WorkflowStates"],
		map[string]any{"id": "st-auto", "name": "auto", "ticket_kind": "ticket", "category": "in_progress", "state_type": "in_progress", "turn": "computer"},
		map[string]any{"id": "st-bound", "name": "bound", "ticket_kind": "ticket", "category": "in_progress", "state_type": "in_progress", "turn": "computer", "handler": "mci.bugs.fix"},
		map[string]any{"id": "st-cdone", "name": "cdone", "ticket_kind": "ticket", "category": "done", "state_type": "done", "turn": "computer"},
	)
	rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"],
		map[string]any{"id": "tr-x1", "from_state_id": "st-open", "to_state_id": "st-auto", "name": "Auto", "roles": []string{}},
		map[string]any{"id": "tr-x2", "from_state_id": "st-open", "to_state_id": "st-bound", "name": "Bind", "roles": []string{}},
		map[string]any{"id": "tr-x3", "from_state_id": "st-open", "to_state_id": "st-cdone", "name": "CDone", "roles": []string{}},
	)
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-auto"})
	if err == nil || !strings.Contains(err.Error(), "rule 5") {
		t.Fatalf("expected rule 5 denial for an unbound computer state, got %v", err)
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-bound"}); err != nil {
		t.Fatalf("a bound computer state must pass: %v", err)
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-cdone"}); err != nil {
		t.Fatalf("a terminal computer state must pass: %v", err)
	}
}

func TestTicketMoves_SeveralEdges_OnePasses(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept,
		map[string]any{"id": "tr-g1", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Start", "roles": []string{"kind:plugin"},
			"guard": `v2:{"op":"eq","ref":"ticket.title","val":"b"}`},
		map[string]any{"id": "tr-g2", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Begin", "roles": []string{"kind:human"}, "guard": ""},
	)
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// A human is not admitted by the plugin edge; the human edge has no
	// guard and allows.
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("one passing edge must allow the move: %v", err)
	}
}

func TestTicketMoves_SeveralEdges_GuardMessagePreferred(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept,
		map[string]any{"id": "tr-g1", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Start", "roles": []string{"approver"}, "guard": ""},
		map[string]any{"id": "tr-g2", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Begin", "roles": []string{},
			"guard": `v2:{"op":"eq","ref":"ticket.title","val":"something-else"}`},
	)
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	// No edge admits by roles except Begin (empty list), whose guard
	// denies: the denial carries the guard's message.
	err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("expected the admitting edge's guard denial, got %v", err)
	}
}

// TestTicketMoves_OperatorCheckedForRolesAndGuards: an operator is an
// ordinary human caller — checked against the workflow edges like anyone
// else. Without the edge's role the move is refused (rule 3); the
// structural rules still hold (rule 1).
func TestTicketMoves_OperatorCheckedForRolesAndGuards(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-b" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
		"name": "Start", "roles": []string{"approver"},
		"guard": `v2:{"op":"eq","ref":"ticket.title","val":"something-else"}`,
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, nil)

	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("operator"), map[string]any{"state_id": "st-work"}); err == nil {
		t.Fatal("operator must not skip rules 3 and 4")
	} else if !strings.Contains(err.Error(), "rule 3") {
		t.Fatalf("expected rule 3, got %v", err)
	}
	// ...and is still held to the structural rules.
	if err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("operator"), map[string]any{"state_id": "st-done"}); err == nil {
		t.Fatal("operator must still fail rule 1 across workflows")
	} else if !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1, got %v", err)
	}
}

func TestTicketMoves_OperatorStillNoTrap(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["WorkflowStates"] = append(rows["WorkflowStates"],
		map[string]any{"id": "st-auto", "name": "auto", "ticket_kind": "bugs", "category": "in_progress", "state_type": "in_progress", "turn": "computer"},
	)
	rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"],
		map[string]any{"id": "tr-x", "from_state_id": "st-new", "to_state_id": "st-auto", "name": "Auto", "roles": []string{}},
	)
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, nil)

	err := runMoveUpdate(t, h, s, "Bugs", "t-bug", moveCtx("operator"), map[string]any{"state_id": "st-auto"})
	if err == nil || !strings.Contains(err.Error(), "rule 5") {
		t.Fatalf("operator must still fail rule 5, got %v", err)
	}
}

func TestTicketMoves_NoChangePasses(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, nil)

	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("none"), map[string]any{"state_id": "st-open"}); err != nil {
		t.Fatalf("equal state is not a change: %v", err)
	}
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("none"), map[string]any{"title": "only"}); err != nil {
		t.Fatalf("patch without state_id must pass: %v", err)
	}
}

func TestTicketMoves_Create(t *testing.T) {
	s := moveTestSchema(t)
	newHooks := func(rows map[string][]map[string]any) (*Hooks, *stubSource) {
		ds := &stubSource{rows: rows}
		return moveHooks(s, ds, nil), ds
	}
	// A ticket may be filed into any state of its own workflow, with no
	// edge, roles, or guard check.
	h, _ := newHooks(moveRows())
	if err := h.RunBeforeCreate(moveCtx("human"), s.Tables["Tickets"], map[string]any{"title": "n", "state_id": "st-done"}); err != nil {
		t.Fatalf("create into a same-workflow state rejected: %v", err)
	}
	// Rule 1 applies on create.
	h, _ = newHooks(moveRows())
	err := h.RunBeforeCreate(moveCtx("human"), s.Tables["Tickets"], map[string]any{"title": "n", "state_id": "st-new"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial on create, got %v", err)
	}
	// Rule 5 applies on create.
	rows := moveRows()
	rows["WorkflowStates"] = append(rows["WorkflowStates"],
		map[string]any{"id": "st-auto", "name": "auto", "ticket_kind": "ticket", "category": "in_progress", "state_type": "in_progress", "turn": "computer"},
	)
	h, _ = newHooks(rows)
	err = h.RunBeforeCreate(moveCtx("human"), s.Tables["Tickets"], map[string]any{"title": "n", "state_id": "st-auto"})
	if err == nil || !strings.Contains(err.Error(), "rule 5") {
		t.Fatalf("expected rule 5 denial on create, got %v", err)
	}
}

func TestTicketMoves_TemplateOwner(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["TicketTemplates"] = []map[string]any{{"id": "tmpl-x", "name": "X"}}
	rows["WorkflowStates"] = append(rows["WorkflowStates"],
		map[string]any{"id": "st-y1", "name": "y1", "template_id": "tmpl-y", "category": "open", "state_type": "todo", "turn": "human"},
	)
	rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"], map[string]any{
		"id": "tr-x", "from_state_id": "st-t1", "to_state_id": "st-y1", "name": "Hop", "roles": []string{},
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, nil)

	// Same template: allowed. Other template even with an edge: rule 1.
	if err := runMoveUpdate(t, h, s, "Chores", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-t2"}); err != nil {
		t.Fatalf("same-template move rejected: %v", err)
	}
	err := runMoveUpdate(t, h, s, "Chores", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-y1"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial across templates, got %v", err)
	}
}

func TestTicketMoves_AnchorTemplateOwner(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["TicketTemplates"] = []map[string]any{
		{"id": "tmpl-x", "name": "X"},
		{"id": "tmpl-y", "name": "Y"},
	}
	rows["WorkflowStates"] = append(rows["WorkflowStates"],
		map[string]any{"id": "st-y1", "name": "y1", "template_id": "tmpl-y", "category": "open", "state_type": "todo", "turn": "human"},
	)
	rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"], map[string]any{
		"id": "tr-x", "from_state_id": "st-t1", "to_state_id": "st-y1", "name": "Hop", "roles": []string{},
	})
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, nil)

	// A templated ticket moved through the Tickets anchor resolves its
	// workflow from its template: along its own template edge it is
	// allowed.
	if err := runMoveUpdate(t, h, s, "Tickets", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-t2"}); err != nil {
		t.Fatalf("anchor same-template move rejected: %v", err)
	}
	// To a state of another template it is refused by rule 1, even
	// with an edge.
	err := runMoveUpdate(t, h, s, "Tickets", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-y1"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial across templates via anchor, got %v", err)
	}
	// To a typed kind's state it is refused by rule 1.
	err = runMoveUpdate(t, h, s, "Tickets", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-new"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial to a typed kind state via anchor, got %v", err)
	}
}

type failTemplateSource struct {
	*stubSource
}

func (f failTemplateSource) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	// Fail only the template resolution read through the flattened
	// kind def; the anchor read itself succeeds.
	if t.Name == "Chores" {
		return nil, errors.New("boom")
	}
	return f.stubSource.GetByID(ctx, t, cols, id)
}

func TestTicketMoves_AnchorTemplateReadFailureDenies(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	rows["TicketTemplates"] = []map[string]any{{"id": "tmpl-x", "name": "X"}}
	ds := &failTemplateSource{&stubSource{rows: rows}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h, WithRoleHolders(stubRoleHolders(nil)))

	err := h.RunBeforeUpdate(moveCtx("human"), s.Tables["Tickets"], "t-chore", map[string]any{"state_id": "st-t2"})
	if err == nil || !strings.Contains(err.Error(), "cannot resolve template") {
		t.Fatalf("expected template-resolution denial, got %v", err)
	}
}

func TestTicketMoves_NoWorkflowTablesSkip(t *testing.T) {
	s, err := parser.Parse("bare.dsl", []byte(`table Tickets {
  id     uuid  pk  default(gen_random_uuid())
  kind   text      filter
  title  text
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ds := &stubSource{rows: map[string][]map[string]any{}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)

	if err := h.RunBeforeUpdate(context.Background(), s.Tables["Tickets"], "t1", map[string]any{"state_id": "st-x"}); err != nil {
		t.Fatalf("workflow-less schema must skip move checks: %v", err)
	}
}

// errDataSource fails GetByID reads so the fail-closed path is pinned.
type errDataSource struct {
	DataSource
}

func (e errDataSource) GetByID(_ context.Context, _ ir.TableDef, _ []string, _ any) (map[string]any, error) {
	return nil, errors.New("boom")
}

func TestTicketMoves_ReadFailureDenies(t *testing.T) {
	s := moveTestSchema(t)
	ds := errDataSource{&stubSource{rows: moveRows()}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h, WithRoleHolders(stubRoleHolders(nil)))

	err := h.RunBeforeUpdate(moveCtx("human"), s.Tables["Tickets"], "t-anchor", map[string]any{"state_id": "st-done"})
	if err == nil {
		t.Fatal("expected a denial on read failure, got nil")
	}
}

// TestCheckedStateHandoff pins the hook-to-resolver handoff: a checked
// move stamps the reserved key into the patch, and the resolver pops it
// before writing.
func TestCheckedStateHandoff(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, stubRoleHolders(nil))

	patch := map[string]any{"state_id": "st-done"}
	if err := h.RunBeforeUpdate(moveCtx("human"), s.Tables["Tickets"], "t-anchor", patch); err != nil {
		t.Fatalf("allowed move rejected: %v", err)
	}
	checked, ok := popTicketCheckedState(patch)
	if !ok || checked != "st-open" {
		t.Fatalf("checked state = %q, %v; want st-open, true", checked, ok)
	}
	if _, ok := patch[ticketCheckedStateKey]; ok {
		t.Fatal("reserved key left in the patch after pop")
	}
	if _, ok := popTicketCheckedState(patch); ok {
		t.Fatal("second pop must report absent")
	}
}

// TestUpdateChecked_StubHonorsCondition pins the stub's compare-and-set:
// a matching checked state applies, a stale one updates nothing.
func TestUpdateChecked_StubHonorsCondition(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}

	row, err := ds.UpdateChecked(context.Background(), s.Tables["Tickets"], "t-anchor",
		map[string]any{"state_id": "st-done"}, []string{"id", "state_id"}, "state_id", "st-open")
	if err != nil || row == nil {
		t.Fatalf("matching checked state must apply: %v %v", row, err)
	}
	if row["state_id"] != "st-done" {
		t.Fatalf("state_id = %v, want st-done", row["state_id"])
	}
	row, err = ds.UpdateChecked(context.Background(), s.Tables["Tickets"], "t-anchor",
		map[string]any{"state_id": "st-open"}, []string{"id", "state_id"}, "state_id", "st-open")
	if err != nil || row != nil {
		t.Fatalf("stale checked state must match nothing: %v %v", row, err)
	}

	// The lost race surfaces the moved message through the helper.
	patch := map[string]any{}
	for _, r := range ds.rows["Tickets"] {
		if r["id"] == "t-anchor" {
			r["state_id"] = "st-done"
			patch["state_id"] = "st-done"
		}
	}
	_, err = updateTicketAnchorRow(context.Background(), s, ds, s.Tables["Tickets"], "t-anchor",
		map[string]any{"title": "x"}, []string{"id"}, "st-open", "", true)
	if err == nil || !strings.Contains(err.Error(), "moved since it was read") {
		t.Fatalf("expected the moved refusal, got %v", err)
	}
}

func lastTicketLog(t *testing.T, ds *stubSource) map[string]any {
	t.Helper()
	rows := ds.rows["TicketLog"]
	if len(rows) == 0 {
		t.Fatal("no TicketLog row filed")
	}
	return rows[len(rows)-1]
}

func logCount(ds *stubSource) int { return len(ds.rows["TicketLog"]) }

// TestTicketMoves_AllowedHelpers pins the allowed row: it carries the
// transition name, from and to ids, the caller, and the via message. A
// state whose name cannot be resolved falls back to its id.
func TestTicketMoves_AllowedHelpers(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	ctx := moveCtx("human")

	recordTicketMoveAllowed(ctx, s, ds, "t-anchor", "g-team", "st-open", "st-done", "Finish")
	got := lastTicketLog(t, ds)
	for k, want := range map[string]any{
		"kind": "transition", "status": "ok", "transition": "Finish",
		"from_state_id": "st-open", "to_state_id": "st-done",
		"actor_id": "u-human", "group_id": "g-team",
		"ticket_id": "t-anchor", "message": "moved to done via Finish",
	} {
		if got[k] != want {
			t.Errorf("TicketLog[%s] = %v, want %v (row: %v)", k, got[k], want, got)
		}
	}

	// Unresolvable state names fall back to the id, and a missing
	// TicketLog table skips silently.
	recordTicketMoveAllowed(ctx, s, ds, "t-anchor", "", "st-open", "st-missing", "Finish")
	if got := lastTicketLog(t, ds); got["message"] != "moved to st-missing via Finish" {
		t.Errorf("message = %q, want the id fallback", got["message"])
	}
	delete(s.Tables, "TicketLog")
	recordTicketMoveAllowed(ctx, s, ds, "t-anchor", "", "st-open", "st-done", "Finish")
}

// TestTicketMoves_CreateFilesNoLogRow: filing a ticket is not a move —
// an allowed create leaves no reserved key in the input and files no
// TicketLog row.
func TestTicketMoves_CreateFilesNoLogRow(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	h := moveHooks(s, ds, nil)
	before := logCount(ds)
	in := map[string]any{"title": "n", "state_id": "st-done"}
	if err := h.RunBeforeCreate(moveCtx("human"), s.Tables["Tickets"], in); err != nil {
		t.Fatalf("create into a same-workflow state rejected: %v", err)
	}
	if _, ok := in[ticketTransitionKey]; ok {
		t.Error("allowed create left the transition key in the input")
	}
	if logCount(ds) != before {
		t.Errorf("allowed create filed %d TicketLog row(s), want none", logCount(ds)-before)
	}
}

// TestTicketMoves_LogDeniedPerRule pins one denied row per rule: status
// denied, the from and to ids, the denial as the message, and
// data.guard_result when a guard denied.
func TestTicketMoves_LogDeniedPerRule(t *testing.T) {
	denyCase := func(name string, mutate func(rows map[string][]map[string]any), table, id string, patch map[string]any, wantRule, wantData string) {
		t.Helper()
		rows := moveRows()
		if mutate != nil {
			mutate(rows)
		}
		ds := &stubSource{rows: rows}
		s := moveTestSchema(t)
		h := moveHooks(s, ds, stubRoleHolders(nil))
		if err := h.RunBeforeUpdate(moveCtx("human"), s.Tables[table], id, patch); err == nil {
			t.Fatalf("%s: expected a denial, got nil", name)
		}
		if logCount(ds) != 1 {
			t.Fatalf("%s: TicketLog rows = %d, want 1", name, logCount(ds))
		}
		got := lastTicketLog(t, ds)
		if got["status"] != "denied" || got["kind"] != "transition" {
			t.Errorf("%s: row = %v, want denied transition", name, got)
		}
		if !strings.Contains(got["message"].(string), wantRule) {
			t.Errorf("%s: message = %q, want it to name %s", name, got["message"], wantRule)
		}
		if got["ticket_id"] != id {
			t.Errorf("%s: ticket_id = %v, want %s", name, got["ticket_id"], id)
		}
		if got["actor_id"] != "u-human" {
			t.Errorf("%s: actor_id = %v, want u-human", name, got["actor_id"])
		}
		if wantData == "" {
			if _, present := got["data"]; present {
				t.Errorf("%s: data must be absent without a guard denial, have %v", name, got["data"])
			}
		} else if data, _ := got["data"].(string); !strings.Contains(data, wantData) {
			t.Errorf("%s: data = %q, want it to carry %q", name, data, wantData)
		}
	}

	denyCase("rule 1", nil, "Tickets", "t-anchor", map[string]any{"state_id": "st-new"}, "rule 1", "")
	denyCase("rule 2", func(rows map[string][]map[string]any) {
		for _, r := range rows["Tickets"] {
			if r["id"] == "t-anchor" {
				r["state_id"] = "st-done"
			}
		}
	}, "Tickets", "t-anchor", map[string]any{"state_id": "st-open"}, "rule 2", "")
	denyCase("rule 3", func(rows map[string][]map[string]any) {
		var kept []map[string]any
		for _, e := range rows["WorkflowTransitions"] {
			if e["id"] != "tr-a" {
				kept = append(kept, e)
			}
		}
		rows["WorkflowTransitions"] = append(kept, map[string]any{
			"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
			"name": "Approve", "roles": []string{"approver"},
		})
	}, "Tickets", "t-anchor", map[string]any{"state_id": "st-done"}, "rule 3", "")
	denyCase("rule 4", func(rows map[string][]map[string]any) {
		var kept []map[string]any
		for _, e := range rows["WorkflowTransitions"] {
			if e["id"] != "tr-a" {
				kept = append(kept, e)
			}
		}
		rows["WorkflowTransitions"] = append(kept, map[string]any{
			"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
			"name": "Approve", "roles": []string{},
			"guard": `v2:{"op":"eq","ref":"ticket.title","val":"nope"}`,
		})
	}, "Tickets", "t-anchor", map[string]any{"state_id": "st-done"}, "rule 4", "guard_result")
	denyCase("rule 5", func(rows map[string][]map[string]any) {
		rows["WorkflowStates"] = append(rows["WorkflowStates"],
			map[string]any{"id": "st-auto", "name": "auto", "ticket_kind": "ticket", "category": "in_progress", "state_type": "in_progress", "turn": "computer"})
		rows["WorkflowTransitions"] = append(rows["WorkflowTransitions"],
			map[string]any{"id": "tr-x", "from_state_id": "st-open", "to_state_id": "st-auto", "name": "Auto", "roles": []string{}})
	}, "Tickets", "t-anchor", map[string]any{"state_id": "st-auto"}, "rule 5", "")
}

// TestTicketMoves_LogCreateDenied pins the denied file row: rule 1 on a
// starting state outside the workflow.
func TestTicketMoves_LogCreateDenied(t *testing.T) {
	ds := &stubSource{rows: moveRows()}
	s := moveTestSchema(t)
	h := moveHooks(s, ds, stubRoleHolders(nil))

	err := h.RunBeforeCreate(moveCtx("human"), s.Tables["Tickets"], map[string]any{"id": "t-filed", "title": "n", "state_id": "st-new"})
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("expected rule 1 denial, got %v", err)
	}
	if logCount(ds) != 1 {
		t.Fatalf("TicketLog rows = %d, want 1", logCount(ds))
	}
	got := lastTicketLog(t, ds)
	if got["status"] != "denied" || got["to_state_id"] != "st-new" || got["ticket_id"] != "t-filed" {
		t.Errorf("row = %v, want the denied file row", got)
	}
}

// TestTicketMoves_LogStep3Denied pins the lost-race row: a stale checked
// state files one denied row and returns the moved refusal.
func TestTicketMoves_LogStep3Denied(t *testing.T) {
	s := moveTestSchema(t)
	ds := &stubSource{rows: moveRows()}
	for _, r := range ds.rows["Tickets"] {
		if r["id"] == "t-anchor" {
			r["state_id"] = "st-done"
		}
	}
	_, err := updateTicketAnchorRow(moveCtx("human"), s, ds, s.Tables["Tickets"], "t-anchor",
		map[string]any{"title": "x", "state_id": "st-work"}, []string{"id"}, "st-open", "Start", true)
	if err == nil || !strings.Contains(err.Error(), "moved since it was read") {
		t.Fatalf("expected the moved refusal, got %v", err)
	}
	if logCount(ds) != 1 {
		t.Fatalf("TicketLog rows = %d, want 1", logCount(ds))
	}
	got := lastTicketLog(t, ds)
	if got["status"] != "denied" || got["transition"] != "Start" || got["from_state_id"] != "st-open" {
		t.Errorf("row = %v, want the step-3 denial", got)
	}
}

// guardEdge replaces the st-new → st-work edge (or st-t1 → st-t2 when
// from is st-t1) with one carrying the guard.
func guardEdge(rows map[string][]map[string]any, id, from, to, guard string) {
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["from_state_id"] != from {
			kept = append(kept, e)
		}
	}
	e := map[string]any{"id": id, "from_state_id": from, "to_state_id": to, "name": "Start", "roles": []string{}}
	if guard != "" {
		e["guard"] = guard
	}
	rows["WorkflowTransitions"] = append(kept, e)
}

const typedGuard = `v2:{"op":"and","args":[` +
	`{"op":"not_empty","ref":"ticket.component","msg":"no component"},` +
	`{"op":"not_empty","ref":"ticket.source","msg":"no source"},` +
	`{"op":"not_empty","ref":"ticket.filePath","msg":"no file path"}]}`

func TestTicketMoves_Rule4_TypedGuardSameVerdictBothMutations(t *testing.T) {
	s := moveTestSchema(t)
	for _, table := range []string{"Tickets", "Bugs"} {
		for _, empty := range []bool{false, true} {
			rows := moveRows()
			guardEdge(rows, "tr-g", "st-new", "st-work", typedGuard)
			if empty {
				rows["Bugs"][0]["component"] = ""
			}
			for _, r := range rows["Tickets"] {
				if _, ok := r["component"]; ok {
					t.Fatal("Tickets fixture row must not carry typed columns")
				}
			}
			ds := &stubSource{rows: rows}
			h := moveHooks(s, ds, stubRoleHolders(nil))
			err := runMoveUpdate(t, h, s, table, "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"})
			if !empty {
				if err != nil {
					t.Fatalf("%s: columns set must pass: %v", table, err)
				}
				continue
			}
			if err == nil || !strings.Contains(err.Error(), "rule 4") || !strings.Contains(err.Error(), "no component") {
				t.Fatalf("%s: expected rule 4 'no component' denial, got %v", table, err)
			}
			got := lastTicketLog(t, ds)
			if got["status"] != "denied" {
				t.Errorf("%s: log = %v, want denied", table, got)
			}
			if d := fmt.Sprint(got["data"]); !strings.Contains(d, "guard_result") {
				t.Errorf("%s: denied row lacks data.guard_result: %v", table, got)
			}
		}
	}
}

func TestTicketMoves_Rule4_GuardReadsDataThroughAnchor(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	guardEdge(rows, "tr-g", "st-new", "st-work", `v2:{"op":"eq","ref":"data.sev","val":"high"}`)
	ds := &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))
	if err := runMoveUpdate(t, h, s, "Tickets", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("data.sev=high through Tickets must pass: %v", err)
	}
}

// TestTicketMoves_Rule4_TemplatedKindGuardThroughAnchor pins the same
// rule for a templated flattened kind.
func TestTicketMoves_Rule4_TemplatedKindGuardThroughAnchor(t *testing.T) {
	s := moveTestSchema(t)
	for _, note := range []string{"n", ""} {
		rows := moveRows()
		rows["TicketTemplates"] = []map[string]any{{"id": "tmpl-x", "name": "X"}}
		guardEdge(rows, "tr-g", "st-t1", "st-t2", `v2:{"op":"not_empty","ref":"ticket.note","msg":"no note"}`)
		rows["Chores"][0]["note"] = note
		ds := &stubSource{rows: rows}
		h := moveHooks(s, ds, stubRoleHolders(nil))
		err := runMoveUpdate(t, h, s, "Tickets", "t-chore", moveCtx("human"), map[string]any{"state_id": "st-t2"})
		if note != "" && err != nil {
			t.Fatalf("note set must pass: %v", err)
		}
		if note == "" && (err == nil || !strings.Contains(err.Error(), "no note")) {
			t.Fatalf("empty note must deny with 'no note', got %v", err)
		}
	}
}

type failBugsSource struct {
	*stubSource
}

func (f failBugsSource) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	if t.Name == "Bugs" {
		return nil, errors.New("boom")
	}
	return f.stubSource.GetByID(ctx, t, cols, id)
}

func TestTicketMoves_Rule4_KindRowReadFailureDenies(t *testing.T) {
	s := moveTestSchema(t)
	rows := moveRows()
	guardEdge(rows, "tr-g", "st-new", "st-work", typedGuard)
	ds := &failBugsSource{&stubSource{rows: rows}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h, WithRoleHolders(stubRoleHolders(nil)))
	err := h.RunBeforeUpdate(moveCtx("human"), s.Tables["Tickets"], "t-bug", map[string]any{"state_id": "st-work"})
	if err == nil || !strings.Contains(err.Error(), "rule 4") || !strings.Contains(err.Error(), "cannot build guard context") {
		t.Fatalf("expected guard-context denial, got %v", err)
	}

	rows = moveRows()
	guardEdge(rows, "tr-g", "st-new", "st-work", "")
	ds = &failBugsSource{&stubSource{rows: rows}}
	h = NewHooks()
	RegisterBuiltinHooks(s, ds, h, WithRoleHolders(stubRoleHolders(nil)))
	if err := h.RunBeforeUpdate(moveCtx("human"), s.Tables["Tickets"], "t-bug", map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("unguarded edge must not read the kind row: %v", err)
	}
}

func TestTicketMoves_Rule4_AnchorTicketUnchanged(t *testing.T) {
	s := moveTestSchema(t)
	for _, title := range []string{"a", ""} {
		rows := moveRows()
		guardEdge(rows, "tr-g", "st-open", "st-done", `v2:{"op":"not_empty","ref":"ticket.title","msg":"no title"}`)
		rows["Tickets"][0]["title"] = title
		ds := &stubSource{rows: rows}
		h := moveHooks(s, ds, stubRoleHolders(nil))
		err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", moveCtx("human"), map[string]any{"state_id": "st-done"})
		if title != "" && err != nil {
			t.Fatalf("title set must pass: %v", err)
		}
		if title == "" && (err == nil || !strings.Contains(err.Error(), "no title")) {
			t.Fatalf("empty title must deny, got %v", err)
		}
		for _, l := range ds.log {
			if strings.HasPrefix(l, "getByID Bugs") || strings.HasPrefix(l, "getByID Chores") {
				t.Fatalf("anchor ticket read a kind table: %s", l)
			}
		}
	}
}

// ticketTakeDSL is the ticket-take fixture: the anchor with assignee_id,
// one typed kind with an extension column, users, a workflow edge per
// kind, and TicketLog.
const ticketTakeDSL = `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text
  kind  text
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

ticket Bugs {
  component text ?
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ? filter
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
`

const (
	takeUserA    = "11111111-1111-4111-8111-111111111111"
	takeUserB    = "22222222-2222-4222-8222-222222222222"
	takeGroup    = "33333333-3333-4333-8333-333333333333"
	takeOpen     = "44444444-4444-4444-8444-444444444444"
	takeDone     = "55555555-5555-4555-8555-555555555555"
	takeBugsOpen = "66666666-6666-4666-8666-666666666666"
	takeBugsDone = "77777777-7777-4777-8777-777777777777"
	takeFree     = "a1111111-1111-4111-8111-111111111111"
	takeOther    = "a2222222-2222-4222-8222-222222222222"
	takeSame     = "a3333333-3333-4333-8333-333333333333"
	takeMove     = "a4444444-4444-4444-8444-444444444444"
	takeBug      = "a5555555-5555-4555-8555-555555555555"
)

func ticketTakeFixtures(t *testing.T) (ir.Schema, ir.Schema) {
	t.Helper()
	orig, err := parser.Parse("take.dsl", []byte(ticketTakeDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	expanded, _, err := ExpandTicketKinds(orig)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	return orig, expanded
}

func ticketTakeRows() map[string][]map[string]any {
	rows := map[string][]map[string]any{
		"Users": {
			{"id": takeUserA, "email": "a@example.com", "kind": "human"},
			{"id": takeUserB, "email": "b@example.com", "kind": "human"},
		},
		"Groups": {{"id": takeGroup, "name": "team", "path": "system.acme.team"}},
		"WorkflowStates": {
			{"id": takeOpen, "name": "open", "ticket_kind": "ticket", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": takeDone, "name": "done", "ticket_kind": "ticket", "category": "done", "state_type": "done", "turn": "human"},
			{"id": takeBugsOpen, "name": "open", "ticket_kind": "bugs", "category": "open", "state_type": "todo", "turn": "human"},
			{"id": takeBugsDone, "name": "done", "ticket_kind": "bugs", "category": "done", "state_type": "done", "turn": "human"},
		},
		"WorkflowTransitions": {
			{"id": "b1111111-1111-4111-8111-111111111111", "from_state_id": takeOpen, "to_state_id": takeDone, "name": "Finish", "roles": []string{}},
			{"id": "b2222222-2222-4222-8222-222222222222", "from_state_id": takeBugsOpen, "to_state_id": takeBugsDone, "name": "Fix", "roles": []string{}},
		},
		"Tickets": {
			{"id": takeFree, "group_id": takeGroup, "kind": "ticket", "title": "free", "state_id": takeOpen, "assignee_id": nil},
			{"id": takeOther, "group_id": takeGroup, "kind": "ticket", "title": "other", "state_id": takeOpen, "assignee_id": takeUserB},
			{"id": takeSame, "group_id": takeGroup, "kind": "ticket", "title": "same", "state_id": takeOpen, "assignee_id": takeUserA},
			{"id": takeMove, "group_id": takeGroup, "kind": "ticket", "title": "move", "state_id": takeOpen, "assignee_id": nil},
			{"id": takeBug, "group_id": takeGroup, "kind": "bugs", "title": "bug", "state_id": takeBugsOpen, "assignee_id": takeUserB},
		},
		"TicketLog": []map[string]any{},
	}
	// The stub has no anchor⋈extension view: serve the flattened kind
	// read from the same row maps production would merge.
	rows["Bugs"] = []map[string]any{
		{
			"id": takeBug, "group_id": takeGroup, "kind": "bugs", "title": "bug",
			"state_id": takeBugsOpen, "assignee_id": takeUserB, "component": "core",
		},
	}
	return rows
}

func ticketTakeHarness(t *testing.T, rows map[string][]map[string]any) (ir.Schema, ir.Schema, *stubSource, *Hooks, graphql.Schema) {
	t.Helper()
	orig, expanded := ticketTakeFixtures(t)
	ds := &stubSource{rows: rows}
	h := NewHooks()
	RegisterBuiltinHooks(expanded, ds, h, WithRoleHolders(stubRoleHolders(nil)))
	sch, err := BuildGraphQLSchema(orig, ds, nil, h)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return orig, expanded, ds, h, sch
}

func doTakeMutation(t *testing.T, sch graphql.Schema, ctx context.Context, query string) (map[string]any, string) {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: query, Context: ctx})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0].Message
	}
	data, _ := res.Data.(map[string]any)
	return data, ""
}

func takeRow(t *testing.T, ds *stubSource, table, id string) map[string]any {
	t.Helper()
	for _, r := range ds.rows[table] {
		if fmt.Sprint(r["id"]) == id {
			return r
		}
	}
	t.Fatalf("no %s row %s", table, id)
	return nil
}

func TestTicketTake_UnassignedOnly(t *testing.T) {
	_, _, ds, _, sch := ticketTakeHarness(t, ticketTakeRows())
	ctx := context.Background()

	// An input without assigneeId is refused and writes nothing.
	_, errMsg := doTakeMutation(t, sch, ctx,
		fmt.Sprintf(`mutation { updateTickets(id: %q, input: {title: "x"}, ifUnassigned: true) { id } }`, takeFree))
	if errMsg != "ifUnassigned needs assigneeId in the input" {
		t.Fatalf("missing assigneeId error = %q, want ifUnassigned needs assigneeId in the input", errMsg)
	}
	if got := takeRow(t, ds, "Tickets", takeFree); got["title"] != "free" || got["assignee_id"] != nil {
		t.Fatalf("refused missing-assignee update wrote: %v", got)
	}

	// An unassigned ticket takes the assignee.
	if _, errMsg := doTakeMutation(t, sch, ctx,
		fmt.Sprintf(`mutation { updateTickets(id: %q, input: {assigneeId: %q}, ifUnassigned: true) { id } }`, takeFree, takeUserA)); errMsg != "" {
		t.Fatalf("unassigned take refused: %s", errMsg)
	}
	if got := takeRow(t, ds, "Tickets", takeFree); got["assignee_id"] != takeUserA {
		t.Fatalf("assigneeId = %v, want %s", got["assignee_id"], takeUserA)
	}

	// A ticket assigned to another user is refused and keeps its assignee.
	wantOther := fmt.Sprintf("ticket %s is already assigned; nothing was written", takeOther)
	_, errMsg = doTakeMutation(t, sch, ctx,
		fmt.Sprintf(`mutation { updateTickets(id: %q, input: {assigneeId: %q}, ifUnassigned: true) { id } }`, takeOther, takeUserA))
	if errMsg != wantOther {
		t.Fatalf("assigned-to-other error = %q, want %q", errMsg, wantOther)
	}
	if got := takeRow(t, ds, "Tickets", takeOther); got["assignee_id"] != takeUserB {
		t.Fatalf("refused take changed assignee to %v, want %s", got["assignee_id"], takeUserB)
	}

	// A ticket already assigned to the same user is refused the same way.
	wantSame := fmt.Sprintf("ticket %s is already assigned; nothing was written", takeSame)
	_, errMsg = doTakeMutation(t, sch, ctx,
		fmt.Sprintf(`mutation { updateTickets(id: %q, input: {assigneeId: %q}, ifUnassigned: true) { id } }`, takeSame, takeUserA))
	if errMsg != wantSame {
		t.Fatalf("assigned-to-same error = %q, want %q", errMsg, wantSame)
	}
	if got := takeRow(t, ds, "Tickets", takeSame); got["assignee_id"] != takeUserA {
		t.Fatalf("refused same-user take changed assignee to %v, want %s", got["assignee_id"], takeUserA)
	}

	// A caller without the assign permission is refused by the
	// permission check, with or without the argument.
	orig, expanded := ticketTakeFixtures(t)
	permDS := &stubSource{rows: ticketTakeRows()}
	permHooks := NewHooks()
	RegisterBuiltinHooks(expanded, permDS, permHooks, WithRoleHolders(stubRoleHolders(nil)))
	RegisterPermissionHooks(permHooks, allowActions(t, nil, nil), nil, nil, permDS, expanded)
	permSchema, err := BuildGraphQLSchema(orig, permDS, nil, permHooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	caller := auth.WithUser(context.Background(), auth.User{ID: takeUserA, Kind: "human"})
	for _, arg := range []string{"", ", ifUnassigned: true"} {
		_, errMsg := doTakeMutation(t, permSchema, caller,
			fmt.Sprintf(`mutation { updateTickets(id: %q, input: {assigneeId: %q}%s) { id } }`, takeFree, takeUserA, arg))
		if !strings.Contains(errMsg, "not authorized to assign") {
			t.Fatalf("no-assign caller (arg %q) error = %q, want permission denial", arg, errMsg)
		}
		if got := takeRow(t, permDS, "Tickets", takeFree); got["assignee_id"] != nil {
			t.Fatalf("denied update wrote assignee %v", got["assignee_id"])
		}
	}
}

func TestTicketTake_WithMove(t *testing.T) {
	mutation := func() string {
		return fmt.Sprintf(`mutation { updateTickets(id: %q, input: {stateId: %q, assigneeId: %q, title: "taken"}, ifUnassigned: true) { id } }`,
			takeMove, takeDone, takeUserA)
	}

	t.Run("moves and assigns", func(t *testing.T) {
		_, _, ds, _, sch := ticketTakeHarness(t, ticketTakeRows())
		if _, errMsg := doTakeMutation(t, sch, context.Background(), mutation()); errMsg != "" {
			t.Fatalf("move+take refused: %s", errMsg)
		}
		got := takeRow(t, ds, "Tickets", takeMove)
		if got["state_id"] != takeDone || got["assignee_id"] != takeUserA || got["title"] != "taken" {
			t.Fatalf("move+take wrote state=%v assignee=%v title=%v, want %s %s taken",
				got["state_id"], got["assignee_id"], got["title"], takeDone, takeUserA)
		}
	})

	t.Run("already assigned in between", func(t *testing.T) {
		orig, expanded := ticketTakeFixtures(t)
		ds := &stubSource{rows: ticketTakeRows()}
		h := NewHooks()
		RegisterBuiltinHooks(expanded, ds, h, WithRoleHolders(stubRoleHolders(nil)))
		// Runs after the move hook's read, before the write.
		h.BeforeUpdate("Tickets", func(_ context.Context, _ ir.TableDef, id any, _ map[string]any) error {
			if fmt.Sprint(id) == takeMove {
				takeRow(t, ds, "Tickets", takeMove)["assignee_id"] = takeUserB
			}
			return nil
		})
		sch, err := BuildGraphQLSchema(orig, ds, nil, h)
		if err != nil {
			t.Fatalf("BuildGraphQLSchema: %v", err)
		}
		want := fmt.Sprintf("ticket %s is already assigned; nothing was written", takeMove)
		if _, errMsg := doTakeMutation(t, sch, context.Background(), mutation()); errMsg != want {
			t.Fatalf("in-between assignment error = %q, want %q", errMsg, want)
		}
		got := takeRow(t, ds, "Tickets", takeMove)
		if got["title"] != "move" || got["state_id"] != takeOpen || got["assignee_id"] != takeUserB {
			t.Fatalf("refused update wrote title=%v state=%v assignee=%v", got["title"], got["state_id"], got["assignee_id"])
		}
	})

	t.Run("moved in between", func(t *testing.T) {
		orig, expanded := ticketTakeFixtures(t)
		ds := &stubSource{rows: ticketTakeRows()}
		h := NewHooks()
		RegisterBuiltinHooks(expanded, ds, h, WithRoleHolders(stubRoleHolders(nil)))
		// Runs after the move hook's read, before the write.
		h.BeforeUpdate("Tickets", func(_ context.Context, _ ir.TableDef, id any, _ map[string]any) error {
			if fmt.Sprint(id) == takeMove {
				takeRow(t, ds, "Tickets", takeMove)["state_id"] = takeDone
			}
			return nil
		})
		sch, err := BuildGraphQLSchema(orig, ds, nil, h)
		if err != nil {
			t.Fatalf("BuildGraphQLSchema: %v", err)
		}
		want := fmt.Sprintf("ticket %s moved since it was read; nothing was written", takeMove)
		if _, errMsg := doTakeMutation(t, sch, context.Background(), mutation()); errMsg != want {
			t.Fatalf("in-between move error = %q, want %q", errMsg, want)
		}
		got := takeRow(t, ds, "Tickets", takeMove)
		if got["title"] != "move" || got["assignee_id"] != nil {
			t.Fatalf("refused update wrote title=%v assignee=%v", got["title"], got["assignee_id"])
		}
	})
}

// TestGuardActorAgent pins actor.agent: by hand the guard allows, a
// delegated token and an AI client's token are refused under rule 4.
func TestGuardActorAgent(t *testing.T) {
	setup := func() (*Hooks, *stubSource) {
		rows := moveRows()
		var kept []map[string]any
		for _, e := range rows["WorkflowTransitions"] {
			if e["id"] != "tr-b" {
				kept = append(kept, e)
			}
		}
		rows["WorkflowTransitions"] = append(kept, map[string]any{
			"id": "tr-g", "from_state_id": "st-new", "to_state_id": "st-work",
			"name": "Start", "roles": []string{},
			"guard": `v2:{"op":"empty","ref":"actor.agent","msg":"only by hand"}`,
		})
		ds := &stubSource{rows: rows}
		return moveHooks(moveTestSchema(t), ds, stubRoleHolders(nil)), ds
	}
	h, _ := setup()
	if err := runMoveUpdate(t, h, moveTestSchema(t), "Bugs", "t-bug", moveCtx("human"), map[string]any{"state_id": "st-work"}); err != nil {
		t.Fatalf("by hand must cross: %v", err)
	}
	delegated := auth.WithUser(context.Background(), auth.User{ID: "u-human", Kind: "human", Actor: "u-plugin"})
	h, _ = setup()
	if err := runMoveUpdate(t, h, moveTestSchema(t), "Bugs", "t-bug", delegated, map[string]any{"state_id": "st-work"}); err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("delegated token must be refused under rule 4, got %v", err)
	}
	ai := auth.WithUser(context.Background(), auth.User{ID: "u-human", Kind: "human", Client: "Claude Code", Audience: "https://example.com/mcp"})
	h, _ = setup()
	if err := runMoveUpdate(t, h, moveTestSchema(t), "Bugs", "t-bug", ai, map[string]any{"state_id": "st-work"}); err == nil || !strings.Contains(err.Error(), "rule 4") {
		t.Fatalf("AI client must be refused under rule 4, got %v", err)
	}
}

// TestTicketLogRecordsAgent pins data.agent on allowed and denied rows.
func TestTicketLogRecordsAgent(t *testing.T) {
	s := moveTestSchema(t)
	delegated := auth.WithUser(context.Background(), auth.User{ID: "u-human", Kind: "human", Actor: "u-plugin"})

	ds := &stubSource{rows: moveRows()}
	recordTicketMoveAllowed(delegated, s, ds, "t-anchor", "g-team", "st-open", "st-done", "Finish")
	if d, _ := lastTicketLog(t, ds)["data"].(string); !strings.Contains(d, `"agent":"u-plugin"`) {
		t.Errorf("allowed delegated row data = %q, want agent u-plugin", d)
	}

	rows := moveRows()
	var kept []map[string]any
	for _, e := range rows["WorkflowTransitions"] {
		if e["id"] != "tr-a" {
			kept = append(kept, e)
		}
	}
	rows["WorkflowTransitions"] = append(kept, map[string]any{
		"id": "tr-g", "from_state_id": "st-open", "to_state_id": "st-done",
		"name": "Finish", "roles": []string{},
		"guard": `v2:{"op":"eq","ref":"ticket.title","val":"nope"}`,
	})
	ds = &stubSource{rows: rows}
	h := moveHooks(s, ds, stubRoleHolders(nil))
	if err := runMoveUpdate(t, h, s, "Tickets", "t-anchor", delegated, map[string]any{"state_id": "st-done"}); err == nil {
		t.Fatal("guard must deny")
	}
	d, _ := lastTicketLog(t, ds)["data"].(string)
	if !strings.Contains(d, `"agent":"u-plugin"`) || !strings.Contains(d, `"guard_result"`) {
		t.Errorf("denied delegated row data = %q, want agent and guard_result", d)
	}

	ds = &stubSource{rows: moveRows()}
	recordTicketMoveAllowed(moveCtx("human"), s, ds, "t-anchor", "g-team", "st-open", "st-done", "Finish")
	if _, present := lastTicketLog(t, ds)["data"]; present {
		t.Errorf("by-hand row has data %v, want no agent key", lastTicketLog(t, ds)["data"])
	}
}

func TestTicketTake_TypedKindRollsBack(t *testing.T) {
	_, _, ds, _, sch := ticketTakeHarness(t, ticketTakeRows())
	want := fmt.Sprintf("ticket %s is already assigned; nothing was written", takeBug)
	_, errMsg := doTakeMutation(t, sch, context.Background(),
		fmt.Sprintf(`mutation { updateBugs(id: %q, input: {assigneeId: %q, component: "changed"}, ifUnassigned: true) { id } }`,
			takeBug, takeUserA))
	if errMsg != want {
		t.Fatalf("typed take error = %q, want %q", errMsg, want)
	}
	if got := takeRow(t, ds, "Bugs", takeBug); got["component"] != "core" {
		t.Fatalf("refused typed take wrote extension component = %v, want core", got["component"])
	}
	if got := takeRow(t, ds, "Tickets", takeBug); got["assignee_id"] != takeUserB {
		t.Fatalf("refused typed take wrote anchor assignee = %v, want %s", got["assignee_id"], takeUserB)
	}
}

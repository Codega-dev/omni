package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

const ticketPermDSL = `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id   uuid pk default(gen_random_uuid())
  name text filter
  path ltree sort
}

table Tickets {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?   ->Groups.id  filter
  kind          text      filter sort default('ticket')
  path          ltree     filter sort
  parent_id     uuid  ?   ->Tickets.id  filter
  title         text      filter sort
  state_id      uuid  ?   filter
  owner_user_id uuid      ->Users.id  filter
  assignee_id   uuid  ?   ->Users.id  filter
}

ticket Bugs {
  note text ?
}

table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?   ->Groups.id  filter
  ticket_id     uuid      ->Tickets.id  filter
  kind          text      filter
  status        text      filter
  message       text
  from_state_id uuid  ?
  to_state_id   uuid  ?
}
`

func ticketPermSchema(t *testing.T) (ir.Schema, map[string]TicketKind) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(ticketPermDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	expanded, kinds, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	// Hooks and permission checks run against the expanded schema.
	_ = expanded
	// Re-expand for the schema passed to RegisterPermissionHooks (it
	// expects the expanded shape so isTicketFlat matches).
	return expanded, kinds
}

// allowActions builds an engine that allows exactly the given
// "action resource" pairs (lower-cased) and denies everything else.
// A deny rule for an action beats the allow, exercising deny-wins.
func allowActions(t *testing.T, allows []string, denies []string) *permissions.Engine {
	t.Helper()
	allow := map[string]bool{}
	for _, a := range allows {
		allow[strings.ToLower(a)] = true
	}
	deny := map[string]bool{}
	for _, d := range denies {
		deny[strings.ToLower(d)] = true
	}
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		key := strings.ToLower(q.Action) + " " + strings.ToLower(q.ResourceType)
		if deny[key] {
			return []permissions.Rule{{Effect: permissions.EffectDeny}}, nil
		}
		if allow[key] {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
}

func ticketPermHarness(t *testing.T, eng *permissions.Engine, rows map[string][]map[string]any) (*Hooks, ir.Schema, *stubSource) {
	t.Helper()
	s, _ := ticketPermSchema(t)
	ds := &stubSource{rows: rows}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	return h, s, ds
}

func ticketCtx(user string, kind string) context.Context {
	if kind == "plugin" {
		return auth.WithUser(context.Background(), auth.User{ID: user, Kind: "plugin"})
	}
	return auth.WithUser(context.Background(), auth.User{ID: user, Kind: "human"})
}

func TestTicketUpdateRequiredActions_Table(t *testing.T) {
	cases := []struct {
		name        string
		patch       map[string]any
		stored      map[string]any
		wantActions []string
		wantWrite   bool
	}{
		{"state only", map[string]any{"state_id": "s2"}, map[string]any{"state_id": "s1"}, []string{"transition"}, false},
		{"assign only", map[string]any{"assignee_id": "u2"}, map[string]any{"assignee_id": "u1"}, []string{"assign"}, false},
		{"owner only", map[string]any{"owner_user_id": "u2"}, map[string]any{"owner_user_id": "u1"}, []string{"change_owner"}, false},
		{"title only", map[string]any{"title": "new"}, map[string]any{"title": "old", "state_id": "s1"}, nil, true},
		{"state plus title", map[string]any{"state_id": "s2", "title": "new"}, map[string]any{"state_id": "s1", "title": "old"}, []string{"transition"}, true},
		{"unchanged state", map[string]any{"state_id": "s1", "title": "new"}, map[string]any{"state_id": "s1", "title": "old"}, nil, true},
		{"unchanged state only", map[string]any{"state_id": "s1"}, map[string]any{"state_id": "s1"}, nil, true},
		{"all three", map[string]any{"state_id": "s2", "assignee_id": "u2", "owner_user_id": "u3"}, map[string]any{"state_id": "s1"}, []string{"transition", "assign", "change_owner"}, false},
	}
	for _, c := range cases {
		gotActions, gotWrite := TicketUpdateRequiredActions(c.patch, c.stored)
		if gotWrite != c.wantWrite {
			t.Errorf("%s: needsWrite = %v, want %v", c.name, gotWrite, c.wantWrite)
		}
		if len(gotActions) != len(c.wantActions) {
			t.Errorf("%s: actions = %v, want %v", c.name, gotActions, c.wantActions)
			continue
		}
		for i := range gotActions {
			if gotActions[i] != c.wantActions[i] {
				t.Errorf("%s: actions = %v, want %v", c.name, gotActions, c.wantActions)
				break
			}
		}
	}
}

func TestTicketTransitionOnlyRole(t *testing.T) {
	eng := allowActions(t, []string{"transition bugs"}, nil)
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, _ := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("u9", "human")
	// State change alone succeeds.
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"state_id": "s2"}); err != nil {
		t.Errorf("transition-only role changing state: %v", err)
	}
	// Title change is refused.
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"title": "new"}); err == nil {
		t.Error("transition-only role editing title must be denied")
	}
	// Reassignment is refused.
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"assignee_id": "u2"}); err == nil {
		t.Error("transition-only role reassigning must be denied")
	}
	// Owner change is refused.
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"owner_user_id": "u2"}); err == nil {
		t.Error("transition-only role changing owner must be denied")
	}
}

func TestTicketWriteOnlyRole(t *testing.T) {
	eng := allowActions(t, []string{"write bugs"}, nil)
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, _ := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("u9", "human")
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"title": "new"}); err != nil {
		t.Errorf("write role editing title: %v", err)
	}
	for _, patch := range []map[string]any{
		{"state_id": "s2"},
		{"assignee_id": "u2"},
		{"owner_user_id": "u2"},
	} {
		if err := h.RunBeforeUpdate(ctx, bugs, "b1", patch); err == nil {
			t.Errorf("write-only role changing %v must be denied", patch)
		}
	}
}

func TestTicketUnchangedStateNeedsNoGrant(t *testing.T) {
	// No grants at all except write: resubmitting the stored state_id
	// alongside a title change must not demand transition.
	eng := allowActions(t, []string{"write bugs"}, nil)
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, _ := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("u9", "human")
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"state_id": "s1", "title": "new"}); err != nil {
		t.Errorf("unchanged state_id plus title with write grant: %v", err)
	}
}

func TestTicketPluginTransitionDeniedAndLogged(t *testing.T) {
	eng := allowActions(t, nil, nil) // nothing allowed
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old", "group_id": "g1",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, ds := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("plugin-mci", "plugin")
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"state_id": "s2"}); err == nil {
		t.Fatal("plugin transition without grant must be denied")
	}
	if len(ds.rows["TicketLog"]) != 1 {
		t.Fatalf("denied state move must file a TicketLog row, have %d", len(ds.rows["TicketLog"]))
	}
	got := ds.rows["TicketLog"][0]
	if fmt := strings.ToLower(strings.TrimSpace(strings.ToLower(got["status"].(string)))); fmt != "denied" {
		t.Errorf("TicketLog status = %v, want denied", got["status"])
	}
}

func TestTicketDenyBeatsAllowOnAssign(t *testing.T) {
	eng := allowActions(t, []string{"write bugs", "assign bugs"}, []string{"assign bugs"})
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, _ := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("u9", "human")
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"assignee_id": "u2"}); err == nil {
		t.Error("deny on assign must beat the allow")
	}
	if err := h.RunBeforeUpdate(ctx, bugs, "b1", map[string]any{"title": "new"}); err != nil {
		t.Errorf("unrelated write grant still allows title: %v", err)
	}
}

func ownerChangeCtx(user string, kind string, actor string, client string, audience string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: user, Kind: kind, Actor: actor, Client: client, Audience: audience})
}

func TestOwnerChangeNeedsThePersonByHand(t *testing.T) {
	eng := allowActions(t, []string{"change_owner bugs"}, nil)
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, ds := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	const wantMsg = "changing a ticket's owner needs the person themself; an agent or a plugin cannot do it"

	// A person by hand changes the owner.
	if err := h.RunBeforeUpdate(ticketCtx("u1", "human"), bugs, "b1", map[string]any{"owner_user_id": "u2"}); err != nil {
		t.Errorf("person by hand changing owner: %v", err)
	}
	// The same person under a delegated token is refused.
	if err := h.RunBeforeUpdate(ownerChangeCtx("u1", "human", "plugin-mci", "", ""), bugs, "b1", map[string]any{"owner_user_id": "u2"}); err == nil || err.Error() != wantMsg {
		t.Errorf("delegated token changing owner: err = %v, want %q", err, wantMsg)
	}
	// The same person under an AI client's token is refused.
	if err := h.RunBeforeUpdate(ownerChangeCtx("u1", "human", "", "codega", "https://example.com/mcp"), bugs, "b1", map[string]any{"owner_user_id": "u2"}); err == nil || err.Error() != wantMsg {
		t.Errorf("AI client token changing owner: err = %v, want %q", err, wantMsg)
	}
	// A plugin on its own key that holds change_owner is refused.
	if err := h.RunBeforeUpdate(ticketCtx("plugin-mci", "plugin"), bugs, "b1", map[string]any{"owner_user_id": "u2"}); err == nil || err.Error() != wantMsg {
		t.Errorf("plugin changing owner: err = %v, want %q", err, wantMsg)
	}
	// _access asks the same rule, so it never offers an agent an owner
	// change the write would refuse.
	patch := map[string]any{"owner_user_id": "u2"}
	if !decideTicketUpdateWithStored(ticketCtx("u1", "human"), eng, nil, ds, bugs, "b1", patch, rows["Bugs"][0]) {
		t.Error("_access must let a person by hand change the owner")
	}
	if decideTicketUpdateWithStored(ownerChangeCtx("u1", "human", "plugin-mci", "", ""), eng, nil, ds, bugs, "b1", patch, rows["Bugs"][0]) {
		t.Error("_access must not offer an agent an owner change")
	}
	// Setting ownerUserId to the value it already has is not a change,
	// so an agent is not refused: with write the unchanged-value patch
	// passes (and even without write it would be denied by the
	// permission check, never with the by-hand message).
	eng3 := allowActions(t, []string{"write bugs", "change_owner bugs"}, nil)
	h3, s3, _ := ticketPermHarness(t, eng3, rows)
	if err := h3.RunBeforeUpdate(ownerChangeCtx("u1", "human", "plugin-mci", "", ""), s3.Tables["Bugs"], "b1", map[string]any{"owner_user_id": "u1"}); err != nil {
		t.Errorf("agent resubmitting the stored owner value: %v", err)
	}
	// A person by hand without change_owner is still refused by the
	// permission check.
	eng2 := allowActions(t, nil, nil)
	h2, s2, _ := ticketPermHarness(t, eng2, rows)
	if err := h2.RunBeforeUpdate(ticketCtx("u1", "human"), s2.Tables["Bugs"], "b1", map[string]any{"owner_user_id": "u2"}); err == nil || err.Error() == wantMsg {
		t.Errorf("person by hand without change_owner: err = %v, want a permission denial", err)
	}
}

func TestAccessOwnerChangeNeedsThePersonByHand(t *testing.T) {
	eng := allowActions(t, []string{"change_owner bugs"}, nil)
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	_, s, ds := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	patch := map[string]any{"owner_user_id": "u2"}
	// With change_owner granted, _access says yes to the person by hand...
	if !decideTicketUpdateWithStored(ticketCtx("u1", "human"), eng, nil, ds, bugs, "b1", patch, rows["Bugs"][0]) {
		t.Error("_access must say yes to the person by hand changing the owner")
	}
	// ...and no to the same person under a delegated token.
	if decideTicketUpdateWithStored(ownerChangeCtx("u1", "human", "plugin-mci", "", ""), eng, nil, ds, bugs, "b1", patch, rows["Bugs"][0]) {
		t.Error("_access must say no to the same person under a delegated token")
	}
}

func TestCreateNamingAnotherOwnerNeedsChangeOwner(t *testing.T) {
	eng := allowActions(t, []string{"write bugs"}, nil)
	s, _ := ticketPermSchema(t)
	ds := &stubSource{rows: map[string][]map[string]any{"Bugs": {}, "TicketLog": {}}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	bugs := s.Tables["Bugs"]
	ctx := ticketCtx("u9", "human")

	// No owner: the create passes and the caller becomes the owner.
	in := map[string]any{"title": "x"}
	if err := h.RunBeforeCreate(ctx, bugs, in); err != nil {
		t.Fatalf("create with no owner: %v", err)
	}
	if in["owner_user_id"] != "u9" {
		t.Errorf("no-owner create owner_user_id = %v, want u9", in["owner_user_id"])
	}
	// Naming themself passes.
	if err := h.RunBeforeCreate(ctx, bugs, map[string]any{"title": "x", "owner_user_id": "u9"}); err != nil {
		t.Errorf("create naming themself: %v", err)
	}
	// Naming another user without change_owner is refused.
	err := h.RunBeforeCreate(ctx, bugs, map[string]any{"title": "x", "owner_user_id": "u2"})
	if err == nil || !strings.Contains(err.Error(), "naming another person as the owner needs the change_owner permission") {
		t.Errorf("create naming another user: err = %v, want the change_owner refusal", err)
	}

	// A plugin holding change_owner on the kind may name another user.
	eng2 := allowActions(t, []string{"write bugs", "change_owner bugs"}, nil)
	h2 := NewHooks()
	RegisterBuiltinHooks(s, ds, h2)
	RegisterPermissionHooks(h2, eng2, nil, nil, ds, s)
	if err := h2.RunBeforeCreate(ticketCtx("plugin-mci", "plugin"), bugs, map[string]any{"title": "x", "owner_user_id": "u2"}); err != nil {
		t.Errorf("plugin with change_owner naming another user: %v", err)
	}
}

func TestRolePermissionActionValidation(t *testing.T) {
	eng := allowActions(t, []string{"write rolepermissions"}, nil)
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, nil, ir.Schema{})
	ctx := ticketCtx("u1", "human")
	rp := ir.TableDef{Name: "RolePermissions"}
	for _, action := range []string{"transition", "assign", "change_owner", "read", "write", "delete", "subscribe", "invoke"} {
		if err := h.RunBeforeCreate(ctx, rp, map[string]any{"action": action}); err != nil {
			t.Errorf("action %q must validate: %v", action, err)
		}
	}
	if err := h.RunBeforeCreate(ctx, rp, map[string]any{"action": "approve"}); err == nil {
		t.Error("unknown action approve must be rejected")
	}
}

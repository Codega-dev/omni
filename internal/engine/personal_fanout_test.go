package engine

import (
	"context"
	"testing"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

const fanoutDSL = `
table Users {
  id uuid pk
  kind text ?
  disabled bool ?
}
table Groups {
  id uuid pk
  path ltree ?
}
table Memberships {
  id uuid pk
  user_id uuid ->Users.id
  group_id uuid ->Groups.id
}
table Notes {
  id uuid pk
  recipient_id uuid ->Users.id
  scope text ?
  group_id uuid ? ->Groups.id
  broadcast_id uuid ?
  title text ?
  @personal(recipient_id)
}
`

func fanoutHarness(t *testing.T) (*stubSource, *Hooks) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(fanoutDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Users": {
			{"id": "u1", "kind": "human"},
			{"id": "u2", "kind": "human"},
			{"id": "u3", "kind": "human", "disabled": true},
			{"id": "p1", "kind": "plugin"},
		},
		"Groups": {
			{"id": "g-parent", "path": "parent"},
			{"id": "g-child", "path": "parent.child"},
			{"id": "g-other", "path": "other"},
		},
		"Memberships": {
			{"id": "m1", "user_id": "u1", "group_id": "g-parent"},
			{"id": "m2", "user_id": "u2", "group_id": "g-child"},
			{"id": "m3", "user_id": "u3", "group_id": "g-other"},
		},
		"Notes": {},
	}}
	hooks := NewHooks()
	RegisterPersonalHooks(s, hooks, src)
	return src, hooks
}

func TestPersonalFanout_ServerCopiesToEveryEnabledHuman(t *testing.T) {
	src, hooks := fanoutHarness(t)
	s, _ := parser.Parse("t.dsl", []byte(fanoutDSL))
	tbl := s.Tables["Notes"]
	orig := map[string]any{"id": "n0", "recipient_id": "p1", "scope": "server", "title": "hello"}
	src.rows["Notes"] = append(src.rows["Notes"], orig)
	pluginCtx := auth.WithUser(context.Background(), auth.User{ID: "p1", Kind: "plugin"})
	if err := hooks.RunAfterCreate(pluginCtx, tbl, orig); err != nil {
		t.Fatalf("AfterCreate: %v", err)
	}
	broadcast, _ := orig["broadcast_id"].(string)
	if broadcast == "" {
		t.Fatal("original row missing broadcast_id write-back")
	}
	seen := map[string]string{}
	for _, r := range src.rows["Notes"] {
		seen[r["id"].(string)] = ownerIDString(r["broadcast_id"])
	}
	if len(src.rows["Notes"]) != 3 {
		t.Fatalf("rows = %d, want original + 2 copies (u1,u2)", len(src.rows["Notes"]))
	}
	for _, r := range src.rows["Notes"] {
		if ownerIDString(r["broadcast_id"]) != broadcast {
			t.Errorf("row %v broadcast mismatch", r["id"])
		}
	}
	recipients := map[string]bool{}
	for _, r := range src.rows["Notes"] {
		recipients[ownerIDString(r["recipient_id"])] = true
	}
	for _, want := range []string{"p1", "u1", "u2"} {
		if !recipients[want] {
			t.Errorf("missing copy for %s (have %v)", want, recipients)
		}
	}
	if recipients["u3"] {
		t.Error("disabled user received a copy")
	}
}

func TestPersonalFanout_GroupCopiesToSubtree(t *testing.T) {
	src, hooks := fanoutHarness(t)
	s, _ := parser.Parse("t.dsl", []byte(fanoutDSL))
	tbl := s.Tables["Notes"]
	orig := map[string]any{"id": "n0", "recipient_id": "p1", "scope": "group", "group_id": "g-parent", "title": "g"}
	src.rows["Notes"] = append(src.rows["Notes"], orig)
	pluginCtx := auth.WithUser(context.Background(), auth.User{ID: "p1", Kind: "plugin"})
	if err := hooks.RunAfterCreate(pluginCtx, tbl, orig); err != nil {
		t.Fatalf("AfterCreate: %v", err)
	}
	if len(src.rows["Notes"]) != 3 {
		t.Fatalf("rows = %d, want original + u1,u2", len(src.rows["Notes"]))
	}
	recipients := map[string]bool{}
	for _, r := range src.rows["Notes"] {
		recipients[ownerIDString(r["recipient_id"])] = true
		if r["scope"] != "group" {
			t.Errorf("copy scope = %v, want group preserved", r["scope"])
		}
	}
	if !recipients["u1"] || !recipients["u2"] {
		t.Errorf("subtree members missing: %v", recipients)
	}
	if recipients["u3"] {
		t.Error("outside-group user received a copy")
	}
}

func TestPersonalFanout_HumanRowNeverFansOut(t *testing.T) {
	src, hooks := fanoutHarness(t)
	s, _ := parser.Parse("t.dsl", []byte(fanoutDSL))
	tbl := s.Tables["Notes"]
	orig := map[string]any{"id": "n0", "recipient_id": "u1", "scope": "user", "title": "mine"}
	src.rows["Notes"] = append(src.rows["Notes"], orig)
	humanCtx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if err := hooks.RunAfterCreate(humanCtx, tbl, orig); err != nil {
		t.Fatalf("AfterCreate: %v", err)
	}
	if len(src.rows["Notes"]) != 1 {
		t.Fatalf("human row fanned out: %d rows", len(src.rows["Notes"]))
	}
	if _, ok := orig["broadcast_id"]; ok {
		t.Error("human row gained a broadcast_id")
	}
}

func TestPersonalFanout_CopyNeverFansOutAgain(t *testing.T) {
	src, hooks := fanoutHarness(t)
	s, _ := parser.Parse("t.dsl", []byte(fanoutDSL))
	tbl := s.Tables["Notes"]
	orig := map[string]any{"id": "n0", "recipient_id": "u1", "scope": "server", "broadcast_id": "b-existing", "title": "copy"}
	src.rows["Notes"] = append(src.rows["Notes"], orig)
	pluginCtx := auth.WithUser(context.Background(), auth.User{ID: "p1", Kind: "plugin"})
	if err := hooks.RunAfterCreate(pluginCtx, tbl, orig); err != nil {
		t.Fatalf("AfterCreate: %v", err)
	}
	if len(src.rows["Notes"]) != 1 {
		t.Fatalf("copy fanned out again: %d rows", len(src.rows["Notes"]))
	}
}

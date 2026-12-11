package engine

import (
	"context"
	"testing"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

const personalDSL = `
table Users {
  id uuid pk
}
table Notes {
  id uuid pk
  recipient_id uuid ->Users.id
  scope text ?
  @personal(recipient_id)
}
`

func personalCtx(userID, kind string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: userID, Kind: kind})
}

func pluginCtx() context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: "plugin-1", Kind: "plugin"})
}

func newPersonalSchema(t *testing.T, rows []map[string]any) (*stubSource, *Hooks) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(personalDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Notes": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterPersonalHooks(s, hooks, src)
	return src, hooks
}

func TestPersonal_List_OnlyOwnRows(t *testing.T) {
	_, hooks := newPersonalSchema(t, []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
		{"id": "n2", "recipient_id": "u2"},
		{"id": "n3", "recipient_id": "u1"},
	})
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	opt := ListOptions{}
	if err := hooks.RunBeforeList(personalCtx("u1", "human"), tbl, &opt); err != nil {
		t.Fatalf("BeforeList: %v", err)
	}
	if opt.OwnerScope == nil || opt.OwnerScope.Column != "recipient_id" || opt.OwnerScope.UserID != "u1" {
		t.Fatalf("OwnerScope = %+v, want recipient_id/u1", opt.OwnerScope)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Notes": []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
		{"id": "n2", "recipient_id": "u2"},
	}}}
	got, _ := src.List(context.Background(), tbl, []string{"id"}, opt)
	if len(got) != 1 || got[0]["id"] != "n1" {
		t.Fatalf("stub list = %v, want only n1", got)
	}
}

func TestPersonal_List_NoUserSeesNothing(t *testing.T) {
	_, hooks := newPersonalSchema(t, []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
	})
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	opt := ListOptions{}
	if err := hooks.RunBeforeList(context.Background(), tbl, &opt); err != nil {
		t.Fatalf("BeforeList: %v", err)
	}
	if opt.OwnerScope == nil || opt.OwnerScope.UserID != "" {
		t.Fatalf("OwnerScope = %+v, want empty UserID", opt.OwnerScope)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Notes": []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
	}}}
	got, _ := src.List(context.Background(), tbl, []string{"id"}, opt)
	if len(got) != 0 {
		t.Fatalf("unauthenticated sees %d rows, want 0", len(got))
	}
}

func TestPersonal_AfterRead_RejectsForeignRow(t *testing.T) {
	_, hooks := newPersonalSchema(t, nil)
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	if err := hooks.RunAfterRead(personalCtx("u1", "human"), tbl, map[string]any{"id": "n1", "recipient_id": "u2"}); err == nil {
		t.Fatal("expected foreign row rejection")
	}
	if err := hooks.RunAfterRead(personalCtx("u1", "human"), tbl, map[string]any{"id": "n1", "recipient_id": "u1"}); err != nil {
		t.Fatalf("own row rejected: %v", err)
	}
}

func TestPersonal_Create_ForcesRecipientAndScope(t *testing.T) {
	_, hooks := newPersonalSchema(t, nil)
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	input := map[string]any{"scope": "server"}
	if err := hooks.RunBeforeCreate(personalCtx("u1", "human"), tbl, input); err != nil {
		t.Fatalf("BeforeCreate: %v", err)
	}
	if input["recipient_id"] != "u1" {
		t.Errorf("recipient_id = %v, want u1", input["recipient_id"])
	}
	if input["scope"] != "user" {
		t.Errorf("scope = %v, want user (forced for humans)", input["scope"])
	}
}

func TestPersonal_Create_RejectsForeignRecipient(t *testing.T) {
	_, hooks := newPersonalSchema(t, nil)
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	input := map[string]any{"recipient_id": "u2"}
	if err := hooks.RunBeforeCreate(personalCtx("u1", "human"), tbl, input); err == nil {
		t.Fatal("expected foreign recipient rejection")
	}
}

func TestPersonal_Update_ImmutableAndForeignRefused(t *testing.T) {
	_, hooks := newPersonalSchema(t, []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
		{"id": "n2", "recipient_id": "u2"},
	})
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	if err := hooks.RunBeforeUpdate(personalCtx("u1", "human"), tbl, "n1", map[string]any{"recipient_id": "u1"}); err == nil {
		t.Fatal("expected immutable column rejection")
	}
	if err := hooks.RunBeforeUpdate(personalCtx("u1", "human"), tbl, "n2", map[string]any{"body": "x"}); err == nil {
		t.Fatal("expected foreign row refusal")
	}
	if err := hooks.RunBeforeUpdate(personalCtx("u1", "human"), tbl, "n1", map[string]any{"body": "x"}); err != nil {
		t.Fatalf("own update rejected: %v", err)
	}
}

func TestPersonal_Delete_ForeignRefused(t *testing.T) {
	src, hooks := newPersonalSchema(t, []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
		{"id": "n2", "recipient_id": "u2"},
	})
	_ = src
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	if err := hooks.RunBeforeDelete(personalCtx("u1", "human"), tbl, "n2"); err == nil {
		t.Fatal("expected foreign delete refusal")
	}
	if err := hooks.RunBeforeDelete(personalCtx("u1", "human"), tbl, "n1"); err != nil {
		t.Fatalf("own delete rejected: %v", err)
	}
}

// TestPersonal_PluginBypass: a plugin service account stays unrestricted
// by personal scoping. A human operator is scoped like anyone else: there
// is no all-powerful identity anymore.
func TestPersonal_PluginBypass(t *testing.T) {
	_, hooks := newPersonalSchema(t, []map[string]any{
		{"id": "n1", "recipient_id": "u1"},
	})
	s, _ := parser.Parse("t.dsl", []byte(personalDSL))
	tbl := s.Tables["Notes"]
	ctx := pluginCtx()
	opt := ListOptions{}
	if err := hooks.RunBeforeList(ctx, tbl, &opt); err != nil {
		t.Fatalf("bypass BeforeList: %v", err)
	}
	if opt.OwnerScope != nil {
		t.Fatalf("bypass should leave OwnerScope nil, got %+v", opt.OwnerScope)
	}
	if err := hooks.RunAfterRead(ctx, tbl, map[string]any{"id": "n1", "recipient_id": "u9"}); err != nil {
		t.Fatalf("bypass AfterRead: %v", err)
	}
	input := map[string]any{"recipient_id": "u9", "scope": "server"}
	if err := hooks.RunBeforeCreate(ctx, tbl, input); err != nil {
		t.Fatalf("bypass BeforeCreate: %v", err)
	}
	if input["recipient_id"] != "u9" || input["scope"] != "server" {
		t.Fatalf("bypass must not rewrite input: %v", input)
	}

	op := operatorCtx()
	opOpt := ListOptions{}
	if err := hooks.RunBeforeList(op, tbl, &opOpt); err != nil {
		t.Fatalf("operator BeforeList: %v", err)
	}
	if opOpt.OwnerScope == nil || opOpt.OwnerScope.UserID != "u-operator" {
		t.Fatalf("operator must be scoped to their own rows, got %+v", opOpt.OwnerScope)
	}
	if err := hooks.RunAfterRead(op, tbl, map[string]any{"id": "n1", "recipient_id": "u9"}); err == nil {
		t.Fatal("operator must not read another user's row")
	}
}

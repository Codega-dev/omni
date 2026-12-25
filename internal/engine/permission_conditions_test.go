package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

const condInvoicesDSL = `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id   uuid pk default(gen_random_uuid())
  name text filter
  path ltree sort
}

table Invoices {
  id            uuid pk default(gen_random_uuid())
  amount        int
  status        text filter
  owner_user_id uuid ->Users.id filter
}

table RolePermissions {
  id            uuid pk default(gen_random_uuid())
  resource      text filter
  action        text filter
  effect        text
  conditions    jsonb ?
}
`

func condSchema(t *testing.T) ir.Schema {
	t.Helper()
	s, err := parser.Parse("c.dsl", []byte(condInvoicesDSL))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

func condEngine(rules func(q permissions.Query) []permissions.Rule) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return rules(q), nil
	})
}

func TestConditionalWriteUpdateStoredAndPatched(t *testing.T) {
	s := condSchema(t)
	eng := condEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "write" && q.ResourceType == "invoices" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`)}}
		}
		return nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{
		"Invoices": {
			{"id": "i1", "amount": 40000, "status": "draft", "owner_user_id": "u1"},
			{"id": "i2", "amount": 90000, "status": "draft", "owner_user_id": "u1"},
		},
	}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	inv := s.Tables["Invoices"]
	if err := h.RunBeforeUpdate(ctx, inv, "i1", map[string]any{"amount": 45000}); err != nil {
		t.Errorf("40000 -> 45000 should allow: %v", err)
	}
	if err := h.RunBeforeUpdate(ctx, inv, "i1", map[string]any{"amount": 90000}); err == nil {
		t.Error("40000 -> 90000 must refuse")
	}
	if err := h.RunBeforeUpdate(ctx, inv, "i2", map[string]any{"amount": 100}); err == nil {
		t.Error("stored 90000 must refuse whatever the patch")
	}
}

func TestConditionalCreate(t *testing.T) {
	s := condSchema(t)
	eng := condEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "write" && q.ResourceType == "invoices" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`)}}
		}
		return nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	inv := s.Tables["Invoices"]
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{"amount": 90000}); err == nil {
		t.Error("create with amount 90000 must refuse")
	}
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{"amount": 10}); err != nil {
		t.Errorf("create with amount 10 should allow: %v", err)
	}
}

func TestConditionalDeleteDeny(t *testing.T) {
	s := condSchema(t)
	eng := condEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "delete" && q.ResourceType == "invoices" {
			return []permissions.Rule{
				{Effect: permissions.EffectAllow},
				{Effect: permissions.EffectDeny, Conditions: json.RawMessage(`{"op":"eq","ref":"row.status","val":"paid"}`)},
			}
		}
		return nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{
		"Invoices": {
			{"id": "i1", "amount": 1, "status": "paid", "owner_user_id": "u1"},
			{"id": "i2", "amount": 1, "status": "draft", "owner_user_id": "u1"},
		},
	}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	inv := s.Tables["Invoices"]
	if err := h.RunBeforeDelete(ctx, inv, "i1"); err == nil {
		t.Error("deleting a paid row must refuse")
	}
	if err := h.RunBeforeDelete(ctx, inv, "i2"); err != nil {
		t.Errorf("deleting a draft row should allow: %v", err)
	}
}

func TestConditionalTicketTransition(t *testing.T) {
	// Conditional allow on transition bugs: owner must be the caller and
	// the ticket must be in state s1 (stored and patched state_id agree
	// only via the patch; use title-independent state check).
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if q.Action == "transition" && q.ResourceType == "bugs" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: json.RawMessage(`{"op":"eq","ref":"row.owner_user_id","val":{"ref":"actor.id"}}`)}}, nil
		}
		return nil, nil
	})
	rows := map[string][]map[string]any{
		"Bugs": {{
			"id": "b1", "kind": "bugs", "title": "old",
			"state_id": "s1", "owner_user_id": "u1", "assignee_id": "u1",
		}},
		"TicketLog": {},
	}
	h, s, _ := ticketPermHarness(t, eng, rows)
	bugs := s.Tables["Bugs"]
	if err := h.RunBeforeUpdate(ticketCtx("u1", "human"), bugs, "b1", map[string]any{"state_id": "s2"}); err != nil {
		t.Errorf("owner transition should allow: %v", err)
	}
	if err := h.RunBeforeUpdate(ticketCtx("u9", "human"), bugs, "b1", map[string]any{"state_id": "s2"}); err == nil {
		t.Error("non-owner transition must refuse")
	}
}

func TestUnconditionalRulesDoNotReadRow(t *testing.T) {
	s := condSchema(t)
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{
		"Invoices": {{"id": "i1", "amount": 1, "status": "draft", "owner_user_id": "u1"}},
	}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if err := h.RunBeforeUpdate(ctx, s.Tables["Invoices"], "i1", map[string]any{"amount": 2}); err != nil {
		t.Fatalf("unconditional update: %v", err)
	}
	for _, l := range ds.log {
		if strings.HasPrefix(l, "getByID") {
			t.Fatalf("unconditional rules must not read a row for the permission check; log=%v", ds.log)
		}
	}
}

func TestBadStoredConditionFailsClosed(t *testing.T) {
	s := condSchema(t)
	eng := condEngine(func(q permissions.Query) []permissions.Rule {
		if q.Action == "write" && q.ResourceType == "invoices" {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Conditions: json.RawMessage(`{"op":"xor","args":[]}`)}}
		}
		return nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	err := h.RunBeforeCreate(ctx, s.Tables["Invoices"], map[string]any{"amount": 1})
	if err == nil {
		t.Fatal("an undecodable stored condition must fail the write")
	}
}

func TestValidateConditionRefusals(t *testing.T) {
	s := condSchema(t)
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
	ds := &stubSource{rows: map[string][]map[string]any{
		"RolePermissions": {{
			"id": "rp1", "resource": "invoices", "action": "write", "effect": "allow",
			"conditions": json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`),
		}},
	}}
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, ds, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	rp := ir.TableDef{Name: "RolePermissions"}
	cond := json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`)
	cases := []struct {
		name string
		in   map[string]any
	}{
		{"read", map[string]any{"resource": "invoices", "action": "read", "effect": "allow", "conditions": cond}},
		{"subscribe", map[string]any{"resource": "invoices", "action": "subscribe", "effect": "allow", "conditions": cond}},
		{"invoke", map[string]any{"resource": "invoices", "action": "invoke", "effect": "allow", "conditions": cond}},
		{"handler resource", map[string]any{"resource": "handler:x", "action": "write", "effect": "allow", "conditions": cond}},
		{"channel resource", map[string]any{"resource": "channel:x", "action": "write", "effect": "allow", "conditions": cond}},
		{"schema resource", map[string]any{"resource": "schema", "action": "write", "effect": "allow", "conditions": cond}},
		{"sharedfilters resource", map[string]any{"resource": "sharedfilters", "action": "write", "effect": "allow", "conditions": cond}},
		{"unknown column", map[string]any{"resource": "invoices", "action": "write", "effect": "allow", "conditions": json.RawMessage(`{"op":"lte","ref":"row.nosuchcolumn","val":"1"}`)}},
		{"user ref", map[string]any{"resource": "invoices", "action": "write", "effect": "allow", "conditions": json.RawMessage(`{"op":"eq","ref":"user.id","val":"x"}`)}},
		{"not a predicate", map[string]any{"resource": "invoices", "action": "write", "effect": "allow", "conditions": json.RawMessage(`not json`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := h.RunBeforeCreate(ctx, rp, tc.in)
			if err == nil {
				t.Fatalf("%s: expected refusal", tc.name)
			}
			if !strings.Contains(err.Error(), tc.in["resource"].(string)) || !strings.Contains(err.Error(), tc.in["action"].(string)) {
				t.Errorf("%s: error %q must name resource and action", tc.name, err)
			}
		})
	}
	// An update changing only the action re-validates the stored condition.
	if err := h.RunBeforeUpdate(ctx, rp, "rp1", map[string]any{"action": "read"}); err == nil {
		t.Error("changing action to read with a stored condition must refuse")
	}
	if err := h.RunBeforeUpdate(ctx, rp, "rp1", map[string]any{"action": "delete"}); err != nil {
		t.Errorf("changing action to delete keeps the stored condition valid: %v", err)
	}
}

func TestValidateConditionTicketKindColumns(t *testing.T) {
	// A condition on a ticket kind may reference anchor and kind columns.
	s, _ := ticketPermSchema(t)
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, nil, s)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	rp := ir.TableDef{Name: "RolePermissions"}
	if err := h.RunBeforeCreate(ctx, rp, map[string]any{
		"resource": "bugs", "action": "transition", "effect": "allow",
		"conditions": json.RawMessage(`{"op":"eq","ref":"row.note","val":"x"}`),
	}); err != nil {
		t.Errorf("kind column note should validate: %v", err)
	}
	if err := h.RunBeforeCreate(ctx, rp, map[string]any{
		"resource": "bugs", "action": "transition", "effect": "allow",
		"conditions": json.RawMessage(`{"op":"eq","ref":"row.nope","val":"x"}`),
	}); err == nil {
		t.Error("unknown kind column must refuse")
	}
}

package permissions

import (
	"context"
	"encoding/json"
	"testing"
)

// The acceptance text: an amount cap plus ownership by ref value.
const amountOwnerCondition = `{"op":"and","args":[{"op":"lte","ref":"row.amount","val":"50000"},{"op":"eq","ref":"row.owner_user_id","val":{"ref":"actor.id"}}]}`

func TestValidateCondition_AcceptanceText(t *testing.T) {
	cols := map[string]bool{"amount": true, "owner_user_id": true, "status": true}
	if err := ValidateCondition(json.RawMessage(amountOwnerCondition), ActionWrite, cols); err != nil {
		t.Fatalf("ValidateCondition: %v", err)
	}
	// Null is unconditional and valid for any action.
	if err := ValidateCondition(json.RawMessage("null"), ActionRead, cols); err != nil {
		t.Errorf("null condition: %v", err)
	}
}

func TestEvalCondition_AcceptanceText(t *testing.T) {
	cases := []struct {
		name string
		row  map[string]any
		want bool
	}{
		{"owned, under cap", map[string]any{"amount": 40000, "owner_user_id": "u1"}, true},
		{"owned, over cap", map[string]any{"amount": 60000, "owner_user_id": "u1"}, false},
		{"other owner", map[string]any{"amount": 40000, "owner_user_id": "u2"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvalCondition(json.RawMessage(amountOwnerCondition), tc.row, "u1", "human")
			if err != nil {
				t.Fatalf("EvalCondition: %v", err)
			}
			if got != tc.want {
				t.Errorf("EvalCondition = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvalCondition_RefValue(t *testing.T) {
	cond := `{"op":"eq","ref":"row.owner_user_id","val":{"ref":"actor.id"}}`
	got, err := EvalCondition(json.RawMessage(cond), map[string]any{"owner_user_id": "u1"}, "u1", "human")
	if err != nil || !got {
		t.Errorf("matching owner: got %v err %v", got, err)
	}
	got, err = EvalCondition(json.RawMessage(cond), map[string]any{"owner_user_id": "u2"}, "u1", "human")
	if err != nil || got {
		t.Errorf("other owner: got %v err %v", got, err)
	}
}

func TestEvalCondition_Invalid(t *testing.T) {
	for _, bad := range []string{
		`not json`,
		`{"op":"xor","args":[]}`,
		`{"op":"eq","ref":"user.id","val":"x"}`,
		`{"op":"eq","ref":"row.amount","val":{"ref":"user.id"}}`,
	} {
		if _, err := EvalCondition(json.RawMessage(bad), map[string]any{"amount": 1}, "u1", "human"); err == nil {
			t.Errorf("EvalCondition(%q): expected an error", bad)
		}
	}
}

func TestValidateCondition_Refusals(t *testing.T) {
	cols := map[string]bool{"amount": true}
	cases := []struct {
		name   string
		cond   string
		action string
	}{
		{"read action", amountOwnerCondition, ActionRead},
		{"subscribe action", amountOwnerCondition, ActionSubscribe},
		{"invoke action", amountOwnerCondition, ActionInvoke},
		{"unknown column", `{"op":"lte","ref":"row.nosuchcolumn","val":"1"}`, ActionWrite},
		{"user ref", `{"op":"eq","ref":"user.id","val":"x"}`, ActionWrite},
		{"not a predicate", `not json`, ActionWrite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateCondition(json.RawMessage(tc.cond), tc.action, cols); err == nil {
				t.Errorf("ValidateCondition(%q, %q): expected refusal", tc.cond, tc.action)
			}
		})
	}
}

func TestAuthorize_ConditionalAllowStoredAndPatched(t *testing.T) {
	e := New(fixedResolver(Rule{Effect: EffectAllow, Conditions: json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`)}))
	req := Request{UserID: "u1", ResourceType: "invoices", Action: ActionWrite}
	req.Rows = []map[string]any{
		{"amount": 40000}, {"amount": 45000},
	}
	if !mustAuthorize(t, e, req) {
		t.Error("stored 40000 patched to 45000 should allow")
	}
	req.Rows = []map[string]any{
		{"amount": 40000}, {"amount": 90000},
	}
	if mustAuthorize(t, e, req) {
		t.Error("patched to 90000 must refuse (allow needs both rows)")
	}
	req.Rows = []map[string]any{
		{"amount": 90000}, {"amount": 100},
	}
	if mustAuthorize(t, e, req) {
		t.Error("stored 90000 must refuse whatever the patch")
	}
}

func TestAuthorize_ConditionalDenyStoredOrPatched(t *testing.T) {
	e := New(fixedResolver(
		Rule{Effect: EffectAllow},
		Rule{Effect: EffectDeny, Conditions: json.RawMessage(`{"op":"eq","ref":"row.status","val":"paid"}`)},
	))
	req := Request{UserID: "u1", ResourceType: "invoices", Action: ActionDelete}
	req.Rows = []map[string]any{{"status": "draft"}}
	if !mustAuthorize(t, e, req) {
		t.Error("draft row should allow")
	}
	req.Rows = []map[string]any{{"status": "paid"}}
	if mustAuthorize(t, e, req) {
		t.Error("paid row must refuse")
	}
	// Deny holds for either row: patched to paid refuses, patched away allows.
	req.Rows = []map[string]any{{"status": "draft"}, {"status": "paid"}}
	if mustAuthorize(t, e, req) {
		t.Error("patched to paid must refuse")
	}
	req.Rows = []map[string]any{{"status": "paid"}, {"status": "draft"}}
	if mustAuthorize(t, e, req) {
		t.Error("stored paid must refuse even when patched away")
	}
}

func TestAuthorize_BadConditionFailsClosed(t *testing.T) {
	e := New(fixedResolver(Rule{Effect: EffectAllow, Conditions: json.RawMessage(`{"op":"xor"}`)}))
	_, err := e.Authorize(context.Background(), Request{
		UserID: "u1", ResourceType: "invoices", Action: ActionWrite,
		Rows: []map[string]any{{"amount": 1}},
	})
	if err == nil {
		t.Fatal("an undecodable condition must error, never allow")
	}
}

func TestAuthorize_ConditionalWithoutRowsSkips(t *testing.T) {
	e := New(fixedResolver(Rule{Effect: EffectAllow, Conditions: json.RawMessage(`{"op":"lte","ref":"row.amount","val":"50000"}`)}))
	if mustAuthorize(t, e, Request{UserID: "u1", ResourceType: "invoices", Action: ActionRead}) {
		t.Error("conditional rule must not apply without a row")
	}
}

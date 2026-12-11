package permissions

import (
	"encoding/json"
	"testing"
)

func TestCompare_Operators(t *testing.T) {
	cases := []struct {
		name    string
		left    any
		op      string
		right   any
		want    bool
		wantErr bool
	}{
		{"eq numbers", 5.0, "eq", 5.0, true, false},
		{"eq cross-type number", 5, "eq", 5.0, true, false},
		{"eq strings", "a", "eq", "a", true, false},
		{"neq", "a", "neq", "b", true, false},
		{"lt true", 1.0, "lt", 2.0, true, false},
		{"lt false", 2.0, "lt", 2.0, false, false},
		{"lte", 2.0, "lte", 2.0, true, false},
		{"gt", 3.0, "gt", 2.0, true, false},
		{"gte", 2.0, "gte", 2.0, true, false},
		{"in true", "b", "in", []any{"a", "b", "c"}, true, false},
		{"in false", "z", "in", []any{"a", "b"}, false, false},
		{"nin true", "z", "nin", []any{"a", "b"}, true, false},
		{"between true", 5.0, "between", []any{1.0, 10.0}, true, false},
		{"between false", 50.0, "between", []any{1.0, 10.0}, false, false},
		{"lt non-numeric", "a", "lt", "b", false, true},
		{"in non-list", "a", "in", "b", false, true},
		{"unknown op", 1.0, "frobnicate", 1.0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compare(tc.left, tc.op, tc.right)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("compare: expected an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("compare: unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("compare(%v, %q, %v) = %v, want %v", tc.left, tc.op, tc.right, got, tc.want)
			}
		})
	}
}

func TestEvalCondition_AndOr(t *testing.T) {
	attrs := Attributes{Resource: map[string]any{"amount": 100.0, "status": "open"}}
	cases := []struct {
		name string
		json string
		want bool
	}{
		{"and all true", `{"operator":"and","rules":[
			{"attribute":"resource.amount","op":"lte","value":200},
			{"attribute":"resource.status","op":"eq","value":"open"}]}`, true},
		{"and one false", `{"operator":"and","rules":[
			{"attribute":"resource.amount","op":"lte","value":50},
			{"attribute":"resource.status","op":"eq","value":"open"}]}`, false},
		{"or one true", `{"operator":"or","rules":[
			{"attribute":"resource.amount","op":"lte","value":50},
			{"attribute":"resource.status","op":"eq","value":"open"}]}`, true},
		{"or all false", `{"operator":"or","rules":[
			{"attribute":"resource.amount","op":"lte","value":50},
			{"attribute":"resource.status","op":"eq","value":"closed"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evalCondition(json.RawMessage(tc.json), attrs)
			if err != nil {
				t.Fatalf("evalCondition: %v", err)
			}
			if got != tc.want {
				t.Errorf("evalCondition = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvalCondition_Placeholder(t *testing.T) {
	attrs := Attributes{
		User:     map[string]any{"id": "user-1"},
		Resource: map[string]any{"owner_id": "user-1"},
	}
	cond := `{"operator":"and","rules":[
		{"attribute":"resource.owner_id","op":"eq","value":"{{user.id}}"}]}`
	got, err := evalCondition(json.RawMessage(cond), attrs)
	if err != nil {
		t.Fatalf("evalCondition: %v", err)
	}
	if !got {
		t.Error("owner_id == {{user.id}} should hold when they match")
	}

	attrs.Resource["owner_id"] = "someone-else"
	got, err = evalCondition(json.RawMessage(cond), attrs)
	if err != nil {
		t.Fatalf("evalCondition: %v", err)
	}
	if got {
		t.Error("owner_id == {{user.id}} should not hold when they differ")
	}
}

func TestEvalCondition_MissingAttributeIsFalse(t *testing.T) {
	cond := `{"operator":"and","rules":[
		{"attribute":"resource.absent","op":"eq","value":1}]}`
	got, err := evalCondition(json.RawMessage(cond), Attributes{Resource: map[string]any{}})
	if err != nil {
		t.Fatalf("evalCondition: %v", err)
	}
	if got {
		t.Error("a predicate on an absent attribute should be false, not an error")
	}
}

func TestEvalCondition_Errors(t *testing.T) {
	attrs := Attributes{Resource: map[string]any{"x": 1.0}}
	for _, bad := range []string{
		`not json`,
		`{"operator":"xor","rules":[]}`,
	} {
		if _, err := evalCondition(json.RawMessage(bad), attrs); err == nil {
			t.Errorf("evalCondition(%q): expected an error", bad)
		}
	}
}

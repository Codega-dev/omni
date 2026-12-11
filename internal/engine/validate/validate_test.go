package validate

import (
	"testing"
)

// TestRules exercises each rule's pass/fail path with representative
// inputs. The matrix is small per rule but the catch is breadth: a
// rule that ships without coverage drifts away from its
// go-playground/validator counterpart and the client codegen mirror.
func TestRules(t *testing.T) {
	type tc struct {
		name   string
		rule   string
		args   []string
		input  map[string]any
		field  string
		passes bool
	}
	cases := []tc{
		// required
		{"required pass", "required", nil, map[string]any{"x": "hi"}, "x", true},
		{"required fail empty string", "required", nil, map[string]any{"x": ""}, "x", false},
		{"required fail nil", "required", nil, map[string]any{}, "x", false},

		// email
		{"email pass", "email", nil, map[string]any{"x": "a@b.c"}, "x", true},
		{"email fail", "email", nil, map[string]any{"x": "not-email"}, "x", false},
		{"email skip when empty", "email", nil, map[string]any{"x": ""}, "x", true},

		// url
		{"url pass", "url", nil, map[string]any{"x": "https://example.com"}, "x", true},
		{"url fail no host", "url", nil, map[string]any{"x": "not a url"}, "x", false},

		// uuid
		{"uuid pass", "uuid", nil, map[string]any{"x": "00000000-0000-0000-0000-000000000001"}, "x", true},
		{"uuid fail", "uuid", nil, map[string]any{"x": "abc"}, "x", false},

		// alpha / alphanum / numeric
		{"alpha pass", "alpha", nil, map[string]any{"x": "Foo"}, "x", true},
		{"alpha fail digit", "alpha", nil, map[string]any{"x": "Foo1"}, "x", false},
		{"alphanum pass", "alphanum", nil, map[string]any{"x": "Foo1"}, "x", true},
		{"alphanum fail symbol", "alphanum", nil, map[string]any{"x": "Foo!"}, "x", false},
		{"numeric pass int", "numeric", nil, map[string]any{"x": 42}, "x", true},
		{"numeric pass string", "numeric", nil, map[string]any{"x": "1.5"}, "x", true},
		{"numeric fail", "numeric", nil, map[string]any{"x": "abc"}, "x", false},

		// gt/gte/lt/lte
		{"gt pass", "gt", []string{"3"}, map[string]any{"x": 5}, "x", true},
		{"gt fail equal", "gt", []string{"5"}, map[string]any{"x": 5}, "x", false},
		{"gte pass equal", "gte", []string{"5"}, map[string]any{"x": 5}, "x", true},
		{"lt pass", "lt", []string{"5"}, map[string]any{"x": 3}, "x", true},
		{"lte pass equal", "lte", []string{"5"}, map[string]any{"x": 5}, "x", true},

		// min/max/len on strings
		{"min string pass", "min", []string{"3"}, map[string]any{"x": "abcd"}, "x", true},
		{"min string fail", "min", []string{"3"}, map[string]any{"x": "ab"}, "x", false},
		{"max string fail", "max", []string{"3"}, map[string]any{"x": "abcd"}, "x", false},
		{"len string pass", "len", []string{"3"}, map[string]any{"x": "abc"}, "x", true},
		{"len string fail", "len", []string{"3"}, map[string]any{"x": "ab"}, "x", false},

		// min on numbers
		{"min number pass", "min", []string{"10"}, map[string]any{"x": 15}, "x", true},
		{"min number fail", "min", []string{"10"}, map[string]any{"x": 5}, "x", false},

		// oneof
		{"oneof pass", "oneof", []string{"a", "b", "c"}, map[string]any{"x": "b"}, "x", true},
		{"oneof fail", "oneof", []string{"a", "b"}, map[string]any{"x": "c"}, "x", false},

		// contains / startswith / endswith
		{"contains pass", "contains", []string{"foo"}, map[string]any{"x": "barfoobaz"}, "x", true},
		{"contains fail", "contains", []string{"foo"}, map[string]any{"x": "bar"}, "x", false},
		{"startswith pass", "startswith", []string{"foo"}, map[string]any{"x": "foobar"}, "x", true},
		{"endswith pass", "endswith", []string{"bar"}, map[string]any{"x": "foobar"}, "x", true},

		// regexp
		{"regexp pass", "regexp", []string{"^[a-z]+$"}, map[string]any{"x": "hello"}, "x", true},
		{"regexp fail", "regexp", []string{"^[a-z]+$"}, map[string]any{"x": "Hello"}, "x", false},

		// required_if
		{"required_if other matches pass", "required_if", []string{"kind", "pro"}, map[string]any{"x": "ok", "kind": "pro"}, "x", true},
		{"required_if other matches fail", "required_if", []string{"kind", "pro"}, map[string]any{"kind": "pro"}, "x", false},
		{"required_if other differs skip", "required_if", []string{"kind", "pro"}, map[string]any{"kind": "free"}, "x", true},

		// required_with
		{"required_with companion present and self present", "required_with", []string{"a"}, map[string]any{"x": "v", "a": "set"}, "x", true},
		{"required_with companion present and self missing", "required_with", []string{"a"}, map[string]any{"a": "set"}, "x", false},
		{"required_with companion absent", "required_with", []string{"a"}, map[string]any{}, "x", true},

		// eqfield / nefield
		{"eqfield pass", "eqfield", []string{"y"}, map[string]any{"x": "v", "y": "v"}, "x", true},
		{"eqfield fail", "eqfield", []string{"y"}, map[string]any{"x": "v", "y": "w"}, "x", false},
		{"nefield pass", "nefield", []string{"y"}, map[string]any{"x": "v", "y": "w"}, "x", true},

		// gtfield / ltfield
		{"gtfield pass", "gtfield", []string{"y"}, map[string]any{"x": 5, "y": 3}, "x", true},
		{"gtfield fail", "gtfield", []string{"y"}, map[string]any{"x": 1, "y": 3}, "x", false},
		{"ltfield pass", "ltfield", []string{"y"}, map[string]any{"x": 1, "y": 3}, "x", true},

		// before / after — strict
		{"before date pass", "before", []string{"2026-05-28"}, map[string]any{"x": "2026-05-27"}, "x", true},
		{"before date fail equal", "before", []string{"2026-05-28"}, map[string]any{"x": "2026-05-28"}, "x", false},
		{"after date pass", "after", []string{"2026-05-28"}, map[string]any{"x": "2026-05-29"}, "x", true},
		{"after date fail before", "after", []string{"2026-05-28"}, map[string]any{"x": "2026-05-27"}, "x", false},
		{"before time pass", "before", []string{"09:00:00"}, map[string]any{"x": "08:30:00"}, "x", true},
		{"after time pass", "after", []string{"09:00:00"}, map[string]any{"x": "09:30:00"}, "x", true},

		// mindate / maxdate — inclusive
		{"mindate pass equal", "mindate", []string{"2026-05-28"}, map[string]any{"x": "2026-05-28"}, "x", true},
		{"mindate fail before", "mindate", []string{"2026-05-28"}, map[string]any{"x": "2026-05-27"}, "x", false},
		{"maxdate pass equal", "maxdate", []string{"2026-05-28"}, map[string]any{"x": "2026-05-28"}, "x", true},
		{"maxdate fail after", "maxdate", []string{"2026-05-28"}, map[string]any{"x": "2026-05-29"}, "x", false},

		// disablepast / disablefuture — relative to now (stable via
		// far-past / far-future values; the value's own kind decides
		// the precision of the comparison).
		{"disablepast pass far future", "disablepast", nil, map[string]any{"x": "9999-12-31"}, "x", true},
		{"disablepast fail far past", "disablepast", nil, map[string]any{"x": "1970-01-01"}, "x", false},
		{"disablefuture pass far past", "disablefuture", nil, map[string]any{"x": "1970-01-01"}, "x", true},
		{"disablefuture fail far future", "disablefuture", nil, map[string]any{"x": "9999-12-31"}, "x", false},
		{"disablepast pass far future ts", "disablepast", nil, map[string]any{"x": "9999-12-31T00:00:00Z"}, "x", true},
		{"disablefuture pass far past ts", "disablefuture", nil, map[string]any{"x": "1970-01-01T00:00:00Z"}, "x", true},

		// Cross-field date comparisons (e.g. end_date afterfield start_date)
		{"beforefield pass", "beforefield", []string{"y"},
			map[string]any{"x": "2026-05-01", "y": "2026-05-10"}, "x", true},
		{"beforefield fail", "beforefield", []string{"y"},
			map[string]any{"x": "2026-05-10", "y": "2026-05-01"}, "x", false},
		{"afterfield pass", "afterfield", []string{"y"},
			map[string]any{"x": "2026-05-10", "y": "2026-05-01"}, "x", true},
		{"afterfield skip when sibling missing", "afterfield", []string{"y"},
			map[string]any{"x": "2026-05-10"}, "x", true},

		// Bad argument literal — surfaces as a coding-style error
		// (non-*Error return) so the request fails fast rather than
		// silently passing a typo'd date.
		{"before bad arg", "before", []string{"yesterday"},
			map[string]any{"x": "2026-05-28"}, "x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ApplyRule(c.field, c.rule, c.args, c.input)
			if c.passes && err != nil {
				t.Errorf("expected pass, got error: %v", err)
			}
			if !c.passes && err == nil {
				t.Errorf("expected fail, got no error")
			}
		})
	}
}

func TestUnknownRuleSurfacesAsCodingError(t *testing.T) {
	err := ApplyRule("x", "nonexistent_rule", nil, map[string]any{"x": "v"})
	if err == nil {
		t.Fatal("expected error for unknown rule")
	}
	if _, isField := err.(*Error); isField {
		t.Errorf("unknown-rule errors should NOT be *Error (field-level), got %T", err)
	}
}

package workflow

// Regression: every operator's shipped behavior, pinned.
//
// v2 case-fold event: comparisons now fold case (except regex, whose
// pattern carries its own case). The two assertions that pinned
// case-sensitivity were updated to pin folding instead — the single
// deliberate behavior change of the unification, reviewed and approved
// with the differential verdicts, not a silent edit.
//
// v1 removal event: the legacy envelope no longer parses or evaluates.
// All fixtures below are v2; any v1 string reaching Eval denies as an
// unknown version.

import (
	"strings"
	"testing"
)

func TestRegression_EqNe(t *testing.T) {
	ctx := Context{Ticket: map[string]any{"component": "glimmer/inputs/alert"}}
	if r := Eval(`v2:{"op":"eq","ref":"ticket.component","val":"glimmer/inputs/alert"}`, ctx); !r.Allowed {
		t.Fatalf("eq same: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"eq","ref":"ticket.component","val":"other"}`, ctx); r.Allowed {
		t.Fatal("eq different must deny")
	}
	if r := Eval(`v2:{"op":"ne","ref":"ticket.component","val":"other"}`, ctx); !r.Allowed {
		t.Fatalf("ne different: %q", r.Message)
	}
	// Case-insensitive since the v2 unification: normalization folds case.
	if r := Eval(`v2:{"op":"eq","ref":"ticket.component","val":"GLIMMER/INPUTS/ALERT"}`, ctx); !r.Allowed {
		t.Fatalf("eq must fold case: %q", r.Message)
	}
}

func TestRegression_EmptyNotEmpty(t *testing.T) {
	if r := Eval(`v2:{"op":"empty","ref":"ticket.test_ref"}`, Context{Ticket: map[string]any{}}); !r.Allowed {
		t.Fatalf("missing is empty: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"empty","ref":"ticket.test_ref"}`, Context{Ticket: map[string]any{"test_ref": "  "}}); !r.Allowed {
		t.Fatal("whitespace-only is empty")
	}
	if r := Eval(`v2:{"op":"not_empty","ref":"ticket.test_ref"}`, Context{Ticket: map[string]any{"test_ref": "x"}}); !r.Allowed {
		t.Fatalf("set: %q", r.Message)
	}
}

func TestRegression_InNotIn(t *testing.T) {
	ctx := Context{Ticket: map[string]any{"source": "conformance"}}
	g := `v2:{"op":"in","ref":"ticket.source","val":["conformance","visual"]}`
	if r := Eval(g, ctx); !r.Allowed {
		t.Fatalf("in: %q", r.Message)
	}
	g2 := `v2:{"op":"not_in","ref":"ticket.source","val":["human"]}`
	if r := Eval(g2, ctx); !r.Allowed {
		t.Fatalf("not_in: %q", r.Message)
	}
	// Scalar val behaves as a one-element set.
	g3 := `v2:{"op":"in","ref":"ticket.source","val":"conformance"}`
	if r := Eval(g3, ctx); !r.Allowed {
		t.Fatalf("scalar in: %q", r.Message)
	}
}

func TestRegression_ContainsRegex(t *testing.T) {
	ctx := Context{Ticket: map[string]any{"title": "Slider handle is too small"}}
	if r := Eval(`v2:{"op":"contains","ref":"ticket.title","val":"too small"}`, ctx); !r.Allowed {
		t.Fatalf("contains: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"contains","ref":"ticket.title","val":"Too Small"}`, ctx); !r.Allowed {
		t.Fatalf("contains must fold case: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"regex","ref":"ticket.title","val":"^Slider.*small$"}`, ctx); !r.Allowed {
		t.Fatalf("regex: %q", r.Message)
	}
}

func TestRegression_NumericCompare(t *testing.T) {
	ctx := Context{Data: map[string]any{"score": "5"}}
	for _, tc := range []struct{ op, val string }{
		{"gt", "4"}, {"gte", "5"}, {"lt", "6"}, {"lte", "5"},
	} {
		g := `v2:{"op":"` + tc.op + `","ref":"data.score","val":"` + tc.val + `"}`
		if r := Eval(g, ctx); !r.Allowed {
			t.Fatalf("%s %s: %q", tc.op, tc.val, r.Message)
		}
	}
	if r := Eval(`v2:{"op":"gt","ref":"data.score","val":"5"}`, ctx); r.Allowed {
		t.Fatal("5 > 5 must deny")
	}
	// Non-numeric denies fail-closed, never panics.
	if r := Eval(`v2:{"op":"gt","ref":"data.score","val":"abc"}`, ctx); r.Allowed {
		t.Fatal("non-numeric compare must deny")
	}
}

func TestRegression_Dates(t *testing.T) {
	ctx := Context{Data: map[string]any{"due": "2026-09-01"}}
	if r := Eval(`v2:{"op":"before","ref":"data.due","val":"2026-10-01"}`, ctx); !r.Allowed {
		t.Fatalf("before: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"after","ref":"data.due","val":"2026-10-01"}`, ctx); r.Allowed {
		t.Fatal("after a later date must deny")
	}
	if r := Eval(`v2:{"op":"before","ref":"data.due","val":"not-a-date"}`, ctx); r.Allowed {
		t.Fatal("bad date must deny")
	}
}

func TestRegression_NotAndOrMessages(t *testing.T) {
	ctx := Context{Ticket: map[string]any{"a": "1"}}
	// First failing branch's message wins for and.
	g := `v2:{"op":"and","args":[
		{"op":"eq","ref":"ticket.a","val":"1"},
		{"op":"eq","ref":"ticket.b","val":"2","msg":"b must be 2"}]}`
	if r := Eval(g, ctx); r.Allowed || !strings.Contains(r.Message, "b must be 2") {
		t.Fatalf("and message = %q", r.Message)
	}
	// or without custom msg gets the fallback.
	g2 := `v2:{"op":"or","args":[
		{"op":"eq","ref":"ticket.a","val":"x"},
		{"op":"eq","ref":"ticket.b","val":"y"}]}`
	if r := Eval(g2, ctx); r.Allowed || r.Message == "" {
		t.Fatalf("or must deny with a message, got %+v", r)
	}
	// not inverts.
	if r := Eval(`v2:{"op":"not","arg":{"op":"eq","ref":"ticket.a","val":"zzz"}}`, ctx); !r.Allowed {
		t.Fatalf("not: %q", r.Message)
	}
}

func TestRegression_DataNestedPaths(t *testing.T) {
	ctx := Context{Data: map[string]any{"fix": map[string]any{"sha": "abc"}}}
	if r := Eval(`v2:{"op":"eq","ref":"data.fix.sha","val":"abc"}`, ctx); !r.Allowed {
		t.Fatalf("nested: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"not_empty","ref":"data.fix.missing"}`, ctx); r.Allowed {
		t.Fatal("missing nested path must deny not_empty")
	}
}

func TestRegression_ActorRefs(t *testing.T) {
	ctx := Context{Actor: Actor{Kind: "plugin", ID: "p1", Email: "plugin-mci@localhost"}}
	if r := Eval(`v2:{"op":"eq","ref":"actor.kind","val":"plugin"}`, ctx); !r.Allowed {
		t.Fatalf("actor.kind: %q", r.Message)
	}
	if r := Eval(`v2:{"op":"eq","ref":"actor.email","val":"plugin-mci@localhost"}`, ctx); !r.Allowed {
		t.Fatalf("actor.email: %q", r.Message)
	}
}

func TestRegression_ParseCanonicalizes(t *testing.T) {
	a, err := ParseGuard(`v2: { "op" : "eq" , "ref" : "ticket.a" , "val" : "1" }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	b, err := ParseGuard(a)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if a != b {
		t.Fatalf("not idempotent:\n%s\n%s", a, b)
	}
}

func TestRegression_LinksBlockedByDerived(t *testing.T) {
	// A `links.blocked_by` guard is satisfied by an inward `blocks` edge:
	// LinkCounts folds the outward blocks edge into the inward ref.
	edges := []Edge{
		{FromTicketID: "blocker", ToTicketID: "blocked", Kind: "blocks"},
	}
	ctx := Context{Ticket: map[string]any{"id": "blocked"}, Links: LinkCounts("blocked", edges)}
	g := `v2:{"op":"gte","ref":"links.blocked_by","val":"1"}`
	if r := Eval(g, ctx); !r.Allowed {
		t.Fatalf("inward blocks must satisfy links.blocked_by: %q", r.Message)
	}
	ctx2 := Context{Ticket: map[string]any{"id": "blocker"}, Links: LinkCounts("blocker", edges)}
	if r := Eval(g, ctx2); r.Allowed {
		t.Fatal("outward blocks must not satisfy links.blocked_by")
	}
}

func TestRegression_FieldToField(t *testing.T) {
	eq := `v3:{"op":"eq","ref":"ticket.assigneeId","val_ref":"actor.id"}`
	same := Context{Ticket: map[string]any{"assigneeId": "u-1"}, Actor: Actor{ID: "u-1"}}
	if r := Eval(eq, same); !r.Allowed {
		t.Fatalf("eq same: %q", r.Message)
	}
	differ := Context{Ticket: map[string]any{"assigneeId": "u-1"}, Actor: Actor{ID: "u-2"}}
	if r := Eval(eq, differ); r.Allowed {
		t.Fatal("eq different must deny")
	}
	noAssignee := Context{Ticket: map[string]any{}, Actor: Actor{ID: "u-1"}}
	if r := Eval(eq, noAssignee); r.Allowed {
		t.Fatal("eq with no assignee must deny")
	}
	noActor := Context{Ticket: map[string]any{"assigneeId": "u-1"}}
	if r := Eval(eq, noActor); r.Allowed {
		t.Fatal("eq with empty actor id must deny")
	}

	ne := `v3:{"op":"ne","ref":"ticket.assigneeId","val_ref":"actor.id"}`
	if r := Eval(ne, differ); !r.Allowed {
		t.Fatalf("ne different: %q", r.Message)
	}
	for name, ctx := range map[string]Context{
		"no assignee": noAssignee,
		"empty actor": noActor,
	} {
		if r := Eval(ne, ctx); r.Allowed {
			t.Fatalf("ne with %s must deny", name)
		}
	}

	canonical, err := ParseGuard(eq)
	if err != nil {
		t.Fatalf("parse field comparison: %v", err)
	}
	if !strings.HasPrefix(canonical, "v3:") {
		t.Fatalf("field comparison canonical = %q, want v3: prefix", canonical)
	}
	again, err := ParseGuard(canonical)
	if err != nil {
		t.Fatalf("reparse canonical: %v", err)
	}
	if again != canonical {
		t.Fatalf("not idempotent:\n%s\n%s", canonical, again)
	}
	if _, err := ParseGuard(`v3:{"op":"eq","ref":"ticket.assigneeId","val_ref":"nope.x"}`); err == nil || !strings.Contains(err.Error(), "nope.x") {
		t.Fatalf("unknown right ref error = %v, want one naming nope.x", err)
	}
}

package schema_test

import (
	"testing"

	"example.com/omni/gen/parser"
	"example.com/omni/workflow"
)

// TestTicketLinks_EnumMatchesWorkflow pins the single-vocabulary
// invariant: the TicketLinks.kind DSL enum equals workflow.LinkKinds.
// Only relates_to is symmetric; blocked_by is derived, never stored.
func TestTicketLinks_EnumMatchesWorkflow(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}
	tbl, ok := s.Tables["TicketLinks"]
	if !ok {
		t.Fatal("no TicketLinks table in the schema")
	}
	f := tbl.FieldsByName["kind"]
	if f == nil {
		t.Fatal("TicketLinks has no kind column")
	}
	if f.Type.Base != "enum" {
		t.Fatalf("TicketLinks.kind base = %q, want enum", f.Type.Base)
	}
	want := map[string]bool{}
	for _, k := range workflow.LinkKinds {
		want[k.Kind] = true
	}
	if len(f.Type.EnumValues) != len(want) {
		t.Errorf("TicketLinks.kind enum = %q, want %d values matching workflow.LinkKinds", f.Type.EnumValues, len(want))
	}
	for _, v := range f.Type.EnumValues {
		if !want[v] {
			t.Errorf("TicketLinks.kind value %q not in workflow.LinkKinds", v)
		}
		if v == "blocked_by" {
			t.Error("TicketLinks.kind must not store blocked_by — it is a derived inward ref")
		}
	}
	for k := range want {
		found := false
		for _, v := range f.Type.EnumValues {
			if v == k {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("workflow kind %q missing from TicketLinks.kind enum", k)
		}
	}
	// Composite unique (from, to, kind).
	found := false
	for _, u := range tbl.Directives.CompositeUniques {
		if len(u) == 3 && u[0] == "from_ticket_id" && u[1] == "to_ticket_id" && u[2] == "kind" {
			found = true
		}
	}
	if !found {
		t.Error("TicketLinks missing @unique(from_ticket_id, to_ticket_id, kind)")
	}
	// Self-link check.
	from := tbl.FieldsByName["from_ticket_id"]
	if from == nil || from.Check == "" {
		t.Error("TicketLinks.from_ticket_id must carry check(from_ticket_id <> to_ticket_id)")
	}
}

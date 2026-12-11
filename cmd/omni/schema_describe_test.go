package main

import (
	"testing"

	"example.com/omni/internal/schemaops"
)

// TestDescribeIR_TicketKindExposesAnchorColumns verifies that /schema/describe
// expands ticket-kind tables so a kind (Bugs) describes the shared Tickets
// anchor's columns — notably the state_id FK to WorkflowStates — alongside its
// own extension columns. Without expansion, binding tools (garnish) never see
// the state relation and can't offer an editable state dropdown for a kind
// ticket. The plain anchor table keeps working either way.
func TestDescribeIR_TicketKindExposesAnchorColumns(t *testing.T) {
	const dsl = `
table WorkflowStates {
  id   uuid pk default(gen_random_uuid())
  name text filter sort
}

table Tickets {
  id        uuid  pk default(gen_random_uuid())
  kind      text      filter sort default('ticket')
  path      ltree     filter sort
  parent_id uuid  ?   ->Tickets.id       filter
  title     text      filter sort
  state_id  uuid  ?   ->WorkflowStates.id filter
}

ticket Bugs {
  severity enum(low,medium,high,critical) filter
}
`
	s, err := schemaops.Parse([]byte(dsl))
	if err != nil {
		t.Fatalf("parse DSL: %v", err)
	}
	resp := describeIR(s)

	var bugs *TableDesc
	for i := range resp.Tables {
		if resp.Tables[i].Name == "Bugs" {
			bugs = &resp.Tables[i]
		}
	}
	if bugs == nil {
		t.Fatal("describe has no Bugs table")
	}
	if !bugs.IsTicket {
		t.Error("Bugs should stay marked IsTicket after expansion")
	}

	var stateFK *FKRef
	var hasTitle, hasSeverity bool
	for _, f := range bugs.Fields {
		switch f.Name {
		case "state_id":
			stateFK = f.FK
		case "title":
			hasTitle = true
		case "severity":
			hasSeverity = true
		}
	}
	if stateFK == nil {
		t.Fatal("Bugs.state_id is absent — anchor columns were not expanded into the kind")
	}
	if stateFK.Table != "WorkflowStates" {
		t.Errorf("Bugs.state_id FK table = %q, want %q", stateFK.Table, "WorkflowStates")
	}
	if !hasTitle {
		t.Error("expansion should merge the anchor's title column into Bugs")
	}
	if !hasSeverity {
		t.Error("Bugs should keep its own severity extension column")
	}
}

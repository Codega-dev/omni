//go:build integration

package migration

import (
	"context"
	"testing"
)

// TestIntegration_TicketExtensionRoundTrip: a ticket block's physical
// extension table (`_data` suffix, pk=fk CASCADE) plus its read view
// applies cleanly and re-plans to a no-op — the view is invisible to
// introspection and the CASCADE action converges.
func TestIntegration_TicketExtensionRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Tickets {
  id        uuid  pk default(gen_random_uuid())
  kind      text      filter default('ticket')
  path      ltree     filter sort
  parent_id uuid  ?   ->Tickets.id  filter
  title     text      filter sort
}

ticket Requirements {
  origin   enum(authored, extracted, inherited)  filter default('authored')
  test_ref text ?  filter
}
`
	applyDSL(t, conn, dsl)
	s := mustParseIR(t, dsl)
	if sql := GenerateTicketViewDDL(s); sql != "" {
		if _, err := conn.Exec(context.Background(), sql); err != nil {
			t.Fatalf("view DDL: %v", err)
		}
	}
	assertRoundTrip(t, conn, dsl)

	// The physical table took the _data name; the bare name is the view.
	var relkind string
	if err := conn.QueryRow(context.Background(),
		`SELECT relkind::text FROM pg_class WHERE relname = 'requirements'`).Scan(&relkind); err != nil {
		t.Fatalf("view relkind: %v", err)
	}
	if relkind != "v" {
		t.Errorf("requirements relkind = %q, want view", relkind)
	}
	var delType string
	if err := conn.QueryRow(context.Background(),
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'requirements_data_id_fkey'`).Scan(&delType); err != nil {
		t.Fatalf("extension fk: %v", err)
	}
	if delType != "c" {
		t.Errorf("extension FK confdeltype = %q, want c (CASCADE)", delType)
	}
}

// TestIntegration_CrossColumnCheckConverges: the WorkflowStates re-key
// shape — a nullable FK pair with an exactly-one-of check spanning both
// columns — must re-plan to a no-op, or every boot would report phantom
// check drift.
func TestIntegration_CrossColumnCheckConverges(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Templates {
  id uuid pk default(gen_random_uuid())
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  template_id uuid ?  ->Templates.id  filter
  kind        text ?  filter check((template_id is null) <> (kind is null))
  name        text     filter
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

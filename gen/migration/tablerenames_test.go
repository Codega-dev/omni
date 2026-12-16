package migration

import (
	"strings"
	"testing"
)

func TestTableRenameOps_PlainTableEmitsAndRewrites(t *testing.T) {
	oldDSL := `
table DevPlans {
  id    uuid pk default(gen_random_uuid())
  title text filter
}
`
	newDSL := `
table Epics {
  id    uuid pk default(gen_random_uuid())
  title text filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("ops = %d, want 3 (table, pkey, index):\n%s", len(ops), opSummary(ops))
	}
	rt, ok := ops[0].(RenameTable)
	if !ok {
		t.Fatalf("ops[0] = %T, want RenameTable", ops[0])
	}
	if rt.From != "devplans" || rt.To != "epics" {
		t.Errorf("rename = %+v, want devplans → epics", rt)
	}
	rc, ok := ops[1].(RenameConstraint)
	if !ok || rc.From != "devplans_pkey" || rc.To != "epics_pkey" {
		t.Errorf("ops[1] = %+v, want constraint devplans_pkey → epics_pkey", ops[1])
	}
	ri, ok := ops[2].(RenameIndex)
	if !ok || ri.From != "devplans_title_idx" || ri.To != "epics_title_idx" {
		t.Errorf("ops[2] = %+v, want index devplans_title_idx → epics_title_idx", ops[2])
	}
	for _, op := range ops {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
	}
	// The rewritten current must diff clean against the desired
	// schema: the rename plans as renames, never drop+create.
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
	// The rename is declared, never inferred: without the directive
	// the same shape diffs as drop+create behind the destructive gate.
	if diff := Diff(desired, current); len(diff) == 0 {
		t.Fatal("expected drop+create without the directive, got empty diff")
	}
}

func TestTableRenameOps_TicketKindRenamesDataAndDropsView(t *testing.T) {
	oldDSL := `
table Tickets {
  id   uuid pk default(gen_random_uuid())
  kind text filter sort default('ticket')
}

ticket DevPlans {
  severity enum(low,high) ? filter
}
`
	newDSL := `
table Tickets {
  id   uuid pk default(gen_random_uuid())
  kind text filter sort default('ticket')
}

ticket Epics {
  severity enum(low,high) ? filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawTable, sawView, sawPkey, sawFkey, sawEnum, sawIdx bool
	for _, op := range ops {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
		switch v := op.(type) {
		case RenameTable:
			sawTable = v.From == "devplans_data" && v.To == "epics_data"
			if v.SQL() != `ALTER TABLE "devplans_data" RENAME TO "epics_data"` {
				t.Errorf("RenameTable SQL = %q", v.SQL())
			}
		case DropView:
			sawView = v.Name == "devplans"
			if v.SQL() != `DROP VIEW IF EXISTS "devplans"` {
				t.Errorf("DropView SQL = %q", v.SQL())
			}
		case RenameConstraint:
			switch {
			case v.From == "devplans_data_pkey" && v.To == "epics_data_pkey":
				sawPkey = true
			case v.From == "devplans_data_id_fkey" && v.To == "epics_data_id_fkey":
				sawFkey = true
			case v.From == "devplans_data_severity_enum" && v.To == "epics_data_severity_enum":
				sawEnum = true
			}
		case RenameIndex:
			sawIdx = v.From == "devplans_data_severity_idx" && v.To == "epics_data_severity_idx"
		}
	}
	if !sawTable {
		t.Error("missing RenameTable devplans_data → epics_data")
	}
	if !sawView {
		t.Error("missing DropView devplans (the old kind's read view)")
	}
	if !sawPkey {
		t.Error("missing primary key rename")
	}
	if !sawFkey {
		t.Error("missing anchor foreign key rename")
	}
	if !sawEnum {
		t.Error("missing enum check rename")
	}
	if !sawIdx {
		t.Error("missing severity index rename")
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}

func TestTableRenameOps_RewritesFKReferences(t *testing.T) {
	oldDSL := `
table Widgets {
  id uuid pk default(gen_random_uuid())
}

table Gadgets {
  id        uuid pk default(gen_random_uuid())
  widget_id uuid ->Widgets.id
}
`
	newDSL := `
table Thingamajigs {
  id uuid pk default(gen_random_uuid())
}

table Gadgets {
  id        uuid pk default(gen_random_uuid())
  widget_id uuid ->Thingamajigs.id
}

rename Thingamajigs {
  table Widgets
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawTable bool
	for _, op := range ops {
		if rt, ok := op.(RenameTable); ok {
			sawTable = rt.From == "widgets" && rt.To == "thingamajigs"
		}
	}
	if !sawTable {
		t.Error("missing RenameTable widgets → thingamajigs")
	}
	gadgets := rewritten.FindTable("gadgets")
	if gadgets == nil {
		t.Fatal("gadgets table missing from rewritten schema")
	}
	if len(gadgets.ForeignKeys) != 1 {
		t.Fatalf("gadgets FKs = %d, want 1", len(gadgets.ForeignKeys))
	}
	if got := gadgets.ForeignKeys[0].RefTable; got != "thingamajigs" {
		t.Errorf("FK RefTable = %q, want thingamajigs", got)
	}
	// Without the RefTable rewrite the FK would diff as drop+add
	// even though PG carried it along on the table rename.
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}

func TestTableRenameOps_FreshDatabaseEmitsNothing(t *testing.T) {
	newDSL := `
table Epics {
  id    uuid pk default(gen_random_uuid())
  title text filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	// A fresh database: the desired schema itself, nothing else.
	current := BuildDesired(s)

	ops, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("a fresh database must emit no table-rename ops, got %d:\n%s", len(ops), opSummary(ops))
	}
	if len(rewritten.Tables) != len(current.Tables) {
		t.Errorf("rewritten tables = %d, want %d", len(rewritten.Tables), len(current.Tables))
	}
}

func TestTableRenameOps_ConvergedEmitsNothing(t *testing.T) {
	// The rename already happened: the new name exists, the old is
	// gone. The same schema must plan no ops for it — the directive
	// is a standing fact, not a migration step.
	newDSL := `
table Epics {
  id    uuid pk default(gen_random_uuid())
  title text filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	current := BuildDesired(s)

	ops, _, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("a converged database must emit no table-rename ops, got %d:\n%s", len(ops), opSummary(ops))
	}
}

func TestTableRenameOps_AmbiguousOldName(t *testing.T) {
	oldDSL := `
table Tickets {
  id   uuid pk default(gen_random_uuid())
  kind text filter sort default('ticket')
}

ticket DevPlans {
  severity enum(low,high) ? filter
}
`
	newDSL := `
table Tickets {
  id   uuid pk default(gen_random_uuid())
  kind text filter sort default('ticket')
}

ticket Epics {
  severity enum(low,high) ? filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	// Both the old `_data` extension table and the bare old name
	// exist: the pre-pass cannot tell which one the rename meant.
	current.Tables = append(current.Tables, Table{Name: "devplans", Columns: []Column{{Name: "id", Type: "uuid"}}})
	sortSchema(&current)

	_, _, err := TableRenameOps(s, current)
	if err == nil {
		t.Fatal("expected an ambiguity error, got nil")
	}
	for _, want := range []string{"devplans", "devplans_data"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err.Error(), want)
		}
	}
}

func TestTableRenameOps_TargetExists(t *testing.T) {
	oldDSL := `
table DevPlans {
  id uuid pk default(gen_random_uuid())
}
`
	newDSL := `
table Epics {
  id uuid pk default(gen_random_uuid())
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	// The rename target is already taken by another table.
	epics := BuildDesired(s).FindTable("epics")
	if epics == nil {
		t.Fatal("desired schema missing epics")
	}
	current.Tables = append(current.Tables, *epics)
	sortSchema(&current)

	_, _, err := TableRenameOps(s, current)
	if err == nil {
		t.Fatal("expected a target-taken error, got nil")
	}
	if !strings.Contains(err.Error(), "epics") {
		t.Errorf("error = %q, want it to name %q", err.Error(), "epics")
	}
}

func TestTableRenameOps_CombinedWithColumnRename(t *testing.T) {
	// One block renames the table AND a column. The table pre-pass
	// must run first so the column pre-pass finds the table under
	// its new physical name; together they plan as renames only.
	oldDSL := `
table DevPlans {
  id    uuid pk default(gen_random_uuid())
  title text filter
}
`
	newDSL := `
table Epics {
  id       uuid pk default(gen_random_uuid())
  headline text filter
}

rename Epics {
  table DevPlans
  column title headline
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	tableOps, afterTables, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	columnOps, rewritten := ColumnRenameOps(s, afterTables)
	ops := append(tableOps, columnOps...)

	var sawTable, sawColumn bool
	for _, op := range ops {
		switch op.(type) {
		case RenameTable:
			sawTable = true
		case RenameColumn:
			sawColumn = true
		}
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
	}
	if !sawTable || !sawColumn {
		t.Errorf("want a table rename and a column rename, got: %v", opSummary(ops))
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}
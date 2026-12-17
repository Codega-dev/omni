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

	ops, _, rewritten, err := TableRenameOps(s, current)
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

	ops, identity, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	// The kind's identity on ticket rows moves with the table:
	// tickets.kind devplans → epics. This schema declares no
	// workflowstates, rolepermissions, savedviews or
	// savedboardlayouts, so no other identity op is emitted.
	if len(identity) != 1 {
		t.Fatalf("identity ops = %d, want 1 (tickets.kind):\n%s", len(identity), opSummary(identity))
	}
	rr, ok := identity[0].(RenameRows)
	if !ok {
		t.Fatalf("identity[0] = %T, want RenameRows", identity[0])
	}
	if rr.Table != "tickets" || rr.Match[0].Column != "kind" ||
		rr.Match[0].Value != "devplans" || rr.Set[0].Value != "epics" {
		t.Errorf("identity op = %+v, want tickets.kind devplans → epics", rr)
	}
	if rr.Destructive() {
		t.Error("identity rename must not be destructive")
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

	ops, _, rewritten, err := TableRenameOps(s, current)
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

	ops, _, rewritten, err := TableRenameOps(s, current)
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

	ops, _, _, err := TableRenameOps(s, current)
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

	_, _, _, err := TableRenameOps(s, current)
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

	_, _, _, err := TableRenameOps(s, current)
	if err == nil {
		t.Fatal("expected a both-exist error, got nil")
	}
	// The error names both tables: the old one and the taken target.
	for _, want := range []string{"devplans", "epics"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err.Error(), want)
		}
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

	tableOps, _, afterTables, err := TableRenameOps(s, current)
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
func TestTableRenameOps_TicketKindIdentityRewrite(t *testing.T) {
	// The kind's identity lives beyond the table: tickets.kind,
	// workflowstates.ticket_kind, rolepermissions.resource, and the
	// free text of saved views and board layouts. All of it moves
	// with the rename, as row UPDATEs that keep every id.
	coreDSL := `
table Tickets {
  id   uuid pk default(gen_random_uuid())
  kind text filter sort default('ticket')
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

table RolePermissions {
  id       uuid pk default(gen_random_uuid())
  resource text    filter
  action   text    filter
}

table SavedViews {
  id   uuid pk default(gen_random_uuid())
  name text filter
}

table SavedBoardLayouts {
  id      uuid pk default(gen_random_uuid())
  scope_key text filter
}
`
	oldDSL := coreDSL + `
ticket DevPlans {
  level int ? filter
}
`
	newDSL := coreDSL + `
ticket Epics {
  stage int ? filter
}

rename Epics {
  table DevPlans
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)

	_, identity, _, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawTickets, sawWorkflow, sawRoles bool
	var sawViews, sawLayouts int
	for _, op := range identity {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
		switch v := op.(type) {
		case RenameRows:
			switch {
			case v.Table == "tickets" && v.Match[0].Column == "kind" &&
				v.Match[0].Value == "devplans" && v.Set[0].Value == "epics":
				sawTickets = true
			case v.Table == "workflowstates" && v.Match[0].Column == "ticket_kind" &&
				v.Match[0].Value == "devplans" && v.Set[0].Value == "epics":
				sawWorkflow = true
			case v.Table == "rolepermissions" && v.Match[0].Column == "resource" &&
				v.Match[0].Value == "devplans" && v.Set[0].Value == "epics":
				sawRoles = true
			default:
				t.Errorf("unexpected row rename %+v", v)
			}
		case RewriteText:
			if v.Replaces == nil || len(v.Replaces) != 3 {
				t.Fatalf("%s: want 3 replacements, got %+v", v.Description(), v.Replaces)
			}
			if v.Replaces[0].From != "DevPlans" || v.Replaces[0].To != "Epics" ||
				v.Replaces[1].From != "devplans" || v.Replaces[1].To != "epics" ||
				v.Replaces[2].From != "devPlans" || v.Replaces[2].To != "epics" {
				t.Errorf("%s: replacements = %+v", v.Description(), v.Replaces)
			}
			switch v.Table {
			case "savedviews":
				if v.Column != "name" && v.Column != "title" && v.Column != "source" {
					t.Errorf("savedviews rewrite on unexpected column %q", v.Column)
				}
				sawViews++
			case "savedboardlayouts":
				if v.Column != "layout" {
					t.Errorf("savedboardlayouts rewrite on unexpected column %q", v.Column)
				}
				sawLayouts++
			default:
				t.Errorf("unexpected text rewrite on %q", v.Table)
			}
		default:
			t.Errorf("unexpected identity op %T: %s", op, op.Description())
		}
	}
	if !sawTickets {
		t.Error("missing tickets.kind devplans → epics rename")
	}
	if !sawWorkflow {
		t.Error("missing workflowstates.ticket_kind devplans → epics rename")
	}
	if !sawRoles {
		t.Error("missing rolepermissions.resource devplans → epics rename")
	}
	if sawViews != 3 {
		t.Errorf("savedviews rewrites = %d, want 3 (name, title, source)", sawViews)
	}
	if sawLayouts != 1 {
		t.Errorf("savedboardlayouts rewrites = %d, want 1 (layout)", sawLayouts)
	}
}

func TestTableRenameOps_SelfReferencingFKKeepsItsName(t *testing.T) {
	// A self-referencing FK on the renamed table: PG carries it
	// along on RENAME, and the desired side already points at the
	// new name, so the pre-pass must rewrite the current RefTable
	// BEFORE pairing constraints — otherwise the FK keeps its old
	// name and Diff emits a destructive drop+add instead of a
	// rename.
	oldDSL := `
table Nodes {
  id        uuid pk default(gen_random_uuid())
  parent_id uuid ? ->Nodes.id
}
`
	newDSL := `
table Leaves {
  id        uuid pk default(gen_random_uuid())
  parent_id uuid ? ->Leaves.id
}

rename Leaves {
  table Nodes
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, _, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawFkey bool
	for _, op := range ops {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
		if rc, ok := op.(RenameConstraint); ok &&
			rc.From == "nodes_parent_id_fkey" && rc.To == "leaves_parent_id_fkey" {
			sawFkey = true
		}
	}
	if !sawFkey {
		t.Errorf("missing the self-referencing FK rename, got:\n%s", opSummary(ops))
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}

func TestTableRenameOps_CrossTableFKRenamesWithItsTarget(t *testing.T) {
	// Tasks (renamed FIRST) carries an FK to Projects (renamed
	// LATER). The RefTable rewrite for every rename must happen
	// before any pairing: at pairing time the FK must already point
	// at the new target name, or it keeps its old name and Diff emits
	// a destructive drop+add instead of a rename.
	oldDSL := `
table Tasks {
  id         uuid pk default(gen_random_uuid())
  project_id uuid ->Projects.id
}

table Projects {
  id uuid pk default(gen_random_uuid())
}
`
	newDSL := `
table Jobs {
  id         uuid pk default(gen_random_uuid())
  project_id uuid ->Epics.id
}

table Epics {
  id uuid pk default(gen_random_uuid())
}

rename Jobs {
  table Tasks
}

rename Epics {
  table Projects
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, _, rewritten, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawTableTasks, sawTableProjects, sawFkey int
	for _, op := range ops {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
		switch v := op.(type) {
		case RenameTable:
			switch {
			case v.From == "tasks" && v.To == "jobs":
				sawTableTasks++
			case v.From == "projects" && v.To == "epics":
				sawTableProjects++
			}
		case RenameConstraint:
			if v.From == "tasks_project_id_fkey" && v.To == "jobs_project_id_fkey" {
				sawFkey++
			}
		}
	}
	if sawTableTasks != 1 || sawTableProjects != 1 {
		t.Errorf("table renames wrong (tasks=%d projects=%d), want one each:\n%s", sawTableTasks, sawTableProjects, opSummary(ops))
	}
	if sawFkey != 1 {
		t.Errorf("missing the cross-table FK rename tasks_project_id_fkey → jobs_project_id_fkey, got:\n%s", opSummary(ops))
	}
	// The rewrite must be order-independent: the same schema with the
	// renames declared in the other order must plan identically.
	sRev := columnRenameIR(t, `
table Jobs {
  id         uuid pk default(gen_random_uuid())
  project_id uuid ->Epics.id
}

table Epics {
  id uuid pk default(gen_random_uuid())
}

rename Epics {
  table Projects
}

rename Jobs {
  table Tasks
}
`)
	opsRev, _, rewrittenRev, err := TableRenameOps(sRev, current)
	if err != nil {
		t.Fatalf("TableRenameOps (reversed): %v", err)
	}
	var sawFkeyRev int
	for _, op := range opsRev {
		if rc, ok := op.(RenameConstraint); ok &&
			rc.From == "tasks_project_id_fkey" && rc.To == "jobs_project_id_fkey" {
			sawFkeyRev++
		}
	}
	if sawFkeyRev != 1 {
		t.Errorf("reversed order must rename the cross-table FK too, got:\n%s", opSummary(opsRev))
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
	if diff := Diff(desired, rewrittenRev); len(diff) != 0 {
		t.Errorf("reversed rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}

func TestTableRenameOps_CombinedColumnRenameMovesIndexAndCheck(t *testing.T) {
	// One block renames the table AND a column the table's index and
	// check sit on. The pairing must compare the current shapes under
	// the names the column will have, so the index and check are
	// PHYSICALLY renamed here — ColumnRenameOps runs after this pass
	// and would otherwise adopt the desired names in the introspected
	// schema only, leaving the database on the stale names and the
	// next plan seeing drop+add drift.
	oldDSL := `
table DevPlans {
  id    uuid pk default(gen_random_uuid())
  level int ? filter check(level >= 0)
}
`
	newDSL := `
table Epics {
  id    uuid pk default(gen_random_uuid())
  stage int ? filter check(stage >= 0)
}

rename Epics {
  table DevPlans
  column level stage
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	tableOps, _, afterTables, err := TableRenameOps(s, current)
	if err != nil {
		t.Fatalf("TableRenameOps: %v", err)
	}
	var sawPk, sawkCheck, sawIdx int
	for _, op := range tableOps {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
		switch v := op.(type) {
		case RenameConstraint:
			switch {
			case v.From == "devplans_pkey" && v.To == "epics_pkey":
				sawPk++
			case v.From == "devplans_level_check" && v.To == "epics_stage_check":
				sawkCheck++
			}
		case RenameIndex:
			if v.From == "devplans_level_idx" && v.To == "epics_stage_idx" {
				sawIdx++
			}
		}
	}
	if sawPk != 1 {
		t.Errorf("missing the PK rename, got:\n%s", opSummary(tableOps))
	}
	if sawkCheck != 1 {
		t.Errorf("missing the check rename devplans_level_check → epics_stage_check, got:\n%s", opSummary(tableOps))
	}
	if sawIdx != 1 {
		t.Errorf("missing the index rename devplans_level_idx → epics_stage_idx, got:\n%s", opSummary(tableOps))
	}
	// The column pre-pass then renames the column itself, and the
	// whole upgrade must diff clean: no drop, no add, no drift.
	columnOps, rewritten := ColumnRenameOps(s, afterTables)
	all := append(tableOps, columnOps...)
	for _, op := range all {
		if op.Destructive() {
			t.Errorf("%s must not be destructive", op.Description())
		}
	}
	var sawColumn bool
	for _, op := range columnOps {
		if rc, ok := op.(RenameColumn); ok && rc.From == "level" && rc.To == "stage" {
			sawColumn = true
		}
	}
	if !sawColumn {
		t.Errorf("missing the column rename, got:\n%s", opSummary(columnOps))
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
}

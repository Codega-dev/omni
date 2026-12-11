package migration

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

func TestRenameRows_SQL(t *testing.T) {
	op := RenameRows{
		Table: "workflowstates",
		Match: []Assignment{
			{Column: "ticket_kind", Value: "labels"},
			{Column: "name", Value: "changes_requested"},
		},
		Set: []Assignment{
			{Column: "name", Value: "malformed"},
			{Column: "category", Value: "dropped"},
			{Column: "state_type", Value: "dropped"},
		},
		Since: "1.1",
	}
	want := `UPDATE "workflowstates" SET "name" = 'malformed', "category" = 'dropped', "state_type" = 'dropped' WHERE "ticket_kind" = 'labels' AND "name" = 'changes_requested'`
	if got := op.SQL(); got != want {
		t.Errorf("SQL =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(op.SQL(), ";") {
		t.Error("SQL must not contain a semicolon (the caller frames statements)")
	}
}

func TestRenameRows_LiteralEscaping(t *testing.T) {
	op := RenameRows{
		Table: "notes",
		Match: []Assignment{{Column: "title", Value: "o'brien"}},
		Set:   []Assignment{{Column: "title", Value: `say "hi"`}},
	}
	want := `UPDATE "notes" SET "title" = 'say "hi"' WHERE "title" = 'o''brien'`
	if got := op.SQL(); got != want {
		t.Errorf("SQL =\n%s\nwant\n%s", got, want)
	}
}

func TestRenameRows_QuotedIdents(t *testing.T) {
	// Identifiers are always quoted, so a column that collides with a
	// reserved word still renders.
	op := RenameRows{
		Table: "select",
		Match: []Assignment{{Column: "user", Value: "x"}},
		Set:   []Assignment{{Column: "user", Value: "y"}},
	}
	want := `UPDATE "select" SET "user" = 'y' WHERE "user" = 'x'`
	if got := op.SQL(); got != want {
		t.Errorf("SQL =\n%s\nwant\n%s", got, want)
	}
}

func TestRenameRows_Description(t *testing.T) {
	op := RenameRows{
		Table: "workflowstates",
		Match: []Assignment{{Column: "ticket_kind", Value: "labels"}, {Column: "name", Value: "changes_requested"}},
		Set:   []Assignment{{Column: "name", Value: "malformed"}},
		Since: "1.1",
	}
	want := "rename rows workflowstates ticket_kind=labels name=changes_requested → name=malformed [since 1.1]"
	if got := op.Description(); got != want {
		t.Errorf("description = %q, want %q", got, want)
	}

	plain := RenameRows{
		Table: "t",
		Match: []Assignment{{Column: "a", Value: "b"}},
		Set:   []Assignment{{Column: "a", Value: "c"}},
	}
	if got, want := plain.Description(), "rename rows t a=b → a=c"; got != want {
		t.Errorf("description without since = %q, want %q", got, want)
	}
}

func TestRenameRows_NotDestructive(t *testing.T) {
	// The directive in reviewed DSL is the authorization and the
	// statement is conditional; forcing --allow-destructive on every
	// apply forever would be the worse posture.
	op := RenameRows{
		Table: "workflowstates",
		Match: []Assignment{{Column: "name", Value: "old"}},
		Set:   []Assignment{{Column: "name", Value: "new"}},
	}
	if op.Destructive() {
		t.Error("RenameRows must not be destructive")
	}
}

func renameTestIR(t *testing.T, dsl string) ir.Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func TestRenameOps_PhysicalNames(t *testing.T) {
	s := renameTestIR(t, `
table Tickets {
  id uuid pk
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?
  name        text
}

ticket Bugs {
  severity text ?
}

rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed
  since "1.1"
}

rename Bugs {
  match severity high
  set   severity critical
}
`)
	ops := RenameOps(s)
	if len(ops) != 2 {
		t.Fatalf("ops = %d, want 2", len(ops))
	}
	first, ok := ops[0].(RenameRows)
	if !ok {
		t.Fatalf("ops[0] = %T, want RenameRows", ops[0])
	}
	if first.Table != "workflowstates" {
		t.Errorf("plain table resolved to %q, want workflowstates", first.Table)
	}
	if first.Since != "1.1" {
		t.Errorf("since = %q, want 1.1", first.Since)
	}
	second, ok := ops[1].(RenameRows)
	if !ok {
		t.Fatalf("ops[1] = %T, want RenameRows", ops[1])
	}
	// Ticket kinds address their physical extension tables.
	if second.Table != "bugs_data" {
		t.Errorf("ticket kind resolved to %q, want bugs_data", second.Table)
	}
}

func TestRenameOps_Empty(t *testing.T) {
	s := renameTestIR(t, `
table T {
  id uuid pk
}
`)
	if ops := RenameOps(s); len(ops) != 0 {
		t.Errorf("schema without renames produced %d ops", len(ops))
	}
}

func TestRenameOps_ParseToPlanShape(t *testing.T) {
	// The full journey from DSL text to executable op: parse, resolve,
	// render. This is the shape the labels directive must take.
	s := renameTestIR(t, `
table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?
  name        text
  category    text
  state_type  text ?
}

rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped state_type dropped
  since "1.1"
}
`)
	ops := RenameOps(s)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	want := `UPDATE "workflowstates" SET "name" = 'malformed', "category" = 'dropped', "state_type" = 'dropped' WHERE "ticket_kind" = 'labels' AND "name" = 'changes_requested'`
	if got := ops[0].SQL(); got != want {
		t.Errorf("SQL =\n%s\nwant\n%s", got, want)
	}
}

func TestRenameOps_ColumnOnlyEmitsNoRowRename(t *testing.T) {
	s := renameTestIR(t, `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}

rename Tickets {
  column reporter_id owner_user_id
}
`)
	if ops := RenameOps(s); len(ops) != 0 {
		t.Errorf("column-only block must emit no RenameRows, got %d", len(ops))
	}
}

func columnRenameIR(t *testing.T, dsl string) ir.Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func TestColumnRenameOps_EmitsAndRewrites(t *testing.T) {
	newDSL := `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}

rename Tickets {
  column reporter_id owner_user_id
}
`
	oldDSL := `
table Tickets {
  id          uuid pk default(gen_random_uuid())
  reporter_id uuid ?
  title       text
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)

	ops, rewritten := ColumnRenameOps(s, current)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	rc, ok := ops[0].(RenameColumn)
	if !ok {
		t.Fatalf("ops[0] = %T, want RenameColumn", ops[0])
	}
	if rc.Table != "tickets" || rc.From != "reporter_id" || rc.To != "owner_user_id" {
		t.Errorf("rename = %+v, want tickets.reporter_id → owner_user_id", rc)
	}
	if rc.Destructive() {
		t.Error("RenameColumn must not be destructive")
	}
	// The rewritten current must no longer diff on that column.
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("rewritten current still diffs (%d ops): %v", len(diff), opSummary(diff))
	}
	// Without the directive the same shape diffs as drop+add behind
	// the destructive gate — detection is declared, never inferred.
	if diff := Diff(desired, current); len(diff) == 0 {
		t.Fatal("expected drop+add without the directive, got empty diff")
	}
	var sawDrop, sawAdd bool
	for _, op := range Diff(desired, current) {
		if _, ok := op.(DropColumn); ok {
			sawDrop = true
		}
		if _, ok := op.(AddColumn); ok {
			sawAdd = true
		}
	}
	if !sawDrop || !sawAdd {
		t.Errorf("want drop+add without directive, got: %v", opSummary(Diff(desired, current)))
	}
}

func TestColumnRenameOps_ConvergedNoOp(t *testing.T) {
	dsl := `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}

rename Tickets {
  column reporter_id owner_user_id
}
`
	s := columnRenameIR(t, dsl)
	// Current already has the new column (converged).
	current := BuildDesired(s)
	ops, rewritten := ColumnRenameOps(s, current)
	if len(ops) != 0 {
		t.Errorf("converged schema must emit no ops, got %v", opSummary(ops))
	}
	if diff := Diff(BuildDesired(s), rewritten); len(diff) != 0 {
		t.Errorf("converged rewrite must not diff, got %v", opSummary(diff))
	}
	// A table that never had the old column (fresh shape without it)
	// also emits nothing.
	freshDSL := `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}
`
	fresh := columnRenameIR(t, freshDSL)
	_ = fresh
	// current lacking From entirely: drop the old column from a copy
	// that never had it — same as converged above, no op.
	ops2, _ := ColumnRenameOps(s, BuildDesired(s))
	if len(ops2) != 0 {
		t.Errorf("schema lacking From must emit no ops, got %v", opSummary(ops2))
	}
}

func TestColumnRenameOps_TicketKindResolves(t *testing.T) {
	s := columnRenameIR(t, `
table Tickets {
  id uuid pk
}

ticket Bugs {
  owner_user_id uuid ?
  title         text ?
}

rename Bugs {
  column reporter_id owner_user_id
}
`)
	old := columnRenameIR(t, `
table Tickets {
  id uuid pk
}

ticket Bugs {
  reporter_id uuid ?
  title       text ?
}
`)
	current := BuildDesired(old)
	ops, rewritten := ColumnRenameOps(s, current)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	rc, ok := ops[0].(RenameColumn)
	if !ok {
		t.Fatalf("ops[0] = %T, want RenameColumn", ops[0])
	}
	if rc.Table != "bugs_data" {
		t.Errorf("ticket kind resolved to %q, want bugs_data", rc.Table)
	}
	if diff := Diff(BuildDesired(s), rewritten); len(diff) != 0 {
		t.Errorf("rewritten ticket current still diffs: %v", opSummary(diff))
	}
}

func TestColumnRenameOps_IndexRenamedNoDiff(t *testing.T) {
	// A filtered column carries a btree index whose name embeds the
	// column name. The pre-pass adopts the desired index name so Diff
	// emits nothing for it — pinned here.
	newDSL := `
table Notes {
  id    uuid pk default(gen_random_uuid())
  owner text filter
  title text
}

rename Notes {
  column author owner
}
`
	oldDSL := `
table Notes {
  id     uuid pk default(gen_random_uuid())
  author text filter
  title  text
}
`
	s := columnRenameIR(t, newDSL)
	old := columnRenameIR(t, oldDSL)
	current := BuildDesired(old)
	desired := BuildDesired(s)
	ops, rewritten := ColumnRenameOps(s, current)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	if diff := Diff(desired, rewritten); len(diff) != 0 {
		t.Errorf("index rename must emit no diff, got %v", opSummary(diff))
	}
	// Pin the alternative we did NOT choose: without the pre-pass the
	// index name mismatch would diff as drop+create.
	raw := Diff(desired, current)
	var sawDropIdx, sawCreateIdx bool
	for _, op := range raw {
		if _, ok := op.(DropIndex); ok {
			sawDropIdx = true
		}
		if _, ok := op.(CreateIndex); ok {
			sawCreateIdx = true
		}
	}
	if !sawDropIdx || !sawCreateIdx {
		t.Errorf("want drop+create index without pre-pass, got: %v", opSummary(raw))
	}
}

func TestRenameRows_CountSQL(t *testing.T) {
	op := RenameRows{
		Table: "workflowstates",
		Match: []Assignment{
			{Column: "ticket_kind", Value: "labels"},
			{Column: "name", Value: "changes_requested"},
		},
		Set:   []Assignment{{Column: "name", Value: "malformed"}},
		Since: "1.1",
	}
	want := `SELECT count(*) FROM "workflowstates" WHERE "ticket_kind" = 'labels' AND "name" = 'changes_requested'`
	got := op.CountSQL()
	if got != want {
		t.Errorf("CountSQL =\n%s\nwant\n%s", got, want)
	}
	const where = " WHERE "
	sqlWhere := op.SQL()[strings.Index(op.SQL(), where):]
	countWhere := got[strings.Index(got, where):]
	if sqlWhere != countWhere {
		t.Errorf("CountSQL WHERE %q differs from SQL WHERE %q", countWhere, sqlWhere)
	}
	if !op.Standing() {
		t.Error("RenameRows must stay standing")
	}
	if op.Destructive() {
		t.Error("RenameRows must not be destructive")
	}
}

func TestRenameRows_CountSQL_LiteralEscaping(t *testing.T) {
	op := RenameRows{
		Table: "notes",
		Match: []Assignment{{Column: "title", Value: "o'brien"}},
		Set:   []Assignment{{Column: "title", Value: "x"}},
	}
	want := `SELECT count(*) FROM "notes" WHERE "title" = 'o''brien'`
	if got := op.CountSQL(); got != want {
		t.Errorf("CountSQL =\n%s\nwant\n%s", got, want)
	}
}

func TestRenameRows_CountedDescription(t *testing.T) {
	op := RenameRows{
		Table: "workflowstates",
		Match: []Assignment{{Column: "name", Value: "old"}},
		Set:   []Assignment{{Column: "name", Value: "new"}},
		Since: "1.1",
	}
	base := "rename rows workflowstates name=old → name=new [since 1.1]"
	if got := op.Description(); got != base || strings.Contains(got, "rows)") {
		t.Errorf("uncounted description = %q, want %q", got, base)
	}
	op.Counted, op.Rows = true, 3
	if got, want := op.Description(), base+" (3 rows)"; got != want {
		t.Errorf("counted description = %q, want %q", got, want)
	}
	op.Rows = 0
	if got := op.Description(); got != base {
		t.Errorf("zero-row description = %q, want %q", got, base)
	}
	if !op.Standing() {
		t.Error("Standing must stay true")
	}
}

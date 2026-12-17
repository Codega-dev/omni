//go:build integration

package migration

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

const renameV1DSL = `
table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
  category    enum(open,in_progress,done)  filter sort
}
`

// renameV2DSL is the "1.1" upgrade: the enum widens AND the row
// rename lands, in one schema. The planner must order the check
// swap before the UPDATE or the UPDATE violates the old check.
const renameV2DSL = `
table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
  category    enum(open,in_progress,done,dropped)  filter sort
}

rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped
  since "1.1"
}
`

func TestIntegration_RenameConvergesRows(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	// v1: narrow enum, old row present.
	applyDSL(t, conn, renameV1DSL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name, category) VALUES ('labels', 'changes_requested', 'done')`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	// Plan the upgrade: DropCheck + AddCheck for the widened enum,
	// then the rename — in that order, or the UPDATE would violate
	// the old check mid-transaction.
	s, err := parser.Parse("v2.dsl", []byte(renameV2DSL))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	ops, err := Plan(ctx, conn, s, PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("want 3 ops (drop check, add check, rename), got %d:\n%s", len(ops), opSummary(ops))
	}
	if _, ok := ops[0].(DropCheck); !ok {
		t.Errorf("ops[0] = %T, want DropCheck", ops[0])
	}
	if _, ok := ops[1].(AddCheck); !ok {
		t.Errorf("ops[1] = %T, want AddCheck", ops[1])
	}
	rr, ok := ops[2].(RenameRows)
	if !ok {
		t.Fatalf("ops[2] = %T, want RenameRows", ops[2])
	}
	if rr.Table != "workflowstates" {
		t.Errorf("rename table = %q, want workflowstates", rr.Table)
	}

	// The check swap is destructive-classified, so the default
	// policy refuses the whole plan — the operator must opt in.
	if _, err := Plan(ctx, conn, s, PlanOptions{}); !IsDestructiveError(err) {
		t.Errorf("plan without allowDestructive must refuse, got %v", err)
	}

	// Apply: one transaction, rows converged.
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var name, category string
	if err := conn.QueryRow(ctx,
		`SELECT name, category FROM workflowstates WHERE ticket_kind = 'labels'`).Scan(&name, &category); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if name != "malformed" || category != "dropped" {
		t.Errorf("row = (%q, %q), want (malformed, dropped)", name, category)
	}

	// Second apply: DDL converged and the rename now matches zero
	// live rows, so the settled-rename filter drops it — the re-plan
	// is empty, the data path is idempotent.
	ops2, err := Plan(ctx, conn, s, PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("re-plan: %v", err)
	}
	if len(ops2) != 0 {
		t.Fatalf("re-plan on a converged database must hold zero rename ops, got %d:\n%s", len(ops2), opSummary(ops2))
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	var name2 string
	if err := conn.QueryRow(ctx,
		`SELECT name FROM workflowstates WHERE ticket_kind = 'labels'`).Scan(&name2); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if name2 != "malformed" {
		t.Errorf("row changed on re-apply: %q", name2)
	}
}

func TestIntegration_RenameOnFreshDatabase(t *testing.T) {
	// First boot with the directive already in the schema: the table
	// does not exist at plan time, the CREATE lands first in the
	// same transaction, and the UPDATE matches zero rows.
	conn := integrationConn(t)
	ctx := context.Background()

	s, err := parser.Parse("v2.dsl", []byte(renameV2DSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err != nil {
		t.Fatalf("fresh migrate with rename: %v", err)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM workflowstates`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("fresh table holds %d rows, want 0", n)
	}
}

func TestIntegration_RenameSkippedVersions(t *testing.T) {
	// The 1.0 → 1.3 jump: the starting schema never knew the rename
	// (no directive, narrow enum), yet converging straight to v2
	// renames the rows. No chain to walk — the directive is
	// evaluated against actual rows, not version history.
	conn := integrationConn(t)
	ctx := context.Background()

	applyDSL(t, conn, renameV1DSL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name, category) VALUES ('bugs', 'changes_requested', 'done')`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	// v2's directive only matches labels rows; the bugs row must be
	// untouched — renames are scoped by their match, not by table.
	s, err := parser.Parse("v2.dsl", []byte(renameV2DSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var name string
	if err := conn.QueryRow(ctx,
		`SELECT name FROM workflowstates WHERE ticket_kind = 'bugs'`).Scan(&name); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if name != "changes_requested" {
		t.Errorf("non-matching row renamed to %q — match scoping broken", name)
	}
}

func TestIntegration_RenameFailsAtomically(t *testing.T) {
	// The ordering proof by contradiction: a rename whose new values
	// violate the check in force (no widening in this schema) fails,
	// and the single transaction rolls everything back — the old row
	// survives intact.
	conn := integrationConn(t)
	ctx := context.Background()

	applyDSL(t, conn, renameV1DSL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name, category) VALUES ('labels', 'changes_requested', 'done')`); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	const badDSL = `
table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
  category    enum(open,in_progress,done)  filter sort
}

rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped
}
`
	s, err := parser.Parse("bad.dsl", []byte(badDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err == nil {
		t.Fatal("migrate must fail: the UPDATE violates the narrow check")
	}
	var name, category string
	if err := conn.QueryRow(ctx,
		`SELECT name, category FROM workflowstates WHERE ticket_kind = 'labels'`).Scan(&name, &category); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if name != "changes_requested" || category != "done" {
		t.Errorf("row changed despite rollback: (%q, %q)", name, category)
	}
}

const renameColumnV1DSL = `
table Tickets {
  id          uuid pk default(gen_random_uuid())
  reporter_id uuid ?
  title       text
}
`

const renameColumnV2DSL = `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}

rename Tickets {
  column reporter_id owner_user_id
  since "2.0"
}
`

const renameColumnV2NoDirectiveDSL = `
table Tickets {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ?
  title         text
}
`

func TestIntegration_ColumnRenamePreservesData(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	// v1: old column populated.
	applyDSL(t, conn, renameColumnV1DSL)
	var reporter string
	if err := conn.QueryRow(ctx, `SELECT id FROM tickets LIMIT 1`).Scan(&reporter); err == nil {
		_ = reporter
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO tickets (reporter_id, title) VALUES ('11111111-1111-1111-1111-111111111111', 'keep me')`); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	// Without the directive the same shape plans as drop+add behind
	// the destructive gate — detection is declared, never inferred.
	plain, err := parser.Parse("plain.dsl", []byte(renameColumnV2NoDirectiveDSL))
	if err != nil {
		t.Fatalf("parse plain: %v", err)
	}
	if _, err := Plan(ctx, conn, plain, PlanOptions{}); !IsDestructiveError(err) {
		t.Errorf("plan without directive must refuse as destructive, got %v", err)
	}

	// With the directive the plan is exactly one non-destructive
	// rename-column op (no index on this column, so no follow-ons).
	s, err := parser.Parse("v2.dsl", []byte(renameColumnV2DSL))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	ops, err := Plan(ctx, conn, s, PlanOptions{})
	if err != nil {
		t.Fatalf("plan with directive must not refuse: %v", err)
	}
	if len(ops) != 1 {
		t.Fatalf("want 1 op (rename column), got %d:\n%s", len(ops), opSummary(ops))
	}
	rc, ok := ops[0].(RenameColumn)
	if !ok {
		t.Fatalf("ops[0] = %T, want RenameColumn", ops[0])
	}
	if rc.Table != "tickets" || rc.From != "reporter_id" || rc.To != "owner_user_id" {
		t.Errorf("rename = %+v, want tickets.reporter_id → owner_user_id", rc)
	}
	if ops[0].Destructive() {
		t.Error("rename column op must not be destructive")
	}

	// Apply: the data survives under the new name.
	if _, err := Migrate(ctx, conn, s, PlanOptions{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var owner, title string
	if err := conn.QueryRow(ctx, `SELECT owner_user_id, title FROM tickets`).Scan(&owner, &title); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if owner != "11111111-1111-1111-1111-111111111111" || title != "keep me" {
		t.Errorf("row = (%q, %q), want data preserved under new name", owner, title)
	}

	// Second apply of the same DSL plans nothing: DDL converged and
	// the column line is converged, and there are no row-rename
	// no-ops in this block.
	ops2, err := Plan(ctx, conn, s, PlanOptions{})
	if err != nil {
		t.Fatalf("re-plan: %v", err)
	}
	if len(ops2) != 0 {
		t.Errorf("re-plan must be a no-op, got %d:\n%s", len(ops2), opSummary(ops2))
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{}); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	var owner2 string
	if err := conn.QueryRow(ctx, `SELECT owner_user_id FROM tickets`).Scan(&owner2); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if owner2 != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("row changed on re-apply: %q", owner2)
	}
}

// renameTicketV1DSL is the "1.0" shape: the DevPlans ticket kind with
// data, workflow states, saved text, comments and links under the old
// kind name. The level column carries an index and a check so the
// rename must move their names too, not just the column's.
const renameTicketV1DSL = `
table Tickets {
  id    uuid pk default(gen_random_uuid())
  kind  text filter default('ticket')
  title text filter sort
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

table SavedViews {
  id     uuid pk default(gen_random_uuid())
  name   text filter
  title  text filter
  source text
}

table SavedBoardLayouts {
  id        uuid pk default(gen_random_uuid())
  scope_key text filter
  layout    text
}

table TicketLinks {
  id             uuid pk default(gen_random_uuid())
  from_ticket_id uuid      ->Tickets.id  filter
  to_ticket_id   uuid      ->Tickets.id  filter
  kind           text      filter
}

table TicketComments {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid      ->Tickets.id  filter
  body      text
}

ticket DevPlans {
  level int ? filter check(level >= 0)
  note  text ? filter
}
`

// renameTicketV2DSL is the "2.0" upgrade: the ticket kind's table is
// renamed in place (DevPlans → Epics) AND one of its columns is
// renamed (level → stage), in one rename block. The kind's identity
// must follow the table everywhere core stores it: ticket rows,
// workflow states, and the free text of saved views and board
// layouts — all while every row keeps its id.
const renameTicketV2DSL = `
table Tickets {
  id    uuid pk default(gen_random_uuid())
  kind  text filter default('ticket')
  title text filter sort
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

table SavedViews {
  id     uuid pk default(gen_random_uuid())
  name   text filter
  title  text filter
  source text
}

table SavedBoardLayouts {
  id        uuid pk default(gen_random_uuid())
  scope_key text filter
  layout    text
}

table TicketLinks {
  id             uuid pk default(gen_random_uuid())
  from_ticket_id uuid      ->Tickets.id  filter
  to_ticket_id   uuid      ->Tickets.id  filter
  kind           text      filter
}

table TicketComments {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid      ->Tickets.id  filter
  body      text
}

ticket Epics {
  stage int ? filter check(stage >= 0)
  note  text ? filter
}

rename Epics {
  table DevPlans
  column level stage
  since "2.0"
}
`

func TestIntegration_TicketKindTableAndColumnRename(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	// v1: the old kind, its extension table, the read view, and
	// rows under the old kind name.
	applyDSL(t, conn, renameTicketV1DSL)
	v1 := mustParseIR(t, renameTicketV1DSL)
	if sql := GenerateTicketViewDDL(v1); sql != "" {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("v1 view DDL: %v", err)
		}
	}
	const ticketID = "22222222-2222-2222-2222-222222222222"
	if _, err := conn.Exec(ctx,
		`INSERT INTO tickets (id, kind, title) VALUES ($1, 'devplans', 'keep me')`, ticketID); err != nil {
		t.Fatalf("seed ticket: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO devplans_data (id, level, note) VALUES ($1, 7, 'keep note')`, ticketID); err != nil {
		t.Fatalf("seed extension row: %v", err)
	}
	// A second ticket, a comment on the renamed kind's ticket, and a
	// link between the two: the rename must leave all of them in
	// place with their ids, still attached.
	const linkedID = "44444444-4444-4444-4444-444444444444"
	const commentID = "55555555-5555-5555-5555-555555555555"
	const linkID = "66666666-6666-6666-6666-666666666666"
	if _, err := conn.Exec(ctx,
		`INSERT INTO tickets (id, kind, title) VALUES ($1, 'ticket', 'the link target')`, linkedID); err != nil {
		t.Fatalf("seed linked ticket: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO ticketcomments (id, ticket_id, body) VALUES ($1, $2, 'keep comment')`, commentID, ticketID); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO ticketlinks (id, from_ticket_id, to_ticket_id, kind) VALUES ($1, $2, $3, 'blocks')`, linkID, ticketID, linkedID); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name) VALUES ('devplans', 'open')`); err != nil {
		t.Fatalf("seed workflow state: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO savedviews (name, title, source) VALUES ('DevPlans board', 'My DevPlans view', 'source: DevPlans devPlans')`); err != nil {
		t.Fatalf("seed saved view: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO savedboardlayouts (scope_key, layout) VALUES ('default', '{"sort":"devPlans"}')`); err != nil {
		t.Fatalf("seed board layout: %v", err)
	}

	// The upgrade plans as one non-destructive set: the table rename
	// (with its constraint, index, and dead-view follow-ons), the
	// column rename, then the identity UPDATEs after all DDL.
	s, err := parser.Parse("v2.dsl", []byte(renameTicketV2DSL))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	ops, err := Plan(ctx, conn, s, PlanOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var sawTable, sawView, sawColumn, sawTickets, sawWorkflow, sawViews, sawLayouts int
	var sawLevelCheck, sawLevelIdx, sawkFkey, sawPk int
	tableIdx, identityIdx := -1, -1
	for i, op := range ops {
		if op.Destructive() {
			t.Errorf("op %d (%s) must not be destructive", i, op.Description())
		}
		switch v := op.(type) {
		case RenameTable:
			sawTable++
			tableIdx = i
			if v.From != "devplans_data" || v.To != "epics_data" {
				t.Errorf("rename table = %q → %q, want devplans_data → epics_data", v.From, v.To)
			}
		case DropView:
			sawView++
			if v.Name != "devplans" {
				t.Errorf("drop view = %q, want devplans", v.Name)
			}
		case RenameColumn:
			sawColumn++
			if v.Table != "epics_data" || v.From != "level" || v.To != "stage" {
				t.Errorf("rename column = %+v, want epics_data.level → stage", v)
			}
		case RenameConstraint:
			switch {
			case v.From == "devplans_data_level_check" && v.To == "epics_data_stage_check":
				sawLevelCheck++
			case v.From == "devplans_data_id_fkey" && v.To == "epics_data_id_fkey":
				sawkFkey++
			case v.From == "devplans_data_pkey" && v.To == "epics_data_pkey":
				sawPk++
			}
		case RenameIndex:
			if v.From == "devplans_data_level_idx" && v.To == "epics_data_stage_idx" {
				sawLevelIdx++
			}
		case RenameRows:
			switch {
			case v.Table == "tickets" && v.Match[0].Column == "kind" &&
				v.Match[0].Value == "devplans" && v.Set[0].Value == "epics":
				sawTickets++
				identityIdx = i
			case v.Table == "workflowstates" && v.Match[0].Column == "ticket_kind" &&
				v.Match[0].Value == "devplans" && v.Set[0].Value == "epics":
				sawWorkflow++
			default:
				t.Errorf("unexpected row rename %+v", v)
			}
		case RewriteText:
			switch v.Table {
			case "savedviews":
				sawViews++
			case "savedboardlayouts":
				sawLayouts++
			default:
				t.Errorf("unexpected text rewrite on %q", v.Table)
			}
		}
	}
	if sawTable != 1 || sawView != 1 || sawColumn != 1 || sawTickets != 1 || sawWorkflow != 1 {
		t.Fatalf("op mix wrong (table=%d view=%d column=%d tickets=%d workflow=%d):\n%s",
			sawTable, sawView, sawColumn, sawTickets, sawWorkflow, opSummary(ops))
	}
	if sawViews != 3 || sawLayouts != 1 {
		t.Errorf("text rewrites: savedviews=%d savedboardlayouts=%d, want 3 and 1", sawViews, sawLayouts)
	}
	// The table rename moves the names the extension table's PK,
	// anchor FK, and the level column's check and index carry: the
	// column rename runs after, and RENAME COLUMN would not move
	// them either way.
	if sawLevelCheck != 1 || sawLevelIdx != 1 || sawkFkey != 1 || sawPk != 1 {
		t.Errorf("constraint/index renames wrong (level check=%d level idx=%d id fkey=%d pkey=%d):\n%s",
			sawLevelCheck, sawLevelIdx, sawkFkey, sawPk, opSummary(ops))
	}
	if identityIdx >= 0 && tableIdx >= 0 && identityIdx < tableIdx {
		t.Errorf("identity UPDATE at %d runs before the table rename at %d", identityIdx, tableIdx)
	}

	// Apply: one transaction, everything converged.
	if _, err := Migrate(ctx, conn, s, PlanOptions{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// The extension table took the new name and the column the new
	// name; the row kept its data and id.
	var stage int
	var note string
	if err := conn.QueryRow(ctx,
		`SELECT stage, note FROM epics_data WHERE id = $1`, ticketID).Scan(&stage, &note); err != nil {
		t.Fatalf("read extension row: %v", err)
	}
	if stage != 7 || note != "keep note" {
		t.Errorf("extension row = (%d, %q), want (7, %q)", stage, note, "keep note")
	}
	var relkind string
	if err := conn.QueryRow(ctx,
		`SELECT relkind::text FROM pg_class WHERE relname = 'devplans_data'`).Scan(&relkind); err == nil {
		t.Errorf("old extension table still exists (relkind %q)", relkind)
	}
	// The old kind's read view is gone; the bare name no longer serves.
	if err := conn.QueryRow(ctx,
		`SELECT 1 FROM pg_class WHERE relname = 'devplans'`).Scan(&relkind); err == nil {
		t.Errorf("old read view still exists (relkind %q)", relkind)
	}
	// The index and check on the renamed column were PHYSICALLY
	// renamed: RENAME COLUMN does not move them, so the database
	// must not keep a single stale devplans_data_* name.
	var idxName string
	if err := conn.QueryRow(ctx,
		`SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'epics_data' AND indexdef LIKE '%stage%'`).Scan(&idxName); err != nil {
		t.Fatalf("the level column's index did not follow the rename: %v", err)
	}
	if idxName != "epics_data_stage_idx" {
		t.Errorf("index name = %q, want epics_data_stage_idx", idxName)
	}
	var conName string
	if err := conn.QueryRow(ctx,
		`SELECT conname FROM pg_constraint WHERE conrelid = 'epics_data'::regclass AND contype = 'c'`).Scan(&conName); err != nil {
		t.Fatalf("the level column's check did not follow the rename: %v", err)
	}
	if conName != "epics_data_stage_check" {
		t.Errorf("check name = %q, want epics_data_stage_check", conName)
	}
	// Every constraint and index name the schema model owns followed
	// the rename. PG's implicit not-null on the PK column (contype
	// 'n', named <table>_<col>_not_null) is the one name the model
	// never sees — introspect reads only 'p', 'f' and 'c' — so it
	// never diffs and stays behind, as it does on every plain
	// PG table rename.
	var stale int
	if err := conn.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND indexname LIKE 'devplans_data_%')
		      + (SELECT count(*) FROM pg_constraint WHERE conname LIKE 'devplans_data_%' AND contype <> 'n')`).Scan(&stale); err != nil {
		t.Fatalf("stale-name count: %v", err)
	}
	if stale != 0 {
		t.Errorf("%d stale devplans_data_* index or constraint names remain", stale)
	}

	// Comments and links keep their ids and stay attached: the rename
	// moved the kind's label on the ticket row, not the rows hanging
	// off it, and the counts did not move either.
	var cBody, cTicket string
	if err := conn.QueryRow(ctx,
		`SELECT body, ticket_id FROM ticketcomments WHERE id = $1`, commentID).Scan(&cBody, &cTicket); err != nil {
		t.Fatalf("read comment: %v", err)
	}
	if cBody != "keep comment" || cTicket != ticketID {
		t.Errorf("comment = (%q, %q), want (keep comment, the renamed ticket's id)", cBody, cTicket)
	}
	var lFrom, lTo string
	if err := conn.QueryRow(ctx,
		`SELECT from_ticket_id, to_ticket_id FROM ticketlinks WHERE id = $1`, linkID).Scan(&lFrom, &lTo); err != nil {
		t.Fatalf("read link: %v", err)
	}
	if lFrom != ticketID || lTo != linkedID {
		t.Errorf("link = (%q → %q), want the same pair of tickets", lFrom, lTo)
	}
	var nTickets, nComments, nLinks int
	if err := conn.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM tickets),
		        (SELECT count(*) FROM ticketcomments),
		        (SELECT count(*) FROM ticketlinks)`).Scan(&nTickets, &nComments, &nLinks); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if nTickets != 2 || nComments != 1 || nLinks != 1 {
		t.Errorf("counts = (%d, %d, %d), want (2, 1, 1): the rename must not add or lose a row", nTickets, nComments, nLinks)
	}

	// The kind answers under its new read view: the view DDL is
	// generated from the DSL, so it follows the rename, and the row
	// carries the renamed column's old values.
	v2 := mustParseIR(t, renameTicketV2DSL)
	if sql := GenerateTicketViewDDL(v2); sql != "" {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("v2 view DDL: %v", err)
		}
	}
	var vRowTitle string
	var vStage int
	if err := conn.QueryRow(ctx,
		`SELECT title, stage FROM epics WHERE id = $1`, ticketID).Scan(&vRowTitle, &vStage); err != nil {
		t.Fatalf("read the epics view: %v", err)
	}
	if vRowTitle != "keep me" || vStage != 7 {
		t.Errorf("epics view row = (%q, %d), want (keep me, 7)", vRowTitle, vStage)
	}

	// The kind's identity moved everywhere it is stored.
	var kind, title string
	if err := conn.QueryRow(ctx, `SELECT kind, title FROM tickets WHERE id = $1`, ticketID).Scan(&kind, &title); err != nil {
		t.Fatalf("read ticket: %v", err)
	}
	if kind != "epics" || title != "keep me" {
		t.Errorf("ticket = (%q, %q), want (epics, keep me)", kind, title)
	}
	var wKind string
	if err := conn.QueryRow(ctx,
		`SELECT ticket_kind FROM workflowstates WHERE name = 'open'`).Scan(&wKind); err != nil {
		t.Fatalf("read workflow state: %v", err)
	}
	if wKind != "epics" {
		t.Errorf("workflow state kind = %q, want epics", wKind)
	}
	var vName, vTitle, vSource string
	if err := conn.QueryRow(ctx,
		`SELECT name, title, source FROM savedviews`).Scan(&vName, &vTitle, &vSource); err != nil {
		t.Fatalf("read saved view: %v", err)
	}
	if vName != "Epics board" || vTitle != "My Epics view" || vSource != "source: Epics epics" {
		t.Errorf("saved view = (%q, %q, %q), want the kind name rewritten in every text", vName, vTitle, vSource)
	}
	var layout string
	if err := conn.QueryRow(ctx,
		`SELECT layout FROM savedboardlayouts`).Scan(&layout); err != nil {
		t.Fatalf("read board layout: %v", err)
	}
	if layout != `{"sort":"epics"}` {
		t.Errorf("board layout = %q, want the kind name rewritten", layout)
	}

	// Re-plan on the converged database: the rename is no longer in
	// flight, the identity UPDATEs match zero rows and are filtered,
	// and the DDL converged — the plan is empty.
	ops2, err := Plan(ctx, conn, s, PlanOptions{})
	if err != nil {
		t.Fatalf("re-plan: %v", err)
	}
	if len(ops2) != 0 {
		t.Fatalf("re-plan must be a no-op, got %d:\n%s", len(ops2), opSummary(ops2))
	}
	if _, err := Migrate(ctx, conn, s, PlanOptions{}); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	var kind2 string
	if err := conn.QueryRow(ctx, `SELECT kind FROM tickets WHERE id = $1`, ticketID).Scan(&kind2); err != nil {
		t.Fatalf("read ticket after re-apply: %v", err)
	}
	if kind2 != "epics" {
		t.Errorf("ticket kind changed on re-apply: %q", kind2)
	}
}

func TestIntegration_TicketKindRenameRefusedOnBothKinds(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	// v1 plus workflow states under BOTH kind names: the rename's
	// identity UPDATE would move the old rows onto the new kind name
	// and collide on WorkflowStates' unique (ticket_kind, name).
	// Seed the states directly: the v1 shape plus an Epics state.
	applyDSL(t, conn, renameTicketV1DSL)
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name) VALUES ('devplans', 'open')`); err != nil {
		t.Fatalf("seed old state: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name) VALUES ('epics', 'open')`); err != nil {
		t.Fatalf("seed new state: %v", err)
	}

	s, err := parser.Parse("v2.dsl", []byte(renameTicketV2DSL))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	_, err = Plan(ctx, conn, s, PlanOptions{})
	if err == nil {
		t.Fatal("expected the both-kinds conflict to refuse the plan, got nil")
	}
	for _, want := range []string{"devplans", "epics"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err.Error(), want)
		}
	}

	// Nothing changed: the old kind's state is still under the old
	// name, and the old table still exists.
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM workflowstates WHERE ticket_kind = 'devplans'`).Scan(&n); err != nil {
		t.Fatalf("count states: %v", err)
	}
	if n != 1 {
		t.Errorf("old-kind states = %d, want 1 (plan refused before any change)", n)
	}
}

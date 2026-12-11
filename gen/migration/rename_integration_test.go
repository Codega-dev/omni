//go:build integration

package migration

import (
	"context"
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

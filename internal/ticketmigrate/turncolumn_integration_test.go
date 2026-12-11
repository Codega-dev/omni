//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// resetTurnFixture drops the public schema and recreates workflowstates in
// the shape the pre-rename DSL converged: an owner enum column with the
// <table>_<column>_idx btree and <table>_<column>_enum CHECK gen/migration
// names, plus SAVED rows carrying both turn values.
func resetTurnFixture(t *testing.T, ctx context.Context, conn *pgx.Conn) {
	t.Helper()
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE workflowstates (
		   id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		   ticket_kind text,
		   name text NOT NULL,
		   owner text,
		   CONSTRAINT workflowstates_owner_enum CHECK (owner IN ('human', 'computer')));
		 CREATE INDEX workflowstates_owner_idx ON workflowstates (owner);
		 INSERT INTO workflowstates (ticket_kind, name, owner) VALUES
		   ('bugs', 'triage', 'human'),
		   ('bugs', 'fixing', 'computer'),
		   ('bugs', 'unset', NULL)`); err != nil {
		t.Fatalf("old shape: %v", err)
	}
}

// TestTurnRename_EndToEnd proves the data-preserving property: a
// workflowstates table carrying owner (plus the index and CHECK names the
// old DSL declared) comes out with turn holding the same values, the DSL's
// index/constraint names, the CHECK still guarding the column, and no
// owner — so the subsequent self-migrate plans no column drop/add.
// Re-running is a no-op.
func TestTurnRename_EndToEnd(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	resetTurnFixture(t, ctx, conn)

	rep, err := RenameWorkflowStateTurnColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if !rep.RenamedColumn || !rep.RenamedIndex || !rep.RenamedConstraint {
		t.Fatalf("report = %+v, want all three renames", rep)
	}

	for name, want := range map[string]string{"triage": "human", "fixing": "computer", "unset": ""} {
		var got *string
		if err := conn.QueryRow(ctx,
			`SELECT turn FROM workflowstates WHERE name = $1`, name).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		gotS := ""
		if got != nil {
			gotS = *got
		}
		if gotS != want {
			t.Errorf("%s.turn = %q, want %q — data did not survive", name, gotS, want)
		}
	}
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name = 'workflowstates' AND column_name = 'owner'`).Scan(&n); err != nil {
		t.Fatalf("owner probe: %v", err)
	}
	if n != 0 {
		t.Error("owner survives the rename")
	}
	var hasIdx, hasCheck bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_class WHERE relname = 'workflowstates_turn_idx'),
		        EXISTS(SELECT 1 FROM pg_constraint WHERE conname = 'workflowstates_turn_enum')`).Scan(&hasIdx, &hasCheck); err != nil {
		t.Fatalf("name probe: %v", err)
	}
	if !hasIdx || !hasCheck {
		t.Errorf("index=%v check=%v, want both under the turn names", hasIdx, hasCheck)
	}
	// The renamed CHECK still guards the renamed column.
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (name, turn) VALUES ('bad', 'robot')`); err == nil {
		t.Error("turn accepted a value outside the enum — CHECK lost in the rename")
	}

	// Idempotent: a second run renames nothing and errors on nothing.
	rep2, err := RenameWorkflowStateTurnColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep2.RenamedColumn || rep2.RenamedIndex || rep2.RenamedConstraint {
		t.Fatalf("second run renamed: %+v, want a no-op", rep2)
	}
}

// TestTurnRename_DryRun changes nothing: the column stays owner.
func TestTurnRename_DryRun(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	resetTurnFixture(t, ctx, conn)

	rep, err := RenameWorkflowStateTurnColumn(ctx, conn, Options{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !rep.DryRun || !rep.RenamedColumn {
		t.Fatalf("dry-run report = %+v, want would-rename", rep)
	}
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name = 'workflowstates' AND column_name = 'owner'`).Scan(&n); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if n != 1 {
		t.Error("dry run renamed the column — rollback broken")
	}
}

// TestTurnRename_FreshInstall is a no-op: no workflowstates table, nothing
// to do.
func TestTurnRename_FreshInstall(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	rep, err := RenameWorkflowStateTurnColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("fresh install: %v", err)
	}
	if rep.RenamedColumn || rep.RenamedIndex || rep.RenamedConstraint {
		t.Fatalf("fresh install renamed: %+v, want a no-op", rep)
	}
}

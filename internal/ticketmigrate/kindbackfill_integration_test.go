//go:build integration

// Kind-retirement backfill test against a live Postgres: a legacy
// workflowstates table (kind, no state_type/turn) with SAVED rows →
// BackfillKind (twice — idempotency — plus dry-run and post-drop no-op)
// → assert the derived columns.
package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func newKindFixture(t *testing.T) *pgx.Conn {
	t.Helper()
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
	// Legacy shape: kind present, state_type/turn absent — exactly what
	// the retirement found in the wild.
	if _, err := conn.Exec(ctx,
		`CREATE TABLE workflowstates (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			ticket_kind text,
			name text NOT NULL,
			category text NOT NULL,
			kind text NOT NULL
		)`); err != nil {
		t.Fatalf("legacy table: %v", err)
	}
	seeds := []struct{ kind, name, category, ticketKind string }{
		{"initial", "detected", "open", "bugs"},
		{"human", "triaged", "open", "bugs"},
		{"plugin", "fixing", "in_progress", "bugs"},
		{"terminal", "implemented", "done", "bugs"},
		{"terminal", "dismissed", "dropped", "bugs"},
	}
	for _, s := range seeds {
		if _, err := conn.Exec(ctx,
			`INSERT INTO workflowstates (ticket_kind, name, category, kind)
			 VALUES ($1, $2, $3, $4)`, s.ticketKind, s.name, s.category, s.kind); err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
	}
	return conn
}

// TestBackfillKind_LegacyRows is the deployment sequence in miniature:
// derive, prove converged values survive, re-run (idempotent), then drop
// the kind column and prove the post-drop run is a no-op.
func TestBackfillKind_LegacyRows(t *testing.T) {
	ctx := context.Background()
	conn := newKindFixture(t)

	rep, err := BackfillKind(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("BackfillKind: %v", err)
	}
	if rep.Backfilled != 5 {
		t.Fatalf("backfilled = %d, want 5 legacy rows", rep.Backfilled)
	}
	want := map[string][2]string{
		"detected":    {"todo", "human"},
		"triaged":     {"todo", "human"},
		"fixing":      {"in_progress", "computer"},
		"implemented": {"done", "human"},
		"dismissed":   {"done", "human"},
	}
	for name, wantV := range want {
		var st, turn string
		if err := conn.QueryRow(ctx,
			`SELECT state_type, turn FROM workflowstates WHERE name = $1`, name).Scan(&st, &turn); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if st != wantV[0] || turn != wantV[1] {
			t.Errorf("%s = (%s, %s), want (%s, %s)", name, st, turn, wantV[0], wantV[1])
		}
	}

	// A converged row (both columns filled, one disagreeing with the
	// kind derivation) survives the backfill untouched.
	if _, err := conn.Exec(ctx,
		`INSERT INTO workflowstates (ticket_kind, name, category, kind, state_type, turn)
		 VALUES ('bugs', 'auto_resolved', 'done', 'terminal', 'done', 'computer')`); err != nil {
		t.Fatalf("seed converged row: %v", err)
	}
	rep2, err := BackfillKind(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("second BackfillKind: %v", err)
	}
	if rep2.Backfilled != 0 {
		t.Errorf("second run backfilled %d rows, want 0", rep2.Backfilled)
	}
	var st, turn string
	if err := conn.QueryRow(ctx,
		`SELECT state_type, turn FROM workflowstates WHERE name = 'auto_resolved'`).Scan(&st, &turn); err != nil {
		t.Fatalf("read auto_resolved: %v", err)
	}
	if st != "done" || turn != "computer" {
		t.Errorf("auto_resolved = (%s, %s), want (done, computer) — backfill clobbered a converged row", st, turn)
	}

	// Post-drop: the column is gone, the run is a no-op success.
	if _, err := conn.Exec(ctx, `ALTER TABLE workflowstates DROP COLUMN kind`); err != nil {
		t.Fatalf("drop kind: %v", err)
	}
	rep3, err := BackfillKind(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("post-drop BackfillKind: %v", err)
	}
	if rep3.Backfilled != 0 {
		t.Errorf("post-drop run backfilled %d rows, want 0", rep3.Backfilled)
	}
}

// TestBackfillKind_DryRun: counts are reported but nothing changes.
func TestBackfillKind_DryRun(t *testing.T) {
	ctx := context.Background()
	conn := newKindFixture(t)

	rep, err := BackfillKind(ctx, conn, Options{DryRun: true})
	if err != nil {
		t.Fatalf("BackfillKind: %v", err)
	}
	if rep.Backfilled != 5 || !rep.DryRun {
		t.Fatalf("dry-run report: %+v", rep)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'workflowstates' AND column_name = 'state_type'`).Scan(&n); err != nil {
		t.Fatalf("columns: %v", err)
	}
	if n != 0 {
		t.Error("dry run left the state_type column behind")
	}
}

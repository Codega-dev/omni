//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestOwnerRename_EndToEnd proves the data-preserving property Plan 101
// step 2 requires: a tickets table carrying reporter_id (plus the index
// and FK names the old DSL declared) comes out with owner_user_id holding
// the same values, the DSL's index/constraint names, and no reporter_id —
// so the subsequent /schema/apply plans no column drop/add. Re-running is
// a no-op.
func TestOwnerRename_EndToEnd(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE EXTENSION IF NOT EXISTS ltree`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}

	// The old shape: what the pre-rename DSL converged.
	if _, err := conn.Exec(ctx,
		`CREATE TABLE users (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text UNIQUE);
		 CREATE TABLE tickets (
		   id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		   title text NOT NULL,
		   reporter_id uuid NOT NULL REFERENCES users(id));
		 CREATE INDEX tickets_reporter_id_idx ON tickets (reporter_id)`); err != nil {
		t.Fatalf("old shape: %v", err)
	}
	// Old-shape constraint name check: the REFERENCES above lets PG pick
	// the name, so pin what we got before asserting the rename of it.
	var fkName string
	if err := conn.QueryRow(ctx,
		`SELECT conname FROM pg_constraint WHERE conrelid = 'tickets'::regclass AND contype = 'f'`).Scan(&fkName); err != nil {
		t.Fatalf("fk name: %v", err)
	}
	if fkName != "tickets_reporter_id_fkey" {
		t.Fatalf("precondition: fk = %q, want tickets_reporter_id_fkey", fkName)
	}

	var userID, ticketID string
	if err := conn.QueryRow(ctx,
		`INSERT INTO users (email) VALUES ('owner@x') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := conn.QueryRow(ctx,
		`INSERT INTO tickets (title, reporter_id) VALUES ('t', $1) RETURNING id`, userID).Scan(&ticketID); err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	rep, err := RenameTicketOwnerColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if !rep.RenamedColumn || !rep.RenamedIndex || !rep.RenamedConstraint {
		t.Fatalf("report = %+v, want all three renames", rep)
	}

	var owner string
	if err := conn.QueryRow(ctx,
		`SELECT owner_user_id::text FROM tickets WHERE id = $1`, ticketID).Scan(&owner); err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if owner != userID {
		t.Errorf("owner_user_id = %q, want the reporter value %q — data did not survive", owner, userID)
	}
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name = 'tickets' AND column_name = 'reporter_id'`).Scan(&n); err != nil {
		t.Fatalf("reporter probe: %v", err)
	}
	if n != 0 {
		t.Error("reporter_id survives the rename")
	}

	// Idempotent: a second run renames nothing and errors on nothing.
	rep2, err := RenameTicketOwnerColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep2.RenamedColumn || rep2.RenamedIndex || rep2.RenamedConstraint {
		t.Fatalf("second run renamed: %+v, want a no-op", rep2)
	}
}

// TestOwnerRename_DryRun changes nothing: the column stays reporter_id.
func TestOwnerRename_DryRun(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE tickets (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), reporter_id uuid NOT NULL)`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}

	rep, err := RenameTicketOwnerColumn(ctx, conn, Options{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !rep.DryRun || !rep.RenamedColumn {
		t.Fatalf("dry-run report = %+v, want would-rename", rep)
	}
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name = 'tickets' AND column_name = 'reporter_id'`).Scan(&n); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if n != 1 {
		t.Error("dry run renamed the column — rollback broken")
	}
}

// TestOwnerRename_FreshInstall is a no-op: no tickets table, nothing to do.
func TestOwnerRename_FreshInstall(t *testing.T) {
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
	rep, err := RenameTicketOwnerColumn(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("fresh install: %v", err)
	}
	if rep.RenamedColumn || rep.RenamedIndex || rep.RenamedConstraint {
		t.Fatalf("fresh install renamed: %+v, want a no-op", rep)
	}
}

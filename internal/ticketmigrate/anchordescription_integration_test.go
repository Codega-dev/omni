//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestBackfillAnchorDescription(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })

	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE tickets (id uuid PRIMARY KEY, description text);
		 CREATE TABLE bugs_data (id uuid PRIMARY KEY, description text,
		    CONSTRAINT bugs_fk FOREIGN KEY (id) REFERENCES tickets(id));
		 CREATE TABLE notes_data (id uuid PRIMARY KEY,
		    CONSTRAINT notes_fk FOREIGN KEY (id) REFERENCES tickets(id));
		 INSERT INTO tickets (id, description) VALUES
		   ('11111111-1111-1111-1111-111111111111', NULL),
		   ('22222222-2222-2222-2222-222222222222', 'existing'),
		   ('33333333-3333-3333-3333-333333333333', NULL);
		 INSERT INTO bugs_data (id, description) VALUES
		   ('11111111-1111-1111-1111-111111111111', 'body1'),
		   ('22222222-2222-2222-2222-222222222222', 'should not overwrite');
		 INSERT INTO notes_data (id) VALUES
		   ('33333333-3333-3333-3333-333333333333');`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rep, err := BackfillAnchorDescription(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if rep.Filled != 1 {
		t.Fatalf("filled = %d, want 1", rep.Filled)
	}

	var d1, d2 *string
	if err := conn.QueryRow(ctx, `SELECT description FROM tickets WHERE id = '11111111-1111-1111-1111-111111111111'`).Scan(&d1); err != nil {
		t.Fatal(err)
	}
	if d1 == nil || *d1 != "body1" {
		t.Errorf("copy: got %v", d1)
	}
	if err := conn.QueryRow(ctx, `SELECT description FROM tickets WHERE id = '22222222-2222-2222-2222-222222222222'`).Scan(&d2); err != nil {
		t.Fatal(err)
	}
	if d2 == nil || *d2 != "existing" {
		t.Errorf("no-overwrite: got %v", d2)
	}

	again, err := BackfillAnchorDescription(ctx, conn, Options{})
	if err != nil || again.Filled != 0 {
		t.Fatalf("rerun = %+v, %v; want no-op", again, err)
	}

	// Add-column case: a tickets table without description gets it added.
	conn2, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect2: %v", err)
	}
	t.Cleanup(func() { conn2.Close(context.Background()) })
	if _, err := conn2.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE tickets (id uuid PRIMARY KEY);`); err != nil {
		t.Fatalf("seed2: %v", err)
	}
	if _, err := BackfillAnchorDescription(ctx, conn2, Options{}); err != nil {
		t.Fatalf("backfill2: %v", err)
	}
	var exists bool
	if err := conn2.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.columns
		              WHERE table_name='tickets' AND column_name='description')`).Scan(&exists); err != nil || !exists {
		t.Fatalf("description column not added: %v %v", err, exists)
	}
}

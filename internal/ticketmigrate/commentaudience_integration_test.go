//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestBackfillCommentAudience_LegacyRowsTwice: legacy comments (audience
// defaulted to group, no audience group) take their ticket's group;
// a second run changes nothing; an external comment and a comment that
// already names another audience group are left alone; a database without
// the columns is a no-op.
func TestBackfillCommentAudience_LegacyRowsTwice(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatalf("reset: %v", err)
	}

	// Before the columns exist: nothing to do, no error.
	if _, err := conn.Exec(ctx, `
		CREATE TABLE tickets (id uuid PRIMARY KEY, group_id uuid NOT NULL);
		CREATE TABLE ticketcomments (id uuid PRIMARY KEY, ticket_id uuid NOT NULL, body text NOT NULL)`); err != nil {
		t.Fatalf("legacy tables: %v", err)
	}
	if rep, err := BackfillCommentAudience(ctx, conn, Options{}); err != nil || rep.Backfilled != 0 {
		t.Fatalf("pre-columns run = %+v, %v; want a no-op", rep, err)
	}

	const (
		gT = "00000000-0000-0000-0000-0000000000a1"
		gO = "00000000-0000-0000-0000-0000000000a2"
		tk = "00000000-0000-0000-0000-0000000000b1"
	)
	if _, err := conn.Exec(ctx, `
		ALTER TABLE ticketcomments ADD COLUMN audience text NOT NULL DEFAULT 'group', ADD COLUMN audience_group_id uuid;
		INSERT INTO tickets VALUES ('`+tk+`', '`+gT+`');
		INSERT INTO ticketcomments (id, ticket_id, body) VALUES
		  ('00000000-0000-0000-0000-0000000000c1', '`+tk+`', 'legacy 1'),
		  ('00000000-0000-0000-0000-0000000000c2', '`+tk+`', 'legacy 2');
		INSERT INTO ticketcomments (id, ticket_id, body, audience_group_id) VALUES
		  ('00000000-0000-0000-0000-0000000000c3', '`+tk+`', 'already placed', '`+gO+`');
		INSERT INTO ticketcomments (id, ticket_id, body, audience) VALUES
		  ('00000000-0000-0000-0000-0000000000c4', '`+tk+`', 'external', 'external')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rep, err := BackfillCommentAudience(ctx, conn, Options{})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep.Backfilled != 2 {
		t.Fatalf("first run backfilled %d, want the 2 legacy rows", rep.Backfilled)
	}
	rep, err = BackfillCommentAudience(ctx, conn, Options{})
	if err != nil || rep.Backfilled != 0 {
		t.Fatalf("second run = %+v, %v; want 0 (idempotent)", rep, err)
	}

	want := map[string]string{
		"legacy 1": gT, "legacy 2": gT, "already placed": gO, "external": "",
	}
	rows, err := conn.Query(ctx, `SELECT body, coalesce(audience_group_id::text, ''), audience FROM ticketcomments`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var body, group, audience string
		if err := rows.Scan(&body, &group, &audience); err != nil {
			t.Fatal(err)
		}
		if group != want[body] {
			t.Errorf("%q: audience_group_id = %q, want %q", body, group, want[body])
		}
		if body == "external" && audience != "external" {
			t.Errorf("external comment's audience changed to %q", audience)
		}
	}
}

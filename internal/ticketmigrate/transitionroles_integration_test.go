//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestBackfillTransitionRoles_EndToEnd(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE workflowtransitions (
		   id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL,
		   actor_kind text NOT NULL, auto_fire boolean NOT NULL DEFAULT false, roles jsonb);
		 INSERT INTO workflowtransitions (name, actor_kind, auto_fire, roles) VALUES
		   ('h',  'human',  false, NULL),
		   ('ha', 'human',  true,  NULL),
		   ('p',  'plugin', false, NULL),
		   ('keep-null-list', 'human', true, '["approver"]'),
		   ('keep-empty', 'plugin', false, '[]')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rep, err := BackfillTransitionRoles(ctx, conn, Options{})
	if err != nil || rep.Filled != 3 {
		t.Fatalf("backfill = %+v, %v; want 3 filled", rep, err)
	}
	for name, want := range map[string]string{
		"h": `["kind:human"]`, "ha": `["kind:human", "kind:plugin"]`, "p": `["kind:plugin"]`,
		"keep-null-list": `["approver"]`, "keep-empty": `[]`,
	} {
		var got string
		if err := conn.QueryRow(ctx, `SELECT roles::text FROM workflowtransitions WHERE name = $1`, name).Scan(&got); err != nil || got != want {
			t.Errorf("%s roles = %q (%v), want %q", name, got, err, want)
		}
	}
	again, err := BackfillTransitionRoles(ctx, conn, Options{})
	if err != nil || again.Filled != 0 {
		t.Fatalf("rerun = %+v, %v; want no-op", again, err)
	}
}

// TestBackfillTransitionRoles_PredatesRolesColumn: a database that never
// had the roles column (a jump straight to the drop) gets it and every
// list derived, so the apply that drops the old columns loses nothing.
func TestBackfillTransitionRoles_PredatesRolesColumn(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE workflowtransitions (
		   id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL,
		   actor_kind text NOT NULL, auto_fire boolean NOT NULL DEFAULT false);
		 INSERT INTO workflowtransitions (name, actor_kind, auto_fire) VALUES
		   ('h', 'human', false), ('p', 'plugin', false)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rep, err := BackfillTransitionRoles(ctx, conn, Options{})
	if err != nil || rep.Filled != 2 {
		t.Fatalf("backfill = %+v, %v; want 2 filled", rep, err)
	}
	for name, want := range map[string]string{"h": `["kind:human"]`, "p": `["kind:plugin"]`} {
		var got string
		if err := conn.QueryRow(ctx, `SELECT roles::text FROM workflowtransitions WHERE name = $1`, name).Scan(&got); err != nil || got != want {
			t.Errorf("%s roles = %q (%v), want %q", name, got, err, want)
		}
	}
}

func TestBackfillTransitionRoles_NoOldColumns(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE workflowtransitions (id uuid PRIMARY KEY, name text, roles jsonb);
		 INSERT INTO workflowtransitions VALUES (gen_random_uuid(), 'x', NULL)`); err != nil {
		t.Fatal(err)
	}
	rep, err := BackfillTransitionRoles(ctx, conn, Options{})
	if err != nil || rep.Filled != 0 {
		t.Fatalf("got %+v, %v; want no-op", rep, err)
	}
	if _, err := conn.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if rep, err := BackfillTransitionRoles(ctx, conn, Options{}); err != nil || rep.Filled != 0 {
		t.Fatalf("no table: %+v, %v", rep, err)
	}
}

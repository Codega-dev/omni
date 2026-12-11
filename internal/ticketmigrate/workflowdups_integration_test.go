//go:build integration

package ticketmigrate

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestRenameDuplicateWorkflowRows_EndToEnd seeds a duplicate state (by kind
// and by template) and a duplicate transition, runs the step, and checks the
// oldest keeps its name, the others carry the suffix, nothing is deleted or
// repointed, and a rerun is a no-op.
func TestRenameDuplicateWorkflowRows_EndToEnd(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;
		 CREATE TABLE workflowstates (
		   id uuid PRIMARY KEY, ticket_kind text, template_id uuid, name text NOT NULL,
		   created_at timestamptz NOT NULL DEFAULT now());
		 CREATE TABLE workflowtransitions (
		   id uuid PRIMARY KEY, from_state_id uuid NOT NULL, to_state_id uuid NOT NULL, name text NOT NULL,
		   created_at timestamptz NOT NULL DEFAULT now());
		 INSERT INTO workflowstates (id, ticket_kind, template_id, name, created_at) VALUES
		   ('11111111-1111-1111-1111-111111111111','bugs',NULL,'Open','2026-01-01'),
		   ('22222222-2222-2222-2222-222222222222','bugs',NULL,'Open','2026-01-02'),
		   ('33333333-3333-3333-3333-333333333333',NULL,'99999999-9999-9999-9999-999999999999','Todo','2026-01-01'),
		   ('44444444-4444-4444-4444-444444444444',NULL,'99999999-9999-9999-9999-999999999999','Todo','2026-01-02');
		 INSERT INTO workflowtransitions (id, from_state_id, to_state_id, name, created_at) VALUES
		   ('aaaaaaaa-0000-0000-0000-000000000001','11111111-1111-1111-1111-111111111111','22222222-2222-2222-2222-222222222222','Go','2026-01-01'),
		   ('bbbbbbbb-0000-0000-0000-000000000002','11111111-1111-1111-1111-111111111111','22222222-2222-2222-2222-222222222222','Go','2026-01-02')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var lines int
	rep, err := RenameDuplicateWorkflowRows(ctx, conn, Options{}, func(string, ...any) { lines++ })
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if len(rep.Renamed) != 3 || lines != 3 {
		t.Fatalf("renamed=%d logged=%d, want 3 and 3", len(rep.Renamed), lines)
	}
	names := func(table string) map[string]string {
		rs, err := conn.Query(ctx, `SELECT id::text, name FROM `+table)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		m := map[string]string{}
		for rs.Next() {
			var id, n string
			if err := rs.Scan(&id, &n); err != nil {
				t.Fatal(err)
			}
			m[id] = n
		}
		return m
	}
	st := names("workflowstates")
	for id, want := range map[string]string{
		"11111111-1111-1111-1111-111111111111": "Open",
		"22222222-2222-2222-2222-222222222222": "Open (duplicate 22222222)",
		"33333333-3333-3333-3333-333333333333": "Todo",
		"44444444-4444-4444-4444-444444444444": "Todo (duplicate 44444444)",
	} {
		if st[id] != want {
			t.Errorf("state %s = %q, want %q", id, st[id], want)
		}
	}
	tr := names("workflowtransitions")
	if len(tr) != 2 || tr["aaaaaaaa-0000-0000-0000-000000000001"] != "Go" || tr["bbbbbbbb-0000-0000-0000-000000000002"] != "Go (duplicate bbbbbbbb)" {
		t.Errorf("transitions = %v", tr)
	}
	var refs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM workflowtransitions WHERE from_state_id='11111111-1111-1111-1111-111111111111'`).Scan(&refs); err != nil || refs != 2 {
		t.Errorf("transition endpoints repointed: refs=%d err=%v", refs, err)
	}

	again, err := RenameDuplicateWorkflowRows(ctx, conn, Options{}, nil)
	if err != nil || len(again.Renamed) != 0 {
		t.Fatalf("rerun = %+v, %v; want no-op", again, err)
	}
}

func TestRenameDuplicateWorkflowRows_NoTables(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	rep, err := RenameDuplicateWorkflowRows(ctx, conn, Options{}, nil)
	if err != nil || len(rep.Renamed) != 0 {
		t.Fatalf("got %+v, %v; want no-op", rep, err)
	}
}

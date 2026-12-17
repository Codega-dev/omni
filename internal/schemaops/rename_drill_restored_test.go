//go:build integration

package schemaops

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/migration"
)

// refuseLive stops a drill on the live database. It asks the connection, so
// no spelling of the DSN gets past it.
func refuseLive(t *testing.T, ctx context.Context, conn *pgx.Conn) {
	t.Helper()
	var db string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatal(err)
	}
	if db == "omni" {
		t.Fatalf("the rename drill refuses to run against the live %q database", db)
	}
}

// restored reports whether the database came from a running omni: it holds
// the schema fragments that omni converged.
func restored(t *testing.T, ctx context.Context, conn *pgx.Conn) bool {
	t.Helper()
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('schema_fragments') IS NOT NULL`).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	if !ok {
		return false
	}
	frags, err := LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	return len(frags) > 0
}

// rehearseRestored swaps fragment name for dsl in the stored schema and
// applies it as an approval does. Beyond what the stored schema already plans,
// only renames may be planned; every row of every table a rename touches must
// come through with the same ids and content.
func rehearseRestored(t *testing.T, ctx context.Context, conn *pgx.Conn, name, dsl string) {
	frags, err := LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	plan := func(frags []Fragment) []migration.Op {
		t.Helper()
		s, err := Parse(MergeSchemaFragments(frags))
		if err != nil {
			t.Fatalf("parse the merged schema: %v", err)
		}
		ops, err := migration.Plan(ctx, conn, s, migration.PlanOptions{AllowDestructive: true})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		return ops
	}
	standing := map[string]bool{}
	for _, op := range plan(frags) {
		standing[op.SQL()] = true
		if !isRenameOp(op) {
			t.Logf("already planned before the fragment: %s", op.Description())
		}
	}
	next := WithFragment(frags, name, dsl)
	if len(next) != len(frags) {
		t.Fatalf("the database has no fragment %q to replace", name)
	}
	merged := MergeSchemaFragments(next)
	s, err := Parse(merged)
	if err != nil {
		t.Fatalf("parse the merged schema: %v", err)
	}
	type kind struct{ old, new string }
	var kinds []kind
	for _, r := range s.Renames {
		if r.OldTable != "" && s.Tables[r.Table].Ticket != nil {
			kinds = append(kinds, kind{strings.ToLower(r.OldTable), strings.ToLower(r.Table)})
		}
	}
	if len(kinds) == 0 {
		t.Fatal("the fragment renames no ticket kind")
	}
	for _, op := range plan(next) {
		if standing[op.SQL()] {
			continue
		}
		t.Logf("plan: %s", op.Description())
		if op.Destructive() || !isRenameOp(op) {
			t.Errorf("not a rename: %s", op.Description())
		}
	}
	if t.Failed() {
		t.Fatal("nothing applied")
	}

	// digest is the row count and a hash of every row's content.
	digest := func(q string) (d string) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT count(*) || ' ' || coalesce(md5(string_agg(h, '' ORDER BY h)), '-') FROM (SELECT md5(x::text) AS h FROM (`+q+`) x) y`).Scan(&d); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return d
	}
	// The kind column is the one value a rename changes; give the old rows
	// their new name before comparing.
	renamed := func(col string) string {
		out := col
		for _, k := range kinds {
			out = "replace(" + out + ", '" + k.old + "', '" + k.new + "')"
		}
		return out
	}
	shared := map[string]string{
		"tickets":             `SELECT (to_jsonb(t) - 'kind' - 'updated_at')::text || ` + renamed("t.kind") + ` FROM tickets t`,
		"tickets, updated_at": `SELECT id, updated_at FROM tickets`,
		"comments":            `SELECT * FROM ticketcomments`,
		"links":               `SELECT * FROM ticketlinks`,
		"ticket log":          `SELECT id, ticket_id, from_state_id, to_state_id, message FROM ticketlog`,
		"workflow states":     `SELECT (to_jsonb(w) - 'ticket_kind' - 'updated_at')::text || coalesce(` + renamed("w.ticket_kind") + `, '') FROM workflowstates w`,
		"transitions":         `SELECT * FROM workflowtransitions`,
		"role permissions":    `SELECT (to_jsonb(p) - 'resource' - 'updated_at')::text || coalesce(` + renamed("p.resource") + `, '') FROM rolepermissions p`,
	}
	before := map[string]string{}
	for what, q := range shared {
		before[what] = digest(q)
	}
	for _, k := range kinds {
		before[k.new] = digest(`SELECT ROW(d.*) FROM ` + k.old + `_data d`)
	}

	start := time.Now()
	if _, err := Apply(ctx, conn, merged, false); err != nil {
		t.Fatalf("apply: %v", err)
	}
	t.Logf("applied in %s", time.Since(start).Round(time.Millisecond))

	for what, q := range shared {
		if got := digest(q); got != before[what] {
			t.Errorf("%s changed: %s, was %s", what, got, before[what])
		} else {
			t.Logf("%s unchanged: %s", what, got)
		}
	}
	for _, k := range kinds {
		if got := digest(`SELECT ROW(d.*) FROM ` + k.new + `_data d`); got != before[k.new] {
			t.Errorf("%s changed: %s, was %s", k.new, got, before[k.new])
		} else {
			t.Logf("%s unchanged: %s", k.new, got)
		}
		var rows, view, old int
		var gone bool
		if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM `+k.new+`_data), (SELECT count(*) FROM `+k.new+`),
			(SELECT count(*) FROM tickets WHERE kind = $1) + (SELECT count(*) FROM workflowstates WHERE ticket_kind = $1),
			to_regclass($1) IS NULL AND to_regclass($1 || '_data') IS NULL`, k.old).Scan(&rows, &view, &old, &gone); err != nil {
			t.Fatal(err)
		}
		if rows != view || old != 0 || !gone {
			t.Errorf("%s: %d rows, %d through its view, %d rows still named %s, old relations gone: %v", k.new, rows, view, old, k.old, gone)
		}
	}
	for _, op := range plan(next) {
		if !standing[op.SQL()] && op.SQL() != "" {
			if rr, ok := op.(migration.RenameRows); ok && rr.Rows == 0 {
				continue
			}
			t.Errorf("still planned after the apply: %s", op.Description())
		}
	}
}

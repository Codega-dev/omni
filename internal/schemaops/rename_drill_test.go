//go:build integration

// The table-rename drill: an operator-facing rehearsal of a ticket-kind
// table rename, modelled on the restore drill (cmd/omni-backup). Like
// OMNI_RESTORE_DRILL it is opt-in, but it names two things: the database
// to rehearse on and the fragment file that carries the rename.
//
//	OMNI_RENAME_DRILL           a database DSN — a database restored from
//	                          a live backup; never the live `omni`
//	OMNI_RENAME_DRILL_FRAGMENT  a path to the schema fragment file whose
//	                          rename block renames a ticket kind's table
//
// On the database the drill lays the "before" shape — the old ticket
// kind plus a ticket of it, a comment, a second ticket and a link —
// then applies the fragment's rename. It checks that only rename ops
// were planned and that every ticket id, comment, link and count of the
// renamed kind is unchanged: the rename moves the kind's label, never a
// row. It refuses a database named `omni`, so it cannot run on a live
// one.
//
//	go test -tags integration -run TestRenameDrill ./internal/schemaops/...
package schemaops

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
)

// renameDrillV1Template is the drill's "before" schema: the core tables
// a rename must leave in place, plus the old ticket kind. The fragment
// file's rename block names the kind (its `table <Old>` line) and the
// column it renames, and the drill fills them in, so the before shape
// always matches the rename under test. The fragment itself must be a
// complete schema — a table the fragment omits is a table the apply
// drops.
const renameDrillV1Template = `
table Tickets {
  id    uuid pk default(gen_random_uuid())
  kind  text filter default('ticket')
  title text filter sort
}

table TicketComments {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid      ->Tickets.id  filter
  body      text
}

table TicketLinks {
  id             uuid pk default(gen_random_uuid())
  from_ticket_id uuid      ->Tickets.id  filter
  to_ticket_id   uuid      ->Tickets.id  filter
  kind           text      filter
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

ticket %s {
  %s  int ?
  note text ? filter
}
`

// Fixed ids for the drill's representative rows: the rename must leave
// every one of them in place, under the new kind name.
const (
	drillTicketID  = "33333333-3333-3333-3333-333333333333"
	drillLinkedID  = "44444444-4444-4444-4444-444444444444"
	drillCommentID = "55555555-5555-5555-5555-555555555555"
	drillLinkID    = "66666666-6666-6666-6666-666666666666"
	drillStateID   = "77777777-7777-7777-7777-777777777777"
)

// TestRenameDrill rehearses a ticket-kind table rename against the
// database OMNI_RENAME_DRILL names, applying the fragment
// OMNI_RENAME_DRILL_FRAGMENT names. It is opt-in and refuses the live
// `omni` database.
func TestRenameDrill(t *testing.T) {
	dsn := os.Getenv("OMNI_RENAME_DRILL")
	fragPath := os.Getenv("OMNI_RENAME_DRILL_FRAGMENT")
	if dsn == "" || fragPath == "" {
		t.Skip("set OMNI_RENAME_DRILL (a database DSN) and OMNI_RENAME_DRILL_FRAGMENT (a fragment file) to run the rename drill")
	}
	if db := dsnDatabase(dsn); db == "omni" {
		t.Fatalf("the rename drill refuses to run against the live %q database (got %q)", "omni", db)
	}
	frag, err := os.ReadFile(fragPath)
	if err != nil {
		t.Fatalf("read the rename fragment %s: %v", fragPath, err)
	}
	v2, err := parser.Parse(fragPath, frag)
	if err != nil {
		t.Fatalf("parse the fragment %s: %v", fragPath, err)
	}
	rn, ok := tableRenameOf(v2)
	if !ok {
		t.Fatalf("the fragment %s carries no table rename (no `table <Old>` line in a rename block)", fragPath)
	}
	if len(rn.Columns) == 0 {
		t.Fatalf("the fragment's rename of %q carries no column line; the drill renames a column with the table", rn.Table)
	}
	oldKind := strings.ToLower(rn.OldTable)
	newKind := strings.ToLower(rn.Table)
	oldCol := strings.ToLower(rn.Columns[0].From)
	newCol := strings.ToLower(rn.Columns[0].To)
	oldData := oldKind + "_data"
	newData := newKind + "_data"

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the drill database (named %q): %v", dsnDatabase(dsn), err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })

	// The before shape: the old kind, then representative rows — a
	// ticket of the renamed kind, a comment on it, a second ticket and
	// a link between them, and a workflow state. Fixed ids and ON
	// CONFLICT DO NOTHING: a restored database keeps whatever it
	// already holds, a fresh one gets exactly this.
	v1 := fmt.Sprintf(renameDrillV1Template, rn.OldTable, rn.Columns[0].From)
	if _, err := Apply(ctx, conn, []byte(v1), false); err != nil {
		t.Fatalf("apply the drill's v1 base: %v", err)
	}
	seed := []string{
		fmt.Sprintf(`INSERT INTO tickets (id, kind, title) VALUES ('%s', '%s', 'keep me') ON CONFLICT DO NOTHING`, drillTicketID, oldKind),
		fmt.Sprintf(`INSERT INTO %s (id, %s, note) VALUES ('%s', 7, 'keep note') ON CONFLICT DO NOTHING`, oldData, oldCol, drillTicketID),
		fmt.Sprintf(`INSERT INTO tickets (id, kind, title) VALUES ('%s', 'ticket', 'the link target') ON CONFLICT DO NOTHING`, drillLinkedID),
		fmt.Sprintf(`INSERT INTO ticketcomments (id, ticket_id, body) VALUES ('%s', '%s', 'keep comment') ON CONFLICT DO NOTHING`, drillCommentID, drillTicketID),
		fmt.Sprintf(`INSERT INTO ticketlinks (id, from_ticket_id, to_ticket_id, kind) VALUES ('%s', '%s', '%s', 'blocks') ON CONFLICT DO NOTHING`, drillLinkID, drillTicketID, drillLinkedID),
		fmt.Sprintf(`INSERT INTO workflowstates (id, ticket_kind, name) VALUES ('%s', '%s', 'open') ON CONFLICT DO NOTHING`, drillStateID, oldKind),
	}
	for _, sql := range seed {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}

	// The before picture: every id the renamed kind holds, and the
	// database's row counts.
	ticketIDs := idList(t, ctx, conn, `SELECT id FROM tickets WHERE kind = $1 ORDER BY id`, oldKind)
	commentOf := idPairMap(t, ctx, conn,
		`SELECT id, ticket_id FROM ticketcomments WHERE ticket_id IN (SELECT id FROM tickets WHERE kind = $1)`, oldKind)
	linkEnds := idLinkMap(t, ctx, conn,
		`SELECT id, from_ticket_id, to_ticket_id FROM ticketlinks WHERE from_ticket_id IN (SELECT id FROM tickets WHERE kind = $1) OR to_ticket_id IN (SELECT id FROM tickets WHERE kind = $1)`, oldKind)
	nBefore := rowCounts(t, ctx, conn)

	// Only renames are planned: no drop, no create, nothing
	// destructive.
	ops, err := migration.Plan(ctx, conn, v2, migration.PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("plan the fragment: %v", err)
	}
	if len(ops) == 0 {
		t.Fatal("the fragment planned nothing — the rename is not in flight on this database")
	}
	for i, op := range ops {
		if op.Destructive() {
			t.Errorf("op %d (%s) is destructive; a table rename must be non-destructive", i, op.Description())
		}
		if !isRenameOp(op) {
			t.Errorf("op %d (%s) is not a rename op; only renames may be planned", i, op.Description())
		}
	}

	// Apply the fragment: one transaction, the rename and the kind's
	// identity rewrites together.
	if _, err := Apply(ctx, conn, frag, false); err != nil {
		t.Fatalf("apply the fragment: %v", err)
	}

	// Every ticket id of the renamed kind survives under the new name.
	for _, id := range ticketIDs {
		var kind string
		if err := conn.QueryRow(ctx, `SELECT kind FROM tickets WHERE id = $1`, id).Scan(&kind); err != nil {
			t.Fatalf("ticket %s vanished after the rename: %v", id, err)
		}
		if kind != newKind {
			t.Errorf("ticket %s kind = %q after the rename, want %q", id, kind, newKind)
		}
	}
	// Comments keep their ids and stay attached to the same ticket.
	for id, ticket := range commentOf {
		var got string
		if err := conn.QueryRow(ctx, `SELECT ticket_id FROM ticketcomments WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatalf("comment %s vanished after the rename: %v", id, err)
		}
		if got != ticket {
			t.Errorf("comment %s ticket_id = %q, want %q (unchanged)", id, got, ticket)
		}
	}
	// Links keep their ids and their endpoints.
	for id, ends := range linkEnds {
		var from, to string
		if err := conn.QueryRow(ctx, `SELECT from_ticket_id, to_ticket_id FROM ticketlinks WHERE id = $1`, id).Scan(&from, &to); err != nil {
			t.Fatalf("link %s vanished after the rename: %v", id, err)
		}
		if [2]string{from, to} != ends {
			t.Errorf("link %s endpoints = (%q → %q), want (%q → %q) (unchanged)", id, from, to, ends[0], ends[1])
		}
	}
	// The counts did not move: the rename adds and loses no row.
	nAfter := rowCounts(t, ctx, conn)
	if nBefore != nAfter {
		t.Errorf("row counts moved %d → %d; the rename must not add or lose a row", nBefore, nAfter)
	}
	// The renamed kind's data and column took the new names; the row
	// kept its id and values.
	var stage int
	var note string
	if err := conn.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s, note FROM %s WHERE id = $1`, newCol, newData), drillTicketID).Scan(&stage, &note); err != nil {
		t.Fatalf("read the renamed extension row: %v", err)
	}
	if stage != 7 || note != "keep note" {
		t.Errorf("extension row = (%d, %q), want (7, %q)", stage, note, "keep note")
	}
	// The workflow state followed the kind, and the old table is gone.
	var wfKind string
	if err := conn.QueryRow(ctx, `SELECT ticket_kind FROM workflowstates WHERE id = $1`, drillStateID).Scan(&wfKind); err != nil {
		t.Fatalf("read the workflow state: %v", err)
	}
	if wfKind != newKind {
		t.Errorf("workflow state kind = %q, want %q", wfKind, newKind)
	}
	var relkind string
	if err := conn.QueryRow(ctx, `SELECT relkind::text FROM pg_class WHERE relname = $1`, oldData).Scan(&relkind); err == nil {
		t.Errorf("the old table %s still exists (relkind %q)", oldData, relkind)
	}
}

// tableRenameOf returns the first rename block that carries a `table`
// line — the table rename under drill.
func tableRenameOf(s ir.Schema) (ir.RenameDef, bool) {
	for _, r := range s.Renames {
		if r.OldTable != "" {
			return r, true
		}
	}
	return ir.RenameDef{}, false
}

// isRenameOp reports whether op belongs to the rename family a table
// rename plans: the table, column, constraint, index and row renames,
// the free-text rewrites, and the old kind's dead read view. Anything
// else — a drop, a create, a column add — is drift the drill refuses.
func isRenameOp(op migration.Op) bool {
	switch op.(type) {
	case migration.RenameTable, migration.RenameColumn, migration.RenameConstraint,
		migration.RenameIndex, migration.RenameRows, migration.RewriteText,
		migration.DropView:
		return true
	}
	return false
}

// idList returns the first column of every row q returns.
func idList(t *testing.T, ctx context.Context, conn *pgx.Conn, q string, arg string) []string {
	t.Helper()
	rows, err := conn.Query(ctx, q, arg)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", q, err)
	}
	return out
}

// idPairMap returns id → the second column, for rows of a two-column
// query whose first column is the id.
func idPairMap(t *testing.T, ctx context.Context, conn *pgx.Conn, q string, arg string) map[string]string {
	t.Helper()
	rows, err := conn.Query(ctx, q, arg)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, val string
		if err := rows.Scan(&id, &val); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[id] = val
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", q, err)
	}
	return out
}

// idLinkMap returns id → [from, to], for rows of a three-column query
// whose first column is the id.
func idLinkMap(t *testing.T, ctx context.Context, conn *pgx.Conn, q string, arg string) map[string][2]string {
	t.Helper()
	rows, err := conn.Query(ctx, q, arg)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	out := map[string][2]string{}
	for rows.Next() {
		var id, from, to string
		if err := rows.Scan(&id, &from, &to); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[id] = [2]string{from, to}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", q, err)
	}
	return out
}

// rowCounts returns the total rows in the three tables a rename must
// leave untouched, as one comparable number.
func rowCounts(t *testing.T, ctx context.Context, conn *pgx.Conn) int {
	t.Helper()
	var nTickets, nComments, nLinks int
	if err := conn.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM tickets),
		        (SELECT count(*) FROM ticketcomments),
		        (SELECT count(*) FROM ticketlinks)`).Scan(&nTickets, &nComments, &nLinks); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return nTickets*1000000 + nComments*1000 + nLinks
}

// dsnDatabase extracts the database name from a postgres DSN — the path
// component of `postgres://host:port/<db>[?query]`, or the query's dbname.
// It returns "" when no database is named.
func dsnDatabase(dsn string) string {
	base, query, _ := strings.Cut(dsn, "?")
	if i := strings.LastIndex(base, "/"); i >= 0 {
		if db := base[i+1:]; db != "" {
			return db
		}
	}
	for _, part := range strings.Split(query, "&") {
		if k, v, ok := strings.Cut(part, "="); ok && k == "dbname" {
			return v
		}
	}
	return ""
}

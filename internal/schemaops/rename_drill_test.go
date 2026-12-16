//go:build integration

// The table-rename drill: an operator-facing rehearsal of a ticket-kind
// table rename, modelled on the restore drill (cmd/omni-backup). Like
// OMNI_RESTORE_DRILL it is opt-in — set OMNI_RENAME_DRILL to run it — and
// like every drill it must never touch the live appliance database, so it
// refuses to run when the maintenance DSN resolves to the `omni` database.
//
// The drill rehearses the whole in-place rename path against a throwaway
// scratch database (created on the maintenance server, dropped on cleanup —
// the same isolation the fragment integration tests use): a "1.0" schema with
// a ticket kind and representative rows, then the "2.0" upgrade whose rename
// block renames the kind's table and one of its columns. It asserts the plan
// is non-destructive, the apply converges in one transaction, and the kind's
// identity — ticket rows, workflow states, saved-view and board-layout text —
// follows the rename while every row keeps its id. A second apply must be a
// no-op: the drill is also the idempotence proof.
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
)

const renameDrillV1 = `
table Tickets {
  id    uuid pk default(gen_random_uuid())
  kind  text filter default('ticket')
  title text filter sort
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

table SavedViews {
  id     uuid pk default(gen_random_uuid())
  name   text filter
  title  text filter
  source text
}

table SavedBoardLayouts {
  id        uuid pk default(gen_random_uuid())
  scope_key text filter
  layout    text
}

ticket DevPlans {
  level int ?
  note  text ? filter
}
`

const renameDrillV2 = `
table Tickets {
  id    uuid pk default(gen_random_uuid())
  kind  text filter default('ticket')
  title text filter sort
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
}

table SavedViews {
  id     uuid pk default(gen_random_uuid())
  name   text filter
  title  text filter
  source text
}

table SavedBoardLayouts {
  id        uuid pk default(gen_random_uuid())
  scope_key text filter
  layout    text
}

ticket Epics {
  stage int ?
  note  text ? filter
}

rename Epics {
  table DevPlans
  column level stage
  since "2.0"
}
`

// TestRenameDrill rehearses a ticket-kind table rename end to end. It is
// opt-in (OMNI_RENAME_DRILL) and refuses the live `omni` database.
func TestRenameDrill(t *testing.T) {
	if os.Getenv("OMNI_RENAME_DRILL") == "" {
		t.Skip("set OMNI_RENAME_DRILL to run the table-rename drill")
	}
	if db := dsnDatabase(schemaopsDSN()); db == "omni" {
		t.Fatalf("the rename drill refuses to run against the live %q database (got %q)", "omni", db)
	}
	ctx := context.Background()
	conn := schemaopsPool(t)

	// 1.0: the old kind, its read view, and rows under the old name.
	res, err := Apply(ctx, conn, []byte(renameDrillV1), false)
	if err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	if res.NoOp {
		t.Fatal("v1 apply planned nothing on a fresh database")
	}
	const ticketID = "33333333-3333-3333-3333-333333333333"
	seed := []string{
		`INSERT INTO tickets (id, kind, title) VALUES ('` + ticketID + `', 'devplans', 'keep me')`,
		`INSERT INTO devplans_data (id, level, note) VALUES ('` + ticketID + `', 7, 'keep note')`,
		`INSERT INTO workflowstates (ticket_kind, name) VALUES ('devplans', 'open')`,
		`INSERT INTO savedviews (name, title, source) VALUES ('DevPlans board', 'My DevPlans view', 'source: DevPlans devPlans')`,
		`INSERT INTO savedboardlayouts (scope_key, layout) VALUES ('default', '{"sort":"devPlans"}')`,
	}
	for _, sql := range seed {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}

	// The upgrade: one non-destructive plan, applied in one transaction.
	plan, err := Plan(ctx, conn, []byte(renameDrillV2))
	if err != nil {
		t.Fatalf("plan v2: %v", err)
	}
	if plan.Destructive {
		t.Fatalf("v2 rename plan must be non-destructive, got:\n%s", stepsSummary(plan.Steps))
	}
	res, err = Apply(ctx, conn, []byte(renameDrillV2), false)
	if err != nil {
		t.Fatalf("apply v2: %v", err)
	}

	// The extension table and column took the new names; the row kept
	// its data and id.
	var stage int
	var note string
	if err := conn.QueryRow(ctx,
		`SELECT stage, note FROM epics_data WHERE id = $1`, ticketID).Scan(&stage, &note); err != nil {
		t.Fatalf("read extension row: %v", err)
	}
	if stage != 7 || note != "keep note" {
		t.Errorf("extension row = (%d, %q), want (7, %q)", stage, note, "keep note")
	}
	// The kind's identity moved everywhere it is stored, and the old
	// table and read view are gone.
	assertRenamedIdentity(t, ctx, conn, ticketID)

	// A second apply is a no-op: the rename is no longer in flight, the
	// identity UPDATEs match zero rows, and the DDL converged.
	again, err := Plan(ctx, conn, []byte(renameDrillV2))
	if err != nil {
		t.Fatalf("re-plan: %v", err)
	}
	if !again.NoOp {
		t.Errorf("re-plan must be a no-op, got:\n%s", stepsSummary(again.Steps))
	}
	if _, err := Apply(ctx, conn, []byte(renameDrillV2), false); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	assertRenamedIdentity(t, ctx, conn, ticketID)
}

// assertRenamedIdentity checks that every trace of the old kind name is
// gone and the new name is in place, after the drill's rename.
func assertRenamedIdentity(t *testing.T, ctx context.Context, conn *pgx.Conn, ticketID string) {
	t.Helper()
	var kind, title string
	if err := conn.QueryRow(ctx, `SELECT kind, title FROM tickets WHERE id = $1`, ticketID).Scan(&kind, &title); err != nil {
		t.Fatalf("read ticket: %v", err)
	}
	if kind != "epics" || title != "keep me" {
		t.Errorf("ticket = (%q, %q), want (epics, keep me)", kind, title)
	}
	var wKind string
	if err := conn.QueryRow(ctx, `SELECT ticket_kind FROM workflowstates WHERE name = 'open'`).Scan(&wKind); err != nil {
		t.Fatalf("read workflow state: %v", err)
	}
	if wKind != "epics" {
		t.Errorf("workflow state kind = %q, want epics", wKind)
	}
	var vName, vTitle, vSource string
	if err := conn.QueryRow(ctx, `SELECT name, title, source FROM savedviews`).Scan(&vName, &vTitle, &vSource); err != nil {
		t.Fatalf("read saved view: %v", err)
	}
	if vName != "Epics board" || vTitle != "My Epics view" || vSource != "source: Epics epics" {
		t.Errorf("saved view = (%q, %q, %q), want the kind name rewritten in every text", vName, vTitle, vSource)
	}
	var layout string
	if err := conn.QueryRow(ctx, `SELECT layout FROM savedboardlayouts`).Scan(&layout); err != nil {
		t.Fatalf("read board layout: %v", err)
	}
	if layout != `{"sort":"epics"}` {
		t.Errorf("board layout = %q, want the kind name rewritten", layout)
	}
	var relkind string
	if err := conn.QueryRow(ctx, `SELECT relkind::text FROM pg_class WHERE relname IN ('devplans_data', 'devplans')`).Scan(&relkind); err == nil {
		t.Errorf("old table or read view still exists (relkind %q)", relkind)
	}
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

// stepsSummary renders steps one per line for a failure message.
func stepsSummary(steps []Step) string {
	var b strings.Builder
	for i, s := range steps {
		fmt.Fprintf(&b, "%d: %s\n", i, s.Description)
	}
	return b.String()
}

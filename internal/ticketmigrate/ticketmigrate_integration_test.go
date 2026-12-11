//go:build integration

// End-to-end restructure test against a live Postgres:
// old fat-Tickets schema → seed template-discriminated rows →
// ticketmigrate.Run (twice — idempotency) → destructive apply of the
// new anchor+extension schema → read views. Uses the migration test
// database (CODEGEN_TEST_DATABASE_URL or the codegen_migration_test
// default).
package ticketmigrate

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
)

// testDSN deliberately does NOT share the migration package's database:
// both packages reset the public schema, and `go test ./...` runs
// packages in parallel — sharing would let the resets race.
func testDSN() string {
	if v := os.Getenv("TICKETMIGRATE_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/codegen_ticketmigrate_test?sslmode=disable"
}

// oldDSL is the essential pre-restructure framework shape.
const oldDSL = `
table Groups {
  id   uuid pk default(gen_random_uuid())
  name text
}

table Users {
  id    uuid pk default(gen_random_uuid())
  email text unique
}

table TicketTemplates {
  id   uuid pk default(gen_random_uuid())
  name text unique filter
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  template_id uuid    ->TicketTemplates.id  filter
  name        text    filter
  category    enum(open,in_progress,done)  filter
  kind        enum(initial,human,plugin,terminal)
}

table Tickets {
  id           uuid    pk default(gen_random_uuid())
  group_id     uuid        ->Groups.id  filter
  path         ltree       filter sort
  parent_id    uuid    ?   ->Tickets.id  filter
  title        text        filter sort
  description  text    ?
  data         jsonb       default('{}')
  template_id  uuid    ?   ->TicketTemplates.id  filter
  state_id     uuid    ?   ->WorkflowStates.id  filter
  reporter_id  uuid        ->Users.id  filter
  priority     enum(trivial,low,medium,high,urgent)  default('medium')  filter sort
  story_points int     ?   filter sort
  start_date   timestamptz ? filter sort
  end_date     timestamptz ? filter sort
  resolved_at  timestamptz ? filter sort
  @scoped
}

table TicketComments {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid ->Tickets.id  filter
  body      text
}
`

// newDSL is the essential post-restructure shape (mirrors schema.dsl).
const newDSL = `
table Groups {
  id   uuid pk default(gen_random_uuid())
  name text
}

table Users {
  id    uuid pk default(gen_random_uuid())
  email text unique
}

table TicketTemplates {
  id   uuid pk default(gen_random_uuid())
  name text unique filter
}

table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  template_id uuid ?  ->TicketTemplates.id  filter
  ticket_kind text ?  filter check((template_id is null) <> (ticket_kind is null))
  name        text    filter
  category    enum(open,in_progress,done)  filter
  kind        enum(initial,human,plugin,terminal)
}

table Tickets {
  id           uuid    pk default(gen_random_uuid())
  group_id     uuid        ->Groups.id  filter
  kind         text        filter sort default('ticket')
  path         ltree       filter sort
  parent_id    uuid    ?   ->Tickets.id  filter
  title        text        filter sort
  state_id     uuid    ?   ->WorkflowStates.id  filter
  owner_user_id  uuid        ->Users.id  filter
  @scoped
}

table TicketComments {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid ->Tickets.id  filter
  body      text
}

ticket TemplateTickets {
  description  text ?
  data         jsonb   default('{}')
  template_id  uuid ?  ->TicketTemplates.id  filter
  priority     enum(trivial,low,medium,high,urgent)  default('medium')  filter sort
  story_points int  ?  filter sort
  start_date   timestamptz ? filter sort
  end_date     timestamptz ? filter sort
  resolved_at  timestamptz ? filter sort
}

ticket Requirements {
  origin   enum(authored,extracted,inherited)  default('authored')  filter
  test_ref text ?  filter
  details  text ?
  tree     jsonb ?
  tests    jsonb ?
}

ticket Bugs {
  severity       enum(low,medium,high,critical) ? filter sort
  requirement_id uuid ? ->Tickets.id  filter
  filed_by       text ? filter
  description    text ?
  data           jsonb  default('{}')
}

ticket Tests {
  test_ref    text    filter
  state       enum(pass,fail,unknown)  default('unknown')  filter
  last_run_at timestamptz ? sort
}
`

type fixture struct {
	t    *testing.T
	conn *pgx.Conn
	ids  map[string]string // seeded row handles
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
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
	f := &fixture{t: t, conn: conn, ids: map[string]string{}}
	f.apply(oldDSL)
	f.seed()
	return f
}

func (f *fixture) apply(dsl string) {
	f.t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		f.t.Fatalf("parse: %v", err)
	}
	if _, err := migration.Migrate(context.Background(), f.conn, s, migration.PlanOptions{AllowDestructive: true}); err != nil {
		f.t.Fatalf("migrate: %v", err)
	}
	if sql := migration.GenerateTicketViewDDL(s); sql != "" {
		if _, err := f.conn.Exec(context.Background(), sql); err != nil {
			f.t.Fatalf("view DDL: %v", err)
		}
	}
}

// one inserts a row and stores its returned id under key.
func (f *fixture) one(key, sql string, args ...any) {
	f.t.Helper()
	var id string
	if err := f.conn.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("seed %s: %v", key, err)
	}
	f.ids[key] = id
}

// seed builds the pre-restructure world: templates, workflow states,
// a component node with a requirement under it (data.origin/test_ref/
// tree), a bug, a test, a Feature ticket, and a comment on the
// requirement.
func (f *fixture) seed() {
	f.t.Helper()
	f.one("group", `INSERT INTO groups (name) VALUES ('g') RETURNING id`)
	f.one("user", `INSERT INTO users (email) VALUES ('u@x') RETURNING id`)
	for _, tmpl := range []string{"Component", "Requirement", "Bug", "Test", "Feature"} {
		f.one("tmpl:"+tmpl, `INSERT INTO tickettemplates (name) VALUES ($1) RETURNING id`, tmpl)
	}
	f.one("st:req:proposed",
		`INSERT INTO workflowstates (template_id, name, category, kind) VALUES ($1, 'proposed', 'open', 'initial') RETURNING id`,
		f.ids["tmpl:Requirement"])
	f.one("st:feat:proposed",
		`INSERT INTO workflowstates (template_id, name, category, kind) VALUES ($1, 'proposed', 'open', 'initial') RETURNING id`,
		f.ids["tmpl:Feature"])

	f.one("comp",
		`INSERT INTO tickets (group_id, path, title, template_id, reporter_id, data)
		 VALUES ($1, 'comp1', 'glimmer/inputs', $2, $3, '{"component":"glimmer/inputs"}') RETURNING id`,
		f.ids["group"], f.ids["tmpl:Component"], f.ids["user"])
	f.one("req",
		`INSERT INTO tickets (group_id, path, parent_id, title, description, template_id, state_id, reporter_id, data)
		 VALUES ($1, 'comp1.req1', $2, 'must focus on click', '- detail one', $3, $4, $5,
		         '{"origin":"extracted","test_ref":"focus_test.go:TestFocus","tree":[{"id":"n1","text":"sub"}]}') RETURNING id`,
		f.ids["group"], f.ids["comp"], f.ids["tmpl:Requirement"], f.ids["st:req:proposed"], f.ids["user"])
	f.one("bug",
		`INSERT INTO tickets (group_id, path, title, description, template_id, reporter_id, data)
		 VALUES ($1, 'bug1', 'crash on resize', 'repro: resize fast', $2, $3,
		         jsonb_build_object('filed_by', 'human', 'requirement_id', $4::text)) RETURNING id`,
		f.ids["group"], f.ids["tmpl:Bug"], f.ids["user"], f.ids["req"])
	f.one("test",
		`INSERT INTO tickets (group_id, path, title, template_id, reporter_id, data)
		 VALUES ($1, 'test1', 'focus_test.go:TestFocus', $2, $3,
		         '{"test_ref":"focus_test.go:TestFocus","state":"pass"}') RETURNING id`,
		f.ids["group"], f.ids["tmpl:Test"], f.ids["user"])
	f.one("feat",
		`INSERT INTO tickets (group_id, path, title, description, template_id, reporter_id, priority)
		 VALUES ($1, 'feat1', 'dark mode', 'someday', $2, $3, 'high') RETURNING id`,
		f.ids["group"], f.ids["tmpl:Feature"], f.ids["user"])
	f.one("comment",
		`INSERT INTO ticketcomments (ticket_id, body) VALUES ($1, 'looks right') RETURNING id`,
		f.ids["req"])
}

func (f *fixture) scanOne(dest any, sql string, args ...any) {
	f.t.Helper()
	if err := f.conn.QueryRow(context.Background(), sql, args...).Scan(dest); err != nil {
		f.t.Fatalf("query %s: %v", sql, err)
	}
}

// TestRestructure_EndToEnd is the deployment sequence in miniature:
// migrate (twice), destructive apply, then assert the new world.
func TestRestructure_EndToEnd(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	rep, err := Run(ctx, f.conn, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The legacy Component template ticket has no typed kind now, so it
	// falls through to the templatetickets catch-all alongside Feature — two
	// template tickets, no components.
	if rep.Requirements != 1 || rep.Bugs != 1 || rep.Tests != 1 || rep.TemplateTickets != 2 {
		t.Fatalf("counts: %+v", rep)
	}
	if rep.StatesRekeyed != 1 {
		t.Fatalf("states re-keyed: %+v", rep)
	}

	// Idempotent: a second run converts nothing and breaks nothing.
	rep2, err := Run(ctx, f.conn, Options{})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if rep2.Requirements+rep2.Bugs+rep2.Tests+rep2.TemplateTickets != 0 {
		t.Fatalf("second run converted rows: %+v", rep2)
	}

	// Plan 101: the reporter_id → owner_user_id column rename runs between
	// the restructure and the destructive apply, so the apply plans no
	// column drop/add and every row keeps its owner.
	if _, err := RenameTicketOwnerColumn(ctx, f.conn, Options{}); err != nil {
		t.Fatalf("owner rename: %v", err)
	}

	// The destructive apply converges this tool's DDL and drops the
	// moved columns.
	f.apply(newDSL)

	var s string
	f.scanOne(&s, `SELECT kind FROM tickets WHERE id = $1`, f.ids["req"])
	if s != "requirements" {
		t.Errorf("requirement kind = %q", s)
	}
	f.scanOne(&s, `SELECT origin FROM requirements_data WHERE id = $1`, f.ids["req"])
	if s != "extracted" {
		t.Errorf("origin = %q", s)
	}
	f.scanOne(&s, `SELECT tree::text FROM requirements_data WHERE id = $1`, f.ids["req"])
	if s == "" || s == "null" {
		t.Errorf("tree not carried: %q", s)
	}
	// The read view merges anchor + extension and the tree survived.
	f.scanOne(&s, `SELECT test_ref FROM requirements WHERE title = 'must focus on click'`)
	if s != "focus_test.go:TestFocus" {
		t.Errorf("view test_ref = %q", s)
	}
	// Bug promotion: typed requirement link + filed_by, data preserved.
	f.scanOne(&s, `SELECT requirement_id::text FROM bugs_data WHERE id = $1`, f.ids["bug"])
	if s != f.ids["req"] {
		t.Errorf("bug requirement_id = %q", s)
	}
	f.scanOne(&s, `SELECT filed_by FROM bugs WHERE id = $1`, f.ids["bug"])
	if s != "human" {
		t.Errorf("bug filed_by = %q", s)
	}
	// Test promotion.
	f.scanOne(&s, `SELECT state FROM tests_data WHERE id = $1`, f.ids["test"])
	if s != "pass" {
		t.Errorf("test state = %q", s)
	}
	// Feature stayed templated: a TemplateTickets row keeping its
	// template ref and priority.
	f.scanOne(&s, `SELECT kind FROM tickets WHERE id = $1`, f.ids["feat"])
	if s != "templatetickets" {
		t.Errorf("feature kind = %q", s)
	}
	f.scanOne(&s, `SELECT template_id::text FROM templatetickets_data WHERE id = $1`, f.ids["feat"])
	if s != f.ids["tmpl:Feature"] {
		t.Errorf("feature template ref = %q", s)
	}
	f.scanOne(&s, `SELECT priority FROM templatetickets WHERE id = $1`, f.ids["feat"])
	if s != "high" {
		t.Errorf("feature priority = %q", s)
	}
	// Workflow re-key: requirement state keyed by kind, feature state
	// still keyed by template.
	f.scanOne(&s, `SELECT ticket_kind FROM workflowstates WHERE id = $1`, f.ids["st:req:proposed"])
	if s != "requirements" {
		t.Errorf("requirement state ticket_kind = %q", s)
	}
	f.scanOne(&s, `SELECT template_id::text FROM workflowstates WHERE id = $1`, f.ids["st:feat:proposed"])
	if s != f.ids["tmpl:Feature"] {
		t.Errorf("feature state template = %q", s)
	}
	// The requirement kept its state pointer on the anchor.
	f.scanOne(&s, `SELECT state_id::text FROM tickets WHERE id = $1`, f.ids["req"])
	if s != f.ids["st:req:proposed"] {
		t.Errorf("requirement state_id = %q", s)
	}
	// Plan 101: the owner survived the reporter_id rename and the apply.
	f.scanOne(&s, `SELECT owner_user_id::text FROM tickets WHERE id = $1`, f.ids["req"])
	if s != f.ids["user"] {
		t.Errorf("requirement owner_user_id = %q, want the reporting user %q", s, f.ids["user"])
	}
	// And the rename made the apply a non-event for the anchor: re-planning
	// the new DSL finds no column drop/add left to do.
	ns, err := parser.Parse("new.dsl", []byte(newDSL))
	if err != nil {
		t.Fatalf("parse newDSL: %v", err)
	}
	ops, err := migration.Plan(ctx, f.conn, ns, migration.PlanOptions{})
	if err != nil {
		t.Fatalf("re-plan after owner rename: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("re-plan holds %d op(s), want none (the rename should have converged the anchor):", len(ops))
		for _, op := range ops {
			t.Errorf("  pending: %s", op.Description())
		}
	}
	// Cross-cutting comment untouched, tree intact.
	f.scanOne(&s, `SELECT ticket_id::text FROM ticketcomments WHERE id = $1`, f.ids["comment"])
	if s != f.ids["req"] {
		t.Errorf("comment ticket = %q", s)
	}
	var below bool
	f.scanOne(&below, `SELECT r.path <@ c.path FROM tickets r, tickets c WHERE r.id = $1 AND c.id = $2`,
		f.ids["req"], f.ids["comp"])
	if !below {
		t.Error("requirement no longer under its former component parent")
	}
	// The fat columns are gone from the anchor.
	var n int
	f.scanOne(&n, `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'tickets' AND column_name IN ('data','description','template_id','priority')`)
	if n != 0 {
		t.Errorf("%d fat columns survive on tickets", n)
	}
}

// TestRestructure_DryRun: counts are reported but nothing changes.
func TestRestructure_DryRun(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	rep, err := Run(ctx, f.conn, Options{DryRun: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Requirements != 1 || !rep.DryRun {
		t.Fatalf("dry-run report: %+v", rep)
	}
	var n int
	f.scanOne(&n, `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'tickets' AND column_name = 'kind'`)
	if n != 0 {
		t.Error("dry run left the kind column behind")
	}
}

// TestRestructure_RefusesPostRestructureDB: pointing the tool at an
// already-restructured database is an explicit error, not a silent
// no-op that could mask running it against the wrong DSN.
func TestRestructure_RefusesPostRestructureDB(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := Run(ctx, f.conn, Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := RenameTicketOwnerColumn(ctx, f.conn, Options{}); err != nil {
		t.Fatalf("owner rename: %v", err)
	}
	f.apply(newDSL)
	if _, err := Run(ctx, f.conn, Options{}); err == nil {
		t.Fatal("expected refusal on a post-restructure database")
	}
}

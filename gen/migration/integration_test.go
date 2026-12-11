//go:build integration

// Integration tests for the native migrator. They need a live
// Postgres on:
//
//	CODEGEN_TEST_DATABASE_URL (default:
//	  postgres://postgres:postgres@localhost:5432/codegen_migration_test
//	  ?sslmode=disable)
//
// Each test runs in its own freshly-reset public schema. The harness
// installs ltree unconditionally; vector / timescaledb are
// installed best-effort and the dependent tests skip if their
// extension is missing.
//
// Run with:
//
//	go test -tags integration ./gen/migration/...
package migration

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

const defaultIntegrationDB = "postgres://postgres:postgres@localhost:5432/codegen_migration_test?sslmode=disable"

func integrationDSN() string {
	if v := os.Getenv("CODEGEN_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return defaultIntegrationDB
}

// integrationConn opens a fresh connection, resets the public schema,
// installs ltree, and best-effort installs vector. The connection is
// closed via t.Cleanup so each test is self-contained.
func integrationConn(t *testing.T) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, integrationDSN())
	if err != nil {
		t.Skipf("no Postgres at %s: %v", integrationDSN(), err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })

	_, err = conn.Exec(ctx, `
		DROP SCHEMA IF EXISTS public CASCADE;
		CREATE SCHEMA public;
		CREATE EXTENSION IF NOT EXISTS ltree;
	`)
	if err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	// pgvector is optional — try install but don't fail the harness.
	_, _ = conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`)
	return conn
}

func hasExtension(t *testing.T, conn *pgx.Conn, name string) bool {
	t.Helper()
	var ok bool
	err := conn.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = $1)`, name,
	).Scan(&ok)
	if err != nil {
		t.Fatalf("check extension: %v", err)
	}
	return ok
}

func applyDSL(t *testing.T, conn *pgx.Conn, dsl string) []Op {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ops, err := Migrate(context.Background(), conn, s, PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return ops
}

// ---------- per-column-type introspection round-trips ----------

func TestIntegration_AllPrimitiveTypes_RoundTrip(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table T {
  id uuid pk default(gen_random_uuid())
  a  text
  b  int
  c  decimal
  d  bool
  e  date
  f  time
  g  timestamptz
  h  jsonb
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_LtreeRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Tree {
  id   uuid  pk default(gen_random_uuid())
  path ltree
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_VectorRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	if !hasExtension(t, conn, "vector") {
		t.Skip("pgvector not installed in test DB")
	}
	const dsl = `
table Chunks {
  id        uuid pk default(gen_random_uuid())
  embedding vector(384)
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

// ---------- index introspection ----------

func TestIntegration_UniqueAndCompositeIndexes(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table TemplateFields {
  id          uuid pk default(gen_random_uuid())
  name        text unique
  template_id uuid
  field_name  text
  @unique(template_id, field_name)
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_GISTAndGIN_AutoIndexes(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  path ltree
  meta jsonb
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_HNSW_VectorOpclassRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	if !hasExtension(t, conn, "vector") {
		t.Skip("pgvector not installed in test DB")
	}
	const dsl = `
table Embeds {
  id        uuid pk default(gen_random_uuid())
  embedding vector(128)
}
`
	applyDSL(t, conn, dsl)
	got, err := Introspect(context.Background(), conn)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	idx := got.Tables[0].FindIndex("embeds_embedding_hnsw")
	if idx == nil {
		t.Fatal("hnsw index missing after introspect")
	}
	if idx.Method != "hnsw" {
		t.Errorf("method = %q want hnsw", idx.Method)
	}
	if len(idx.Opclasses) != 1 || idx.Opclasses[0] != "vector_cosine_ops" {
		t.Errorf("opclasses = %v want [vector_cosine_ops]", idx.Opclasses)
	}
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_SearchableExpressionIndex(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Articles {
  id   uuid pk default(gen_random_uuid())
  body text searchable
}
`
	applyDSL(t, conn, dsl)
	got, err := Introspect(context.Background(), conn)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	idx := got.Tables[0].FindIndex("articles_body_tsvector_gin")
	if idx == nil {
		t.Fatal("tsvector index missing")
	}
	if len(idx.Columns) != 1 || idx.Columns[0].Expression == "" {
		t.Fatalf("expected expression column, got %+v", idx.Columns)
	}
	want := "to_tsvector('english', body)"
	if idx.Columns[0].Expression != want {
		t.Errorf("expression = %q\nwant   %q (after normalisation)",
			idx.Columns[0].Expression, want)
	}
	assertRoundTrip(t, conn, dsl)
}

// ---------- FK / check introspection ----------

func TestIntegration_ForeignKeyRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk default(gen_random_uuid())
  org_id uuid ->Orgs.id
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

func TestIntegration_CheckAndEnumRoundTrip(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Items {
  id     uuid    pk default(gen_random_uuid())
  price  decimal check(price > 0)
  status enum(open, closed, archived)
}
`
	applyDSL(t, conn, dsl)
	assertRoundTrip(t, conn, dsl)
}

// ---------- idempotency: the critical property ----------

func TestIntegration_ApplyTwiceIsNoOp(t *testing.T) {
	conn := integrationConn(t)
	const dsl = `
table Orgs {
  id   uuid pk default(gen_random_uuid())
  name text unique filter
  path ltree
}
table Items {
  id     uuid    pk default(gen_random_uuid())
  org_id uuid    ->Orgs.id
  price  decimal check(price > 0)
  status enum(open, closed)
  meta   jsonb
  @audit
}
`
	first := applyDSL(t, conn, dsl)
	if len(first) == 0 {
		t.Fatal("first apply emitted no ops — fixture is broken")
	}

	second := applyDSL(t, conn, dsl)
	if len(second) != 0 {
		t.Errorf("second apply must be a no-op, got %d ops:\n%s",
			len(second), opSummary(second))
	}
}

// ---------- drift / mutation scenarios ----------

func TestIntegration_AddColumnIncremental(t *testing.T) {
	conn := integrationConn(t)
	applyDSL(t, conn, `
table Users {
  id uuid pk default(gen_random_uuid())
}
`)
	ops := applyDSL(t, conn, `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text
}
`)
	// Expect exactly one AddColumn.
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d:\n%s", len(ops), opSummary(ops))
	}
	if _, ok := ops[0].(AddColumn); !ok {
		t.Errorf("want AddColumn, got %T", ops[0])
	}
	// And idempotent after.
	if again := applyDSL(t, conn, `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text
}
`); len(again) != 0 {
		t.Errorf("post-add re-apply should be no-op, got:\n%s", opSummary(again))
	}
}

func TestIntegration_DropTableViaSchemaRemoval(t *testing.T) {
	conn := integrationConn(t)
	applyDSL(t, conn, `
table Tmp {
  id uuid pk default(gen_random_uuid())
}
`)
	// Removing Tmp from the desired DSL means drift toward empty;
	// destructive policy requires AllowDestructive.
	s, err := parser.Parse("e.dsl", []byte(`
table Other {
  id uuid pk default(gen_random_uuid())
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Migrate(context.Background(), conn, s, PlanOptions{AllowDestructive: false})
	if !IsDestructiveError(err) {
		t.Fatalf("expected DestructiveError, got %v", err)
	}

	_, err = Migrate(context.Background(), conn, s, PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("destructive apply failed: %v", err)
	}
	got, _ := Introspect(context.Background(), conn)
	if got.FindTable("tmp") != nil {
		t.Error("Tmp should have been dropped")
	}
	if got.FindTable("other") == nil {
		t.Error("Other should have been created")
	}
}

// ---------- destructive policy ----------

func TestIntegration_DestructivePolicyRefusesDropColumn(t *testing.T) {
	conn := integrationConn(t)
	applyDSL(t, conn, `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text
}
`)
	s, err := parser.Parse("e.dsl", []byte(`
table Users {
  id uuid pk default(gen_random_uuid())
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Migrate(context.Background(), conn, s, PlanOptions{AllowDestructive: false})
	if !IsDestructiveError(err) {
		t.Fatalf("want DestructiveError, got %v", err)
	}
	var de *DestructiveError
	if !errors.As(err, &de) {
		t.Fatalf("errors.As DestructiveError failed")
	}
	if _, ok := de.Op.(DropColumn); !ok {
		t.Errorf("expected DropColumn as the destructive op, got %T", de.Op)
	}
}

// ---------- transaction atomicity ----------

func TestIntegration_FailedApplyRollsBack(t *testing.T) {
	conn := integrationConn(t)
	applyDSL(t, conn, `
table Users {
  id uuid pk default(gen_random_uuid())
}
`)
	// Now apply a desired schema that introduces a CHECK that fails
	// against existing data. Insert a row that violates the future
	// check first.
	_, err := conn.Exec(context.Background(),
		`INSERT INTO users DEFAULT VALUES`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Add a column with a forced-failure scenario: NOT NULL no
	// default. Apply should fail on the existing row.
	s, err := parser.Parse("e.dsl", []byte(`
table Users {
  id   uuid pk default(gen_random_uuid())
  name text
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Migrate(context.Background(), conn, s, PlanOptions{AllowDestructive: true})
	if err == nil {
		t.Fatal("expected Migrate to fail on NOT NULL add with existing row")
	}
	// After failure, the `name` column must NOT exist (rollback worked).
	var exists bool
	row := conn.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM information_schema.columns
		               WHERE table_schema='public' AND table_name='users' AND column_name='name')`)
	if err := row.Scan(&exists); err != nil {
		t.Fatalf("check column: %v", err)
	}
	if exists {
		t.Error("column 'name' exists after rollback — transaction wasn't atomic")
	}
}

// ---------- helpers ----------

func mustParseIR(t *testing.T, dsl string) ir.Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

// assertRoundTrip applies a DSL, introspects, and asserts Diff sees
// no further work — the property that idempotency really cares
// about. (reflect.DeepEqual would be over-strict: it distinguishes
// nil vs empty slice, which Diff correctly treats as equivalent.)
func assertRoundTrip(t *testing.T, conn *pgx.Conn, dsl string) {
	t.Helper()
	got, err := Introspect(context.Background(), conn)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	desired := BuildDesired(mustParseIR(t, dsl))
	ops := Diff(desired, got)
	if len(ops) != 0 {
		t.Errorf("round-trip diff not empty (%d ops):\n%s\ndesired: %#v\ngot:     %#v",
			len(ops), opSummary(ops), desired, got)
	}
}

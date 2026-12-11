//go:build integration

// Engine integration tests. Run with a live Postgres on
//
//	CODEGEN_TEST_DATABASE_URL (default: localhost:5432/codegen_engine_test)
//
// The test DB is wiped (DROP SCHEMA public CASCADE; CREATE SCHEMA) on
// every harness setup, so each test starts from a clean public schema
// with the ltree extension present.
//
//	go test -tags integration ./internal/engine/...
//
// Each test creates one harness; the harness owns the engine, the pool,
// the eventbus hub, and a t.Cleanup that closes them. Tests should
// never share a harness across t.Run calls — that defeats the per-test
// schema reset.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/eventbus"
)

const defaultTestDBURL = "postgres://postgres:postgres@localhost:5432/codegen_engine_test?sslmode=disable"

func testDBURL() string {
	if v := os.Getenv("CODEGEN_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return defaultTestDBURL
}

// harness is the per-test fixture: a fresh Postgres schema, the IR for
// that schema, and an engine wired to a hub. Build one per test via
// newHarness — never share across tests.
type harness struct {
	t      *testing.T
	pool   *pgxpool.Pool
	hub    *eventbus.Hub
	eng    *Engine
	schema graphql.Schema
	// timescale marks a harness whose schema reset must (re)install the
	// timescaledb extension — series tests only. Set by newSeriesHarness
	// after the probe succeeds.
	timescale bool
}

func newHarness(t *testing.T, dsl string) *harness {
	t.Helper()
	h := &harness{t: t}
	h.connectPool()
	h.resetSchema()
	h.applyDSL(dsl)
	h.buildEngine(dsl)
	t.Cleanup(h.close)
	return h
}

// newSeriesHarness is newHarness for DSLs containing `series` blocks:
// it probes for a usable timescaledb extension first and skips the test
// with a clear message when the .so isn't installed/preloaded, so the
// rest of the integration suite keeps running on a plain Postgres.
func newSeriesHarness(t *testing.T, dsl string) *harness {
	t.Helper()
	h := &harness{t: t}
	h.connectPool()
	h.probeTimescale()
	h.resetSchema()
	h.applyDSL(dsl)
	h.buildEngine(dsl)
	t.Cleanup(h.close)
	return h
}

// probeTimescale attempts CREATE EXTENSION timescaledb; failure means
// the extension isn't installed or isn't in shared_preload_libraries —
// skip rather than fail, with the fix in the message.
func (h *harness) probeTimescale() {
	h.t.Helper()
	_, err := h.pool.Exec(context.Background(), `CREATE EXTENSION IF NOT EXISTS timescaledb`)
	if err != nil {
		h.pool.Close()
		h.t.Skipf("timescaledb extension unavailable (install it and set shared_preload_libraries='timescaledb'): %v", err)
	}
	h.timescale = true
}

func (h *harness) connectPool() {
	pool, err := pgxpool.New(context.Background(), testDBURL())
	if err != nil {
		h.t.Fatalf("connecting test DB: %v", err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		h.t.Fatalf("ping test DB: %v", err)
	}
	h.pool = pool
}

func (h *harness) resetSchema() {
	ctx := context.Background()
	// timescaledb installs objects into public, so it must be dropped
	// before the schema and recreated after — otherwise the CASCADE
	// leaves the extension half-gone and create_hypertable errors.
	if h.timescale {
		if _, err := h.pool.Exec(ctx, `DROP EXTENSION IF EXISTS timescaledb CASCADE`); err != nil {
			h.t.Fatalf("drop timescaledb: %v", err)
		}
	}
	_, err := h.pool.Exec(ctx,
		`DROP SCHEMA IF EXISTS public CASCADE;
		 CREATE SCHEMA public;
		 CREATE EXTENSION IF NOT EXISTS ltree`)
	if err != nil {
		h.t.Fatalf("reset schema: %v", err)
	}
	if h.timescale {
		// A backend that has loaded the timescaledb library once refuses
		// a later CREATE EXTENSION ("already been loaded"), and the probe
		// plus the drop above have both touched pooled connections — so
		// recycle the pool to guarantee the create runs on a fresh backend.
		h.pool.Close()
		h.connectPool()
		if _, err := h.pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS timescaledb`); err != nil {
			h.t.Fatalf("recreate timescaledb: %v", err)
		}
	}
}

// applyDSL runs the production migration path: parse → in-process
// migrator.Migrate against the test DB. The migrator is permissive
// here (AllowDestructive: true) because tests intentionally apply
// schemas that drop the previous test's tables on schema reset; the
// production cmd/codegen-migrate gates this behind its CLI flag.
func (h *harness) applyDSL(dsl string) {
	s, err := parser.Parse("test.dsl", []byte(dsl))
	if err != nil {
		h.t.Fatalf("parse DSL: %v\nDSL was:\n%s", err, dsl)
	}
	ctx := context.Background()
	conn, err := h.pool.Acquire(ctx)
	if err != nil {
		h.t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Release()
	if _, err := migration.Migrate(ctx, conn.Conn(), s, migration.PlanOptions{
		AllowDestructive: true,
	}); err != nil {
		h.t.Fatalf("migrate: %v\nDSL was:\n%s", err, dsl)
	}
	// Post-migration DDL, mirroring schemaops.Apply: ticket kinds read
	// through anchor⋈extension views that the differ never manages.
	if viewSQL := migration.GenerateTicketViewDDL(s); viewSQL != "" {
		if _, err := conn.Exec(ctx, viewSQL); err != nil {
			h.t.Fatalf("ticket view DDL: %v\nDSL was:\n%s", err, dsl)
		}
	}
	// Series blocks: hypertable conversion + retention policy, also
	// mirroring schemaops.Apply. Requires the timescaledb extension —
	// use newSeriesHarness so the probe/skip runs first.
	if seriesSQL := migration.GenerateSeriesDDL(s); seriesSQL != "" {
		if _, err := conn.Exec(ctx, seriesSQL); err != nil {
			h.t.Fatalf("series DDL: %v\nDSL was:\n%s", err, dsl)
		}
	}
}

func (h *harness) buildEngine(dsl string) {
	s, err := parser.Parse("test.dsl", []byte(dsl))
	if err != nil {
		h.t.Fatalf("parse DSL (second time): %v", err)
	}
	h.hub = eventbus.NewHub()
	eng, err := New(Config{IR: s, Pool: h.pool, Hub: h.hub})
	if err != nil {
		h.t.Fatalf("engine.New: %v", err)
	}
	h.eng = eng
	h.schema = eng.Schema()
}

func (h *harness) close() {
	if h.pool != nil {
		h.pool.Close()
	}
}

// query is a syntactic shorthand for running a GraphQL operation
// against the harness's engine. Returns the data payload as a JSON
// string for direct string comparison and the result for callers
// that want the raw Errors slice.
func (h *harness) query(req string) (string, *graphql.Result) {
	h.t.Helper()
	res := graphql.Do(graphql.Params{
		Schema:        h.schema,
		RequestString: req,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		// Don't fail here — caller may be testing error conditions.
		return "", res
	}
	b, _ := json.Marshal(res.Data)
	return string(b), res
}

// queryOK fails the test if the query returns any errors; returns the
// data JSON.
func (h *harness) queryOK(req string) string {
	h.t.Helper()
	data, res := h.query(req)
	if len(res.Errors) > 0 {
		h.t.Fatalf("query had errors: %v\nrequest:\n%s", res.Errors, req)
	}
	return data
}

// ---- Smoke test ---------------------------------------------------------
//
// TestIntegration_Smoke validates the harness itself. If this fails,
// every other integration test will too — fix the harness first.
func TestIntegration_Smoke(t *testing.T) {
	const dsl = `
table Widgets {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h := newHarness(t, dsl)
	got := h.queryOK(`{ widgets { name } }`)
	if got != `{"widgets":[]}` {
		t.Errorf("smoke query returned %s, want empty list", got)
	}

	// Verify the DB actually has the table by inserting via raw SQL
	// and reading back through the engine.
	_, err := h.pool.Exec(context.Background(),
		`INSERT INTO widgets (name) VALUES ('alpha'), ('beta')`)
	if err != nil {
		t.Fatalf("raw insert: %v", err)
	}
	got = h.queryOK(`{ widgets { name } }`)
	// Order isn't guaranteed without ORDER BY, so check the set.
	if !strings.Contains(got, `"name":"alpha"`) || !strings.Contains(got, `"name":"beta"`) {
		t.Errorf("expected alpha and beta in %s", got)
	}
}

// gqlError extracts the first error message from a result, or "" if
// the result has none. Used by negative tests.
func gqlError(res *graphql.Result) string {
	if res == nil || len(res.Errors) == 0 {
		return ""
	}
	return fmt.Sprint(res.Errors[0])
}

// ---- CRUD round-trip ---------------------------------------------------

// TestIntegration_CRUD covers the four mutation verbs and the list
// query that backs the typical client app. After every step it
// re-queries through the engine to make sure the change is visible
// — the database is the source of truth, not in-memory state.
func TestIntegration_CRUD(t *testing.T) {
	const dsl = `
table Widgets {
  id   uuid pk default(gen_random_uuid())
  name text
  size int
}
`
	h := newHarness(t, dsl)

	// create
	data := h.queryOK(`mutation { createWidgets(input: { name: "alpha", size: 10 }) { name size } }`)
	if data != `{"createWidgets":{"name":"alpha","size":10}}` {
		t.Errorf("create result = %s", data)
	}

	// list
	data = h.queryOK(`{ widgets { name size } }`)
	if data != `{"widgets":[{"name":"alpha","size":10}]}` {
		t.Errorf("list after create = %s", data)
	}

	// Look up the row's id so we can address it in update/delete.
	var id string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT id FROM widgets WHERE name = $1`, "alpha").Scan(&id); err != nil {
		t.Fatalf("query id: %v", err)
	}

	// update
	data = h.queryOK(fmt.Sprintf(
		`mutation { updateWidgets(id: "%s", input: { size: 20 }) { name size } }`, id))
	if data != `{"updateWidgets":{"name":"alpha","size":20}}` {
		t.Errorf("update result = %s", data)
	}

	// delete
	data = h.queryOK(fmt.Sprintf(`mutation { deleteWidgets(id: "%s") }`, id))
	if data != `{"deleteWidgets":true}` {
		t.Errorf("delete result = %s", data)
	}

	// final list — empty
	data = h.queryOK(`{ widgets { name } }`)
	if data != `{"widgets":[]}` {
		t.Errorf("list after delete = %s", data)
	}
}

// ---- UUID round-trip ---------------------------------------------------

// TestIntegration_UUIDRoundTrip is the bug we hit during bringup:
// pgx returns uuid columns as [16]byte; UUIDScalar.Serialize must
// reproduce the canonical 36-char string.
func TestIntegration_UUIDRoundTrip(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h := newHarness(t, dsl)
	data := h.queryOK(`mutation { createItems(input: { name: "x" }) { id name } }`)
	// id is a 36-character hex-with-dashes UUID — assert the shape
	// rather than a specific value (Postgres assigned it).
	var parsed struct {
		CreateItems struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"createItems"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		t.Fatalf("decode: %v\nraw: %s", err, data)
	}
	if len(parsed.CreateItems.ID) != 36 || strings.Count(parsed.CreateItems.ID, "-") != 4 {
		t.Errorf("UUID id = %q, want canonical 36-char form", parsed.CreateItems.ID)
	}
}

// ---- Filter / OrderBy / Limit / Offset --------------------------------

// TestIntegration_ListOptions exercises every list argument shape
// against real data — these are the args the engine added in
// Landing C step 3.
func TestIntegration_ListOptions(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
  rank int
}
`
	h := newHarness(t, dsl)
	// Seed: 5 rows with predictable ranks and names.
	for i, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		_, err := h.pool.Exec(context.Background(),
			`INSERT INTO items (name, rank) VALUES ($1, $2)`, name, i+1)
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	t.Run("filter equality", func(t *testing.T) {
		data := h.queryOK(`{ items(filter: { name: { _eq: "gamma" } }) { name rank } }`)
		if data != `{"items":[{"name":"gamma","rank":3}]}` {
			t.Errorf("data = %s", data)
		}
	})

	t.Run("orderBy DESC", func(t *testing.T) {
		data := h.queryOK(`{ items(orderBy: [{ field: RANK, direction: DESC }]) { name } }`)
		const want = `{"items":[{"name":"epsilon"},{"name":"delta"},{"name":"gamma"},{"name":"beta"},{"name":"alpha"}]}`
		if data != want {
			t.Errorf("data = %s\nwant   %s", data, want)
		}
	})

	t.Run("limit and offset", func(t *testing.T) {
		data := h.queryOK(`{ items(orderBy: [{ field: RANK, direction: ASC }], limit: 2, offset: 1) { name } }`)
		if data != `{"items":[{"name":"beta"},{"name":"gamma"}]}` {
			t.Errorf("data = %s", data)
		}
	})

	t.Run("filter with no matches returns empty list not null", func(t *testing.T) {
		data := h.queryOK(`{ items(filter: { name: { _eq: "nope" } }) { name } }`)
		if data != `{"items":[]}` {
			t.Errorf("data = %s, want empty list", data)
		}
	})
}

// ---- Defaults and non-null --------------------------------------------

// TestIntegration_DefaultsApplied: an insert that omits a column with
// a DSL `default(...)` clause should pick up the default value from
// Postgres rather than null-failing.
func TestIntegration_DefaultsApplied(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text default('unnamed')
  rank int  default(0)
}
`
	h := newHarness(t, dsl)
	// Insert specifying nothing — every column has a default.
	data := h.queryOK(`mutation { createItems(input: {}) { name rank } }`)
	if data != `{"createItems":{"name":"unnamed","rank":0}}` {
		t.Errorf("defaults not applied: %s", data)
	}
}

// TestIntegration_NonNullViolation: inserting without supplying a
// non-null column that has no default should surface a clear error,
// not a panic or a silently-null row.
func TestIntegration_NonNullViolation(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h := newHarness(t, dsl)
	_, res := h.query(`mutation { createItems(input: {}) { id } }`)
	if msg := gqlError(res); !strings.Contains(strings.ToLower(msg), "null") &&
		!strings.Contains(strings.ToLower(msg), "required") {
		t.Errorf("expected a null/required error, got: %v", msg)
	}
}

// ---- @timestamps -------------------------------------------------------

// TestIntegration_Timestamps verifies the @timestamps decorator
// adds created_at + updated_at and Postgres populates them.
func TestIntegration_Timestamps(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
  @timestamps
}
`
	h := newHarness(t, dsl)
	data := h.queryOK(`mutation { createItems(input: { name: "x" }) { createdAt updatedAt } }`)
	if !strings.Contains(data, `"createdAt":"20`) {
		t.Errorf("createdAt missing or unpopulated: %s", data)
	}
	if !strings.Contains(data, `"updatedAt":"20`) {
		t.Errorf("updatedAt missing or unpopulated: %s", data)
	}
}

// ---- FK relations -----------------------------------------------------

// TestIntegration_FKRelation: a nested selection through a FK column
// should resolve the referenced row. Tests the relationFieldName
// helper too (role_id → role).
func TestIntegration_FKRelation(t *testing.T) {
	const dsl = `
table Roles {
  id    uuid pk default(gen_random_uuid())
  label text
}

table Persons {
  id      uuid pk default(gen_random_uuid())
  name    text
  role_id uuid ->Roles.id
}
`
	h := newHarness(t, dsl)
	// Seed a role + a person referencing it.
	var roleID string
	if err := h.pool.QueryRow(context.Background(),
		`INSERT INTO roles (label) VALUES ('admin') RETURNING id::text`).Scan(&roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	if _, err := h.pool.Exec(context.Background(),
		`INSERT INTO persons (name, role_id) VALUES ('ada', $1::uuid)`, roleID); err != nil {
		t.Fatalf("seed person: %v", err)
	}

	data := h.queryOK(`{ persons { name role { label } } }`)
	const want = `{"persons":[{"name":"ada","role":{"label":"admin"}}]}`
	if data != want {
		t.Errorf("data = %s\nwant   %s", data, want)
	}
}

// ---- Enum --------------------------------------------------------------

// TestIntegration_Enum verifies DSL enums become GraphQL enum types
// with the right value set, Postgres stores them, and the engine
// rejects unknown values at validation time.
func TestIntegration_Enum(t *testing.T) {
	const dsl = `
table Items {
  id     uuid pk default(gen_random_uuid())
  status enum(active, archived, deleted)
}
`
	h := newHarness(t, dsl)
	// A value enum is named exactly as the schema writes the value
	// (active, not ACTIVE), so the database, the API and the screen
	// agree and no client transforms case on the way in or out.
	data := h.queryOK(`mutation { createItems(input: { status: active }) { status } }`)
	if data != `{"createItems":{"status":"active"}}` {
		t.Errorf("create result = %s", data)
	}
	if _, res := h.query(`mutation { createItems(input: { status: ACTIVE }) { status } }`); gqlError(res) == "" {
		t.Error("the old upper-case enum name must be refused")
	}

	// And the row is actually stored lowercase in Postgres.
	var raw string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT status FROM items LIMIT 1`).Scan(&raw); err != nil {
		t.Fatalf("read raw status: %v", err)
	}
	if raw != "active" {
		t.Errorf("stored status = %q, want %q (DB stores the raw value)", raw, "active")
	}

	// Unknown enum value rejected by graphql-go validation.
	_, res := h.query(`mutation { createItems(input: { status: NUCLEAR }) { status } }`)
	if msg := gqlError(res); msg == "" {
		t.Error("expected validation error for unknown enum value")
	}
}

// ---- Multi-row pagination ----------------------------------------------

// TestIntegration_PaginationStability: with 50 rows and a stable
// orderBy, limit+offset returns the expected slice deterministically.
func TestIntegration_PaginationStability(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  rank int
}
`
	h := newHarness(t, dsl)
	for i := 1; i <= 50; i++ {
		if _, err := h.pool.Exec(context.Background(),
			`INSERT INTO items (rank) VALUES ($1)`, i); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	data := h.queryOK(`{ items(orderBy: [{ field: RANK, direction: ASC }], limit: 5, offset: 20) { rank } }`)
	const want = `{"items":[{"rank":21},{"rank":22},{"rank":23},{"rank":24},{"rank":25}]}`
	if data != want {
		t.Errorf("paginated slice = %s\nwant            %s", data, want)
	}
}

// ---- Schema change: add column ----------------------------------------

// TestIntegration_AddColumn: apply schema v1, insert a row, apply v2
// with a new column, query and confirm the new column is exposed
// and (correctly) null for the pre-existing row.
func TestIntegration_AddColumn(t *testing.T) {
	const v1 = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h := newHarness(t, v1)
	if _, err := h.pool.Exec(context.Background(),
		`INSERT INTO items (name) VALUES ('original')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Apply v2 — adds `tag` column as nullable so atlas can backfill
	// existing rows with NULL (otherwise the migration would fail
	// against the row inserted above).
	const v2 = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
  tag  text ?
}
`
	h.applyDSL(v2)
	h.buildEngine(v2)

	data := h.queryOK(`{ items { name tag } }`)
	if data != `{"items":[{"name":"original","tag":null}]}` {
		t.Errorf("post-add-column data = %s", data)
	}

	// And the new column is writable.
	data = h.queryOK(`mutation { createItems(input: { name: "new", tag: "x" }) { name tag } }`)
	if data != `{"createItems":{"name":"new","tag":"x"}}` {
		t.Errorf("post-add-column create = %s", data)
	}
}

// ---- Schema change: drop column ----------------------------------------

// TestIntegration_DropColumn: drop a column via DSL, atlas removes it,
// the engine no longer exposes it in the GraphQL schema.
func TestIntegration_DropColumn(t *testing.T) {
	const v1 = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
  tag  text
}
`
	h := newHarness(t, v1)
	if _, err := h.pool.Exec(context.Background(),
		`INSERT INTO items (name, tag) VALUES ('a', 'b')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const v2 = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h.applyDSL(v2)
	h.buildEngine(v2)

	// The `tag` column is gone — selecting it should error.
	_, res := h.query(`{ items { name tag } }`)
	if msg := gqlError(res); !strings.Contains(strings.ToLower(msg), "tag") {
		t.Errorf("expected error mentioning 'tag' field, got: %v", msg)
	}

	// But `name` still works.
	data := h.queryOK(`{ items { name } }`)
	if data != `{"items":[{"name":"a"}]}` {
		t.Errorf("post-drop data = %s", data)
	}
}

// ---- Ltree -------------------------------------------------------------

// TestIntegration_Ltree: a column of type ltree round-trips a
// dot-separated path through the engine without mangling.
func TestIntegration_Ltree(t *testing.T) {
	const dsl = `
table Groups {
  id   uuid  pk default(gen_random_uuid())
  path ltree
}
`
	h := newHarness(t, dsl)
	data := h.queryOK(`mutation { createGroups(input: { path: "root.org1.team_a" }) { path } }`)
	if data != `{"createGroups":{"path":"root.org1.team_a"}}` {
		t.Errorf("ltree round-trip data = %s", data)
	}
}

// ---- Schema change: rename column --------------------------------------

// TestIntegration_RenameColumn_RefusedByDefault confirms the native
// migrator's destructive-op policy protects data on what looks like a
// column rename. The migrator can't detect renames (no source-level
// hint that "display_name" is the same column as "name") so it sees a
// drop+add — both destructive. Default policy refuses; the
// transaction rolls back; the row's data survives.
//
// To actually perform a rename, the operator does it manually in SQL
// or, eventually, the DSL gains a `@rename(name → display_name)`
// directive that the migrator can translate to ALTER COLUMN RENAME.
func TestIntegration_RenameColumn_RefusedByDefault(t *testing.T) {
	const v1 = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	h := newHarness(t, v1)
	if _, err := h.pool.Exec(context.Background(),
		`INSERT INTO items (name) VALUES ('ada')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const v2 = `
table Items {
  id           uuid pk default(gen_random_uuid())
  display_name text
}
`
	defer func() {
		// Restore v1 so subsequent tests start from the original.
		h.applyDSL(v1)
	}()

	s, err := parser.Parse("test.dsl", []byte(v2))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	ctx := context.Background()
	conn, err := h.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	// Default policy: refuses.
	_, err = migration.Migrate(ctx, conn.Conn(), s, migration.PlanOptions{
		AllowDestructive: false,
	})
	if !migration.IsDestructiveError(err) {
		t.Fatalf("expected DestructiveError, got %v", err)
	}

	// The data must survive the refused migration (transaction rolled back).
	var name string
	if err := h.pool.QueryRow(ctx, `SELECT name FROM items LIMIT 1`).Scan(&name); err != nil {
		t.Fatalf("read original row after refusal: %v", err)
	}
	if name != "ada" {
		t.Errorf("data corrupted by refused migration: name = %q want %q", name, "ada")
	}

	// And the new column must NOT exist — the entire plan was rejected.
	var exists bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.columns
		               WHERE table_schema='public' AND table_name='items' AND column_name='display_name')`,
	).Scan(&exists); err != nil {
		t.Fatalf("check display_name: %v", err)
	}
	if exists {
		t.Error("display_name was created despite DestructiveError — partial apply, not atomic")
	}
}

// ---- Permissions -------------------------------------------------------

// TestIntegration_Permissions wires the engine to a hook that
// denies every request and confirms the engine surfaces that as a
// GraphQL error. The full permissions.Engine pathway is tested in
// internal/permissions; this confirms the engine's Hook wiring.
func TestIntegration_Permissions(t *testing.T) {
	const dsl = `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
}
`
	// Build the harness, then replace its engine with one that has
	// a deny-all hook. This is the only test that bypasses the
	// standard harness wiring.
	h := newHarness(t, dsl)
	s, err := parser.Parse("test.dsl", []byte(dsl))
	if err != nil {
		t.Fatal(err)
	}
	denyAll := NewHooks()
	denyAll.BeforeList(AllTables, func(ctx context.Context, t ir.TableDef, _ *ListOptions) error {
		return fmt.Errorf("hook denied: action=list table=%s", t.Name)
	})
	eng, err := New(Config{
		IR: s, Pool: h.pool, Hub: h.hub,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Build a separate schema wired to denyAll.
	deniedSchema, err := BuildGraphQLSchema(s, NewPgxSource(h.pool), hubAdapter{hub: h.hub}, denyAll)
	if err != nil {
		t.Fatal(err)
	}
	_ = eng

	res := graphql.Do(graphql.Params{
		Schema:        deniedSchema,
		RequestString: `{ items { name } }`,
		Context:       context.Background(),
	})
	if msg := gqlError(res); !strings.Contains(msg, "hook denied") {
		t.Errorf("expected hook-denied error, got: %v", res.Errors)
	}
}

// ---- Schema change: add table ------------------------------------------

// TestIntegration_AddTable: apply v1 with one table, apply v2 with
// two, second table works.
func TestIntegration_AddTable(t *testing.T) {
	const v1 = `
table A {
  id uuid pk default(gen_random_uuid())
}
`
	h := newHarness(t, v1)

	const v2 = `
table A {
  id uuid pk default(gen_random_uuid())
}

table B {
  id   uuid pk default(gen_random_uuid())
  note text
}
`
	h.applyDSL(v2)
	h.buildEngine(v2)

	if _, res := h.query(`{ b { id } }`); len(res.Errors) > 0 {
		t.Errorf("query against new table failed: %v", res.Errors)
	}
	data := h.queryOK(`mutation { createB(input: { note: "hi" }) { note } }`)
	if data != `{"createB":{"note":"hi"}}` {
		t.Errorf("create on new table = %s", data)
	}
}

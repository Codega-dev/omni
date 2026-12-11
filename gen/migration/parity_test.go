//go:build parity

// Parity tests verify the native migrator produces an equivalent
// Postgres schema to what `atlas schema apply` produces from the
// same HCL. They run only when the `parity` build tag is set, and
// require both `atlas` on PATH and the same Postgres setup the
// integration tests use:
//
//	CODEGEN_TEST_DATABASE_URL  — target DB (reset between fixtures)
//	CODEGEN_TEST_ATLAS_DEV_URL — atlas planning DB
//
// Per the transition plan: keep these tests green for one release
// cycle after the native migrator goes live in cmd/codegen-migrate;
// once confidence is high, atlas (and atlas.hcl, the postgres-atlas
// container, the RPM dep) can be removed.
//
//	go test -tags 'integration parity' ./gen/migration/...
package migration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/parser"
)

func testAtlasDevURL() string {
	if v := os.Getenv("CODEGEN_TEST_ATLAS_DEV_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/codegen_atlas_dev?sslmode=disable"
}

// TestParity_AtlasAndNativeProduceEquivalentSchemas applies every
// fixture twice — once via atlas, once via the native migrator —
// against the same fresh public schema, and asserts the introspector
// reports byte-equal Schema values (Diff returns zero ops).
//
// One Diff per fixture. The test fails on the first divergence with
// the offending DSL so the regression is easy to triage.
func TestParity_AtlasAndNativeProduceEquivalentSchemas(t *testing.T) {
	if _, err := exec.LookPath("atlas"); err != nil {
		t.Skip("atlas binary not on PATH — parity tests need it")
	}

	fixtures := map[string]string{
		"simple": `
table T {
  id   uuid pk default(gen_random_uuid())
  name text
}
`,
		"all-primitive-types": `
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
`,
		"fk-and-checks": `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid    pk default(gen_random_uuid())
  org_id uuid    ->Orgs.id
  price  decimal check(price > 0)
  status enum(open, closed)
}
`,
		"audit-and-jsonb": `
table Things {
  id   uuid pk default(gen_random_uuid())
  name text
  meta jsonb
  @audit
}
`,
		"ltree-and-searchable": `
table Articles {
  id   uuid  pk default(gen_random_uuid())
  body text  searchable
  path ltree
}
`,
		"composite-unique-and-indexes": `
table Memberships {
  id          uuid pk default(gen_random_uuid())
  user_id     uuid filter
  org_id      uuid filter
  joined_at   timestamptz sort
  @unique(user_id, org_id)
}
`,
	}

	for name, dsl := range fixtures {
		t.Run(name, func(t *testing.T) {
			atlasSchema := applyViaAtlas(t, dsl)
			nativeSchema := applyViaNative(t, dsl)
			ops := Diff(atlasSchema, nativeSchema)
			if len(ops) != 0 {
				t.Errorf("parity mismatch (%d ops to reconcile):\n%s\nDSL was:\n%s",
					len(ops), opSummary(ops), dsl)
			}
		})
	}
}

// applyViaAtlas resets the DB, generates HCL, applies via the atlas
// CLI, then introspects via the native introspector. Returns the
// introspected Schema.
func applyViaAtlas(t *testing.T, dsl string) Schema {
	t.Helper()
	conn := freshConn(t)
	resetAtlasDevDB(t)

	s, err := parser.Parse("p.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hclFiles := Generate(s) // existing HCL emitter from atlas.go
	dir := t.TempDir()
	var hclPath string
	for _, f := range hclFiles {
		out := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, f.Content, 0o644); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f.Path, ".hcl") {
			hclPath = out
		}
	}
	cmd := exec.Command("atlas", "schema", "apply",
		"-u", integrationDSN(),
		"--to", "file://"+hclPath,
		"--dev-url", testAtlasDevURL(),
		"--auto-approve")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("atlas schema apply: %v\n%s", err, out)
	}
	got, err := Introspect(context.Background(), conn)
	if err != nil {
		t.Fatalf("introspect after atlas: %v", err)
	}
	return got
}

// applyViaNative resets the DB, applies via the native migrator,
// then introspects.
func applyViaNative(t *testing.T, dsl string) Schema {
	t.Helper()
	conn := freshConn(t)
	s, err := parser.Parse("p.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Migrate(context.Background(), conn, s, PlanOptions{
		AllowDestructive: true,
	}); err != nil {
		t.Fatalf("native migrate: %v", err)
	}
	got, err := Introspect(context.Background(), conn)
	if err != nil {
		t.Fatalf("introspect after native: %v", err)
	}
	return got
}

// freshConn connects to the integration DB and resets the public
// schema. The atlas-vs-native parity check applies BOTH against the
// same DB, with a reset between them.
func freshConn(t *testing.T) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, integrationDSN())
	if err != nil {
		t.Skipf("no Postgres: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	_, err = conn.Exec(ctx, `
		DROP SCHEMA IF EXISTS public CASCADE;
		CREATE SCHEMA public;
		CREATE EXTENSION IF NOT EXISTS ltree;
	`)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	_, _ = conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`)
	return conn
}

// resetAtlasDevDB wipes atlas's planning database. Required between
// fixtures so atlas doesn't carry over state from a previous plan.
func resetAtlasDevDB(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testAtlasDevURL())
	if err != nil {
		t.Skipf("no atlas dev DB: %v", err)
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `
		DROP SCHEMA IF EXISTS public CASCADE;
		CREATE SCHEMA public;
		CREATE EXTENSION IF NOT EXISTS ltree;
	`)
	if err != nil {
		t.Fatalf("reset atlas dev: %v", err)
	}
	_, _ = conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`)
}

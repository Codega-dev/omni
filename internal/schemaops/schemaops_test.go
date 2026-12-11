package schemaops

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

const validDSL = `table Things {
  id   uuid pk default(gen_random_uuid())
  name text
}
`

func TestParse_ValidAndInvalid(t *testing.T) {
	if _, err := Parse([]byte(validDSL)); err != nil {
		t.Errorf("valid DSL should parse: %v", err)
	}
	if _, err := Parse([]byte("this is not a schema")); err == nil {
		t.Error("invalid DSL should error")
	}
}

// TestPlanApply_ParseErrorBeforeDB: a parse error surfaces before the
// connection is touched, so a nil conn is safe (and proves parse runs first).
func TestPlanApply_ParseErrorBeforeDB(t *testing.T) {
	ctx := context.Background()
	if _, err := Plan(ctx, nil, []byte("garbage")); err == nil {
		t.Error("Plan should surface a parse error")
	}
	if _, err := Apply(ctx, nil, []byte("garbage"), false); err == nil {
		t.Error("Apply should surface a parse error")
	}
}

// intConn connects to the integration test DB, skipping when none is
// reachable — mirrors gen/migration's integration tests.
func intConn(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("CODEGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/codegen_migration_test?sslmode=disable"
	}
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Skipf("no Postgres at %s: %v", dsn, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// TestPlan_Integration runs Plan against a real database. It's read-only
// (Plan executes nothing), so it's safe regardless of the DB's contents — it
// just proves introspect + diff work end-to-end against a live connection.
func TestPlan_Integration(t *testing.T) {
	conn := intConn(t)
	res, err := Plan(context.Background(), conn, []byte(validDSL))
	if err != nil {
		t.Fatalf("Plan against real DB: %v", err)
	}
	// Every step must be describable (the response serialises these).
	for _, s := range res.Steps {
		if s.Description == "" {
			t.Errorf("plan step missing description: %+v", s)
		}
	}
}

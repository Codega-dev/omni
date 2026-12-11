//go:build integration

// Schema-fragment and version integration tests. They need a live
// Postgres; each test gets its own scratch database (created via the
// maintenance DB, dropped on cleanup) so parallel packages never share
// state:
//
//	CODEGEN_TEST_DATABASE_URL (default:
//	  postgres://postgres:postgres@localhost:5432 — database
//	  codegen_schemaops_test is created here)
//
//	go test -tags integration ./internal/schemaops/...
//
// These cover the parts unit tests with a fake DB cannot: the boot
// seed every fresh install depends on, the transactional rewrite that
// records who owns what after an apply, and RecordDir — the shared
// bookkeeping every apply path (server endpoint, boot, offline CLIs)
// must agree on.
package schemaops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const schemaopsTestDB = "codegen_schemaops_test"

func schemaopsDSN() string {
	if v := os.Getenv("CODEGEN_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"
}

// schemaopsPool creates a scratch database, connects a pool to it,
// and drops it on cleanup. Each test is fully isolated.
func schemaopsPool(t *testing.T) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, schemaopsDSN())
	if err != nil {
		t.Skipf("no Postgres at %s: %v", schemaopsDSN(), err)
	}
	defer admin.Close(ctx)
	// Stay ASCII-quoted: the name is a constant, never user input.
	if _, err := admin.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, schemaopsTestDB)); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, schemaopsTestDB)); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		cleanup, err := pgx.Connect(ctx, schemaopsDSN())
		if err != nil {
			return
		}
		defer cleanup.Close(ctx)
		_, _ = cleanup.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, schemaopsTestDB))
	})
	dsn := scratchDSN(schemaopsDSN())
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

// scratchDSN rewrites a maintenance-DB DSN to the scratch database by
// replacing the path component. Both default and env DSNs end in
// /<dbname>[?query].
func scratchDSN(dsn string) string {
	base, query, _ := strings.Cut(dsn, "?")
	i := strings.LastIndex(base, "/")
	if i < 0 {
		return dsn
	}
	out := base[:i+1] + schemaopsTestDB
	if query != "" {
		out += "?" + query
	} else if strings.HasSuffix(dsn, "?") {
		out += "?"
	}
	return out
}

func writeDSLFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fragmentNames(fs []Fragment) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Name
	}
	return out
}

// TestIntegration_SeedFragmentsFromDirectory is the boot path every fresh
// install takes: one fragment per *.dsl, and the merge of them byte-identical
// to what the directory produces. If these ever diverge, a first boot records
// a schema different from the files it was built from.
func TestIntegration_SeedFragmentsFromDirectory(t *testing.T) {
	ctx := context.Background()
	conn := schemaopsPool(t)

	dir := t.TempDir()
	for name, body := range map[string]string{
		"core-a.dsl": "table Alpha {\n  id uuid pk\n}\n",
		"core-b.dsl": "table Beta {\n  id uuid pk\n  a_id uuid ->Alpha.id\n}\n",
		"mci.dsl":    "table Gamma {\n  id uuid pk\n}\n",
		"README.md":  "not a fragment",
	} {
		writeDSLFile(t, dir, name, body)
	}

	if err := EnsureSchemaFragments(ctx, conn); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := SeedSchemaFragments(ctx, conn, dir); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, err := LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("seeded %d fragments, want 3 (the .md is not one): %v", len(got), fragmentNames(got))
	}
	if got[0].Name != "core-a" || got[2].Name != "mci" {
		t.Errorf("fragment names = %v, want file names without .dsl, sorted", fragmentNames(got))
	}

	// Re-seeding is a no-op: after first boot the database is authoritative,
	// so editing files on disk must not quietly rewrite what is applied.
	if err := PutSchemaFragment(ctx, conn, "mci", "table Gamma {\n  id uuid pk\n  extra text\n}\n"); err != nil {
		t.Fatal(err)
	}
	if err := SeedSchemaFragments(ctx, conn, dir); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	after, _ := LoadSchemaFragments(ctx, conn)
	if len(after) != 3 || after[2].DSL == got[2].DSL {
		t.Error("re-seeding overwrote a fragment the database already owned")
	}
}

// TestIntegration_PutPreservesTimestampOnIdenticalContent: a
// mechanical re-record must not refresh updated_at, or every file
// reads as "stale behind a newer push" on the next boot. Changed
// content must still move it.
func TestIntegration_PutPreservesTimestampOnIdenticalContent(t *testing.T) {
	ctx := context.Background()
	conn := schemaopsPool(t)

	if err := EnsureSchemaFragments(ctx, conn); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	body := "table Alpha {\n  id uuid pk\n}\n"
	if err := PutSchemaFragment(ctx, conn, "core", body); err != nil {
		t.Fatalf("put: %v", err)
	}
	var first string
	if err := conn.QueryRow(ctx, `select updated_at::text from schema_fragments where name='core'`).Scan(&first); err != nil {
		t.Fatalf("read ts: %v", err)
	}
	if err := PutSchemaFragment(ctx, conn, "core", body); err != nil {
		t.Fatalf("re-put identical: %v", err)
	}
	var second string
	if err := conn.QueryRow(ctx, `select updated_at::text from schema_fragments where name='core'`).Scan(&second); err != nil {
		t.Fatalf("read ts: %v", err)
	}
	if first != second {
		t.Errorf("identical re-record moved updated_at %s → %s — the newness signal must survive mechanical rewrites", first, second)
	}
	if err := PutSchemaFragment(ctx, conn, "core", body+"  -- changed\n"); err != nil {
		t.Fatalf("put changed: %v", err)
	}
	var third string
	if err := conn.QueryRow(ctx, `select updated_at::text from schema_fragments where name='core'`).Scan(&third); err != nil {
		t.Fatalf("read ts: %v", err)
	}
	if third == second {
		t.Error("changed content did not move updated_at")
	}
	if first == "" || third == "" {
		t.Error("updated_at should never be empty")
	}
}

// TestIntegration_ReplaceAllPreservesTimestamps keeps the rewrite
// honest: surviving identical fragments keep their updated_at (no
// manufactured pushes), changed ones move, dropped ones vanish.
func TestIntegration_ReplaceAllPreservesTimestamps(t *testing.T) {
	ctx := context.Background()
	conn := schemaopsPool(t)

	if err := EnsureSchemaFragments(ctx, conn); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := PutSchemaFragment(ctx, conn, "core", "table A {\n  id uuid pk\n}\n"); err != nil {
		t.Fatalf("put core: %v", err)
	}
	if err := PutSchemaFragment(ctx, conn, "old", "table Old {\n  id uuid pk\n}\n"); err != nil {
		t.Fatalf("put old: %v", err)
	}
	var before string
	if err := conn.QueryRow(ctx, `select updated_at::text from schema_fragments where name='core'`).Scan(&before); err != nil {
		t.Fatalf("read ts: %v", err)
	}
	next := []Fragment{
		{Name: "core", DSL: "table A {\n  id uuid pk\n}\n"},
		{Name: "mci", DSL: "ticket Bugs {\n  severity text\n}\n"},
	}
	if err := ReplaceAllFragments(ctx, conn, next); err != nil {
		t.Fatalf("replace: %v", err)
	}
	var after string
	if err := conn.QueryRow(ctx, `select updated_at::text from schema_fragments where name='core'`).Scan(&after); err != nil {
		t.Fatalf("read ts: %v", err)
	}
	if before != after {
		t.Errorf("identical survivor moved updated_at %s → %s", before, after)
	}
	var n int
	if err := conn.QueryRow(ctx, `select count(*) from schema_fragments where name='old'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Error("dropped fragment survived the rewrite")
	}
}

// TestIntegration_ReplaceAllFragmentsIsAtomic: a rewrite carrying a
// duplicate name is rejected before touching anything, so a bad set
// changes nothing.
func TestIntegration_ReplaceAllFragmentsIsAtomic(t *testing.T) {
	ctx := context.Background()
	conn := schemaopsPool(t)

	if err := EnsureSchemaFragments(ctx, conn); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := PutSchemaFragment(ctx, conn, "core", "table Alpha {\n  id uuid pk\n}\n"); err != nil {
		t.Fatal(err)
	}
	if err := PutSchemaFragment(ctx, conn, "mci", "table Gamma {\n  id uuid pk\n}\n"); err != nil {
		t.Fatal(err)
	}

	// A rewrite that drops mci entirely — a withdrawal.
	next := []Fragment{{Name: "core", DSL: "table Alpha {\n  id uuid pk\n}\n"}}
	if err := ReplaceAllFragments(ctx, conn, next); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got, _ := LoadSchemaFragments(ctx, conn)
	if len(got) != 1 || got[0].Name != "core" {
		t.Fatalf("after withdrawal the set is %v, want just core", fragmentNames(got))
	}

	// A rewrite carrying a duplicate name violates the primary key and must
	// roll back rather than leave the first row applied.
	bad := []Fragment{
		{Name: "core", DSL: "table Alpha {\n  id uuid pk\n}\n"},
		{Name: "core", DSL: "table Beta {\n  id uuid pk\n}\n"},
	}
	if err := ReplaceAllFragments(ctx, conn, bad); err == nil {
		t.Fatal("a duplicate fragment name was accepted")
	}
	survived, _ := LoadSchemaFragments(ctx, conn)
	if len(survived) != 1 || survived[0].Name != "core" {
		t.Errorf("failed rewrite left %v; the transaction did not roll back", fragmentNames(survived))
	}
}

// TestIntegration_RecordDirWritesVersionsAndFragments is the unification
// proof: recording a directory writes one fragment per file and exactly
// one schema_versions row per distinct merged text. Every apply path —
// server endpoint, boot, offline CLIs — funnels through RecordDir, so
// none of them can leave the recorded state disagreeing again.
func TestIntegration_RecordDirWritesVersionsAndFragments(t *testing.T) {
	ctx := context.Background()
	conn := schemaopsPool(t)

	dir := t.TempDir()
	writeDSLFile(t, dir, "core.dsl", "table Alpha {\n  id uuid pk\n}\n")
	writeDSLFile(t, dir, "mci.dsl", "table Gamma {\n  id uuid pk\n}\n")

	changed, err := RecordDir(ctx, conn, dir, "test")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !changed {
		t.Error("first record must report changed")
	}
	frags, err := LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(frags) != 2 || frags[0].Name != "core" || frags[1].Name != "mci" {
		t.Errorf("fragments = %v, want [core mci]", fragmentNames(frags))
	}
	latest, ok, err := LatestSchemaDSL(ctx, conn)
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if !ok {
		t.Fatal("no version recorded")
	}
	if string(latest) != string(MergeSchemaFragments(frags)) {
		t.Errorf("recorded version differs from the fragment merge:\n%s", latest)
	}

	// Recording the same directory twice is a no-op: no second version row.
	changed, err = RecordDir(ctx, conn, dir, "test")
	if err != nil {
		t.Fatalf("re-record: %v", err)
	}
	if changed {
		t.Error("identical re-record must report unchanged")
	}
	var versions int
	if err := conn.QueryRow(ctx, `select count(*) from schema_versions`).Scan(&versions); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if versions != 1 {
		t.Errorf("versions = %d, want exactly 1", versions)
	}

	// Editing one file records a second version and updates the fragment.
	writeDSLFile(t, dir, "mci.dsl", "table Gamma {\n  id uuid pk\n  extra text\n}\n")
	changed, err = RecordDir(ctx, conn, dir, "test")
	if err != nil {
		t.Fatalf("record edit: %v", err)
	}
	if !changed {
		t.Error("edited directory must report changed")
	}
	if err := conn.QueryRow(ctx, `select count(*) from schema_versions`).Scan(&versions); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if versions != 2 {
		t.Errorf("versions = %d, want 2", versions)
	}
	after, _ := LoadSchemaFragments(ctx, conn)
	for _, f := range after {
		if f.Name == "mci" && f.DSL == frags[1].DSL {
			t.Error("mci fragment was not updated by the re-record")
		}
	}
}

// TestIntegration_ReconcileFragmentOwners seeds legacy rows with no owner
// columns and proves the backfill, the handle rename, and idempotence
// against a real table.
func TestIntegration_ReconcileFragmentOwners(t *testing.T) {
	conn := schemaopsPool(t)
	ctx := context.Background()
	if err := EnsureSchemaFragments(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `create table groups (id uuid primary key, handle text)`); err != nil {
		t.Fatal(err)
	}
	const withHandle, noHandle = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	if _, err := conn.Exec(ctx, `insert into groups values ($1, 'acme'), ($2, null)`, withHandle, noHandle); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"core-auth", "mci", "group:" + withHandle, "group:" + noHandle} {
		if _, err := conn.Exec(ctx, `insert into schema_fragments (name, dsl) values ($1, 'x')`, n); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := ReconcileFragmentOwners(ctx, conn, nil)
	if err != nil || len(changes) != 4 {
		t.Fatalf("first run: %v, %d changes", err, len(changes))
	}
	got, err := LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"core-auth":         {"core", ""},
		"mci":               {"plugin", "mci"},
		"acme":              {"group", withHandle},
		"group:" + noHandle: {"group", noHandle},
	}
	if len(got) != len(want) {
		t.Fatalf("fragments = %+v", got)
	}
	for _, f := range got {
		if w, ok := want[f.Name]; !ok || f.OwnerKind != w[0] || f.OwnerID != w[1] {
			t.Errorf("row %q = %s/%s", f.Name, f.OwnerKind, f.OwnerID)
		}
	}
	if changes, err := ReconcileFragmentOwners(ctx, conn, nil); err != nil || len(changes) != 0 {
		t.Errorf("second run: %v, changes %+v", err, changes)
	}
	// The handle-less group sets its first handle: the next run renames its
	// legacy row to it, keeping the owner, and the run after changes nothing.
	if _, err := conn.Exec(ctx, `update groups set handle = 'beta' where id = $1`, noHandle); err != nil {
		t.Fatal(err)
	}
	if changes, err := ReconcileFragmentOwners(ctx, conn, nil); err != nil || len(changes) != 1 {
		t.Fatalf("run after the handle was set: %v, changes %+v", err, changes)
	}
	got, err = LoadSchemaFragments(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range got {
		if f.Name == "group:"+noHandle {
			t.Errorf("legacy row %q survived the rename", f.Name)
		}
		if f.Name == "beta" {
			found = f.OwnerKind == "group" && f.OwnerID == noHandle
		}
	}
	if !found {
		t.Errorf("no beta row owned by group %s: %+v", noHandle, got)
	}
	if changes, err := ReconcileFragmentOwners(ctx, conn, nil); err != nil || len(changes) != 0 {
		t.Errorf("run after the rename: %v, changes %+v", err, changes)
	}
}

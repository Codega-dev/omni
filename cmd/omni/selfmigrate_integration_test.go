//go:build integration

// Boot self-migrate integration tests. They need a live Postgres;
// each test gets its own scratch database so parallel packages
// never share state:
//
//	CODEGEN_TEST_DATABASE_URL (default:
//	  postgres://postgres:postgres@localhost:5432)
//
//	go test -tags integration ./cmd/omni/ -run TestIntegration_SelfMigrate
//
// These pin the boot contract: non-destructive drift converges
// with no backup traffic, destructive drift converges iff a
// covering backup authorizes it, and every other outcome leaves
// the database untouched without failing boot.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/schemaops"
)

const selfMigrateTestDB = "codegen_selfmigrate_test"

func selfMigrateDSN() string {
	if v := os.Getenv("CODEGEN_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"
}

func selfMigrateScratchDSN(dsn string) string {
	base, query, _ := strings.Cut(dsn, "?")
	i := strings.LastIndex(base, "/")
	if i < 0 {
		return dsn
	}
	out := base[:i+1] + selfMigrateTestDB
	if query != "" {
		out += "?" + query
	}
	return out
}

func selfMigratePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, selfMigrateDSN())
	if err != nil {
		t.Skipf("no Postgres at %s: %v", selfMigrateDSN(), err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, selfMigrateTestDB)); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, selfMigrateTestDB)); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		cleanup, err := pgx.Connect(ctx, selfMigrateDSN())
		if err != nil {
			return
		}
		defer cleanup.Close(ctx)
		_, _ = cleanup.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, selfMigrateTestDB))
	})
	pool, err := pgxpool.New(ctx, selfMigrateScratchDSN(selfMigrateDSN()))
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func tableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name=$1)`,
		name).Scan(&exists); err != nil {
		t.Fatalf("check table %s: %v", name, err)
	}
	return exists
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// fakeMigrateDaemon serves one canned /backup response over a unix
// socket with a short path (Windows AF_UNIX length limits).
func fakeMigrateDaemon(t *testing.T, status int, body string) string {
	t.Helper()
	sock := filepath.Join(os.TempDir(),
		fmt.Sprintf("om-boot-%d-%d.sock", os.Getpid(), time.Now().UnixNano()%1000000))
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(sock) })
	mux := http.NewServeMux()
	mux.HandleFunc("/backup", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	go func() { _ = http.Serve(ln, mux) }()
	return sock
}

// testBootConfig returns a serverConfig with ini defaults and the backup
// dial-out pointed at absent paths (no daemon) or at the given fake-daemon
// socket/state. An empty sock means "no daemon on this box".
func testBootConfig(t *testing.T, sock, state string) serverConfig {
	t.Helper()
	cfg := serverConfigFrom(map[string]string{})
	if sock == "" {
		dir := t.TempDir()
		sock = filepath.Join(dir, "absent.sock")
		state = filepath.Join(dir, "absent-state.json")
	}
	cfg.BackupSockPath = sock
	cfg.BackupStatePath = state
	return cfg
}

const selfMigrateKeepDSL = `
table Keep {
  id uuid pk default(gen_random_uuid())
}
`

// TestIntegration_SelfMigrate_SkipsDestructiveWithoutDaemon: no
// backup subsystem, destructive drift, boot must warn-and-continue
// with the database untouched — exactly today's behavior.
func TestIntegration_SelfMigrate_SkipsDestructiveWithoutDaemon(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	if _, err := pool.Exec(ctx, `CREATE TABLE keep (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE junk (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed junk: %v", err)
	}

	applied, err := selfMigrate(ctx, pool, []byte(selfMigrateKeepDSL), testLogger(), false, bootCfg.backupPolicy())
	if err != nil {
		t.Fatalf("self-migrate must not fail boot on refused drift: %v", err)
	}
	if applied {
		t.Error("applied = true on refused drift — skip must report not-applied")
	}
	if !tableExists(t, ctx, pool, "junk") {
		t.Error("junk dropped without backup authorization — boot must leave refused drift in place")
	}
	if !tableExists(t, ctx, pool, "keep") {
		t.Error("keep table missing after no-op self-migrate")
	}
}

// TestIntegration_SelfMigrate_AppliesWithCoveringBackup: the same
// drift with a daemon present converges on boot — the fleet
// update-with-reboot path.
func TestIntegration_SelfMigrate_AppliesWithCoveringBackup(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")
	sock := fakeMigrateDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/boot.dump","hash":"abc","at":"2026-09-23T12:00:00Z","uploaded":true}`)
	bootCfg.BackupSockPath = sock

	if _, err := pool.Exec(ctx, `CREATE TABLE keep (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE junk (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed junk: %v", err)
	}

	applied, err := selfMigrate(ctx, pool, []byte(selfMigrateKeepDSL), testLogger(), false, bootCfg.backupPolicy())
	if err != nil {
		t.Fatalf("backup-authorized self-migrate: %v", err)
	}
	if !applied {
		t.Error("applied = false after converging drift — must report applied")
	}
	if tableExists(t, ctx, pool, "junk") {
		t.Error("junk survived a backup-authorized boot — drift must converge")
	}
	if !tableExists(t, ctx, pool, "keep") {
		t.Error("keep table missing after self-migrate")
	}
}

// TestIntegration_SelfMigrate_NonDestructiveNeedsNoBackup proves
// the safe path never touches the backup subsystem: no daemon,
// additive drift, boot converges.
func TestIntegration_SelfMigrate_NonDestructiveNeedsNoBackup(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	if _, err := pool.Exec(ctx, `CREATE TABLE keep (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}

	dsl := selfMigrateKeepDSL + `
table Added {
  id uuid pk default(gen_random_uuid())
}
`
	applied, err := selfMigrate(ctx, pool, []byte(dsl), testLogger(), false, bootCfg.backupPolicy())
	if err != nil {
		t.Fatalf("non-destructive self-migrate: %v", err)
	}
	if !applied {
		t.Error("applied = false on converged safe drift")
	}
	if !tableExists(t, ctx, pool, "added") {
		t.Error("added table missing — safe drift must converge with no backup traffic")
	}
}

// TestIntegration_SelfMigrate_BrokenDaemonSkipsWithoutFailingBoot:
// a reachable-but-broken daemon is warn-and-continue (availability
// first), never a failed boot and never unprotected DDL.
func TestIntegration_SelfMigrate_BrokenDaemonSkipsWithoutFailingBoot(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")
	sock := fakeMigrateDaemon(t, http.StatusInternalServerError, "pg_dump: connection refused")
	bootCfg.BackupSockPath = sock

	if _, err := pool.Exec(ctx, `CREATE TABLE keep (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE junk (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed junk: %v", err)
	}

	applied, err := selfMigrate(ctx, pool, []byte(selfMigrateKeepDSL), testLogger(), false, bootCfg.backupPolicy())
	if err != nil {
		t.Fatalf("broken backup daemon must not fail boot: %v", err)
	}
	if applied {
		t.Error("applied = true with a broken daemon and drift in place")
	}
	if !tableExists(t, ctx, pool, "junk") {
		t.Error("junk dropped without a covering backup — broken daemon must leave drift in place")
	}
}

// TestIntegration_SelfMigrate_ExplicitFlagNeedsNoBackup: the
// --allow-destructive boot flag converges destructive drift with no
// backup subsystem at all — the operator owns it, same meaning as
// the flag on `migrate apply` and /schema/apply. This is the dev
// path: `go run ./cmd/omni --allow-destructive`.
func TestIntegration_SelfMigrate_ExplicitFlagNeedsNoBackup(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	if _, err := pool.Exec(ctx, `CREATE TABLE keep (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE junk (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("seed junk: %v", err)
	}

	applied, err := selfMigrate(ctx, pool, []byte(selfMigrateKeepDSL), testLogger(), true, bootCfg.backupPolicy())
	if err != nil {
		t.Fatalf("explicit-flag self-migrate: %v", err)
	}
	if !applied {
		t.Error("applied = false on explicitly authorized drift")
	}
	if tableExists(t, ctx, pool, "junk") {
		t.Error("junk survived an explicitly authorized boot — the flag must converge drift")
	}
}

const selfMigrateTicketDSL = `
table Tickets {
  id        uuid  pk default(gen_random_uuid())
  kind      text      filter default('ticket')
  path      ltree     filter sort
  parent_id uuid  ?   ->Tickets.id  filter
  title     text      filter sort
}

ticket Requirements {
  origin   enum(authored, extracted, inherited)  filter default('authored')
  test_ref text ?  filter
}
`

// TestIntegration_SelfMigrate_ConcurrentBootsSerialize: N boots racing on
// one fresh database must all succeed. Without the advisory single-flight,
// the losers fail with a pg_type unique violation on the ticket read views
// (concurrent CREATE VIEW passes the existence check in both sessions,
// then one type-tuple insert loses) — the dev --all double-boot crash.
func TestIntegration_SelfMigrate_ConcurrentBootsSerialize(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	const boots = 6
	errs := make([]error, boots)
	var wg sync.WaitGroup
	for i := 0; i < boots; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := selfMigrate(ctx, pool, []byte(selfMigrateTicketDSL), testLogger(), false, bootCfg.backupPolicy())
			errs[n] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("boot %d: %v", i, err)
		}
	}
	// The ticket read view converged exactly once.
	var relkind string
	if err := pool.QueryRow(ctx,
		`SELECT relkind::text FROM pg_class WHERE relname = 'requirements'`).Scan(&relkind); err != nil {
		t.Fatalf("view relkind: %v", err)
	}
	if relkind != "v" {
		t.Errorf("requirements relkind = %q, want view", relkind)
	}
}

// --- disk adoption at boot (loadSchemaIR) ---

func writeSchemaFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// touchSchemaFile forces a file's mtime forward so the adoption
// comparison is deterministic regardless of filesystem timestamp
// granularity.
func touchSchemaFile(t *testing.T, dir, name string, forward time.Duration) {
	t.Helper()
	p := filepath.Join(dir, name)
	at := time.Now().Add(forward)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func schemaVersionCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from schema_versions`).Scan(&n); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	return n
}

func fragmentDSL(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var dsl string
	if err := pool.QueryRow(ctx, `select dsl from schema_fragments where name = $1`, name).Scan(&dsl); err != nil {
		t.Fatalf("read fragment %s: %v", name, err)
	}
	return dsl
}

// TestIntegration_BootAdoptsDiskEdits: a dev-style file edit (new
// nullable column, non-destructive) converges on reboot AND is
// recorded — fragments updated, one new version, engine serves it.
func TestIntegration_BootAdoptsDiskEdits(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	dir := t.TempDir()
	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n}\n")
	if _, err := schemaops.RecordDir(ctx, pool, dir, "test"); err != nil {
		t.Fatalf("record initial: %v", err)
	}
	if n := schemaVersionCount(t, ctx, pool); n != 1 {
		t.Fatalf("versions = %d, want 1", n)
	}

	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n  extra text ?\n}\n")
	touchSchemaFile(t, dir, "core-a.dsl", time.Hour)

	irSchema, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg)
	if err != nil {
		t.Fatalf("loadSchemaIR: %v", err)
	}
	alpha, ok := irSchema.Tables["Alpha"]
	if !ok {
		t.Fatal("served schema has no Alpha")
	}
	if alpha.FieldsByName["extra"] == nil {
		t.Error("served schema lacks the adopted column — boot did not adopt the disk edit")
	}
	if got := fragmentDSL(t, ctx, pool, "core-a"); !strings.Contains(got, "extra") {
		t.Error("recorded fragment not updated with the adopted edit")
	}
	if n := schemaVersionCount(t, ctx, pool); n != 2 {
		t.Errorf("versions = %d, want 2 (initial + boot-adopt)", n)
	}
	var nullable bool
	if err := pool.QueryRow(ctx,
		`SELECT is_nullable = 'YES' FROM information_schema.columns WHERE table_name='alpha' AND column_name='extra'`).Scan(&nullable); err != nil {
		t.Fatalf("check column: %v", err)
	}
	if !nullable {
		t.Error("extra column applied as NOT NULL — the DSL says nullable")
	}
}

// TestIntegration_BootAdoptIsIdempotent: a second boot with no new
// edits records nothing further.
func TestIntegration_BootAdoptIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	dir := t.TempDir()
	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n}\n")
	if _, err := schemaops.RecordDir(ctx, pool, dir, "test"); err != nil {
		t.Fatalf("record initial: %v", err)
	}
	if _, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg); err != nil {
		t.Fatalf("first boot: %v", err)
	}
	if _, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg); err != nil {
		t.Fatalf("second boot: %v", err)
	}
	if n := schemaVersionCount(t, ctx, pool); n != 1 {
		t.Errorf("versions = %d, want 1 — identical boots must not record", n)
	}
}

// TestIntegration_BootSkipsDestructiveDiskEditsWithoutBackup:
// removing a column on disk with no daemon and no flag leaves
// everything untouched and serves the recorded schema.
func TestIntegration_BootSkipsDestructiveDiskEditsWithoutBackup(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	dir := t.TempDir()
	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n  extra text ?\n}\n")
	if _, err := schemaops.RecordDir(ctx, pool, dir, "test"); err != nil {
		t.Fatalf("record initial: %v", err)
	}
	// Converge the DB to the recorded state first (non-destructive create).
	if _, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg); err != nil {
		t.Fatalf("converge: %v", err)
	}

	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n}\n")
	touchSchemaFile(t, dir, "core-a.dsl", time.Hour)

	irSchema, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg)
	if err != nil {
		t.Fatalf("boot must not fail on refused disk drift: %v", err)
	}
	if irSchema.Tables["Alpha"].FieldsByName["extra"] == nil {
		t.Error("served schema dropped the column — refused drift must serve recorded state")
	}
	if got := fragmentDSL(t, ctx, pool, "core-a"); !strings.Contains(got, "extra") {
		t.Error("recorded fragment changed on a refused boot — adoption commits only on success")
	}
	if n := schemaVersionCount(t, ctx, pool); n != 1 {
		t.Errorf("versions = %d, want 1 — refused boots record nothing", n)
	}
}

// TestIntegration_BootKeepsNewerPushOverStaleFile: an explicit
// push (fragment newer than file) survives reboot; the stale file
// does not revert it.
func TestIntegration_BootKeepsNewerPushOverStaleFile(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	dir := t.TempDir()
	writeSchemaFile(t, dir, "core-a.dsl", "table Alpha {\n  id uuid pk\n}\n")
	if _, err := schemaops.RecordDir(ctx, pool, dir, "test"); err != nil {
		t.Fatalf("record initial: %v", err)
	}
	// Explicit push after the file was written: fragment strictly newer.
	// (A real push travels through /schema/apply, which records the
	// version alongside the fragment — replicate both halves here.)
	pushed := "table Alpha {\n  id uuid pk\n  pushed text ?\n}\n"
	if err := schemaops.PutSchemaFragment(ctx, pool, "core-a", pushed); err != nil {
		t.Fatalf("push: %v", err)
	}
	frags, err := schemaops.LoadSchemaFragments(ctx, pool)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := schemaops.InsertSchemaVersion(ctx, pool, string(schemaops.MergeSchemaFragments(frags)), "test-push"); err != nil {
		t.Fatalf("record push: %v", err)
	}

	irSchema, err := loadSchemaIR(ctx, pool, dir, testLogger(), false, bootCfg)
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	if irSchema.Tables["Alpha"].FieldsByName["pushed"] == nil {
		t.Error("served schema lost the explicit push — newer fragment must win over stale file")
	}
	if got := fragmentDSL(t, ctx, pool, "core-a"); !strings.Contains(got, "pushed") {
		t.Error("recorded fragment reverted to the stale file")
	}
}

// --- the boot line counts what changed ---

// selfmigrateCaptureHandler is a slog.Handler that keeps every record,
// so a test can assert on what a boot logged. (Distinct from
// apps_test.go's captureHandler, which records formatted strings.)
type selfmigrateCaptureHandler struct {
	mu      *sync.Mutex
	records *[]slog.Record
}

func newCaptureLogger() (*slog.Logger, func() []slog.Record) {
	h := selfmigrateCaptureHandler{mu: &sync.Mutex{}, records: &[]slog.Record{}}
	return slog.New(h), func() []slog.Record {
		h.mu.Lock()
		defer h.mu.Unlock()
		return append([]slog.Record(nil), *h.records...)
	}
}

func (h selfmigrateCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h selfmigrateCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, r.Clone())
	return nil
}
func (h selfmigrateCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h selfmigrateCaptureHandler) WithGroup(string) slog.Handler      { return h }

// bootLines returns the "self-migrated schema on boot" records.
func bootLines(records []slog.Record) []slog.Record {
	var out []slog.Record
	for _, r := range records {
		if r.Message == "self-migrated schema on boot" {
			out = append(out, r)
		}
	}
	return out
}

func recordAttr(r slog.Record, key string) (slog.Value, bool) {
	var v slog.Value
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			v, found = a.Value, true
			return false
		}
		return true
	})
	return v, found
}

const selfMigrateRenameDSL = `table States {
  id   uuid pk default(gen_random_uuid())
  name text
}

rename States {
  match name changes_requested
  set   name malformed
}
`

// TestIntegration_BootLine_ConvergedPlansAreNoOp: a schema with a
// rename block creates its table on the first boot and logs a line
// naming what it created. The second boot plans the recorded DSL: a
// converged plan holds zero ops and is NoOp, so it logs no line at all
// (a zero-row rename row appears nowhere).
func TestIntegration_BootLine_ConvergedPlansAreNoOp(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")
	dir := t.TempDir()
	writeSchemaFile(t, dir, "core-states.dsl", selfMigrateRenameDSL)

	logger, records := newCaptureLogger()
	if _, err := loadSchemaIR(ctx, pool, dir, logger, false, bootCfg); err != nil {
		t.Fatalf("first boot: %v", err)
	}
	first := bootLines(records())
	if len(first) != 1 {
		t.Fatalf("first boot logged %d boot lines, want 1", len(first))
	}
	steps, ok := recordAttr(first[0], "steps")
	if !ok {
		t.Fatal("boot line has no steps attribute")
	}
	names, _ := steps.Any().([]string)
	if !slices.Contains(names, "create table states") {
		t.Errorf("steps = %v, want it to name create table states", names)
	}

	logger2, records2 := newCaptureLogger()
	if _, err := loadSchemaIR(ctx, pool, dir, logger2, false, bootCfg); err != nil {
		t.Fatalf("second boot: %v", err)
	}
	if got := bootLines(records2()); len(got) != 0 {
		v, _ := recordAttr(got[0], "steps")
		t.Errorf("second boot logged %d boot lines (steps %v), want none — its plan is NoOp", len(got), v)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	dsl, ok2, err := schemaops.LatestSchemaDSL(ctx, pool)
	if err != nil {
		t.Fatalf("read recorded schema: %v", err)
	}
	if !ok2 {
		t.Fatal("no schema version recorded after boot")
	}
	res, err := schemaops.Plan(ctx, conn.Conn(), dsl)
	if err != nil {
		t.Fatalf("plan after boot: %v", err)
	}
	if len(res.Steps) != 0 {
		t.Errorf("second boot plan holds %d ops, want 0", len(res.Steps))
	}
	if !res.NoOp {
		t.Error("second boot plan is not NoOp, want NoOp")
	}
}

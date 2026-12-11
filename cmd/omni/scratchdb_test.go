package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// scratch is the test binary's registry of shared scratch databases. mu
// guards every field.
var scratch = struct {
	mu    sync.Mutex
	pools map[string]*pgxpool.Pool // ready databases, by name
	// created names every database this binary created, including one
	// whose setup then failed.
	created map[string]bool
	// tables caches the public.%I comma list per database name. It is
	// valid because DDL is fixed after createScratchDB; the value is the
	// empty string when the database has no tables. Callers hold
	// scratch.mu, so it never locks itself.
	tables map[string]string
	admin  *pgxpool.Pool   // on the postgres database; creates and drops
	config *pgxpool.Config // the admin pool's config
	skip   string          // why Postgres is unusable; never redialled
}{
	pools:   map[string]*pgxpool.Pool{},
	created: map[string]bool{},
	tables:  map[string]string{},
}

// sharedScratchDB returns the pool of the scratch database name, which is
// built once per test binary: the first call recreates it and runs ddl.
// Skips without a live Postgres.
//
// **invariant:** every call returns with all tables in schema public empty
// and their identities restarted. The rows are shared, so callers must not
// run in parallel against the same name, and every caller of one name must
// pass the same ddl.
func sharedScratchDB(t *testing.T, name string, ddl []string) *pgxpool.Pool {
	t.Helper()
	scratch.mu.Lock()
	defer scratch.mu.Unlock()
	pool := scratch.pools[name]
	if pool == nil {
		if scratch.admin == nil && scratch.skip == "" {
			connectScratchAdmin()
		}
		if scratch.skip != "" {
			t.Skipf("%s", scratch.skip)
		}
		pool = createScratchDB(t, name, ddl)
		scratch.pools[name] = pool
	}
	truncateScratchDB(t, name, pool)
	return pool
}

// connectScratchAdmin sets scratch.admin and scratch.config, or records in
// scratch.skip why it could not. The caller holds scratch.mu.
func connectScratchAdmin() {
	ctx := context.Background()
	dsn := os.Getenv("CODEGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/codegen_engine_test?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		scratch.skip = fmt.Sprintf("bad test DSN: %v", err)
		return
	}
	cfg.ConnConfig.Database = "postgres"
	admin, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		scratch.skip = fmt.Sprintf("no live Postgres: %v", err)
		return
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		scratch.skip = fmt.Sprintf("no live Postgres: %v", err)
		return
	}
	scratch.admin, scratch.config = admin, cfg
}

// createScratchDB recreates database name and runs ddl in it. The caller
// holds scratch.mu and has connected scratch.admin.
func createScratchDB(t *testing.T, name string, ddl []string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	if _, err := scratch.admin.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := scratch.admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	// The caller holds scratch.mu, so a recreated database never reuses a stale list.
	delete(scratch.tables, name)
	scratch.created[name] = true
	cfg := scratch.config.Copy()
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	ready := false
	defer func() {
		if !ready {
			pool.Close()
		}
	}()
	for _, sql := range ddl {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("scratch setup: %v", err)
		}
	}
	ready = true
	return pool
}

// truncateScratchDB empties every table in schema public in one statement.
// The caller holds scratch.mu.
func truncateScratchDB(t *testing.T, name string, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	tables, ok := scratch.tables[name]
	if !ok {
		if err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(format('public.%I', tablename), ', '), '') FROM pg_tables WHERE schemaname = 'public'`).Scan(&tables); err != nil {
			t.Fatalf("list scratch tables: %v", err)
		}
		scratch.tables[name] = tables
	}
	if tables == "" {
		return
	}
	if _, err := pool.Exec(ctx, `TRUNCATE `+tables+` RESTART IDENTITY CASCADE`); err != nil {
		delete(scratch.tables, name)
		var fresh string
		if err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(format('public.%I', tablename), ', '), '') FROM pg_tables WHERE schemaname = 'public'`).Scan(&fresh); err != nil {
			t.Fatalf("list scratch tables: %v", err)
		}
		scratch.tables[name] = fresh
		if fresh == "" {
			return
		}
		if _, err := pool.Exec(ctx, `TRUNCATE `+fresh+` RESTART IDENTITY CASCADE`); err != nil {
			t.Fatalf("empty scratch tables: %v", err)
		}
	}
}

// dropScratchDBs closes every shared pool and drops every database
// sharedScratchDB created. It reports whether every drop succeeded.
func dropScratchDBs() bool {
	scratch.mu.Lock()
	defer scratch.mu.Unlock()
	for _, pool := range scratch.pools {
		pool.Close()
	}
	ok := true
	for name := range scratch.created {
		if _, err := scratch.admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			fmt.Fprintf(os.Stderr, "drop scratch db %s: %v\n", name, err)
			ok = false
		}
	}
	if scratch.admin != nil {
		scratch.admin.Close()
	}
	return ok
}

// TestMain drops the shared scratch databases once every test has run.
func TestMain(m *testing.M) {
	code := m.Run()
	if !dropScratchDBs() && code == 0 {
		code = 1
	}
	os.Exit(code)
}

// TestSharedScratchDB_ReusesDatabaseAndResetsRows pins "created once":
// a second call hands back the same pool on the same database, emptied.
func TestSharedScratchDB_ReusesDatabaseAndResetsRows(t *testing.T) {
	const name = "omni_scratch_selftest"
	ddl := []string{`CREATE TABLE things(id serial PRIMARY KEY, label text NOT NULL)`}
	ctx := context.Background()
	oid := func(pool *pgxpool.Pool) uint32 {
		var id uint32
		if err := pool.QueryRow(ctx, `SELECT oid FROM pg_database WHERE datname = current_database()`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	first := sharedScratchDB(t, name, ddl)
	firstOID := oid(first)
	if _, err := first.Exec(ctx, `INSERT INTO things(label) VALUES ('left behind')`); err != nil {
		t.Fatal(err)
	}

	second := sharedScratchDB(t, name, ddl)
	if second != first {
		t.Errorf("second call returned a different pool")
	}
	if got := oid(second); got != firstOID {
		t.Errorf("database OID = %d, want %d (recreated)", got, firstOID)
	}
	var rows int
	if err := second.QueryRow(ctx, `SELECT count(*) FROM things`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("rows after second call = %d, want 0", rows)
	}
}

// TestSharedScratchDB_CachedTruncateStillEmpties pins the cached table
// list: a second call reuses the pool and empties tables from the cache,
// restarting identities, and a third call still sees an empty table.
func TestSharedScratchDB_CachedTruncateStillEmpties(t *testing.T) {
	const name = "omni_scratch_cache_selftest"
	ddl := []string{`CREATE TABLE things(id serial PRIMARY KEY, label text NOT NULL)`}
	ctx := context.Background()

	first := sharedScratchDB(t, name, ddl)
	if _, err := first.Exec(ctx, `INSERT INTO things(label) VALUES ('left behind')`); err != nil {
		t.Fatal(err)
	}

	second := sharedScratchDB(t, name, ddl)
	if second != first {
		t.Errorf("second call returned a different pool")
	}
	var rows int
	if err := second.QueryRow(ctx, `SELECT count(*) FROM things`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("rows after second call = %d, want 0", rows)
	}

	var id int
	if err := second.QueryRow(ctx, `INSERT INTO things(label) VALUES ('again') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != 1 {
		t.Errorf("id after reset = %d, want 1 (RESTART IDENTITY)", id)
	}

	third := sharedScratchDB(t, name, ddl)
	if err := third.QueryRow(ctx, `SELECT count(*) FROM things`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("rows after third call = %d, want 0", rows)
	}
}

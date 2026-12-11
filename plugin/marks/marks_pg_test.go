//go:build integration

package marks

// Live postgres coverage for the marks store: migration, claim
// serialization across connections (the unique-violation path the memory
// store cannot exercise), adopt, budgets, and prune.
//
// Requires DATABASE_URL pointing at a scratch database (tables are
// plugin_marks*, namespaced and safe). Skipped otherwise — unit coverage
// lives in marks_test.go over the memory store's identical predicates.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func pgTestStore(t *testing.T) *PGStore {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL unset: live pg marks coverage needs a scratch database")
	}
	ctx := context.Background()
	s, err := OpenPGStore(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPGStore: %v", err)
	}
	t.Cleanup(s.Close)
	if _, err := s.pool.Exec(ctx, `DELETE FROM plugin_marks`); err != nil {
		t.Fatalf("clean: %v", err)
	}
	return s
}

func TestPG_MigrateIdempotent(t *testing.T) {
	s := pgTestStore(t)
	if err := s.migrate(context.Background()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestPG_ClaimLifecycle(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	c, ok, err := s.Claim(ctx, "pg", "t1", "s", "w1", time.Minute)
	if err != nil || !ok || c.Key.Generation != 0 {
		t.Fatalf("claim = %+v,%v,%v", c, ok, err)
	}
	if _, ok, _ := s.Claim(ctx, "pg", "t1", "s", "w2", time.Minute); ok {
		t.Fatal("duplicate claim won")
	}
	if err := s.Complete(ctx, c); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	c2, ok, err := s.Claim(ctx, "pg", "t1", "s", "w1", time.Minute)
	if err != nil || !ok || c2.Key.Generation != 1 {
		t.Fatalf("re-entry = %+v,%v,%v", c2, ok, err)
	}
	terminal, err := s.Fail(ctx, c2, 1, errors.New("boom"))
	if err != nil || !terminal {
		t.Fatalf("fail at budget = %v,%v, want true,nil", terminal, err)
	}
}

func TestPG_ConcurrentClaimsSerialize(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	const n = 8
	var wg sync.WaitGroup
	won := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok, _ := s.Claim(ctx, "pg", "race", "s", fmt.Sprintf("w%d", i), time.Minute); ok {
				won <- i
			}
		}(i)
	}
	wg.Wait()
	close(won)
	count := 0
	for range won {
		count++
	}
	if count != 1 {
		t.Errorf("%d concurrent pg claimants won, want exactly 1", count)
	}
}

func TestPG_Prune(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "pg", "old", "s", "w1", time.Minute)
	_ = s.Complete(ctx, c)
	n, err := s.Prune(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("prune = %d,%v, want 1,nil", n, err)
	}
}

func TestPG_DeferBlocksUntilDueThenAdopts(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	const ticket = "11111111-1111-1111-1111-111111111111"
	c, ok, err := s.Claim(ctx, "pg", ticket, "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim = %v,%v, want true,nil", ok, err)
	}
	if err := s.Defer(ctx, c, time.Now().UTC().Add(time.Hour), "no slot"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	// Blocked until due.
	if _, ok, _ := s.Claim(ctx, "pg", ticket, "s", "w2", time.Minute); ok {
		t.Fatal("claim during deferral won, want block until due")
	}
	oc, found, err := s.OpenClaim(ctx, ticket, "s", time.Minute)
	if err != nil || !found {
		t.Fatalf("deferred open claim found=%v err=%v, want true nil", found, err)
	}
	if !oc.Deferred {
		t.Error("OpenClaim.Deferred = false, want true for a deferred row")
	}
	if oc.Claim.Attempt != 0 {
		t.Errorf("deferred attempt = %d, want 0 (attempts kept)", oc.Claim.Attempt)
	}
	// A past-due deferral adopts the same generation with the same attempt
	// count, exactly like a due backing_off row.
	if err := s.Defer(ctx, c, time.Now().UTC().Add(-time.Minute), "slot freed"); err != nil {
		t.Fatalf("Defer past due: %v", err)
	}
	c2, ok, err := s.Claim(ctx, "pg", ticket, "s", "w2", time.Minute)
	if err != nil || !ok {
		t.Fatalf("adopt after due = %v,%v, want true,nil", ok, err)
	}
	if c2.Key.Generation != c.Key.Generation || c2.Attempt != c.Attempt {
		t.Errorf("adopted %+v, want same generation %d attempt %d", c2, c.Key.Generation, c.Attempt)
	}
}

func TestPG_Renew(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	const ticket = "22222222-2222-2222-2222-222222222222"
	c, ok, err := s.Claim(ctx, "pg", ticket, "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim = %v,%v, want true,nil", ok, err)
	}
	var before time.Time
	if err := s.pool.QueryRow(ctx, `SELECT updated_at FROM plugin_marks WHERE plugin=$1 AND ticket_id=$2 AND state=$3 AND generation=$4`,
		"pg", ticket, "s", 0).Scan(&before); err != nil {
		t.Fatalf("updated_at before: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	rok, err := s.Renew(ctx, c)
	if err != nil || !rok {
		t.Fatalf("Renew live = %v,%v, want true,nil", rok, err)
	}
	var after time.Time
	if err := s.pool.QueryRow(ctx, `SELECT updated_at FROM plugin_marks WHERE plugin=$1 AND ticket_id=$2 AND state=$3 AND generation=$4`,
		"pg", ticket, "s", 0).Scan(&after); err != nil {
		t.Fatalf("updated_at after: %v", err)
	}
	if !after.After(before) {
		t.Errorf("updated_at %v after renew, want after %v", after, before)
	}
	if err := s.Complete(ctx, c); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if rok, _ := s.Renew(ctx, c); rok {
		t.Error("Renew after Complete = true, want false")
	}
	// Older generation reads false.
	c2, ok, err := s.Claim(ctx, "pg", ticket, "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("re-entry claim = %v,%v, want true,nil", ok, err)
	}
	if rok, _ := s.Renew(ctx, c); rok {
		t.Error("Renew for older generation = true, want false")
	}
	if rok, _ := s.Renew(ctx, c2); !rok {
		t.Error("Renew live gen 1 = false, want true")
	}
	// After Fail and after Reset.
	if _, err := s.Fail(ctx, c2, 1, errors.New("boom")); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if rok, _ := s.Renew(ctx, c2); rok {
		t.Error("Renew after Fail = true, want false")
	}
	const ticket2 = "33333333-3333-3333-3333-333333333333"
	c3, ok, err := s.Claim(ctx, "pg", ticket2, "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim2 = %v,%v, want true,nil", ok, err)
	}
	if err := s.Reset(ctx, "pg", ticket2, "s"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if rok, _ := s.Renew(ctx, c3); rok {
		t.Error("Renew after Reset = true, want false")
	}
}

func TestPG_MigrateV2OnV1AndEmpty(t *testing.T) {
	s := pgTestStore(t)
	ctx := context.Background()
	assertMigrated := func(what string) {
		t.Helper()
		var v int
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM plugin_marks_schema_versions`).Scan(&v); err != nil || v < 2 {
			t.Fatalf("%s: schema version = %d, want >= 2", what, v)
		}
		var def string
		if err := s.pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'plugin_marks_open_idx'`).Scan(&def); err != nil {
			t.Fatalf("%s: open index missing: %v", what, err)
		}
		if !strings.Contains(def, "deferred") {
			t.Fatalf("%s: open index = %q, want deferred in predicate", what, def)
		}
	}
	assertMigrated("fresh migrate")
	// Roll back to a v1-shaped database: v1 index, no v2 marker. Migration
	// 2 must apply on top of migration 1.
	if _, err := s.pool.Exec(ctx, `DELETE FROM plugin_marks_schema_versions WHERE version = 2`); err != nil {
		t.Fatalf("drop v2 marker: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DROP INDEX IF EXISTS plugin_marks_open_idx`); err != nil {
		t.Fatalf("drop open index: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE INDEX plugin_marks_open_idx ON plugin_marks (ticket_id, state) WHERE status IN ('claimed', 'backing_off')`); err != nil {
		t.Fatalf("restore v1 index: %v", err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate v2 on top of v1: %v", err)
	}
	assertMigrated("migrate on v1")
	// An empty database migrates from scratch.
	if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS plugin_marks`); err != nil {
		t.Fatalf("drop marks: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS plugin_marks_schema_versions`); err != nil {
		t.Fatalf("drop versions: %v", err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate on empty: %v", err)
	}
	assertMigrated("migrate on empty")
}

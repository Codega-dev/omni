package marks

// Unit tests over the memory store: claim collapse, generations, leases,
// budgets, pruning, and concurrent-claim serialization. The postgres
// store implements the same predicates (marks_pg_test.go covers it live
// under the integration tag).

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestMarks_ClaimThenCollapse(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	c, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first claim = %v,%v, want true,nil", ok, err)
	}
	if c.Key.Generation != 0 || c.Attempt != 0 {
		t.Errorf("claim = %+v, want gen 0 attempt 0", c)
	}
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w2", time.Minute); ok {
		t.Error("second claim won, want collapse")
	}
}

func TestMarks_CompleteThenNewGeneration(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err := s.Complete(ctx, c); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// Repeating Complete is a no-op, not an error.
	if err := s.Complete(ctx, c); err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	// Re-entry after completion starts a new generation.
	c2, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("re-entry claim = %v,%v, want true,nil", ok, err)
	}
	if c2.Key.Generation != 1 {
		t.Errorf("generation = %d, want 1", c2.Key.Generation)
	}
}

func TestMarks_LeaseAdopt(t *testing.T) {
	now := time.Now().UTC()
	s := &MemStore{rows: map[Key]*memRow{}, now: func() time.Time { return now }}
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	now = now.Add(2 * time.Minute) // lease expired
	c2, ok, err := s.Claim(ctx, "p", "t1", "s", "w2", time.Minute)
	if err != nil || !ok {
		t.Fatalf("adopt = %v,%v, want true,nil", ok, err)
	}
	if c2.Key.Generation != c.Key.Generation {
		t.Errorf("adopt changed generation %d→%d, want same", c.Key.Generation, c2.Key.Generation)
	}
}

func TestMarks_FailBudget(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	terminal, err := s.Fail(ctx, c, 2, errors.New("boom"))
	if err != nil || terminal {
		t.Fatalf("first fail = terminal %v err %v, want false nil", terminal, err)
	}
	// Still backing off: fresh claim loses.
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Hour); ok {
		t.Error("claim during backoff won, want collapse")
	}
	terminal, err = s.Fail(ctx, c, 2, errors.New("boom again"))
	if err != nil || !terminal {
		t.Fatalf("second fail = terminal %v err %v, want true nil", terminal, err)
	}
	// Dead lineage parks: further claims lose until the ticket is
	// observed elsewhere (Reset). Otherwise maxAttempts would be
	// defeated by infinite retry across generations.
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute); ok {
		t.Fatal("claim past dead lineage won, want park")
	}
	if err := s.Reset(ctx, "p", "t1", "s"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	c2, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("post-reset claim = %v,%v, want true,nil", ok, err)
	}
	if c2.Key.Generation != 0 {
		t.Errorf("generation = %d, want 0 after reset", c2.Key.Generation)
	}
}

func TestMarks_OpenClaimForeign(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	if _, found, _ := s.OpenClaim(ctx, "t1", "s", time.Minute); found {
		t.Fatal("open claim on empty store, want none")
	}
	if _, ok, err := s.Claim(ctx, "other-plugin", "t1", "s", "w9", time.Minute); err != nil || !ok {
		t.Fatalf("foreign claim = %v,%v, want true,nil", ok, err)
	}
	oc, found, err := s.OpenClaim(ctx, "t1", "s", time.Minute)
	if err != nil || !found {
		t.Fatalf("foreign open claim found=%v err=%v, want true nil", found, err)
	}
	if oc.Claim.Key.Plugin != "other-plugin" || oc.Owner != "w9" {
		t.Errorf("open claim = %+v owner %q, want other-plugin/w9", oc.Claim, oc.Owner)
	}
}

func TestMarks_Prune(t *testing.T) {
	now := time.Now().UTC()
	s := &MemStore{rows: map[Key]*memRow{}, now: func() time.Time { return now }}
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	_ = s.Complete(ctx, c)
	c2, _, _ := s.Claim(ctx, "p", "t2", "s", "w1", time.Minute)
	_ = s.Complete(ctx, c2)
	now = now.Add(31 * 24 * time.Hour)
	n, err := s.Prune(ctx, now.Add(-30*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("prune = %d,%v, want 2,nil", n, err)
	}
	// Open claims never prune, however old.
	s.Claim(ctx, "p", "t3", "s", "w1", time.Minute)
	now = now.Add(365 * 24 * time.Hour)
	n, _ = s.Prune(ctx, now)
	if n != 0 {
		t.Errorf("pruned %d open claims, want 0", n)
	}
}

func TestMarks_ConcurrentClaimsSerialize(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	const n = 32
	var wg sync.WaitGroup
	won := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok, _ := s.Claim(ctx, "p", "t1", "s", fmt.Sprintf("w%d", i), time.Minute); ok {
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
		t.Errorf("%d concurrent claimants won, want exactly 1", count)
	}
}

func TestMarks_ResetUnblocksDead(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if terminal, _ := s.Fail(ctx, c, 1, errors.New("boom")); !terminal {
		t.Fatal("expected dead lineage")
	}
	// Dead lineage blocks new claims…
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute); ok {
		t.Fatal("claim past dead lineage won, want block")
	}
	// …until the ticket is observed elsewhere (exit abandons lineage).
	if err := s.Reset(ctx, "p", "t1", "s"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	c2, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil || !ok || c2.Key.Generation != 0 {
		t.Fatalf("post-reset claim = %+v,%v,%v, want gen 0 won", c2, ok, err)
	}
}

func TestMarks_Validation(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	if _, _, err := s.Claim(ctx, "", "t", "s", "w", time.Minute); err == nil {
		t.Error("empty plugin accepted, want error")
	}
	if _, _, err := s.Claim(ctx, "p", "t", "s", "w", 0); err == nil {
		t.Error("zero lease accepted, want error")
	}
}

func TestMarks_DeferKeepsAttemptsBlocksUntilDueThenAdopts(t *testing.T) {
	now := time.Now().UTC()
	s := &MemStore{rows: map[Key]*memRow{}, now: func() time.Time { return now }}
	ctx := context.Background()
	c, _, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := s.Defer(ctx, c, now.Add(time.Hour), "no slot"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	// Blocked until due: attempts untouched, so nothing to spend.
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w2", time.Minute); ok {
		t.Fatal("claim during deferral won, want block until due")
	}
	oc, found, err := s.OpenClaim(ctx, "t1", "s", time.Minute)
	if err != nil || !found {
		t.Fatalf("deferred open claim found=%v err=%v, want true nil", found, err)
	}
	if !oc.Deferred {
		t.Error("OpenClaim.Deferred = false, want true for a deferred row")
	}
	if oc.Claim.Attempt != 0 || oc.Owner != "w1" {
		t.Errorf("open deferred claim = %+v owner %q, want attempt 0 owner w1", oc.Claim, oc.Owner)
	}
	// Once due, the same generation is adopted with the same attempt
	// count, exactly like a due backing_off row.
	now = now.Add(2 * time.Hour)
	if _, found, _ := s.OpenClaim(ctx, "t1", "s", time.Minute); found {
		t.Fatal("due deferred row still reported open, want adoptable")
	}
	c2, ok, err := s.Claim(ctx, "p", "t1", "s", "w2", time.Minute)
	if err != nil || !ok {
		t.Fatalf("adopt after due = %v,%v, want true,nil", ok, err)
	}
	if c2.Key.Generation != c.Key.Generation || c2.Attempt != c.Attempt {
		t.Errorf("adopted %+v, want same generation %d attempt %d", c2, c.Key.Generation, c.Attempt)
	}
	// Adopted rows run as claimed again, not deferred.
	if oc, found, _ := s.OpenClaim(ctx, "t1", "s", time.Minute); !found || oc.Deferred {
		t.Errorf("adopted row found=%v deferred=%v, want found non-deferred", found, oc.Deferred)
	}
}

func TestMarks_DeferredIsOpen(t *testing.T) {
	now := time.Now().UTC()
	s := &MemStore{rows: map[Key]*memRow{}, now: func() time.Time { return now }}
	ctx := context.Background()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err := s.Defer(ctx, c, now.Add(time.Hour), "no slot"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	// Fail on a deferred row spends an attempt, as on any open row.
	if terminal, err := s.Fail(ctx, c, 3, errors.New("boom")); err != nil || terminal {
		t.Fatalf("fail on deferred = terminal %v err %v, want false nil", terminal, err)
	}
	if err := s.Complete(ctx, c); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// Deferred rows are open: Prune never touches them, however old.
	c2, _, _ := s.Claim(ctx, "p", "t2", "s", "w1", time.Minute)
	if err := s.Defer(ctx, c2, now.Add(time.Hour), "no slot"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	if n, _ := s.Prune(ctx, now.Add(-time.Hour)); n != 0 {
		t.Fatalf("pruned %d rows, want 0 (deferred rows are open)", n)
	}
	oc, found, _ := s.OpenClaim(ctx, "t2", "s", time.Minute)
	if !found || !oc.Deferred {
		t.Fatal("deferred row lost to prune, want still open and deferred")
	}
}

func TestMarks_RenewLiveStampsAndHolds(t *testing.T) {
	now := time.Now().UTC()
	s := &MemStore{rows: map[Key]*memRow{}, now: func() time.Time { return now }}
	ctx := context.Background()
	c, _, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	before, _, _ := s.OpenClaim(ctx, "t1", "s", time.Minute)
	now = now.Add(time.Minute)
	ok, err := s.Renew(ctx, c)
	if err != nil || !ok {
		t.Fatalf("Renew live = %v,%v, want true,nil", ok, err)
	}
	after, found, err := s.OpenClaim(ctx, "t1", "s", time.Minute)
	if err != nil || !found {
		t.Fatalf("OpenClaim after renew found=%v err=%v, want true nil", found, err)
	}
	if !after.Updated.After(before.Updated) {
		t.Errorf("Updated %v after renew, want after %v", after.Updated, before.Updated)
	}
	// A renewed claim is still fresh: adoption loses.
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w2", time.Minute); ok {
		t.Error("claim won after renew, want collapse")
	}
}

func TestMarks_RenewFalseWhenNotOurs(t *testing.T) {
	ctx := context.Background()
	// After Complete.
	s := NewMemStore()
	c, _, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	_ = s.Complete(ctx, c)
	if ok, _ := s.Renew(ctx, c); ok {
		t.Error("Renew after Complete = true, want false")
	}
	// After Fail (backing_off, then dead).
	s2 := NewMemStore()
	c2, _, _ := s2.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	_, _ = s2.Fail(ctx, c2, 3, errors.New("boom"))
	if ok, _ := s2.Renew(ctx, c2); ok {
		t.Error("Renew after Fail = true, want false (backing_off is not claimed)")
	}
	// After Reset.
	s3 := NewMemStore()
	c3, _, _ := s3.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	_ = s3.Reset(ctx, "p", "t1", "s")
	if ok, _ := s3.Renew(ctx, c3); ok {
		t.Error("Renew after Reset = true, want false")
	}
	// Older generation: completing gen 0 and claiming gen 1 orphans gen 0.
	s4 := NewMemStore()
	old, _, _ := s4.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	_ = s4.Complete(ctx, old)
	_, _, _ = s4.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if ok, _ := s4.Renew(ctx, old); ok {
		t.Error("Renew for older generation = true, want false")
	}
}

func TestComputeBackoff_Bounds(t *testing.T) {
	if got := ComputeBackoff(0); got != 30*time.Second {
		t.Errorf("attempt 0 = %v, want 30s", got)
	}
	if got := ComputeBackoff(100); got != time.Hour {
		t.Errorf("attempt 100 = %v, want 1h cap", got)
	}
	prev := time.Duration(0)
	for i := 0; i < 6; i++ {
		if d := ComputeBackoff(i); d < prev {
			t.Errorf("backoff not monotonic at %d: %v < %v", i, d, prev)
		} else {
			prev = d
		}
	}
}

// NewMemStoreClock's clock decides when a deferred row is due.
func TestMarks_NewMemStoreClockDecidesDue(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 20, 42, 0, time.UTC)
	s := NewMemStoreClock(func() time.Time { return now })
	ctx := context.Background()
	c, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim = %v,%v, want true,nil", ok, err)
	}
	if err := s.Defer(ctx, c, now.Add(time.Minute), "plan not running"); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, ok, _ := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute); ok {
		t.Fatal("claim won 30s into a one-minute deferral, want refused")
	}
	now = now.Add(31 * time.Second)
	if _, ok, err := s.Claim(ctx, "p", "t1", "s", "w1", time.Minute); err != nil || !ok {
		t.Fatalf("claim after the deferral = %v,%v, want adopted", ok, err)
	}
}

package plugin

// Plan 894.49: full-pool keep-pending tests.
//
// Hand-off: tried the production shape first (25 queued rows, 8 workers,
// one-minute defer reason, clock steps of 30s then 37.5s). It reproduced
// the kept-pending behaviour: the first sweep tick after the deferred rows
// became due started 8 workers and kept the remaining 17 pending, and those
// ran once workers freed. The synthetic single-worker cases below also pass.
// Prior attempt took no turn in any repo (executor API credit error); this
// run re-executes steps unchanged. Synthetic cases alone do not prove the
// production cause; they guard the kept-not-dropped contract.

import (
	"context"
	"sync"
	"testing"
	"time"

	"example.com/omni/plugin/marks"
)

func TestBound_FullPoolDoesNotStarveNewerRows(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	store := marks.NewMemStoreClock(clock)

	byID := map[string]map[string]any{}
	for _, id := range []string{"A", "B"} {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: []string{"A", "B"},
	}
	p := boundTestPlugin(t, f)

	// B is deferred until now: due on the first tick at/after now.
	c, ok, err := store.Claim(ctx, "test-plugin", "B", "st-work", "test-plugin", time.Minute)
	if err != nil || !ok {
		t.Fatalf("seed B claim: ok=%v err=%v", ok, err)
	}
	if err := store.Defer(ctx, c, now, "not yet"); err != nil {
		t.Fatalf("seed B defer: %v", err)
	}

	started := make(chan string, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		if bt.ID == "A" {
			started <- bt.ID
			<-release
		} else {
			started <- bt.ID
		}
		return "done", nil
	})
	cfg.Concurrency = 1
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	r.now = clock
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// A holds the only worker.
	if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "A"}); err != nil {
		t.Fatalf("handleEvent A: %v", err)
	}
	select {
	case id := <-started:
		if id != "A" {
			t.Fatalf("first started = %s, want A", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("A did not start")
	}

	// Sweep while A blocks: B is kept pending, not dropped/starved.
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	select {
	case id := <-started:
		t.Fatalf("%s started while pool full, want B kept pending", id)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	r.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if counts["B"] != 1 {
		t.Errorf("B ran %d times, want 1 (kept, not starved)", counts["B"])
	}
}

func TestBound_ProductionShapeDueRowsAreOffered(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	store := marks.NewMemStoreClock(clock)

	n := 25
	ids := make([]string, n)
	byID := map[string]map[string]any{}
	for i := 0; i < n; i++ {
		id := "R" + itoa(i)
		ids[i] = id
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: ids,
	}
	p := boundTestPlugin(t, f)

	// Seed every row as deferred one minute out (one-minute defer reason).
	for _, id := range ids {
		c, ok, err := store.Claim(ctx, "test-plugin", id, "st-work", "test-plugin", time.Minute)
		if err != nil || !ok {
			t.Fatalf("seed claim %s: ok=%v err=%v", id, ok, err)
		}
		if err := store.Defer(ctx, c, now.Add(time.Minute), "one-minute defer reason"); err != nil {
			t.Fatalf("seed defer %s: %v", id, err)
		}
	}

	started := make(chan string, n)
	release := make(chan struct{})
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		started <- bt.ID
		<-release
		return "done", nil
	})
	cfg.Concurrency = 8
	cfg.SweepLimit = 100
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	r.now = clock
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// First tick: still deferred, nothing offered.
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce t0: %v", err)
	}
	r.wg.Wait()

	// Step 30s: still not due.
	now = now.Add(30 * time.Second)
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce +30s: %v", err)
	}
	r.wg.Wait()

	// Step another 37.5s (total 67.5s): now due. First tick after due offers.
	now = now.Add(37500 * time.Millisecond)
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce due: %v", err)
	}

	// 8 workers start on the first due tick.
	got := 0
	deadline := time.Now().Add(5 * time.Second)
	for got < 8 && time.Now().Before(deadline) {
		select {
		case <-started:
			got++
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got != 8 {
		t.Fatalf("due tick started %d workers, want 8", got)
	}
	// Remaining rows are kept pending, not dropped.
	if len(r.pending) != n-8 {
		t.Errorf("pending = %d, want %d (newer rows offered/kept)", len(r.pending), n-8)
	}

	close(release)
	r.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if counts[id] != 1 {
			t.Errorf("ticket %s handled %d times, want 1", id, counts[id])
		}
	}
}

func TestBound_FullPoolKeepsAnEventForTheNextWorker(t *testing.T) {
	ctx := context.Background()
	byID := map[string]map[string]any{}
	for _, id := range []string{"W", "C"} {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()

	started := make(chan string, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		if bt.ID == "W" {
			started <- bt.ID
			<-release
		} else {
			started <- bt.ID
		}
		return "done", nil
	})
	cfg.Concurrency = 1
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "W"}); err != nil {
		t.Fatalf("handleEvent W: %v", err)
	}
	select {
	case id := <-started:
		if id != "W" {
			t.Fatalf("first started = %s, want W", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("W did not start")
	}

	// C arrives while the pool is full: kept, not dropped.
	if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "C"}); err != nil {
		t.Fatalf("handleEvent C: %v", err)
	}
	select {
	case id := <-started:
		t.Fatalf("%s started while pool full, want kept pending", id)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	r.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if counts["C"] != 1 {
		t.Errorf("C ran %d times, want 1 (kept for next worker)", counts["C"])
	}
}

func itoa(i int) string {
	// small helper to avoid strconv import churn
	if i == 0 {
		return "0"
	}
	digits := []byte{}
	for i > 0 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
		i /= 10
	}
	return string(digits)
}

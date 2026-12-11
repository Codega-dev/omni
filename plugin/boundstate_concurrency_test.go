package plugin

// Plan 379 step 6: concurrency, renewal, deadline and ordered-sweep tests.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni/plugin/marks"
)

// renewCountingStore wraps a Store and counts Renew calls.
type renewCountingStore struct {
	marks.Store
	renews atomic.Int32
}

func (s *renewCountingStore) Renew(ctx context.Context, c marks.Claim) (bool, error) {
	s.renews.Add(1)
	return s.Store.Renew(ctx, c)
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestBound_ConcurrencyThreeOfFive(t *testing.T) {
	byID := map[string]map[string]any{}
	ids := []string{"t1", "t2", "t3", "t4", "t5"}
	for _, id := range ids {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: ids,
	}
	p := boundTestPlugin(t, f)
	started := make(chan string, 5)
	release := make(chan struct{})
	var cur, max atomic.Int32
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		c := cur.Add(1)
		for {
			m := max.Load()
			if c <= m || max.CompareAndSwap(m, c) {
				break
			}
		}
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		started <- bt.ID
		<-release
		cur.Add(-1)
		return "done", nil
	})
	cfg.Concurrency = 3
	cfg.Lease = time.Minute
	cfg.CompletionTimeout = time.Hour
	r, err := p.OnBoundState(marks.NewMemStore(), cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// Three run at once.
	got := map[string]bool{}
	for i := 0; i < 3; i++ {
		select {
		case id := <-started:
			got[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d handlers started, want 3", len(got))
		}
	}
	if m := max.Load(); m != 3 {
		t.Errorf("max concurrent = %d, want 3", m)
	}
	select {
	case id := <-started:
		t.Fatalf("fourth handler %s started while pool full, want 3 at once", id)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	// First batch finishes; the sweep left the other two for the next tick.
	waitFor(t, "first batch moves", 5*time.Second, func() bool { return f.moveCount() >= 3 })
	r.wg.Wait()
	// The stub lists sweepIDs unfiltered (the real server filters by
	// state), so narrow the listing to the still-restingtickets for the
	// next tick; the done ones would otherwise re-occupy the pool.
	f.setSweepIDs([]string{"t4", "t5"})
	deadline := time.Now().Add(5 * time.Second)
	for f.moveCount() < 5 && time.Now().Before(deadline) {
		if err := r.sweepOnce(ctx); err != nil {
			t.Fatalf("second sweepOnce: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.wg.Wait()
	if n := f.moveCount(); n != 5 {
		t.Fatalf("moves = %d, want 5", n)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if counts[id] != 1 {
			t.Errorf("ticket %s handled %d times, want 1", id, counts[id])
		}
	}
}

func TestBound_EventReturnsWhileHandlerRuns(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		once.Do(func() { close(started) })
		<-release
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "t1"}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handleEvent: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handleEvent did not return while handler runs")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	if n := f.moveCount(); n != 0 {
		t.Fatalf("moves = %d before release, want 0 (handler still running)", n)
	}
	close(release)
	waitFor(t, "move after release", 5*time.Second, func() bool { return f.moveCount() == 1 })
	r.wg.Wait()
}

func TestBound_RenewKeepsLongHandlerSingle(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := &renewCountingStore{Store: marks.NewMemStore()}
	var calls atomic.Int32
	started := make(chan struct{})
	var once sync.Once
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		once.Do(func() { close(started) })
		time.Sleep(400 * time.Millisecond) // outlives several 60ms leases
		return "done", nil
	})
	cfg.Lease = 60 * time.Millisecond
	cfg.CompletionTimeout = 5 * time.Second
	r, _ := p.OnBoundState(store, cfg)
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- r.handleTicket(ctx, "t1") }()
	<-started
	time.Sleep(150 * time.Millisecond) // several renew intervals in
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("second trigger: %v", err)
	}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first handleTicket: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not finish")
	}
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times, want 1 (renewal holds the claim)", calls.Load())
	}
	if n := store.renews.Load(); n == 0 {
		t.Error("Renew never called while handler ran, want several")
	}
}

func TestBound_ResetCancelsRunningHandler(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	started := make(chan struct{})
	var once sync.Once
	var sawCancel atomic.Bool
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		sawCancel.Store(true)
		return "done", nil
	})
	cfg.Lease = 30 * time.Millisecond
	cfg.CompletionTimeout = 5 * time.Second
	r, _ := p.OnBoundState(store, cfg)
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- r.handleTicket(ctx, "t1") }()
	<-started
	// Someone else moves the ticket: the next trigger's refetch sees it
	// out of the state and resets the lineage under the running handler.
	f.mu.Lock()
	f.ticket["stateId"] = "st-other"
	f.mu.Unlock()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("superseding trigger: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handleTicket: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish after reset")
	}
	if !sawCancel.Load() {
		t.Error("handler context not cancelled after reset")
	}
	if n := f.moveCount(); n != 0 {
		t.Errorf("moves = %d, want 0 (outcome discarded)", n)
	}
	if n := f.logCount(); n != 0 {
		t.Errorf("logs = %d, want 0 (outcome discarded)", n)
	}
}

func TestBound_CompletionTimeoutFailsOnceAndFailsOver(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done", "failed": "st-failed"},
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	var paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		<-ctx.Done()
		return "", ctx.Err()
	})
	cfg.CompletionTimeout = 100 * time.Millisecond
	cfg.Lease = 10 * time.Second
	cfg.MaxAttempts = 1
	cfg.OnFailure = "failed"
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
		if !strings.Contains(lastErr.Error(), "completion timeout after") {
			t.Errorf("lastErr = %v, want completion timeout", lastErr)
		}
	}
	r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times, want 1", calls.Load())
	}
	if paged.Load() != 1 {
		t.Fatalf("OnExhausted ran %d times, want 1", paged.Load())
	}
	if n := f.moveCount(); n != 1 {
		t.Fatalf("moves = %d, want 1 (failure route)", n)
	}
	in, _ := f.moveAt(0)["in"].(map[string]any)
	if in["stateId"] != "st-failed" {
		t.Errorf("move stateId = %v, want st-failed", in["stateId"])
	}
	if n := f.logCount(); n != 1 {
		t.Fatalf("logs = %d, want 1 (failure error row)", n)
	}
}

func TestBound_DeferAfterDeadlineIsTimeout(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		time.Sleep(150 * time.Millisecond)
		return "", Defer(time.Now().Add(time.Hour), "late defer")
	})
	cfg.CompletionTimeout = 50 * time.Millisecond
	cfg.Lease = 10 * time.Second
	cfg.MaxAttempts = 1
	r, _ := p.OnBoundState(store, cfg)
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	// Timeout with MaxAttempts=1 parks dead: no open (deferred) row remains.
	if _, found, _ := store.OpenClaim(context.Background(), "t1", "st-work", time.Minute); found {
		t.Error("deferred row open after late Defer, want timeout (dead lineage)")
	}
	if n := f.moveCount(); n != 0 {
		t.Errorf("moves = %d, want 0", n)
	}
}

func TestBound_SweepQueryIsOrdered(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		queries = append(queries, req.Query)
		mu.Unlock()
		var data map[string]any
		switch {
		case strings.Contains(req.Query, "workflowStates("):
			data = map[string]any{"workflowStates": []any{map[string]any{"id": "st-work"}}}
		case strings.Contains(req.Query, "tickets(filter"):
			data = map[string]any{"tickets": []any{}}
		default:
			data = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	p, err := New(Credentials{Endpoint: srv.URL, APIKey: "test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		return "done", nil
	}))
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	if err := r.Resolve(context.Background()); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(context.Background()); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	r.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, q := range queries {
		if strings.Contains(q, "tickets(filter") {
			found = true
			if !strings.Contains(q, "UPDATED_AT") || !strings.Contains(q, "orderBy") || !strings.Contains(strings.ToUpper(q), "ASC") {
				t.Errorf("sweep query missing oldest-first order: %.200s", q)
			}
		}
	}
	if !found {
		t.Error("sweep issued no tickets query")
	}
}

// Plan 495: a ticket the runner will not work this tick must never take
// the only worker from one it would. starvedStub lists A (oldest), B and
// C in the bound state; seedA puts A's lineage in an unworkable state.
func starvedStub(t *testing.T) *boundStub {
	byID := map[string]map[string]any{}
	ids := []string{"A", "B", "C"}
	for _, id := range ids {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	return &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: ids,
	}
}

// sweepUntilWorked runs sweeps (waiting for each tick's workers) until
// every id in want was handed to Do, or fails after a bounded number.
func sweepUntilWorked(t *testing.T, r *BoundRunner, worked func() map[string]int, want ...string) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := r.sweepOnce(ctx); err != nil {
			t.Fatalf("sweepOnce: %v", err)
		}
		r.wg.Wait()
		got := worked()
		all := true
		for _, id := range want {
			if got[id] == 0 {
				all = false
			}
		}
		if all {
			return
		}
	}
	t.Fatalf("after 10 sweeps Do saw %v, want each of %v", worked(), want)
}

func TestBound_UnworkableOldestDoesNotStarveSweep(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		seed func(t *testing.T, s marks.Store)
	}{
		{"parked after spent attempts", func(t *testing.T, s marks.Store) {
			c, ok, err := s.Claim(ctx, "test-plugin", "A", "st-work", "test-plugin", time.Minute)
			if err != nil || !ok {
				t.Fatalf("seed claim: ok=%v err=%v", ok, err)
			}
			for i := 0; i < 3; i++ {
				if _, err := s.Fail(ctx, c, 3, errors.New("completion timeout after 2h0m0s")); err != nil {
					t.Fatalf("seed fail: %v", err)
				}
			}
		}},
		{"deferred an hour", func(t *testing.T, s marks.Store) {
			c, ok, err := s.Claim(ctx, "test-plugin", "A", "st-work", "test-plugin", time.Minute)
			if err != nil || !ok {
				t.Fatalf("seed claim: ok=%v err=%v", ok, err)
			}
			if err := s.Defer(ctx, c, time.Now().Add(time.Hour), "not yet"); err != nil {
				t.Fatalf("seed defer: %v", err)
			}
		}},
		{"backing off after one failure", func(t *testing.T, s marks.Store) {
			c, ok, err := s.Claim(ctx, "test-plugin", "A", "st-work", "test-plugin", time.Minute)
			if err != nil || !ok {
				t.Fatalf("seed claim: ok=%v err=%v", ok, err)
			}
			if terminal, err := s.Fail(ctx, c, 3, errors.New("boom")); err != nil || terminal {
				t.Fatalf("seed fail: terminal=%v err=%v", terminal, err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := starvedStub(t)
			p := boundTestPlugin(t, f)
			store := marks.NewMemStore()
			tc.seed(t, store)
			var mu sync.Mutex
			counts := map[string]int{}
			cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
				mu.Lock()
				counts[bt.ID]++
				mu.Unlock()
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
			worked := func() map[string]int {
				mu.Lock()
				defer mu.Unlock()
				out := map[string]int{}
				for k, v := range counts {
					out[k] = v
				}
				return out
			}
			sweepUntilWorked(t, r, worked, "B", "C")
			if got := worked(); got["A"] != 0 {
				t.Errorf("Do ran for unworkable A %d times, want 0", got["A"])
			}
		})
	}
}

// parkInPlace gives id a dead lineage in the bound state: its attempts
// are spent and Claim refuses it until it is seen elsewhere.
func parkInPlace(t *testing.T, s marks.Store, id string) {
	t.Helper()
	ctx := context.Background()
	c, ok, err := s.Claim(ctx, "test-plugin", id, "st-work", "test-plugin", time.Minute)
	if err != nil || !ok {
		t.Fatalf("park %s: claim ok=%v err=%v", id, ok, err)
	}
	if terminal, err := s.Fail(ctx, c, 1, errors.New("completion timeout after 2h0m0s")); err != nil || !terminal {
		t.Fatalf("park %s: terminal=%v err=%v", id, terminal, err)
	}
}

// With Concurrency n, one sweep starts work on n workable tickets however
// many unworkable ones come first, and reads no more rows than SweepLimit.
func TestBound_SweepFillsPoolPastUnworkable(t *testing.T) {
	ids := []string{"P1", "P2", "P3", "P4", "P5", "W1", "W2", "W3", "W4"}
	byID := map[string]map[string]any{}
	for _, id := range ids {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: ids,
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	for _, id := range ids[:5] {
		parkInPlace(t, store, id)
	}
	started := make(chan string, len(ids))
	release := make(chan struct{})
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		started <- bt.ID
		<-release
		return "done", nil
	})
	cfg.Concurrency = 3
	cfg.SweepLimit = 100
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	got := map[string]bool{}
	for i := 0; i < 3; i++ {
		select {
		case id := <-started:
			got[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("one sweep started %v, want W1, W2 and W3", got)
		}
	}
	for _, id := range []string{"W1", "W2", "W3"} {
		if !got[id] {
			t.Errorf("one sweep started %v, want W1, W2 and W3", got)
		}
	}
	select {
	case id := <-started:
		t.Fatalf("%s started past a full pool", id)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	r.wg.Wait()

	// SweepLimit bounds the rows read: with a limit of 4 the sweep reads
	// only parked rows and starts nothing.
	f2 := &boundStub{t: t, byID: map[string]map[string]any{},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: []string{"P1", "P2", "P3", "P4", "W1"},
	}
	for _, id := range f2.sweepIDs {
		f2.byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	store2 := marks.NewMemStore()
	for _, id := range f2.sweepIDs[:4] {
		parkInPlace(t, store2, id)
	}
	var calls atomic.Int32
	cfg2 := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "done", nil
	})
	cfg2.Concurrency = 1
	cfg2.SweepLimit = 4
	r2, err := boundTestPlugin(t, f2).OnBoundState(store2, cfg2)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	if err := r2.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r2.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	r2.wg.Wait()
	if n := calls.Load(); n != 0 {
		t.Errorf("Do ran %d times past SweepLimit 4, want 0", n)
	}
	if fetched := f2.fetchedIDs(); len(fetched) != 4 || slices.Contains(fetched, "W1") {
		t.Errorf("sweep read %v, want the 4 rows within SweepLimit", fetched)
	}
}

// Rows the sweep passes over still get the residence check: a ticket that
// left the state has its lineage reset, and an own open claim older than
// CompletionTimeout is failed, while the worker goes to a later row.
func TestBound_SweepResidenceCheckOnPassedOverRows(t *testing.T) {
	ctx := context.Background()
	f := &boundStub{t: t,
		byID: map[string]map[string]any{
			"X": {"id": "X", "kind": "bugs", "groupId": "g1", "stateId": "st-done"}, // left the state
			"Y": {"id": "Y", "kind": "bugs", "groupId": "g1", "stateId": "st-work"}, // overstayed claim
			"B": {"id": "B", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		// The stub lists unfiltered: X stands for a row listed just
		// before it moved out.
		sweepIDs: []string{"X", "Y", "B"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	parkInPlace(t, store, "X")
	if _, ok, err := store.Claim(ctx, "test-plugin", "Y", "st-work", "test-plugin", time.Minute); err != nil || !ok {
		t.Fatalf("seed Y claim: ok=%v err=%v", ok, err)
	}
	var mu sync.Mutex
	var worked []string
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		worked = append(worked, bt.ID)
		mu.Unlock()
		return "done", nil
	})
	cfg.Concurrency = 1
	cfg.MaxAttempts = 2
	cfg.CompletionTimeout = time.Hour
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	later := time.Now().Add(2 * time.Hour)
	r.now = func() time.Time { return later }
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	r.wg.Wait()
	mu.Lock()
	if len(worked) != 1 || worked[0] != "B" {
		t.Errorf("Do saw %v, want [B]", worked)
	}
	mu.Unlock()
	// X's dead lineage was reset: a fresh claim now wins generation 0.
	if c, ok, err := store.Claim(ctx, "test-plugin", "X", "st-work", "test-plugin", time.Minute); err != nil || !ok || c.Key.Generation != 0 {
		t.Errorf("X after sweep: claim=%+v ok=%v err=%v, want a fresh generation-0 claim (lineage reset)", c, ok, err)
	}
	// Y's overstayed claim spent an attempt and now backs off.
	oc, found, err := store.OpenClaim(ctx, "Y", "st-work", time.Minute)
	if err != nil || !found || oc.Claim.Attempt != 1 {
		t.Errorf("Y after sweep: open=%+v found=%v err=%v, want backing off after 1 failed attempt", oc, found, err)
	}
}

// An event arriving while every worker is busy is kept for the next free
// worker instead of dropped, and runs once W finishes even when an
// unworkable ticket precedes it in sweep order.
func TestBound_FullPoolEventKeptPastUnworkable(t *testing.T) {
	ctx := context.Background()
	byID := map[string]map[string]any{}
	for _, id := range []string{"A", "W", "C"} {
		byID[id] = map[string]any{"id": id, "kind": "bugs", "groupId": "g1", "stateId": "st-work"}
	}
	f := &boundStub{t: t, byID: byID,
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	parkInPlace(t, store, "A")
	wStarted := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		if bt.ID == "W" {
			close(wStarted)
			<-release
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
	// W holds the only worker.
	if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "W"}); err != nil {
		t.Fatalf("handleEvent W: %v", err)
	}
	<-wStarted
	// C's event arrives while the pool is full: kept for the next worker.
	if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "C"}); err != nil {
		t.Fatalf("handleEvent C: %v", err)
	}
	close(release)
	r.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if counts["C"] != 1 {
		t.Errorf("C ran %d times after W finished, want 1 (kept event)", counts["C"])
	}
	if counts["A"] != 0 {
		t.Errorf("parked A ran %d times, want 0", counts["A"])
	}
}

// Two workflows with a state of the same name ("designing" in both the
// Plans and the Designs workflow) are bound by one plugin over one marks
// store. Every runner hears every tickets.updated event; the other
// workflow's runner refetches the ticket, finds it outside its own
// "designing" state, and resets on exit. That reset must not touch the
// running handler's claim in the other workflow — before claims were keyed
// by state id, it deleted the claim and the next renewal (Lease/3 into the
// run) cancelled the handler.
func TestBound_SameStateNameInOtherWorkflowKeepsClaim(t *testing.T) {
	row := map[string]any{"id": "t1", "kind": "devplans", "groupId": "g1", "stateId": "st-plan-designing"}
	fa := &boundStub{t: t, ticket: row,
		edge:     map[string]any{"name": "Designed"},
		stateIDs: map[string]string{"designing": "st-plan-designing", "done": "st-plan-done"},
	}
	fb := &boundStub{t: t, ticket: map[string]any{"id": "t1", "kind": "devplans", "groupId": "g1", "stateId": "st-plan-designing"},
		edge:     map[string]any{"name": "Designed"},
		stateIDs: map[string]string{"designing": "st-design-designing", "done": "st-design-done"},
	}
	store := marks.NewMemStore()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var cancelled atomic.Bool
	cfgA := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		once.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			cancelled.Store(true)
			return "", ctx.Err()
		case <-release:
			return "done", nil
		}
	})
	cfgA.Kind, cfgA.State = "devplans", "designing"
	cfgA.Lease = 30 * time.Millisecond
	cfgA.CompletionTimeout = 5 * time.Second
	ra, err := boundTestPlugin(t, fa).OnBoundState(store, cfgA)
	if err != nil {
		t.Fatalf("OnBoundState A: %v", err)
	}
	cfgB := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		t.Errorf("the Designs runner ran a Plan ticket")
		return "", nil
	})
	cfgB.Kind, cfgB.State = "designs", "designing"
	rb, err := boundTestPlugin(t, fb).OnBoundState(store, cfgB)
	if err != nil {
		t.Fatalf("OnBoundState B: %v", err)
	}
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { done <- ra.handleTicket(ctx, "t1") }()
	<-started
	// The handler's own write (a comment, a data update) fans a
	// tickets.updated event out to every runner, the Designs one included.
	if err := rb.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("other workflow's trigger: %v", err)
	}
	time.Sleep(120 * time.Millisecond) // several renew intervals
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handleTicket: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish")
	}
	if cancelled.Load() {
		t.Fatal("handler cancelled: the other workflow's reset took its claim")
	}
	if n := fa.moveCount(); n != 1 {
		t.Errorf("moves = %d, want 1 (the handler's outcome applied)", n)
	}
}

// Plan 915.8: the queue head is parked after spent attempts. With
// Concurrency 1 the sweep must hand the only worker to the later runnable
// ticket in the same tick: Do runs 0 times for A and at least once for B,
// and the sweep ends without holding the worker on A.
func TestBound_ParkedHeadSkippedWithoutStarvingSweep(t *testing.T) {
	f := &boundStub{t: t,
		byID: map[string]map[string]any{
			"A": {"id": "A", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
			"B": {"id": "B", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: []string{"A", "B"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	parkInPlace(t, store, "A")
	var mu sync.Mutex
	counts := map[string]int{}
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		mu.Lock()
		counts[bt.ID]++
		mu.Unlock()
		return "done", nil
	})
	cfg.Concurrency = 1
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	waitFor(t, "runnable B to run", 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return counts["B"] >= 1
	})
	mu.Lock()
	if n := counts["A"]; n != 0 {
		t.Errorf("Do ran for parked A %d times, want 0", n)
	}
	mu.Unlock()
	r.wg.Wait()
	// The sweep ended without holding the worker on A: nothing stays
	// inflight and the pool's only slot is free.
	r.inflightMu.Lock()
	aHeld := false
	if _, ok := r.inflight["A"]; ok {
		aHeld = true
	}
	inflight := len(r.inflight)
	semBusy := r.sem != nil && len(r.sem) > 0
	r.inflightMu.Unlock()
	if aHeld {
		t.Error("parked A still inflight after the sweep, want its slot given back")
	}
	if inflight != 0 {
		t.Errorf("inflight = %d after the sweep, want 0", inflight)
	}
	if semBusy {
		t.Error("the only worker still held after the sweep, want it free")
	}
}

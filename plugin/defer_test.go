package plugin

// Bound-state deferral and failure-route tests: a handler that says "not
// now" waits without spending an attempt, and a ticket that runs out of
// attempts moves somewhere visible when OnFailure names a state. GraphQL is
// the same stub HTTP server as boundstate_test.go; claims are the memory
// marks store (or retryStore where attempts must be spent back to back).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni/plugin/marks"
)

func TestDefer_RoundTripAndWrapping(t *testing.T) {
	until := time.Now().Add(time.Hour)
	err := Defer(until, "no slot")
	got, reason, ok := IsDefer(err)
	if !ok {
		t.Fatal("IsDefer(Defer(...)) = false, want true")
	}
	if !got.Equal(until) || reason != "no slot" {
		t.Errorf("IsDefer = %v %q, want %v %q", got, reason, until, "no slot")
	}
	wrapped := fmt.Errorf("cannot start build: %w", err)
	if _, _, ok := IsDefer(wrapped); !ok {
		t.Error("IsDefer through fmt %w wrapping = false, want true")
	}
	if _, _, ok := IsDefer(errors.New("boom")); ok {
		t.Error("IsDefer(plain error) = true, want false")
	}
}

func deferStub(t *testing.T) *boundStub {
	return &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
}

func TestBound_DeferFiveTimesKeepsAttempts(t *testing.T) {
	f := deferStub(t)
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	var attempts []int
	var generations []int
	r, err := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		n := int(calls.Add(1))
		attempts = append(attempts, bt.Attempt)
		generations = append(generations, bt.Generation)
		if n <= 5 {
			return "", Defer(time.Now().Add(25*time.Millisecond), "no slot")
		}
		return "done", nil
	}))
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// Five deferrals in a two-attempt state: after each due time the next
	// entry runs Do again without spending an attempt.
	for i := 0; i < 5; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket %d: %v", i, err)
		}
		if len(f.moves) != 0 {
			t.Fatalf("deferral %d moved the ticket, want no move", i+1)
		}
		if len(f.logs) != 0 {
			t.Fatalf("deferral %d wrote a TicketLog row, want none", i+1)
		}
		time.Sleep(100 * time.Millisecond) // past the 25ms deferral
	}
	if calls.Load() != 5 {
		t.Fatalf("Do ran %d times, want 5 (one run per due deferral)", calls.Load())
	}
	for i, a := range attempts {
		if a != 0 {
			t.Errorf("run %d attempt = %d, want 0 (deferral spends no attempt)", i+1, a)
		}
		if generations[i] != 0 {
			t.Errorf("run %d generation = %d, want 0 (same claim waiting)", i+1, generations[i])
		}
	}
	// Then it returns an outcome and the ticket moves.
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("final handleTicket: %v", err)
	}
	if calls.Load() != 6 {
		t.Fatalf("Do ran %d times, want 6", calls.Load())
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(f.moves))
	}
	if len(f.logs) != 1 {
		t.Fatalf("logs = %d, want 1 (the move's transition row only)", len(f.logs))
	}
}

func TestBound_DeferredSkipsResidenceTimeout(t *testing.T) {
	store := marks.NewMemStore()
	f := deferStub(t)
	p := boundTestPlugin(t, f)
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		return "", Defer(time.Now().Add(time.Hour), "quota resets hourly")
	})
	cfg.CompletionTimeout = time.Millisecond
	r, _ := p.OnBoundState(store, cfg)
	base := time.Now()
	advanced := base
	r.now = func() time.Time { return advanced }
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	// Hours past the completion timeout, the deferred claim is still
	// waiting — never failed for residence.
	advanced = base.Add(3 * time.Hour)
	for i := 0; i < 3; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket %d: %v", i, err)
		}
	}
	if len(f.moves) != 0 || len(f.logs) != 0 {
		t.Errorf("moves=%d logs=%d, want 0/0 (waiting is not residence)", len(f.moves), len(f.logs))
	}
	oc, found, err := store.OpenClaim(ctx, "t1", "st-work", time.Minute)
	if err != nil || !found {
		t.Fatalf("deferred open claim found=%v err=%v, want true nil", found, err)
	}
	if !oc.Deferred || oc.Claim.Attempt != 0 {
		t.Errorf("open claim deferred=%v attempt=%d, want true/0", oc.Deferred, oc.Claim.Attempt)
	}
}

func TestBound_DeferPastUntilWaitsForSweep(t *testing.T) {
	f := deferStub(t)
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		if calls.Add(1) == 1 {
			return "", Defer(time.Now().Add(-time.Hour), "already expired")
		}
		return "done", nil
	})
	cfg.SweepInterval = 50 * time.Millisecond
	r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	// A past until becomes clock+sweep: immediate re-entry must not re-run
	// Do in a tight loop.
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("immediate retry: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times before the sweep, want 1 (no tight loop)", calls.Load())
	}
	time.Sleep(250 * time.Millisecond) // past the sweep interval
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("sweep retry: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("Do ran %d times after the sweep, want 2", calls.Load())
	}
	if len(f.moves) != 1 {
		t.Errorf("moves = %d, want 1", len(f.moves))
	}
}

func TestBound_WrappedDeferRecognised(t *testing.T) {
	store := marks.NewMemStore()
	f := deferStub(t)
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	r, _ := p.OnBoundState(store, boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", fmt.Errorf("slot unavailable: %w", Defer(time.Now().Add(time.Hour), "quota"))
	}))
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times, want 1 (wrapped defer waits)", calls.Load())
	}
	if len(f.moves) != 0 || len(f.logs) != 0 {
		t.Errorf("moves=%d logs=%d, want 0/0", len(f.moves), len(f.logs))
	}
	oc, found, err := store.OpenClaim(ctx, "t1", "st-work", time.Minute)
	if err != nil || !found || !oc.Deferred {
		t.Fatalf("wrapped defer: found=%v deferred=%v err=%v, want true/true/nil", found, oc.Deferred, err)
	}
	if oc.Claim.Attempt != 0 || oc.Owner != "test-plugin" {
		t.Errorf("deferred claim = %+v owner %q, want attempt 0 owner test-plugin", oc.Claim, oc.Owner)
	}
}

func failureStub(t *testing.T, edge bool) *boundStub {
	f := deferStub(t)
	f.stateIDs["failed"] = "st-failed"
	if edge {
		f.edge = map[string]any{"name": "Escalate"}
	} else {
		f.edge = nil
	}
	return f
}

func TestBound_OnFailureMovesWritesErrorRow(t *testing.T) {
	f := failureStub(t, true)
	p := boundTestPlugin(t, f)
	var calls, paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", errors.New("build exploded")
	})
	cfg.MaxAttempts = 2
	cfg.OnFailure = "failed"
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
		if attempts != 2 {
			t.Errorf("OnExhausted attempts = %d, want 2", attempts)
		}
		if lastErr == nil || !strings.Contains(lastErr.Error(), "build exploded") {
			t.Errorf("OnExhausted lastErr = %v, want the build error", lastErr)
		}
	}
	store := &retryStore{Store: marks.NewMemStore()}
	r, _ := p.OnBoundState(store, cfg)
	ctx := context.Background()
	for i := 0; i < cfg.MaxAttempts+2; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket %d: %v", i, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("Do ran %d times, want 2 (attempts spent, then moved)", calls.Load())
	}
	if paged.Load() != 1 {
		t.Fatalf("OnExhausted called %d times, want 1", paged.Load())
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d, want 1 (to the failure state)", len(f.moves))
	}
	in, _ := f.moves[0]["in"].(map[string]any)
	if in["stateId"] != "st-failed" {
		t.Errorf("move stateId = %v, want st-failed", in["stateId"])
	}
	if got := f.ticket["stateId"]; got != "st-failed" {
		t.Errorf("ticket in %v, want st-failed", got)
	}
	if len(f.logs) != 1 {
		t.Fatalf("logs = %d, want 1 (the failure error row)", len(f.logs))
	}
	row, _ := f.logs[0]["in"].(map[string]any)
	if row["kind"] != "error" || row["status"] != "failed" {
		t.Errorf("log kind/status = %v/%v, want error/failed", row["kind"], row["status"])
	}
	if row["transition"] != "Escalate" || row["fromStateId"] != "st-work" || row["toStateId"] != "st-failed" {
		t.Errorf("log edge = %v %v→%v, want Escalate st-work→st-failed",
			row["transition"], row["fromStateId"], row["toStateId"])
	}
	msg, _ := row["message"].(string)
	if !strings.Contains(msg, "build exploded") {
		t.Errorf("log message = %q, want it to carry the last error", msg)
	}
	data, _ := row["data"].(map[string]any)
	if data["handler"] != "test-plugin" || data["state"] != "work" ||
		data["attempts"] != float64(2) || data["generation"] != float64(0) {
		t.Errorf("log data = %v, want handler/state/attempts/generation", data)
	}
}

func TestBound_OnFailureReentryIsFreshWork(t *testing.T) {
	f := failureStub(t, true)
	p := boundTestPlugin(t, f)
	var calls, paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", errors.New("build exploded")
	})
	cfg.MaxAttempts = 1
	cfg.OnFailure = "failed"
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
	}
	r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if calls.Load() != 1 || len(f.moves) != 1 || paged.Load() != 1 {
		t.Fatalf("calls=%d moves=%d paged=%d, want 1/1/1", calls.Load(), len(f.moves), paged.Load())
	}
	// A later state sends the ticket back: the failure route reset the
	// lineage, so the re-entry is claimed afresh instead of parking.
	f.ticket["stateId"] = "st-work"
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("re-entry: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("Do ran %d times after re-entry, want 2 (fresh claim, not parked)", calls.Load())
	}
	if len(f.moves) != 2 || paged.Load() != 2 {
		t.Errorf("moves=%d paged=%d, want 2/2 (exhaustion fails over again)", len(f.moves), paged.Load())
	}
}

func TestBound_OnFailureWithoutEdgeParks(t *testing.T) {
	f := failureStub(t, false)
	p := boundTestPlugin(t, f)
	var calls, paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", errors.New("build exploded")
	})
	cfg.MaxAttempts = 1
	cfg.OnFailure = "failed"
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
	}
	r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times, want 1", calls.Load())
	}
	if len(f.moves) != 0 {
		t.Errorf("moves = %d, want 0 (no edge: ticket stays)", len(f.moves))
	}
	if len(f.logs) != 0 {
		t.Errorf("logs = %d, want 0 (no move, no error row)", len(f.logs))
	}
	if paged.Load() != 1 {
		t.Errorf("OnExhausted called %d times, want 1", paged.Load())
	}
	if got := f.ticket["stateId"]; got != "st-work" {
		t.Errorf("ticket in %v, want st-work (parked in place)", got)
	}
}

func TestBound_ResolveRejectsBadOnFailure(t *testing.T) {
	ctx := context.Background()
	newRunner := func(t *testing.T, onFailure string, stateIDs map[string]string) *BoundRunner {
		t.Helper()
		f := deferStub(t)
		f.stateIDs = stateIDs
		p := boundTestPlugin(t, f)
		cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
			return "done", nil
		})
		cfg.OnFailure = onFailure
		r, err := p.OnBoundState(marks.NewMemStore(), cfg)
		if err != nil {
			t.Fatalf("OnBoundState: %v", err)
		}
		return r
	}
	r := newRunner(t, "failed", map[string]string{"work": "st-work", "done": "st-done"})
	if err := r.Resolve(ctx); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Errorf("Resolve with unknown OnFailure = %v, want an error naming it", err)
	}
	r = newRunner(t, "work", map[string]string{"work": "st-work", "done": "st-done"})
	if err := r.Resolve(ctx); err == nil {
		t.Error("Resolve with OnFailure == bound state accepted, want rejection")
	}
}

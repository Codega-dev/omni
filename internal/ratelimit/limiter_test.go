package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Take must admit exactly Capacity requests from a concurrent burst; an
// Allow-then-Charge pair would let every goroutine past the check first.
func TestLimiter_TakeIsAtomicUnderConcurrency(t *testing.T) {
	l := New(Config{Capacity: 10, RefillRate: 0})
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Take("10.0.0.1", 1) {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != 10 {
		t.Fatalf("admitted %d of a 200-request burst, want exactly 10", got)
	}
}

func TestLimiter_TakeRefillsAndRefusesWithoutDebit(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 2, RefillRate: 1}) // one unit per second
	l.SetClock(func() time.Time { return clk })
	if !l.Take("k", 1) || !l.Take("k", 1) {
		t.Fatal("the first two takes fit the capacity")
	}
	for i := 0; i < 5; i++ {
		if l.Take("k", 1) {
			t.Fatal("an empty bucket must refuse")
		}
	}
	clk = clk.Add(time.Second)
	if !l.Take("k", 1) {
		t.Fatal("refused takes must not drive the balance negative; one second refills one unit")
	}
}

func TestLimiter_PerUserBudget(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 100, RefillRate: 0})
	l.SetClock(func() time.Time { return clk })

	if !l.Allow("u1") {
		t.Fatal("u1's first request should be allowed")
	}
	l.Charge("u1", 200*time.Millisecond) // 200ms cost vs 100 budget -> deficit
	if l.Allow("u1") {
		t.Error("u1 is in deficit and should be rejected")
	}
	if !l.Allow("u2") {
		t.Error("u2 has an independent budget and should be allowed")
	}
}

func TestLimiter_EvictIdle(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 100, IdleEvict: 5 * time.Minute})
	l.SetClock(func() time.Time { return clk })
	l.Allow("u1")

	clk = clk.Add(10 * time.Minute)
	if n := l.EvictIdle(); n != 1 {
		t.Errorf("EvictIdle evicted %d buckets, want 1", n)
	}
}

func TestLimiter_Middleware(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 100, RefillRate: 0})
	l.SetClock(func() time.Time { return clk })
	uid := func(*http.Request) string { return "u1" }
	h := l.Middleware(uid, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/query", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", rec.Code)
	}

	l.Charge("u1", 500*time.Millisecond) // exhaust the budget
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/query", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("request after exhausting budget: status %d, want 429", rec.Code)
	}
	// A 429 must say when to retry: looping clients (garnish page
	// fetches) honor Retry-After instead of retrying immediately.
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Error("429 carries no Retry-After header")
	}
}

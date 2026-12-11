package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMiddlewareChargesSelfTimeOnly(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 2000, RefillRate: 0})
	l.SetClock(func() time.Time { return clk })
	uid := func(*http.Request) string { return "u1" }
	withExclude := l.Middleware(uid, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk = clk.Add(10 * time.Second)
		Exclude(r.Context(), 9*time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	do := func(h http.Handler) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/query", nil))
		return rec
	}
	if rec := do(withExclude); rec.Code != http.StatusOK {
		t.Fatalf("first with exclude: status %d, want 200", rec.Code)
	}
	if rec := do(withExclude); rec.Code != http.StatusOK {
		t.Fatalf("second with exclude: status %d, want 200 (only 1s charged)", rec.Code)
	}

	clk2 := time.Unix(0, 0)
	l2 := New(Config{Capacity: 2000, RefillRate: 0})
	l2.SetClock(func() time.Time { return clk2 })
	withoutExclude := l2.Middleware(uid, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk2 = clk2.Add(10 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	do2 := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		withoutExclude.ServeHTTP(rec, httptest.NewRequest("POST", "/query", nil))
		return rec
	}
	if rec := do2(); rec.Code != http.StatusOK {
		t.Fatalf("first without exclude: status %d, want 200", rec.Code)
	}
	if rec := do2(); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second without exclude: status %d, want 429", rec.Code)
	}
}

func TestMiddlewareExcludeNeverNegative(t *testing.T) {
	clk := time.Unix(0, 0)
	l := New(Config{Capacity: 1000, RefillRate: 0})
	l.SetClock(func() time.Time { return clk })
	uid := func(*http.Request) string { return "u1" }
	calls := 0
	h := l.Middleware(uid, 0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			clk = clk.Add(500 * time.Millisecond)
			Exclude(r.Context(), 10*time.Second)
		} else {
			clk = clk.Add(1500 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
	}))
	do := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/query", nil))
		return rec
	}
	if rec := do(); rec.Code != http.StatusOK {
		t.Fatalf("first (over-excluded): status %d, want 200", rec.Code)
	}
	if rec := do(); rec.Code != http.StatusOK {
		t.Fatalf("second (1500ms): status %d, want 200", rec.Code)
	}
	if rec := do(); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third: status %d, want 429 (over-exclusion must add no budget)", rec.Code)
	}
}

func TestExcludeWithoutMeterIsNoOp(t *testing.T) {
	ctx := context.Background()
	Exclude(ctx, time.Second)
	if got := Excluded(ctx); got != 0 {
		t.Errorf("Excluded without meter = %v, want 0", got)
	}
}

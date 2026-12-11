package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testLimiter() (*Limiter, *time.Time) {
	clk := time.Unix(1000, 0)
	l := New(Config{Capacity: 1000, RefillRate: 100})
	l.SetClock(func() time.Time { return clk })
	return l, &clk
}

func TestLimitsPerKey(t *testing.T) {
	l, _ := testLimiter()
	small := Limits{Capacity: 100, RefillRate: 10}
	big := Limits{Capacity: 5000, RefillRate: 10}
	l.ChargeLimits("a", small, 200*time.Millisecond)
	l.ChargeLimits("b", big, 200*time.Millisecond)
	if l.AllowLimits("a", small) {
		t.Error("a drained its small bucket and must be refused")
	}
	if !l.AllowLimits("b", big) {
		t.Error("b has its own bucket and must be admitted")
	}
}

func TestLimitsUnlimitedNeverChargedOrRefused(t *testing.T) {
	l, _ := testLimiter()
	un := Limits{Capacity: -1}
	for i := 0; i < 10; i++ {
		l.ChargeLimits("svc", un, time.Hour)
		if !l.AllowLimits("svc", un) {
			t.Fatal("unlimited key refused")
		}
	}
	if _, ok := l.buckets.Load("svc"); ok {
		t.Error("an unlimited key must not allocate a bucket")
	}
}

func TestLimitsLoweredClampsRemaining(t *testing.T) {
	l, _ := testLimiter()
	hi := Limits{Capacity: 1000, RefillRate: 0}
	l.AllowLimits("k", hi)
	lo := Limits{Capacity: 100, RefillRate: 0}
	l.AllowLimits("k", lo)
	b := l.bucketForLimits("k", lo)
	if b.remaining != 100 || b.capacity != 100 {
		t.Fatalf("remaining=%v capacity=%v, want both 100", b.remaining, b.capacity)
	}
}

func TestLimitsRaisedAppliesOnRefill(t *testing.T) {
	l, clk := testLimiter()
	slow := Limits{Capacity: 1000, RefillRate: 10}
	l.ChargeLimits("k", slow, 1000*time.Millisecond) // remaining 0
	*clk = clk.Add(time.Second)
	fast := Limits{Capacity: 5000, RefillRate: 1000}
	if !l.AllowLimits("k", fast) { // 10 credited at old rate
		t.Fatal("bucket should have 10ms")
	}
	*clk = clk.Add(2 * time.Second)
	l.AllowLimits("k", fast)
	b := l.bucketForLimits("k", fast)
	if b.remaining < 2000 || b.capacity != 5000 {
		t.Fatalf("remaining=%v capacity=%v, want >=2000 and 5000", b.remaining, b.capacity)
	}
}

func TestRetryAfterFromDeficit(t *testing.T) {
	l, clk := testLimiter()
	lim := Limits{Capacity: 1000, RefillRate: 100}
	l.ChargeLimits("k", lim, 3500*time.Millisecond) // remaining -2500
	if got := l.RetryAfter("k", lim); got != 25*time.Second {
		t.Errorf("RetryAfter = %v, want 25s", got)
	}
	*clk = clk.Add(10*time.Second + 500*time.Millisecond) // -1450 left
	if got := l.RetryAfter("k", lim); got != 15*time.Second {
		t.Errorf("RetryAfter = %v, want 15s (rounded up)", got)
	}
	*clk = clk.Add(14*time.Second + 600*time.Millisecond) // +10
	if l.AllowLimits("k", lim) != true {
		t.Fatal("obeying Retry-After must find room")
	}
	l.ChargeLimits("k", lim, 20*time.Millisecond) // -10: tiny deficit
	if got := l.RetryAfter("k", lim); got != time.Second {
		t.Errorf("RetryAfter = %v, want the 1s floor", got)
	}
}

func TestMiddlewareAxesBothChargedAndRetryAfter(t *testing.T) {
	l, clk := testLimiter()
	lim := Limits{Capacity: 1000, RefillRate: 100}
	handler := l.MiddlewareAxes(func(r *http.Request) []Axis {
		return []Axis{{Key: r.Header.Get("U"), Limits: lim}, {Key: "group:g", Limits: lim}}
	}, 0)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		*clk = clk.Add(2500 * time.Millisecond)
	}))
	do := func(u string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("U", u)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("u1"); rec.Code != 200 {
		t.Fatalf("first = %d", rec.Code)
	}
	// group bucket is now at -500+150 refill... u2 shares it and is refused.
	rec := do("u2")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("u2 = %d, want 429 from the shared group bucket", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra != "15" {
		t.Errorf("Retry-After = %q, want 15 (deficit 1500ms at 100ms/s)", ra)
	}
}

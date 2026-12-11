package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuthIPRateLimitBurstThenRefuse(t *testing.T) {
	clk := time.Unix(0, 0)
	l := newAuthIPLimiter()
	l.SetClock(func() time.Time { return clk })
	reached := 0
	h := authIPRateLimit(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
	}))
	call := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/email/start", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < authIPBurst; i++ {
		if rec := call("203.0.113.7:4100"); rec.Code != http.StatusOK {
			t.Fatalf("request %d inside the burst: status %d", i+1, rec.Code)
		}
	}
	rec := call("203.0.113.7:4101") // a new source port is the same client
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request past the burst: status %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("a 429 must say when to retry")
	}
	if reached != authIPBurst {
		t.Fatalf("handler reached %d times, want %d: a refused request must not reach the plugin", reached, authIPBurst)
	}
	if rec := call("198.51.100.2:4100"); rec.Code != http.StatusOK {
		t.Fatalf("another client has its own budget: status %d", rec.Code)
	}

	clk = clk.Add(time.Minute / authIPPerMinute)
	if rec := call("203.0.113.7:4102"); rec.Code != http.StatusOK {
		t.Fatalf("one refill interval later: status %d, want 200", rec.Code)
	}
}

func TestClientNetworkKeys(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{"203.0.113.7:1", "203.0.113.7:2", true},
		{"203.0.113.7:1", "203.0.113.8:1", false},
		{"[2001:db8:1:2::1]:443", "[2001:db8:1:2:ffff::9]:80", true},
		{"[2001:db8:1:2::1]:443", "[2001:db8:1:3::1]:443", false},
		{"[::ffff:203.0.113.7]:1", "203.0.113.7:9", true},
	}
	for _, c := range cases {
		if got := clientNetwork(c.a) == clientNetwork(c.b); got != c.same {
			t.Errorf("clientNetwork(%s)=%q vs clientNetwork(%s)=%q: same=%v, want %v",
				c.a, clientNetwork(c.a), c.b, clientNetwork(c.b), got, c.same)
		}
	}
}

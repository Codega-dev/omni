package ratelimit

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// Config sets a Limiter's budget parameters.
type Config struct {
	Capacity   float64       // maximum budget, in milliseconds
	RefillRate float64       // budget refilled per second, in milliseconds
	IdleEvict  time.Duration // buckets untouched this long are evicted
}

// Limits is one key's budget parameters, supplied per call so each key (a
// user, a billing group) can have its own. A negative Capacity means
// unlimited: the key is always admitted and never charged.
type Limits struct {
	Capacity   float64 // maximum budget, in milliseconds; negative = unlimited
	RefillRate float64 // budget refilled per second, in milliseconds
}

// Unlimited reports whether the limits admit everything.
func (l Limits) Unlimited() bool { return l.Capacity < 0 }

// fallbackRetryAfter is the Retry-After for a bucket that never refills.
const fallbackRetryAfter = 5 * time.Second

// Limits returns the Config's budget as per-call Limits, the default for
// keys admitted through Allow and Charge.
func (c Config) Limits() Limits { return Limits{Capacity: c.Capacity, RefillRate: c.RefillRate} }

// Limiter holds a per-user query-time budget. It is safe for concurrent use.
//
// OnCharged, when non-nil, is called once per admitted request that has at
// least one axis, after the handler returns, with the time charged (duration
// minus excluded, never negative) and the excluded time. It is also called
// for a caller whose limits are unlimited.
//
// **invariant:** buckets holds at most one *bucket per user id.
type Limiter struct {
	buckets sync.Map // user id -> *bucket
	cfg     Config
	now     func() time.Time
	// OnCharged observes the charged and excluded durations of each
	// admitted request with at least one axis. Nil means no observation.
	OnCharged func(r *http.Request, charged, excluded time.Duration)
}

// New returns a Limiter using cfg. Its clock is time.Now; SetClock overrides
// that for deterministic tests.
func New(cfg Config) *Limiter {
	return &Limiter{cfg: cfg, now: time.Now}
}

// SetClock replaces the Limiter's clock.
func (l *Limiter) SetClock(now func() time.Time) { l.now = now }

// bucketFor returns the user's bucket, creating it on first use.
func (l *Limiter) bucketFor(userID string) *bucket {
	if b, ok := l.buckets.Load(userID); ok {
		return b.(*bucket)
	}
	b, _ := l.buckets.LoadOrStore(userID, newBucket(l.cfg, l.now()))
	return b.(*bucket)
}

// Allow reports whether a request from userID may proceed.
func (l *Limiter) Allow(userID string) bool {
	return l.AllowLimits(userID, l.cfg.Limits())
}

// AllowLimits is Allow under per-call limits: key's bucket adopts lim, and a
// negative capacity (unlimited) always admits without touching the bucket.
func (l *Limiter) AllowLimits(key string, lim Limits) bool {
	if lim.Unlimited() {
		return true
	}
	return l.bucketForLimits(key, lim).allowWith(lim, l.now())
}

// ChargeLimits is Charge under per-call limits; an unlimited key is never
// charged.
func (l *Limiter) ChargeLimits(key string, lim Limits, d time.Duration) {
	if lim.Unlimited() {
		return
	}
	l.bucketForLimits(key, lim).chargeWith(lim, float64(d.Milliseconds()), l.now())
}

// RetryAfter reports how long a refused key should stay away: the time its
// deficit takes to refill, rounded up to whole seconds, at least one.
func (l *Limiter) RetryAfter(key string, lim Limits) time.Duration {
	if lim.Unlimited() {
		return time.Second
	}
	return l.bucketForLimits(key, lim).wait(lim, l.now())
}

// bucketForLimits returns key's bucket, creating it full under lim.
func (l *Limiter) bucketForLimits(key string, lim Limits) *bucket {
	if b, ok := l.buckets.Load(key); ok {
		return b.(*bucket)
	}
	b, _ := l.buckets.LoadOrStore(key, newBucket(Config{Capacity: lim.Capacity, RefillRate: lim.RefillRate}, l.now()))
	return b.(*bucket)
}

// Take debits cost from key's budget, atomically and only when the balance
// covers it, and reports whether it did. Budget units are whatever the
// Config measures: a request-count limiter sets Capacity and RefillRate in
// requests and takes 1 per request.
func (l *Limiter) Take(key string, cost float64) bool {
	return l.bucketFor(key).take(cost, l.now())
}

// Charge debits userID's budget by a completed query's duration.
func (l *Limiter) Charge(userID string, d time.Duration) {
	l.ChargeLimits(userID, l.cfg.Limits(), d)
}

// EvictIdle drops every bucket untouched for longer than the configured
// IdleEvict window and returns the number evicted. It is a no-op when
// IdleEvict is not set.
func (l *Limiter) EvictIdle() int {
	if l.cfg.IdleEvict <= 0 {
		return 0
	}
	now := l.now()
	n := 0
	l.buckets.Range(func(key, val any) bool {
		if val.(*bucket).idle(now, l.cfg.IdleEvict) {
			l.buckets.Delete(key)
			n++
		}
		return true
	})
	return n
}

// RunEviction calls EvictIdle every interval until ctx is cancelled. Run it in
// its own goroutine.
func (l *Limiter) RunEviction(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.EvictIdle()
		}
	}
}

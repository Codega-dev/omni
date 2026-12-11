package ratelimit

import (
	"math"
	"sync"
	"time"
)

// bucket is one user's query-time budget. remaining is in milliseconds; it
// refills at refillRate ms per second up to capacity, and a charged query can
// drive it negative.
type bucket struct {
	mu         sync.Mutex
	capacity   float64
	remaining  float64
	refillRate float64
	lastRefill time.Time
	lastSeen   time.Time
}

// newBucket returns a full bucket configured from cfg.
func newBucket(cfg Config, now time.Time) *bucket {
	return &bucket{
		capacity:   cfg.Capacity,
		remaining:  cfg.Capacity,
		refillRate: cfg.RefillRate,
		lastRefill: now,
		lastSeen:   now,
	}
}

// refill credits budget for the time elapsed since the last refill. The caller
// holds b.mu.
func (b *bucket) refill(now time.Time) {
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed <= 0 {
		return
	}
	b.remaining += elapsed * b.refillRate
	if b.remaining > b.capacity {
		b.remaining = b.capacity
	}
	b.lastRefill = now
}

// setLimits adopts lim on an existing bucket. Budget accrued so far is
// credited at the old rate first, so new limits apply from the next refill
// on; a lowered capacity clamps remaining down to it, while a raised one
// simply lets the bucket fill further. The caller holds b.mu.
func (b *bucket) setLimits(lim Limits, now time.Time) {
	if lim.Capacity == b.capacity && lim.RefillRate == b.refillRate {
		return
	}
	b.refill(now)
	b.capacity = lim.Capacity
	b.refillRate = lim.RefillRate
	if b.remaining > b.capacity {
		b.remaining = b.capacity
	}
}

// allowWith is allow under per-call limits.
func (b *bucket) allowWith(lim Limits, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setLimits(lim, now)
	b.refill(now)
	b.lastSeen = now
	return b.remaining > 0
}

// chargeWith is charge under per-call limits.
func (b *bucket) chargeWith(lim Limits, costMS float64, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setLimits(lim, now)
	b.refill(now)
	b.remaining -= costMS
	b.lastSeen = now
}

// wait reports how long until the balance is positive again at the current
// refill rate, rounded up to whole seconds and at least one second. A
// bucket that never refills reports fallbackRetryAfter.
func (b *bucket) wait(lim Limits, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setLimits(lim, now)
	b.refill(now)
	if b.refillRate <= 0 {
		return fallbackRetryAfter
	}
	secs := math.Ceil(-b.remaining / b.refillRate)
	if secs < 1 {
		secs = 1
	}
	return time.Duration(secs) * time.Second
}

// allow refills, then reports whether the user has budget left. It is the
// pre-query gate: admission needs only a positive balance, since a query's
// true cost is unknown until it has run.
func (b *bucket) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	b.lastSeen = now
	return b.remaining > 0
}

// charge subtracts a query's measured cost. remaining may go negative, which
// makes the user wait out the deficit before the next request is admitted.
func (b *bucket) charge(costMS float64, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	b.remaining -= costMS
	b.lastSeen = now
}

// take refills, then debits cost only if the balance covers it, all under
// one lock. Unlike allow followed by charge it cannot over-admit a burst of
// concurrent requests, so it suits fixed-cost limits such as requests per
// minute. A refused take leaves the balance untouched.
func (b *bucket) take(cost float64, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	b.lastSeen = now
	if b.remaining < cost {
		return false
	}
	b.remaining -= cost
	return true
}

// idle reports whether the bucket has gone untouched for longer than d.
func (b *bucket) idle(now time.Time, d time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Sub(b.lastSeen) > d
}

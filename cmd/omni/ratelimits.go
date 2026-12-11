package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/ratelimit"
)

// Server-default rate limits: the fallback for a user whose plan (or whose
// plan's column) carries no override, and for a user that cannot be resolved.
// They are only the fallback — Plans.query_budget_ms and
// Plans.query_refill_ms_per_sec are the knob (see
// docs/kb/quotas-and-rate-limits.md).
const (
	defaultQueryBudgetMS       = 20000 // burst budget of query time, ms
	defaultQueryRefillMSPerSec = 4000  // budget refilled per second, ms
)

const (
	// rateLimitCacheTTL bounds how stale a user's resolved limits can be: a
	// change to Plans, Users.plan_id, Users.billing_group_id or
	// Groups.plan_id takes effect within this long, without a restart. The
	// engine has no row-change hook worth wiring for this, so the TTL alone
	// carries it.
	rateLimitCacheTTL = 30 * time.Second
	// rateLimitErrorTTL is how long a fallback caused by a query error is
	// remembered, so a failing database is not asked again on every request.
	rateLimitErrorTTL = 5 * time.Second
	// rateLimitIdleEvict and rateLimitEvictEvery are the bucket and cache
	// eviction schedule.
	rateLimitIdleEvict  = 10 * time.Minute
	rateLimitEvictEvery = 5 * time.Minute
)

// serverDefaultLimits is the limits of a user with no plan override.
func serverDefaultLimits() ratelimit.Limits {
	return ratelimit.Limits{Capacity: defaultQueryBudgetMS, RefillRate: defaultQueryRefillMSPerSec}
}

// rowQuerier is the slice of pgxpool.Pool the limit resolution needs; tests
// substitute a fake.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// resolvedLimits is one user's rate-limit state: their own limits, and the
// billing group's when one resolves and its plan exists.
type resolvedLimits struct {
	user           ratelimit.Limits
	groupID        string // "" = no group axis
	group          ratelimit.Limits
	billingGroupID string // group resolveBillingGroupID names, even without a plan
}

// planLimits turns nullable plan columns into Limits: null falls back to the
// server default, a negative budget is unlimited.
func planLimits(budget, refill *int64) ratelimit.Limits {
	lim := serverDefaultLimits()
	if budget != nil {
		lim.Capacity = float64(*budget)
	}
	if refill != nil {
		lim.RefillRate = float64(*refill)
	}
	if lim.Capacity >= 0 && lim.RefillRate < 0 {
		lim.RefillRate = 0
	}
	return lim
}

// resolveRateLimits resolves userID's limits with the same rules as
// enrichQuota. The user axis is the user's plan, null columns falling back to
// the server default. The group axis is the plan of the billing group
// resolveBillingGroupID names; there is none when no billing group resolves
// or the group has no plan. An unknown user or a query error yields the
// server default and no group axis — never unlimited, never deny-all; err is
// for the caller to log.
func resolveRateLimits(ctx context.Context, db rowQuerier, userID string) (resolvedLimits, error) {
	res := resolvedLimits{user: serverDefaultLimits()}
	var budget, refill *int64
	if err := db.QueryRow(ctx, `
		SELECT p.query_budget_ms, p.query_refill_ms_per_sec
		FROM   users u LEFT JOIN plans p ON p.id = u.plan_id
		WHERE  u.id = $1`, userID).Scan(&budget, &refill); err != nil {
		return resolvedLimits{user: serverDefaultLimits()}, err
	}
	res.user = planLimits(budget, refill)

	var direct []string
	if err := db.QueryRow(ctx,
		`SELECT COALESCE(array_agg(DISTINCT group_id::text), '{}') FROM memberships WHERE user_id = $1`, userID).
		Scan(&direct); err != nil {
		direct = nil
	}
	groupID := resolveBillingGroupID(ctx, db, userID, direct)
	res.billingGroupID = groupID
	if groupID == "" {
		return res, nil
	}
	budget, refill = nil, nil
	if err := db.QueryRow(ctx, `
		SELECT p.query_budget_ms, p.query_refill_ms_per_sec
		FROM   groups g JOIN plans p ON p.id = g.plan_id
		WHERE  g.id = $1`, groupID).Scan(&budget, &refill); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return res, nil // group has no plan: no group axis
		}
		return res, err
	}
	res.groupID = groupID
	res.group = planLimits(budget, refill)
	return res, nil
}

type limitsEntry struct {
	limits  resolvedLimits
	expires time.Time
}

// limitsCache holds each user's resolved limits for rateLimitCacheTTL so a
// request on a cache hit pays no database round trip.
type limitsCache struct {
	db  rowQuerier
	now func() time.Time

	mu      sync.Mutex
	entries map[string]limitsEntry
}

func newLimitsCache(db rowQuerier, now func() time.Time) *limitsCache {
	return &limitsCache{db: db, now: now, entries: map[string]limitsEntry{}}
}

// get returns userID's resolved limits, resolving on a miss or expiry. A
// failed resolution logs and falls back to the server default (cached briefly).
func (c *limitsCache) get(ctx context.Context, userID string) resolvedLimits {
	now := c.now()
	c.mu.Lock()
	if e, ok := c.entries[userID]; ok && now.Before(e.expires) {
		c.mu.Unlock()
		return e.limits
	}
	c.mu.Unlock()

	if c.db == nil {
		return resolvedLimits{user: serverDefaultLimits()}
	}
	res, err := resolveRateLimits(ctx, c.db, userID)
	ttl := rateLimitCacheTTL
	if err != nil {
		log.Printf("rate limits: resolve %s: %v (using server default)", userID, err)
		if !errors.Is(err, pgx.ErrNoRows) {
			ttl = rateLimitErrorTTL
		}
	}
	c.mu.Lock()
	c.entries[userID] = limitsEntry{limits: res, expires: now.Add(ttl)}
	c.mu.Unlock()
	return res
}

// evictExpired drops every expired entry and returns how many it dropped.
func (c *limitsCache) evictExpired() int {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
			n++
		}
	}
	return n
}

// planRateLimiter is the query-time limiter whose limits come from Plans, per
// user and per billing group, instead of one compiled-in Config.
type planRateLimiter struct {
	*ratelimit.Limiter
	limits *limitsCache
}

// newRateLimiter builds the limiter. db resolves plan limits (nil: everyone
// gets the server default); now is the clock for the limiter and the cache.
// ledger receives every charged request (nil: no usage recording, for tests).
func newRateLimiter(db rowQuerier, now func() time.Time, ledger *usageLedger) *planRateLimiter {
	l := ratelimit.New(ratelimit.Config{
		Capacity:   defaultQueryBudgetMS,
		RefillRate: defaultQueryRefillMSPerSec,
		IdleEvict:  rateLimitIdleEvict,
	})
	l.SetClock(now)
	p := &planRateLimiter{Limiter: l, limits: newLimitsCache(db, now)}
	if ledger != nil {
		l.OnCharged = func(r *http.Request, charged, excluded time.Duration) {
			uid := userIDFromRequest(r)
			if uid == "" {
				return
			}
			billingGroup := p.limits.get(r.Context(), uid).billingGroupID
			ledger.Add(uid, billingGroup, charged, excluded)
		}
	}
	return p
}

// axes lists the budgets a request draws on: the user's, and the billing
// group's (shared by every member, key "group:<id>") when there is one. An
// unauthenticated request has none and is not limited.
func (p *planRateLimiter) axes(r *http.Request) []ratelimit.Axis {
	uid := userIDFromRequest(r)
	if uid == "" {
		return nil
	}
	res := p.limits.get(r.Context(), uid)
	axes := []ratelimit.Axis{{Key: uid, Limits: res.user}}
	if res.groupID != "" {
		axes = append(axes, ratelimit.Axis{Key: "group:" + res.groupID, Limits: res.group})
	}
	return axes
}

// middleware admits a request only while every axis has budget and charges
// its duration to all of them; timeout 0 applies no hard timeout.
func (p *planRateLimiter) middleware(timeout time.Duration) func(http.Handler) http.Handler {
	return p.Limiter.MiddlewareAxes(p.axes, timeout)
}

// RunEviction sweeps idle buckets and expired cache entries every interval
// until ctx is cancelled.
func (p *planRateLimiter) RunEviction(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.EvictIdle()
			p.limits.evictExpired()
		}
	}
}

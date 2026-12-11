package ratelimit

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// Axis is one budget a request draws on: a bucket key and the limits that
// apply to it. A user and the billing group they belong to are two axes.
type Axis struct {
	Key    string
	Limits Limits
}

// Middleware returns an HTTP middleware that rate-limits per user and bounds
// each request with a hard timeout. userID extracts the caller's id from a
// request; an empty id (an unauthenticated request) is not limited. A request
// from a user with no budget left gets 429; otherwise it runs, and its
// measured duration minus the wait reported via Exclude is charged back to
// that user's budget, never less than zero. Every user gets
// the Limiter's Config; MiddlewareAxes supplies per-request limits instead.
func (l *Limiter) Middleware(userID func(*http.Request) string, timeout time.Duration) func(http.Handler) http.Handler {
	return l.MiddlewareAxes(func(r *http.Request) []Axis {
		uid := userID(r)
		if uid == "" {
			return nil
		}
		return []Axis{{Key: uid, Limits: l.cfg.Limits()}}
	}, timeout)
}

// MiddlewareAxes is Middleware with the budgets chosen per request. axes
// returns every budget the request draws on; none means the request is not
// limited. The request is admitted only while every axis has budget, and its
// measured duration minus the wait reported via Exclude — time the server
// only waited on work accounted elsewhere, such as a relayed plugin call —
// is charged to all of them, never less than zero. A refusal answers 429 with a
// Retry-After computed from the deepest deficit, so a client that obeys it
// retries when the bucket really has room (see garnish gqlsource's backoff:
// clients that page in a loop must honor it, or they hold the budget at zero
// indefinitely).
func (l *Limiter) MiddlewareAxes(axes func(*http.Request) []Axis, timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			as := axes(r)
			var retry time.Duration
			for _, a := range as {
				if !l.AllowLimits(a.Key, a.Limits) {
					if d := l.RetryAfter(a.Key, a.Limits); d > retry {
						retry = d
					}
				}
			}
			if retry > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(retry/time.Second)))
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
			if timeout > 0 {
				ctx, cancel := context.WithTimeout(r.Context(), timeout)
				defer cancel()
				r = r.WithContext(WithMeter(ctx))
			} else {
				r = r.WithContext(WithMeter(r.Context()))
			}
			start := l.now()
			next.ServeHTTP(w, r)
			d := l.now().Sub(start)
			excluded := Excluded(r.Context())
			var charged time.Duration
			if excluded < d {
				charged = d - excluded
			} else {
				charged = 0
			}
			for _, a := range as {
				l.ChargeLimits(a.Key, a.Limits, charged)
			}
			if len(as) > 0 && l.OnCharged != nil {
				l.OnCharged(r, charged, excluded)
			}
		})
	}
}

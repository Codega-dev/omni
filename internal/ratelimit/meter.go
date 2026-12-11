// Package ratelimit meters per-request self time: MiddlewareAxes charges a
// request's duration minus time the server only waited on work accounted
// elsewhere (see Exclude).
package ratelimit

import (
	"context"
	"sync/atomic"
	"time"
)

// meterKey is the context key carrying a request's self-time meter.
type meterKey struct{}

// meter holds a request's excluded wait as nanoseconds. It is carried in the
// request's context (see WithMeter) so code deep in the handler — a relayed
// plugin call — can report time the server did not itself spend.
type meter struct {
	excluded atomic.Int64
}

// WithMeter returns a context carrying a new self-time meter. A context that
// already carries one is returned as it is. It is safe to call from several
// goroutines.
func WithMeter(ctx context.Context) context.Context {
	if ctx.Value(meterKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, meterKey{}, &meter{})
}

// Exclude adds d to the self-time meter in ctx, so the middleware charges
// the request's duration minus the reported wait. Only time a request spent
// waiting on something that is not this server's work and is accounted
// elsewhere belongs here: a relayed plugin call's wait on the plugin (model
// cost rides the AI quota; the plugin's calls back into this server as the
// caller charge themselves). A positive d only; with no meter it does
// nothing. It is safe to call from several goroutines.
func Exclude(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	m, ok := ctx.Value(meterKey{}).(*meter)
	if !ok || m == nil {
		return
	}
	m.excluded.Add(int64(d))
}

// Excluded reports the meter's total excluded wait, or 0 with no meter. It
// is safe to call from several goroutines.
func Excluded(ctx context.Context) time.Duration {
	m, ok := ctx.Value(meterKey{}).(*meter)
	if !ok || m == nil {
		return 0
	}
	return time.Duration(m.excluded.Load())
}

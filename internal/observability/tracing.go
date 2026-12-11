package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

type ctxKey int

// traceIDKey carries the per-request trace id through the context.
const traceIDKey ctxKey = 0

// Span is one timed operation. Start creates it; End records and logs it.
//
// **invariant:** End is called exactly once per Span (use defer span.End()).
type Span struct {
	obs   *Observer
	name  string
	start time.Time
	trace string
}

// Start begins a span named name. The returned context carries a trace id —
// reused if the parent context already has one, freshly generated otherwise —
// so nested spans share it. Pair every Start with a deferred End.
func (o *Observer) Start(ctx context.Context, name string) (context.Context, *Span) {
	trace, _ := ctx.Value(traceIDKey).(string)
	if trace == "" {
		trace = newTraceID()
		ctx = context.WithValue(ctx, traceIDKey, trace)
	}
	return ctx, &Span{obs: o, name: name, start: time.Now(), trace: trace}
}

// End records the span's duration into the registry timer named after the
// span and logs it at debug level.
func (s *Span) End() {
	d := time.Since(s.start)
	s.obs.Metrics.Timer(s.name).Observe(d)
	s.obs.Logger.Debug("span",
		"trace", s.trace, "span", s.name, "duration_ms", d.Milliseconds())
}

// TraceID returns the trace id carried by ctx, or "" if there is none.
func TraceID(ctx context.Context) string {
	id, _ := ctx.Value(traceIDKey).(string)
	return id
}

// newTraceID returns a fresh 64-bit trace id as hex.
func newTraceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read does not fail in practice; a time-based fallback keeps
		// tracing working rather than panicking the request.
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b[:])
}

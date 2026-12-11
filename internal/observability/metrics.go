package observability

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Counter is a monotonically increasing metric.
//
// **invariant:** Inc, Add, and Value are safe for concurrent use.
type Counter struct {
	v atomic.Uint64
}

// Inc adds one to the counter.
func (c *Counter) Inc() { c.v.Add(1) }

// Add increases the counter by n.
func (c *Counter) Add(n uint64) { c.v.Add(n) }

// Value returns the current count.
func (c *Counter) Value() uint64 { return c.v.Load() }

// Timer tracks the count, total, and maximum of a series of durations.
//
// **invariant:** Observe and Snapshot are safe for concurrent use.
type Timer struct {
	mu    sync.Mutex
	count uint64
	sum   time.Duration
	max   time.Duration
}

// Observe records one duration. A negative duration is clamped to zero.
func (t *Timer) Observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	t.mu.Lock()
	t.count++
	t.sum += d
	if d > t.max {
		t.max = d
	}
	t.mu.Unlock()
}

// Snapshot returns the count, total, and maximum observed so far.
func (t *Timer) Snapshot() (count uint64, sum, max time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.count, t.sum, t.max
}

// Registry is a named set of counters and timers.
//
// **invariant:** Counter and Timer return the same instance for a given name
// on every call; all methods are safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	counters map[string]*Counter
	timers   map[string]*Timer
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		counters: map[string]*Counter{},
		timers:   map[string]*Timer{},
	}
}

// Counter returns the named counter, creating it on first use.
func (r *Registry) Counter(name string) *Counter {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.counters[name]
	if !ok {
		c = &Counter{}
		r.counters[name] = c
	}
	return c
}

// Timer returns the named timer, creating it on first use.
func (r *Registry) Timer(name string) *Timer {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.timers[name]
	if !ok {
		t = &Timer{}
		r.timers[name] = t
	}
	return t
}

// WriteText writes the metrics in Prometheus text exposition format, sorted
// by name so the output is deterministic. Timer durations are reported in
// milliseconds.
func (r *Registry) WriteText(w io.Writer) {
	r.mu.Lock()
	counters := make(map[string]*Counter, len(r.counters))
	for n, c := range r.counters {
		counters[n] = c
	}
	timers := make(map[string]*Timer, len(r.timers))
	for n, t := range r.timers {
		timers[n] = t
	}
	r.mu.Unlock()

	counterNames := make([]string, 0, len(counters))
	for n := range counters {
		counterNames = append(counterNames, n)
	}
	sort.Strings(counterNames)
	for _, n := range counterNames {
		fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", n, n, counters[n].Value())
	}

	timerNames := make([]string, 0, len(timers))
	for n := range timers {
		timerNames = append(timerNames, n)
	}
	sort.Strings(timerNames)
	for _, n := range timerNames {
		count, sum, max := timers[n].Snapshot()
		fmt.Fprintf(w, "# TYPE %s_ms summary\n", n)
		fmt.Fprintf(w, "%s_ms_count %d\n", n, count)
		fmt.Fprintf(w, "%s_ms_sum %d\n", n, sum.Milliseconds())
		fmt.Fprintf(w, "%s_ms_max %d\n", n, max.Milliseconds())
	}
}

// Handler serves the registry's metrics in Prometheus text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.WriteText(w)
	})
}

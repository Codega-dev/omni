package observability

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCounter(t *testing.T) {
	var c Counter
	c.Inc()
	c.Inc()
	c.Add(5)
	if got := c.Value(); got != 7 {
		t.Errorf("Value = %d, want 7", got)
	}
}

func TestTimer(t *testing.T) {
	var tm Timer
	tm.Observe(10 * time.Millisecond)
	tm.Observe(40 * time.Millisecond)
	tm.Observe(20 * time.Millisecond)
	count, sum, max := tm.Snapshot()
	if count != 3 {
		t.Errorf("count = %d, want 3", count)
	}
	if sum != 70*time.Millisecond {
		t.Errorf("sum = %v, want 70ms", sum)
	}
	if max != 40*time.Millisecond {
		t.Errorf("max = %v, want 40ms", max)
	}
}

func TestRegistryReturnsSameInstance(t *testing.T) {
	r := NewRegistry()
	if r.Counter("hits") != r.Counter("hits") {
		t.Error("Counter returned different instances for the same name")
	}
	if r.Timer("lat") != r.Timer("lat") {
		t.Error("Timer returned different instances for the same name")
	}
}

func TestRegistryWriteText(t *testing.T) {
	r := NewRegistry()
	r.Counter("graphql_requests_total").Add(3)
	r.Timer("graphql").Observe(25 * time.Millisecond)

	var buf bytes.Buffer
	r.WriteText(&buf)
	out := buf.String()
	for _, want := range []string{
		"# TYPE graphql_requests_total counter",
		"graphql_requests_total 3",
		"graphql_ms_count 1",
		"graphql_ms_sum 25",
		"graphql_ms_max 25",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics text missing %q\n--- got ---\n%s", want, out)
		}
	}
}

func TestRegistryWriteTextDeterministic(t *testing.T) {
	r := NewRegistry()
	r.Counter("zeta").Inc()
	r.Counter("alpha").Inc()
	r.Counter("mu").Inc()
	var a, b bytes.Buffer
	r.WriteText(&a)
	r.WriteText(&b)
	if a.String() != b.String() {
		t.Error("WriteText output is not deterministic")
	}
	if i, j := strings.Index(a.String(), "alpha"), strings.Index(a.String(), "zeta"); i > j {
		t.Error("WriteText output is not sorted by name")
	}
}

func TestSpanRecordsAndPropagatesTrace(t *testing.T) {
	obs := New(io.Discard, slog.LevelDebug)

	ctx, span := obs.Start(context.Background(), "work")
	trace := TraceID(ctx)
	if trace == "" {
		t.Fatal("Start did not attach a trace id to the context")
	}
	// A nested span reuses the parent's trace id.
	nctx, nspan := obs.Start(ctx, "subwork")
	if TraceID(nctx) != trace {
		t.Errorf("nested span trace = %q, want %q", TraceID(nctx), trace)
	}
	nspan.End()
	span.End()

	if count, _, _ := obs.Metrics.Timer("work").Snapshot(); count != 1 {
		t.Errorf("work timer count = %d, want 1", count)
	}
	if count, _, _ := obs.Metrics.Timer("subwork").Snapshot(); count != 1 {
		t.Errorf("subwork timer count = %d, want 1", count)
	}
}

func TestHTTPMiddleware(t *testing.T) {
	var logs bytes.Buffer
	obs := &Observer{Logger: slog.New(slog.NewJSONHandler(&logs, nil)), Metrics: NewRegistry()}

	handler := obs.HTTPMiddleware("graphql", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if TraceID(r.Context()) == "" {
			t.Error("request context carries no trace id")
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", nil))

	if got := obs.Metrics.Counter("graphql_requests_total").Value(); got != 1 {
		t.Errorf("graphql_requests_total = %d, want 1", got)
	}
	if got := obs.Metrics.Counter("graphql_errors_total").Value(); got != 1 {
		t.Errorf("graphql_errors_total = %d, want 1 (handler returned 500)", got)
	}
	if count, _, _ := obs.Metrics.Timer("graphql").Snapshot(); count != 1 {
		t.Errorf("graphql timer count = %d, want 1", count)
	}
	if !strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("request log missing the 500 status: %s", logs.String())
	}
}

func TestHTTPMiddlewareDefaultStatus(t *testing.T) {
	obs := New(io.Discard, slog.LevelInfo)
	handler := obs.HTTPMiddleware("graphql", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok")) // no explicit WriteHeader — implicit 200
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := obs.Metrics.Counter("graphql_errors_total").Value(); got != 0 {
		t.Errorf("graphql_errors_total = %d, want 0 for a 200 response", got)
	}
}

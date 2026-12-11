// Package observability provides the codegen server's logging, metrics, and
// in-process tracing. It is hand-written and stdlib-only — log/slog plus the
// standard sync/atomic primitives — so it adds no dependency.
//
// An Observer bundles a structured logger and a metric Registry; one is built
// at startup and shared. Metrics are an in-memory Registry of counters and
// timers, exposed in Prometheus text format. Tracing is in-process: a Span
// times an operation, records it to the registry, and logs it under a
// per-request trace id. Distributed tracing (OpenTelemetry) is deliberately
// out of scope — the server is single-instance (design.md §3).
//
// **invariant:** every Counter, Timer, and Registry is safe for concurrent
// use by multiple goroutines.
package observability

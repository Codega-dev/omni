package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/observability"
)

// queryTracer is a pgx.QueryTracer that records every query's duration into
// the observability registry — A18's DB-query instrumentation.
type queryTracer struct {
	obs *observability.Observer
}

// queryStartKey carries a query's start time from TraceQueryStart to
// TraceQueryEnd through the context.
type queryStartKey struct{}

func (t *queryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, time.Now())
}

func (t *queryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	start, ok := ctx.Value(queryStartKey{}).(time.Time)
	if !ok {
		return
	}
	t.obs.Metrics.Timer("db_query").Observe(time.Since(start))
	if data.Err != nil {
		t.obs.Metrics.Counter("db_query_errors_total").Inc()
	}
}

package engine

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/eventbus"
)

// EventPublisher is the optional DataSource extension for emitting
// eventbus events. The series mutation path checks for this interface
// via type assertion and auto-publishes <series>.inserted /
// .updated / .deleted; data sources that don't implement it (test
// stubs) simply don't fire events.
type EventPublisher interface {
	Publish(ctx context.Context, e eventbus.Event) error
}

// Publish satisfies EventPublisher on PgxSource. The NOTIFY runs on the
// source's querier: on the pool (autocommit, fires immediately) by
// default, or on the ambient transaction inside a WithTx callback —
// Postgres then delivers the NOTIFY only if that transaction commits,
// which is exactly the publish-on-commit semantics mutations want.
func (s *PgxSource) Publish(ctx context.Context, e eventbus.Event) error {
	return eventbus.Notify(ctx, s.q, e)
}

// Series implements SeriesQuerier on PgxSource. The SQL shape is:
//
//	SELECT time_bucket(INTERVAL <bucket>, <time_col>) AS bucket,
//	       [<group_exprs>,]
//	       <agg>(<value_col>) AS v
//	FROM <table>
//	WHERE <time_col> >= $1 AND <time_col> < $2
//	  [AND <filter_predicates>]
//	  [AND <group_scope_constraint>]
//	GROUP BY bucket [, <group_exprs>]
//	ORDER BY bucket [, <group_exprs>]
//
// When opt.Fill is "locf" or "interpolate" the bucket function switches
// to time_bucket_gapfill and the aggregate gets wrapped:
//
//	locf(<agg>(<value_col>)) AS v
//	interpolate(<agg>(<value_col>)) AS v
//
// All values come from a closed allow-list (table name, column names,
// group/agg keys) seeded from the IR — they never originate from
// user-supplied strings — so direct interpolation is safe. User
// supplied filter values flow through `$N` placeholders via the args
// slice.
func (s *PgxSource) Series(ctx context.Context, t ir.TableDef, opt SeriesQueryOpt) ([]SeriesRow, error) {
	sql, args, err := buildSeriesSQL(t, opt)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.Series %s: %w", t.Name, err)
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.Series %s: %w", t.Name, err)
	}
	defer rows.Close()

	hasGroup := len(opt.GroupBy) > 0
	var out []SeriesRow
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("scan series row: %w", err)
		}
		row := SeriesRow{}
		// vals: [bucket, group_0, group_1, ..., v]
		if t, ok := vals[0].(time.Time); ok {
			row.Bucket = t
		}
		if hasGroup {
			parts := make([]string, 0, len(opt.GroupBy))
			for i := range opt.GroupBy {
				parts = append(parts, formatGroupKey(vals[1+i]))
			}
			row.Key = strings.Join(parts, "|")
		}
		v := vals[len(vals)-1]
		switch x := v.(type) {
		case float64:
			row.Value = x
		case float32:
			row.Value = float64(x)
		case int64:
			row.Value = float64(x)
		case int:
			row.Value = float64(x)
		case nil:
			row.Value = math.NaN()
		}
		// Drop NaN gaps when fill is "none" — they're just empty buckets
		// the user doesn't want clutter for.
		if opt.Fill == "none" && math.IsNaN(row.Value) {
			continue
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// buildSeriesSQL is the internal SQL builder; lifted so tests can pin
// the emitted text without touching a real DB.
func buildSeriesSQL(t ir.TableDef, opt SeriesQueryOpt) (string, []any, error) {
	if opt.Table == "" {
		opt.Table = strings.ToLower(t.Name)
	}
	if opt.TimeColumn == "" {
		return "", nil, fmt.Errorf("series: missing TimeColumn")
	}
	if opt.ValueColumn == "" {
		opt.ValueColumn = "value"
	}
	if opt.BucketInterval == "" {
		return "", nil, fmt.Errorf("series: missing BucketInterval")
	}
	if opt.Aggregate == "" {
		opt.Aggregate = "avg"
	}

	args := []any{opt.Start, opt.End}
	var b strings.Builder

	// Bucket expression depends on fill.
	bucketExpr := fmt.Sprintf("time_bucket(INTERVAL '%s', %s)", opt.BucketInterval, opt.TimeColumn)
	if opt.Fill == "locf" || opt.Fill == "interpolate" {
		bucketExpr = fmt.Sprintf("time_bucket_gapfill(INTERVAL '%s', %s, $1, $2)",
			opt.BucketInterval, opt.TimeColumn)
	}

	// Aggregate expression.
	aggExpr, err := seriesAggregateExpr(opt.Aggregate, opt.ValueColumn, opt.TimeColumn, opt.Fill)
	if err != nil {
		return "", nil, err
	}

	// Group expressions.
	groupExprs := make([]string, len(opt.GroupBy))
	groupSels := make([]string, len(opt.GroupBy))
	for i, g := range opt.GroupBy {
		expr := g.Column
		if g.LtreeDepth > 0 {
			expr = fmt.Sprintf("subpath(%s, 0, %d)", g.Column, g.LtreeDepth)
		}
		groupExprs[i] = expr
		groupSels[i] = expr
	}

	b.WriteString("SELECT ")
	b.WriteString(bucketExpr)
	b.WriteString(" AS bucket")
	for _, sel := range groupSels {
		b.WriteString(", ")
		b.WriteString(sel)
	}
	b.WriteString(", ")
	b.WriteString(aggExpr)
	b.WriteString(" AS v\n")
	b.WriteString("FROM ")
	b.WriteString(opt.Table)
	fmt.Fprintf(&b, "\nWHERE %s >= $1 AND %s < $2", opt.TimeColumn, opt.TimeColumn)

	if opt.Predicate != nil {
		b.WriteString(" AND ")
		emitPredicate(&b, &args, opt.Predicate)
	}
	if len(opt.GroupScope) > 0 {
		fmt.Fprintf(&b, " AND group_id = ANY($%d)", len(args)+1)
		args = append(args, opt.GroupScope)
	}

	b.WriteString("\nGROUP BY bucket")
	for _, expr := range groupExprs {
		b.WriteString(", ")
		b.WriteString(expr)
	}
	b.WriteString("\nORDER BY bucket")
	for _, expr := range groupExprs {
		b.WriteString(", ")
		b.WriteString(expr)
	}
	return b.String(), args, nil
}

// seriesAggregateExpr renders the per-aggregate SQL fragment, with fill
// wrappers applied when relevant.
func seriesAggregateExpr(agg, valueCol, timeCol, fill string) (string, error) {
	var core string
	switch agg {
	case "avg":
		core = fmt.Sprintf("avg(%s)", valueCol)
	case "sum":
		core = fmt.Sprintf("sum(%s)", valueCol)
	case "min":
		core = fmt.Sprintf("min(%s)", valueCol)
	case "max":
		core = fmt.Sprintf("max(%s)", valueCol)
	case "first":
		core = fmt.Sprintf("first(%s, %s)", valueCol, timeCol)
	case "last":
		core = fmt.Sprintf("last(%s, %s)", valueCol, timeCol)
	case "count":
		core = fmt.Sprintf("count(%s)", valueCol)
	default:
		return "", fmt.Errorf("series: unknown aggregate %q", agg)
	}
	switch fill {
	case "locf":
		core = "locf(" + core + ")"
	case "interpolate":
		core = "interpolate(" + core + ")"
	}
	// DSL `decimal` columns are Postgres numeric, and avg/sum/min/max on
	// numeric come back through pgx rows.Values() as pgtype.Numeric — which
	// the row scanner's float64/int switch would silently drop to 0. Cast
	// the outermost expression so every aggregate reaches Go as float8.
	return "(" + core + ")::float8", nil
}

// formatGroupKey renders one groupBy value as text for the joined Key.
// time.Time / numbers / strings / ltree paths all collapse cleanly.
func formatGroupKey(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

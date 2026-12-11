// Package engine — series.go wires per-`series` GraphQL queries.
//
// For every TableDef with a non-nil Series block, the schema builder
// emits a `<name>Series(...): SeriesResult!` field. The resolver translates
// the GraphQL args into a SeriesQueryOpt, picks the source table via the
// smart-router stub (v1: always raw), and asks the DataSource — which
// must implement SeriesQuerier — for points. The points are then grouped
// by key for the GraphQL response.
package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// SeriesQuerier is the optional DataSource extension that backs the
// series query. pgxsource implements it; test stubs that don't have a
// concrete need can omit the method and the resolver will surface a
// clear "not supported" error if a query reaches them.
//
// **invariant:** the rows returned share Bucket order — ascending — and
// the Key field is the joined groupBy value, "" when groupBy is empty.
type SeriesQuerier interface {
	Series(ctx context.Context, t ir.TableDef, opt SeriesQueryOpt) ([]SeriesRow, error)
}

// SeriesQueryOpt is the resolver-built description of one series query.
type SeriesQueryOpt struct {
	// Table is the underlying Postgres table to read from. v1 always
	// the raw hypertable; future continuous-aggregate tiers will set
	// this to the materialised-view name via chooseTier.
	Table string

	// TimeColumn is the @time-anchored column (e.g. "recorded_at").
	TimeColumn string

	// ValueColumn is the column the aggregate runs over. v1 hard-codes
	// "value" — Phase 8 may grow this to any decimal/numeric column.
	ValueColumn string

	// BucketInterval is the Postgres interval text for time_bucket, e.g.
	// "5 minutes". Parsed by SeriesQueryFromArgs from the shorthand the
	// client passes ("5m", "1h", "1d").
	BucketInterval string

	// Start / End are the time window (inclusive start, exclusive end).
	Start time.Time
	End   time.Time

	// Aggregate is one of "avg", "sum", "min", "max", "first", "last", "count".
	Aggregate string

	// Fill is "none", "locf", or "interpolate". "none" uses time_bucket;
	// the others use time_bucket_gapfill wrapped in the appropriate
	// fill aggregate.
	Fill string

	// GroupBy lists the columns and ltree subpath specs to group on.
	GroupBy []SeriesGroupKey

	// Predicate is the filter input, already translated. nil means no
	// additional WHERE clauses beyond the time range.
	Predicate *Predicate

	// GroupScope is the @scoped permission boundary. nil means no
	// group-id restriction; otherwise the SQL must restrict to rows
	// whose group_id is in this set.
	GroupScope []string
}

// SeriesGroupKey is one grouping axis: either a plain column or an
// ltree subpath. The latter applies only to columns marked
// IsHierarchical.
type SeriesGroupKey struct {
	Column     string
	LtreeDepth int // 0 means "whole column"; > 0 means subpath(col, 0, depth)
}

// SeriesRow is one row from SeriesQuerier.Series. Key is the joined
// groupBy text (empty when no groupBy was set); Bucket is the
// time_bucket value; Value is the aggregate (NaN for gaps when fill is
// none — the resolver drops those).
type SeriesRow struct {
	Bucket time.Time
	Key    string
	Value  float64
}

// ----- GraphQL types -----

// buildSeriesObjects creates the SeriesResult / SeriesGroup / SeriesPoint
// objects shared across every series query. The set is built once per
// schema build and reused.
func (b *schemaBuilder) buildSeriesObjects() (point, group, result *graphql.Object) {
	point = graphql.NewObject(graphql.ObjectConfig{
		Name: "SeriesPoint",
		Fields: graphql.Fields{
			"t": &graphql.Field{Type: graphql.NewNonNull(graphql.DateTime)},
			"v": &graphql.Field{Type: graphql.NewNonNull(graphql.Float)},
		},
	})
	group = graphql.NewObject(graphql.ObjectConfig{
		Name: "SeriesGroup",
		Fields: graphql.Fields{
			"key":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"points": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(point)))},
		},
	})
	result = graphql.NewObject(graphql.ObjectConfig{
		Name: "SeriesResult",
		Fields: graphql.Fields{
			"series": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(group)))},
		},
	})
	return
}

// seriesRangeInput is the shared range argument.
func (b *schemaBuilder) seriesRangeInput() *graphql.InputObject {
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name: "SeriesRangeInput",
		Fields: graphql.InputObjectConfigFieldMap{
			"start": &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.DateTime)},
			"end":   &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.DateTime)},
		},
	})
}

// seriesGroupByInput is the shared groupBy argument.
func (b *schemaBuilder) seriesGroupByInput() *graphql.InputObject {
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name: "SeriesGroupByInput",
		Fields: graphql.InputObjectConfigFieldMap{
			"column":     &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
			"ltreeDepth": &graphql.InputObjectFieldConfig{Type: graphql.Int},
		},
	})
}

// seriesAggregateEnum is the shared aggregate enum.
func (b *schemaBuilder) seriesAggregateEnum() *graphql.Enum {
	return graphql.NewEnum(graphql.EnumConfig{
		Name: "SeriesAggregate",
		Values: graphql.EnumValueConfigMap{
			"avg":   &graphql.EnumValueConfig{Value: "avg"},
			"sum":   &graphql.EnumValueConfig{Value: "sum"},
			"min":   &graphql.EnumValueConfig{Value: "min"},
			"max":   &graphql.EnumValueConfig{Value: "max"},
			"first": &graphql.EnumValueConfig{Value: "first"},
			"last":  &graphql.EnumValueConfig{Value: "last"},
			"count": &graphql.EnumValueConfig{Value: "count"},
		},
	})
}

// seriesFillEnum is the shared fill enum.
func (b *schemaBuilder) seriesFillEnum() *graphql.Enum {
	return graphql.NewEnum(graphql.EnumConfig{
		Name: "SeriesFill",
		Values: graphql.EnumValueConfigMap{
			"NONE":        &graphql.EnumValueConfig{Value: "none"},
			"LOCF":        &graphql.EnumValueConfig{Value: "locf"},
			"INTERPOLATE": &graphql.EnumValueConfig{Value: "interpolate"},
		},
	})
}

// seriesField registers the `<series>Series(...): SeriesResult!` field.
// One per `series` block; only called when t.Series != nil. The shared
// result object and argument types are built once per schema build and
// passed in — rebuilding any of them per block registers two GraphQL
// types under one name and the schema build fails.
func (b *schemaBuilder) seriesField(t ir.TableDef, resultObj *graphql.Object, rangeIn, groupByIn *graphql.InputObject, aggEnum, fillEnum *graphql.Enum) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(resultObj),
		Args: graphql.FieldConfigArgument{
			"range":     &graphql.ArgumentConfig{Type: graphql.NewNonNull(rangeIn)},
			"bucket":    &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"aggregate": &graphql.ArgumentConfig{Type: graphql.NewNonNull(aggEnum)},
			"fill":      &graphql.ArgumentConfig{Type: fillEnum, DefaultValue: "none"},
			"filter":    &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
			"groupBy":   &graphql.ArgumentConfig{Type: graphql.NewList(graphql.NewNonNull(groupByIn))},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			opt, err := seriesQueryFromArgs(t, p.Args)
			if err != nil {
				return nil, err
			}
			if tier := chooseTier(t.Series, opt.BucketInterval, opt.End.Sub(opt.Start)); tier != "" {
				opt.Table = tier
			}
			sq, ok := b.ds.(SeriesQuerier)
			if !ok {
				return nil, fmt.Errorf("data source does not support series queries (%s)", t.Name)
			}
			rows, err := sq.Series(p.Context, t, opt)
			if err != nil {
				return nil, err
			}
			return groupSeriesRows(rows), nil
		},
	}
}

// chooseTier is the smart-router stub. v1 always reads the raw
// hypertable. Phase 8 fills this in: pick the coarsest tier whose
// bucket divides requested bucket and whose retention covers the range.
func chooseTier(s *ir.SeriesConfig, bucket string, span time.Duration) string {
	_ = s
	_ = bucket
	_ = span
	return "" // empty → resolver falls back to raw table name
}

// seriesQueryFromArgs translates GraphQL args into a SeriesQueryOpt.
// Validates required fields and parses bucket shorthand.
func seriesQueryFromArgs(t ir.TableDef, args map[string]any) (SeriesQueryOpt, error) {
	opt := SeriesQueryOpt{
		Table:       strings.ToLower(t.Name),
		TimeColumn:  t.Series.TimeAnchor,
		ValueColumn: "value",
		Fill:        "none",
	}

	rangeArg, ok := args["range"].(map[string]any)
	if !ok {
		return opt, fmt.Errorf("range is required")
	}
	start, ok := rangeArg["start"].(time.Time)
	if !ok {
		return opt, fmt.Errorf("range.start is required")
	}
	end, ok := rangeArg["end"].(time.Time)
	if !ok {
		return opt, fmt.Errorf("range.end is required")
	}
	if !end.After(start) {
		return opt, fmt.Errorf("range.end must be after range.start")
	}
	opt.Start, opt.End = start, end

	bucket, ok := args["bucket"].(string)
	if !ok {
		return opt, fmt.Errorf("bucket is required")
	}
	bucketPg, err := bucketToPostgresInterval(bucket)
	if err != nil {
		return opt, fmt.Errorf("bucket: %w", err)
	}
	opt.BucketInterval = bucketPg

	agg, ok := args["aggregate"].(string)
	if !ok {
		return opt, fmt.Errorf("aggregate is required")
	}
	opt.Aggregate = agg

	if fill, ok := args["fill"].(string); ok {
		opt.Fill = fill
	}

	if groupBy, ok := args["groupBy"].([]any); ok {
		for _, raw := range groupBy {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			key := SeriesGroupKey{}
			if col, ok := m["column"].(string); ok {
				key.Column = col
			}
			if depth, ok := m["ltreeDepth"].(int); ok {
				key.LtreeDepth = depth
			}
			if key.Column == "" {
				return opt, fmt.Errorf("groupBy.column is required")
			}
			opt.GroupBy = append(opt.GroupBy, key)
		}
	}

	if filterRaw, ok := args["filter"].(map[string]any); ok {
		var pathFilters []PathFilter
		opt.Predicate = predicateFromFilterArgs(t, filterRaw, &pathFilters)
		// PathFilters via shortcut fields don't apply inside a series
		// query — the filter input now exposes _descendant_of et al
		// natively, and the shortcut path is for top-level args we
		// don't carry through here.
	}

	return opt, nil
}

// bucketToPostgresInterval parses the shorthand bucket string the
// client sends ("5m", "1h", "1d") and returns the Postgres interval
// form ("5 minutes", "1 hour", "1 day"). Reuses the same vocabulary as
// the @retain / @aggregate parser so DSL and wire format match.
func bucketToPostgresInterval(s string) (string, error) {
	// Delegate to the shared interval parser if available — same
	// table, same shorthand. For now mirror its mapping inline so we
	// don't pull the parser package into the engine.
	suffixes := []struct {
		s    string
		unit string
	}{
		{"mo", "month"},
		{"s", "second"},
		{"m", "minute"},
		{"h", "hour"},
		{"d", "day"},
		{"w", "week"},
		{"y", "year"},
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf.s) {
			num := s[:len(s)-len(suf.s)]
			if num == "" {
				return "", fmt.Errorf("bucket %q has no count", s)
			}
			for _, r := range num {
				if r < '0' || r > '9' {
					return "", fmt.Errorf("bucket %q: count must be digits", s)
				}
			}
			if num == "0" {
				return "", fmt.Errorf("bucket %q: count must be positive", s)
			}
			unit := suf.unit
			if num != "1" {
				unit += "s"
			}
			return num + " " + unit, nil
		}
	}
	return "", fmt.Errorf("bucket %q has no recognised suffix (s/m/h/d/w/mo/y)", s)
}

// groupSeriesRows reshapes a flat []SeriesRow into the GraphQL response
// shape — one entry per Key, with Points in bucket order. The input is
// already ordered by Bucket so each group's slice is built by append.
func groupSeriesRows(rows []SeriesRow) map[string]any {
	groups := map[string]*seriesGroupAccumulator{}
	var order []string
	for _, r := range rows {
		acc, ok := groups[r.Key]
		if !ok {
			acc = &seriesGroupAccumulator{}
			groups[r.Key] = acc
			order = append(order, r.Key)
		}
		acc.points = append(acc.points, map[string]any{"t": r.Bucket, "v": r.Value})
	}
	series := make([]map[string]any, 0, len(order))
	for _, k := range order {
		series = append(series, map[string]any{
			"key":    k,
			"points": groups[k].points,
		})
	}
	return map[string]any{"series": series}
}

type seriesGroupAccumulator struct {
	points []map[string]any
}

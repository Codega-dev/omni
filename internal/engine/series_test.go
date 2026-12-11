package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/eventbus"
)

const seriesDSL = `
series Metrics {
  recorded_at timestamptz time pk
  group_id    uuid        ->Groups.id
  tag         ltree       hierarchical
  name        text        filter
  value       decimal
  @retain(7d)
}

table Groups {
  id uuid pk
}
`

// TestBucketToPostgresInterval covers the shorthand → Postgres-interval
// conversion the resolver does on every series query.
func TestBucketToPostgresInterval(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"5m", "5 minutes", true},
		{"1m", "1 minute", true},
		{"1h", "1 hour", true},
		{"1d", "1 day", true},
		{"1mo", "1 month", true},
		{"30s", "30 seconds", true},
		{"0d", "", false},
		{"5x", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, err := bucketToPostgresInterval(c.in)
			if c.ok && err != nil {
				t.Fatalf("err: %v", err)
			}
			if !c.ok {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestBuildSeriesSQL_PlainBucket covers the standard non-fill case with
// an aggregate, range, and one groupBy column.
func TestBuildSeriesSQL_PlainBucket(t *testing.T) {
	m := seriesTable(t)
	opt := SeriesQueryOpt{
		TimeColumn:     "recorded_at",
		ValueColumn:    "value",
		BucketInterval: "5 minutes",
		Start:          time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC),
		End:            time.Date(2026, 5, 29, 0, 0, 0, 0, time.UTC),
		Aggregate:      "avg",
		Fill:           "none",
		GroupBy:        []SeriesGroupKey{{Column: "name"}},
	}
	sql, args, err := buildSeriesSQL(m, opt)
	if err != nil {
		t.Fatalf("buildSeriesSQL: %v", err)
	}
	wants := []string{
		"time_bucket(INTERVAL '5 minutes', recorded_at) AS bucket",
		"(avg(value))::float8 AS v",
		"FROM metrics",
		"WHERE recorded_at >= $1 AND recorded_at < $2",
		"GROUP BY bucket, name",
		"ORDER BY bucket, name",
	}
	for _, w := range wants {
		if !strings.Contains(sql, w) {
			t.Errorf("missing %q in:\n%s", w, sql)
		}
	}
	if len(args) != 2 || args[0] != opt.Start || args[1] != opt.End {
		t.Errorf("args = %v", args)
	}
}

// TestBuildSeriesSQL_LtreeSubpathGroup confirms a groupBy on an ltree
// tag with depth N translates to subpath(tag, 0, N).
func TestBuildSeriesSQL_LtreeSubpathGroup(t *testing.T) {
	m := seriesTable(t)
	opt := SeriesQueryOpt{
		TimeColumn:     "recorded_at",
		ValueColumn:    "value",
		BucketInterval: "1 hour",
		Start:          time.Now(),
		End:            time.Now().Add(time.Hour),
		Aggregate:      "sum",
		Fill:           "none",
		GroupBy:        []SeriesGroupKey{{Column: "tag", LtreeDepth: 2}},
	}
	sql, _, err := buildSeriesSQL(m, opt)
	if err != nil {
		t.Fatalf("buildSeriesSQL: %v", err)
	}
	if !strings.Contains(sql, "subpath(tag, 0, 2)") {
		t.Errorf("missing subpath(tag, 0, 2) in:\n%s", sql)
	}
	if !strings.Contains(sql, "GROUP BY bucket, subpath(tag, 0, 2)") {
		t.Errorf("groupBy clause wrong:\n%s", sql)
	}
}

// TestBuildSeriesSQL_LOCFGapfill confirms fill=locf emits the gapfill
// bucket function and wraps the aggregate in locf().
func TestBuildSeriesSQL_LOCFGapfill(t *testing.T) {
	m := seriesTable(t)
	opt := SeriesQueryOpt{
		TimeColumn:     "recorded_at",
		ValueColumn:    "value",
		BucketInterval: "1 hour",
		Start:          time.Now(),
		End:            time.Now().Add(time.Hour),
		Aggregate:      "avg",
		Fill:           "locf",
	}
	sql, _, err := buildSeriesSQL(m, opt)
	if err != nil {
		t.Fatalf("buildSeriesSQL: %v", err)
	}
	if !strings.Contains(sql, "time_bucket_gapfill(INTERVAL '1 hour'") {
		t.Errorf("missing gapfill in:\n%s", sql)
	}
	if !strings.Contains(sql, "(locf(avg(value)))::float8 AS v") {
		t.Errorf("missing locf wrapper in:\n%s", sql)
	}
}

// TestBuildSeriesSQL_FirstLast confirms the TimescaleDB native first()
// and last() aggregates pass through.
func TestBuildSeriesSQL_FirstLast(t *testing.T) {
	m := seriesTable(t)
	for _, agg := range []string{"first", "last"} {
		t.Run(agg, func(t *testing.T) {
			opt := SeriesQueryOpt{
				TimeColumn: "recorded_at", ValueColumn: "value",
				BucketInterval: "5 minutes",
				Start:          time.Now(), End: time.Now().Add(time.Hour),
				Aggregate: agg, Fill: "none",
			}
			sql, _, err := buildSeriesSQL(m, opt)
			if err != nil {
				t.Fatalf("buildSeriesSQL: %v", err)
			}
			want := "(" + agg + "(value, recorded_at))::float8 AS v"
			if !strings.Contains(sql, want) {
				t.Errorf("missing %q in:\n%s", want, sql)
			}
		})
	}
}

// TestSchemaRegistersMetricsSeriesField ensures the schema builder
// emits the new field on the Query type for a series block.
func TestSchemaRegistersMetricsSeriesField(t *testing.T) {
	s := parseSchema(t, seriesDSL)
	src := &stubSource{}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	q := gqlSchema.QueryType()
	field, ok := q.Fields()["metricsSeries"]
	if !ok {
		t.Fatalf("metricsSeries field not registered; query fields: %v", q.Fields())
	}
	if field.Type.Name() != "SeriesResult!" && field.Type.Name() != "SeriesResult" {
		t.Errorf("metricsSeries type = %s, want SeriesResult variant", field.Type.Name())
	}
}

// Two series blocks share one set of argument types: the second series
// exposed that every shared input was rebuilt per block, and graphql-go
// rejects the duplicate names.
func TestSchemaRegistersTwoSeriesFields(t *testing.T) {
	const twoSeries = seriesDSL + `
series Samples {
  recorded_at timestamptz time pk
  group_id    uuid        ->Groups.id
  value       decimal
  @retain(7d)
}
`
	s := parseSchema(t, twoSeries)
	src := &stubSource{}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema with two series: %v", err)
	}
	q := gqlSchema.QueryType()
	for _, name := range []string{"metricsSeries", "samplesSeries"} {
		if _, ok := q.Fields()[name]; !ok {
			t.Errorf("%s field not registered; query fields: %v", name, q.Fields())
		}
	}
}

// TestSeriesQuery_StubReturnsGroupedPoints exercises the resolver
// end-to-end against a stubSource that implements SeriesQuerier. Asserts
// the GraphQL response groups points by Key.
func TestSeriesQuery_StubReturnsGroupedPoints(t *testing.T) {
	s := parseSchema(t, seriesDSL)
	src := &stubSeriesSource{
		rows: []SeriesRow{
			{Bucket: time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), Key: "cpu_pct", Value: 10},
			{Bucket: time.Date(2026, 5, 28, 0, 5, 0, 0, time.UTC), Key: "cpu_pct", Value: 12},
			{Bucket: time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), Key: "mem_pct", Value: 50},
		},
	}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `{
			metricsSeries(
				range: { start: "2026-05-28T00:00:00Z", end: "2026-05-29T00:00:00Z" }
				bucket: "5m"
				aggregate: avg
				groupBy: [{ column: "name" }]
			) {
				series { key points { t v } }
			}
		}`,
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	// Decode + structural check; don't pin bucket-string formatting.
	var data struct {
		MetricsSeries struct {
			Series []struct {
				Key    string
				Points []struct {
					T string
					V float64
				}
			}
		}
	}
	if err := json.Unmarshal(out, &data); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if len(data.MetricsSeries.Series) != 2 {
		t.Fatalf("got %d series, want 2: %s", len(data.MetricsSeries.Series), out)
	}
	got := map[string]int{}
	for _, g := range data.MetricsSeries.Series {
		got[g.Key] = len(g.Points)
	}
	if got["cpu_pct"] != 2 || got["mem_pct"] != 1 {
		t.Errorf("group sizes wrong: %v", got)
	}
}

// seriesTable is a small helper that returns the parsed series TableDef
// from seriesDSL.
func seriesTable(t *testing.T) ir.TableDef {
	t.Helper()
	s := parseSchema(t, seriesDSL)
	return s.Tables["Metrics"]
}

// stubSeriesSource is a stubSource extension that satisfies
// SeriesQuerier with canned rows.
type stubSeriesSource struct {
	stubSource
	rows []SeriesRow
}

func (s *stubSeriesSource) Series(ctx context.Context, t ir.TableDef, opt SeriesQueryOpt) ([]SeriesRow, error) {
	_ = ctx
	_ = t
	_ = opt
	return s.rows, nil
}

// recordingEventSource is a stubSource that also captures every
// Publish call so the test can assert auto-publish on series mutations.
type recordingEventSource struct {
	stubSource
	events []eventbus.Event
}

func (r *recordingEventSource) Publish(ctx context.Context, e eventbus.Event) error {
	_ = ctx
	r.events = append(r.events, e)
	return nil
}

// TestSeriesMutationAutoPublishes confirms a createMetrics mutation on a
// series-typed table fires a `metrics.inserted` event via the
// EventPublisher hook the engine probes at resolver time.
func TestSeriesMutationAutoPublishes(t *testing.T) {
	const dsl = `
series Metrics {
  recorded_at timestamptz time pk
  name        text
  value       decimal
}
`
	s := parseSchema(t, dsl)
	rec := &recordingEventSource{}
	rec.rows = map[string][]map[string]any{
		// Insert resolver hands back the row from the source; seed an
		// empty slice so the stub responds with the inserted map.
		"Metrics": {},
	}
	gqlSchema, err := BuildGraphQLSchema(s, rec, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation {
			createMetrics(input: {
				recordedAt: "2026-05-29T10:00:00Z"
				name: "cpu_pct"
				value: 12.5
			}) { recordedAt name value }
		}`,
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	if len(rec.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(rec.events))
	}
	if rec.events[0].EventType != "metrics.inserted" {
		t.Errorf("event type = %q, want metrics.inserted", rec.events[0].EventType)
	}
	if rec.events[0].ResourceType != "metrics" {
		t.Errorf("resource type = %q, want metrics", rec.events[0].ResourceType)
	}
}

// TestPlainTableMutationPublishesLikeASeries confirms a plain table's
// create goes through the same publisher as a series: one
// things.inserted event carrying the new row's id. Plain tables used to
// publish nothing here and leave it to the audit trail, which announced
// the trail row's id instead of the row's (see table_events_test.go).
func TestPlainTableMutationPublishesLikeASeries(t *testing.T) {
	const dsl = `
table Things {
  id   uuid pk
  name text
}
`
	s := parseSchema(t, dsl)
	rec := &recordingEventSource{}
	rec.rows = map[string][]map[string]any{"Things": {}}
	gqlSchema, err := BuildGraphQLSchema(s, rec, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation {
			createThings(input: { name: "x" }) { id name }
		}`,
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	if len(rec.events) != 1 {
		t.Fatalf("expected one event, got %v", rec.events)
	}
	if e := rec.events[0]; e.EventType != "things.inserted" || e.ResourceType != "things" || e.ResourceID != "new-1" {
		t.Errorf("event = %+v, want things.inserted for row new-1", e)
	}
}

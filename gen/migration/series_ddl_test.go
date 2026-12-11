package migration

import (
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

func parseDDL(t *testing.T, src string) string {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return GenerateSeriesDDL(s)
}

// TestGenerateSeriesDDL_PlainSchemaEmitsNothing confirms a DSL without
// a series block produces an empty post-atlas script.
func TestGenerateSeriesDDL_PlainSchemaEmitsNothing(t *testing.T) {
	got := parseDDL(t, `
table Things {
  id   uuid pk
  name text
}
`)
	if got != "" {
		t.Errorf("expected empty DDL, got:\n%s", got)
	}
}

// TestGenerateSeriesDDL_MinimalSeries covers the smallest valid series:
// a time anchor, a value column, no retention. Hypertable creation only.
func TestGenerateSeriesDDL_MinimalSeries(t *testing.T) {
	got := parseDDL(t, `
series Pings {
  recorded_at timestamptz time pk
  value       decimal
}
`)
	wants := []string{
		"-- series: Pings",
		"create_hypertable('pings', 'recorded_at', if_not_exists => true)",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "add_retention_policy") {
		t.Errorf("unexpected retention policy emitted:\n%s", got)
	}
}

// TestGenerateSeriesDDL_RetentionPolicy confirms @retain emits the
// add_retention_policy call with the Postgres interval form.
func TestGenerateSeriesDDL_RetentionPolicy(t *testing.T) {
	got := parseDDL(t, `
series Metrics {
  recorded_at timestamptz time pk
  value       decimal
  @retain(7d)
}
`)
	want := "SELECT add_retention_policy('metrics', INTERVAL '7 days', if_not_exists => true);"
	if !strings.Contains(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
}

// TestGenerateSeriesDDL_ForeverRetention skips the retention policy
// when the user explicitly chose "forever" (TimescaleDB has no infinite
// sentinel; "no policy" achieves the same).
func TestGenerateSeriesDDL_ForeverRetention(t *testing.T) {
	got := parseDDL(t, `
series Events {
  recorded_at timestamptz time pk
  value       decimal
  @retain(forever)
}
`)
	if strings.Contains(got, "add_retention_policy") {
		t.Errorf("forever should not emit a retention policy:\n%s", got)
	}
	if !strings.Contains(got, "-- retention: forever (no policy emitted)") {
		t.Errorf("forever should leave an audit comment:\n%s", got)
	}
}

// TestGenerateSeriesDDL_DeferredAggregateTiers confirms continuous
// aggregates are reserved as comments in v1 output (Phase 8 turns these
// into CREATE MATERIALIZED VIEW + add_continuous_aggregate_policy).
func TestGenerateSeriesDDL_DeferredAggregateTiers(t *testing.T) {
	got := parseDDL(t, `
series Metrics {
  recorded_at timestamptz time pk
  value       decimal
  @retain(7d)
  @aggregate(bucket=1h, retain=90d)
  @aggregate(bucket=1d, retain=5y, from=hourly)
}
`)
	wants := []string{
		"-- DEFERRED tier: bucket=1h retain=90d from=raw",
		"-- DEFERRED tier: bucket=1d retain=5y from=hourly",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "CREATE MATERIALIZED VIEW") {
		t.Errorf("v1 must not emit continuous-aggregate DDL yet:\n%s", got)
	}
}

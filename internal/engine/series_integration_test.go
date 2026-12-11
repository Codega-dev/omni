//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// pluginHealthDSL mirrors the production PluginHealth block in
// schema/core-plugins.dsl — the series feature's first real consumer.
const pluginHealthDSL = `
series PluginHealth {
  recorded_at timestamptz time pk default(now())
  plugin      text        filter
  metric      text        filter
  value       decimal
  @retain(30d)
}
`

// TestIntegration_SeriesPluginHealth is the first series test to run
// against live TimescaleDB: hypertable + retention DDL, ingestion the
// way the server writes (per-metric rows with +1µs offsets), and the
// <name>Series query with filter + groupBy. The non-zero assertion is
// load-bearing: avg() over a `decimal` column returns numeric, which
// the row scanner only handles via the ::float8 cast — without it every
// point flatlines at 0.
func TestIntegration_SeriesPluginHealth(t *testing.T) {
	h := newSeriesHarness(t, pluginHealthDSL)
	ctx := context.Background()

	// Hypertable + retention policy actually installed?
	var hyper int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM timescaledb_information.hypertables
		  WHERE hypertable_name = 'pluginhealth'`).Scan(&hyper); err != nil {
		t.Fatalf("hypertable check: %v", err)
	}
	if hyper != 1 {
		t.Fatalf("pluginhealth is not a hypertable (count=%d)", hyper)
	}
	var retention int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM timescaledb_information.jobs
		  WHERE proc_name = 'policy_retention' AND hypertable_name = 'pluginhealth'`).Scan(&retention); err != nil {
		t.Fatalf("retention check: %v", err)
	}
	if retention != 1 {
		t.Fatalf("retention policy missing (count=%d)", retention)
	}

	// Ingest 10 minutes of beats for two plugins, exactly the way the
	// server's store writes: one row per metric, +1µs apart.
	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	insert := func(ts time.Time, plugin, metric string, v float64) {
		t.Helper()
		_, err := h.pool.Exec(ctx, `
			INSERT INTO pluginhealth (recorded_at, plugin, metric, value)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (recorded_at) DO NOTHING`, ts, plugin, metric, v)
		if err != nil {
			t.Fatalf("insert %s/%s: %v", plugin, metric, err)
		}
	}
	for i := 0; i < 20; i++ { // 20 beats × 30s = 10 minutes
		ts := base.Add(time.Duration(i) * 30 * time.Second)
		insert(ts, "git", "cpu", 10)
		insert(ts.Add(time.Microsecond), "git", "rss", 40_000_000)
		insert(ts.Add(2*time.Microsecond), "mci", "cpu", 50)
		insert(ts.Add(3*time.Microsecond), "mci", "rss", 90_000_000)
	}

	// An exact-duplicate timestamp is silently dropped — the collision
	// escape hatch the store's ON CONFLICT relies on.
	tag, err := h.pool.Exec(ctx, `
		INSERT INTO pluginhealth (recorded_at, plugin, metric, value)
		VALUES ($1, 'git', 'cpu', 99)
		ON CONFLICT (recorded_at) DO NOTHING`, base)
	if err != nil {
		t.Fatalf("duplicate insert: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Errorf("duplicate timestamp inserted %d rows, want 0", tag.RowsAffected())
	}

	// The GUI's query: cpu only, grouped by plugin, 1m buckets.
	req := fmt.Sprintf(`{
		pluginHealthSeries(
			range: {start: %q, end: %q},
			bucket: "1m",
			aggregate: avg,
			filter: {metric: {_eq: "cpu"}},
			groupBy: [{column: "plugin"}]
		) { series { key points { t v } } }
	}`, base.Format(time.RFC3339), base.Add(10*time.Minute).Format(time.RFC3339))
	data := h.queryOK(req)

	var out struct {
		PluginHealthSeries struct {
			Series []struct {
				Key    string `json:"key"`
				Points []struct {
					T string  `json:"t"`
					V float64 `json:"v"`
				} `json:"points"`
			} `json:"series"`
		} `json:"pluginHealthSeries"`
	}
	if err := json.Unmarshal([]byte(data), &out); err != nil {
		t.Fatalf("decode: %v\ndata: %s", err, data)
	}

	want := map[string]float64{"git": 10, "mci": 50}
	if len(out.PluginHealthSeries.Series) != len(want) {
		t.Fatalf("got %d groups, want %d: %s", len(out.PluginHealthSeries.Series), len(want), data)
	}
	for _, g := range out.PluginHealthSeries.Series {
		wantV, ok := want[g.Key]
		if !ok {
			t.Errorf("unexpected group key %q", g.Key)
			continue
		}
		if len(g.Points) != 10 { // 10 minutes of 1m buckets
			t.Errorf("group %s: %d points, want 10", g.Key, len(g.Points))
		}
		for _, p := range g.Points {
			if p.V != wantV {
				// The load-bearing non-zero check: a numeric-scan
				// regression makes every V come back 0.
				t.Errorf("group %s point %s: v = %v, want %v", g.Key, p.T, p.V, wantV)
			}
		}
	}
}

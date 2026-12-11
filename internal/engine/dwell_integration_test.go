//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
)

// Dwell integration tests: the generic <t>Dwell / <t>Flows fields end
// to end against live Postgres, through the harness's production
// migration path. The audit trail is seeded by hand (the harness
// builds its engine without an audit recorder, so mutations leave no
// trail here — exactly what the seed replaces).
//
// A second engine with a Groups resolver proves tenant isolation on
// the generic path: the same question scoped to g1 never sees g2's
// rests.
const dwellIntegrationDSL = `
table Groups {
  id uuid pk default(gen_random_uuid())
}

table Widgets {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid      ->Groups.id  filter
  status    text  ?   filter

  @scoped
  @timestamps
}

table AuditEvents {
  id            uuid         pk  default(gen_random_uuid())
  occurred_at   timestamptz      default(now()) sort
  action        text             filter
  resource_type text             filter
  resource_id   text         ?   filter
  group_id      uuid         ?   filter
  before        jsonb        ?
  after         jsonb        ?
  result        text             default('ok') filter
}
`

const (
	dwG1 = "99999999-9999-9999-9999-999999999999"
	dwG2 = "88888888-8888-8888-8888-888888888888"
	dwW1 = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	dwW2 = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	dwW3 = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	dwW9 = "dddddddd-dddd-dddd-dddd-dddddddddddd"
)

const dwellIntegrationSeed = `
INSERT INTO groups(id) VALUES ('` + dwG1 + `'), ('` + dwG2 + `');
INSERT INTO widgets(id, group_id, status) VALUES
 ('` + dwW1 + `', '` + dwG1 + `', 'doing'),
 ('` + dwW2 + `', '` + dwG1 + `', 'doing'),
 ('` + dwW3 + `', '` + dwG1 + `', NULL),
 ('` + dwW9 + `', '` + dwG2 + `', 'doing');
INSERT INTO auditevents(resource_type, action, resource_id, group_id, occurred_at, result, before, after) VALUES
 ('widgets', 'create', '` + dwW1 + `', '` + dwG1 + `', '2026-08-01T00:00:00Z', 'ok', NULL,
  '{"status": "open"}'),
 ('widgets', 'update', '` + dwW1 + `', '` + dwG1 + `', '2026-08-03T00:00:00Z', 'ok',
  '{"status": "open"}', '{"status": "doing"}'),
 ('widgets', 'update', '` + dwW1 + `', '` + dwG1 + `', '2026-08-06T00:00:00Z', 'denied',
  '{"status": "doing"}', '{"status": "open"}'),
 ('widgets', 'create', '` + dwW2 + `', '` + dwG1 + `', '2026-07-20T00:00:00Z', 'ok', NULL,
  '{"status": "open"}'),
 ('widgets', 'update', '` + dwW2 + `', '` + dwG1 + `', '2026-08-10T00:00:00Z', 'ok',
  '{"status": "open"}', '{"status": "doing"}'),
 ('widgets', 'create', '` + dwW9 + `', '` + dwG2 + `', '2026-08-02T00:00:00Z', 'ok', NULL,
  '{"status": "open"}'),
 ('widgets', 'update', '` + dwW9 + `', '` + dwG2 + `', '2026-08-04T00:00:00Z', 'ok',
  '{"status": "open"}', '{"status": "doing"}');
`

type dwellIntegrationGroup struct {
	Value          *string  `json:"value"`
	CountNow       int      `json:"countNow"`
	Touched        int      `json:"touchedInPeriod"`
	AvgSecs        *float64 `json:"avgSecs"`
	CurrentAvgSecs *float64 `json:"currentAvgSecs"`
}

func queryIntegrationDwell(t *testing.T, sch graphql.Schema, extra string) []dwellIntegrationGroup {
	t.Helper()
	req := `{ widgetsDwell(column: STATUS, range: {start: "2026-08-01T00:00:00Z", end: "2026-09-01T00:00:00Z"}` + extra + `) { value countNow touchedInPeriod avgSecs currentAvgSecs } }`
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: req, Context: context.Background()})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v\nrequest: %s", res.Errors, req)
	}
	data, _ := json.Marshal(res.Data)
	var out struct {
		WidgetsDwell []dwellIntegrationGroup `json:"widgetsDwell"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out.WidgetsDwell
}

func dwellIntegrationByValue(t *testing.T, groups []dwellIntegrationGroup, want *string) dwellIntegrationGroup {
	t.Helper()
	for _, g := range groups {
		if (g.Value == nil && want == nil) || (g.Value != nil && want != nil && *g.Value == *want) {
			return g
		}
	}
	t.Fatalf("no group %v in %+v", want, groups)
	return dwellIntegrationGroup{}
}

func mustDwellApprox(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = null, want %v", what, want)
		return
	}
	if math.Abs(*got-want) > 0.5 {
		t.Errorf("%s = %v, want %v", what, *got, want)
	}
}

func strp(s string) *string { return &s }

func TestIntegration_DwellWidgets(t *testing.T) {
	h := newHarness(t, dwellIntegrationDSL)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, dwellIntegrationSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}

	t.Run("unscoped sees every group", func(t *testing.T) {
		groups := queryIntegrationDwell(t, h.schema, "")
		if len(groups) != 3 {
			t.Fatalf("groups = %+v, want 3 (doing, open + NULL)", groups)
		}
		open := dwellIntegrationByValue(t, groups, strp("open"))
		if open.Touched != 3 {
			t.Errorf("open touched = %d, want 3 (w1, w2, w9)", open.Touched)
		}
		// Periods: w1 2d, w2 9d clipped, w9 2d.
		mustDwellApprox(t, "open avg", open.AvgSecs, 374400)
		doing := dwellIntegrationByValue(t, groups, strp("doing"))
		if doing.Touched != 3 || doing.CountNow != 3 {
			t.Errorf("doing = %+v; want touched 3 count 3", doing)
		}
		// Holders w1 (in 8-03), w2 (in 8-10), w9 (in 8-04): mean age
		// against the database clock (real time, like the funnel's
		// since() assertions — never a fixed date).
		since := func(d string) float64 {
			t0, _ := time.Parse(time.RFC3339, d+"T00:00:00Z")
			return time.Since(t0).Seconds()
		}
		wantAge := (since("2026-08-03") + since("2026-08-10") + since("2026-08-04")) / 3
		if doing.CurrentAvgSecs == nil || math.Abs(*doing.CurrentAvgSecs-wantAge) > 120 {
			t.Errorf("doing age = %v, want ~%v", doing.CurrentAvgSecs, wantAge)
		}
		nullG := dwellIntegrationByValue(t, groups, nil)
		if nullG.CountNow != 1 || nullG.Touched != 0 {
			t.Errorf("null = %+v; want count 1 touched 0 (pre-trail row)", nullG)
		}
	})

	t.Run("flows count whole stays", func(t *testing.T) {
		res := graphql.Do(graphql.Params{
			Schema:        h.schema,
			RequestString: `{ widgetsFlows(column: STATUS, range: {start: "2026-08-01T00:00:00Z", end: "2026-09-01T00:00:00Z"}) { from to count avgSecs } }`,
			Context:       context.Background(),
		})
		if len(res.Errors) > 0 {
			t.Fatalf("errors: %v", res.Errors)
		}
		data, _ := json.Marshal(res.Data)
		var out struct {
			WidgetsFlows []struct {
				From    string   `json:"from"`
				To      string   `json:"to"`
				Count   int      `json:"count"`
				AvgSecs *float64 `json:"avgSecs"`
			} `json:"widgetsFlows"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(out.WidgetsFlows) != 1 {
			t.Fatalf("flows = %+v; want exactly open→doing (denied excluded)", out.WidgetsFlows)
		}
		f := out.WidgetsFlows[0]
		if f.From != "open" || f.To != "doing" || f.Count != 3 {
			t.Errorf("flow = %+v; want open→doing × 3", f)
		}
		// Whole stays: w1 2d, w2 21d (pre-window entry), w9 2d.
		mustDwellApprox(t, "open→doing avg", f.AvgSecs, 720000)
	})

	t.Run("scoped engine isolates tenants", func(t *testing.T) {
		s, err := parser.Parse("test.dsl", []byte(dwellIntegrationDSL))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		eng, err := New(Config{
			IR:   s,
			Pool: h.pool,
			Hub:  h.hub,
			Groups: func(context.Context) (GroupSet, error) {
				return GroupSet{Direct: []string{dwG1}, Visible: []string{dwG1}}, nil
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		sch := eng.Schema()
		groups := queryIntegrationDwell(t, sch, "")
		if len(groups) != 3 {
			t.Fatalf("groups = %+v, want 3", groups)
		}
		open := dwellIntegrationByValue(t, groups, strp("open"))
		if open.Touched != 2 {
			t.Errorf("g1 open touched = %d, want 2 (w9 excluded)", open.Touched)
		}
		// Periods now w1 2d + w2 9d clipped.
		mustDwellApprox(t, "g1 open avg", open.AvgSecs, 475200)
		doing := dwellIntegrationByValue(t, groups, strp("doing"))
		if doing.Touched != 2 || doing.CountNow != 2 {
			t.Errorf("g1 doing = %+v; want touched 2 count 2", doing)
		}
		nullG := dwellIntegrationByValue(t, groups, nil)
		if nullG.CountNow != 1 {
			t.Errorf("g1 null count = %d, want 1", nullG.CountNow)
		}

		valued := queryIntegrationDwell(t, sch, ` values: ["doing"]`)
		if len(valued) != 1 || valued[0].Value == nil || *valued[0].Value != "doing" {
			t.Errorf("valued = %+v, want [doing]", valued)
		}
	})
}

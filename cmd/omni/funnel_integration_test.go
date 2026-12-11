//go:build integration

// Ticket-funnel integration tests, now proving the generic dwell
// engine reproduces the funnel's numbers exactly. Run with a live
// Postgres; the DSN comes from CODEGEN_TEST_DATABASE_URL (same
// convention as internal/engine/integration_test.go) with the database
// name replaced by a scratch omni_funnel_test database this file owns
// end to end (create → seed → assert → drop), so it never touches the
// shared codegen_engine_test schema other engine harnesses wipe.
//
//	go test -tags integration ./cmd/omni/ -run TestTicketFunnel_Integration -v
//
// The seed is unchanged from the hand-SQL era on purpose: identical
// expectations through the dwell builders prove the migration kept
// every semantic (window clipping, re-entry, deletes, denied rows,
// group isolation, whole-vs-clipped stays). The engine-level
// subtests assert trail numbers; the resolver subtests assert the
// ticket-specific wire (dimension selection, rank, ages,
// unassigned) on top.
package main

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

const funnelTestDDL = `
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE workflowstates(id uuid PRIMARY KEY, ticket_kind text, name text NOT NULL, category text NOT NULL, kind text NOT NULL);
CREATE TABLE workflowtransitions(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), from_state_id uuid NOT NULL, to_state_id uuid NOT NULL);
CREATE TABLE auditevents(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), occurred_at timestamptz DEFAULT now(), action text, resource_type text, resource_id text, group_id uuid, before jsonb, after jsonb, result text);
CREATE TABLE tickets(id uuid PRIMARY KEY, group_id uuid, kind text, state_id uuid);
`

// Seed vocabulary: two groups, three typed states, one template-owned
// state (ticket_kind NULL), and tickets exercising every funnel edge.
const (
	fG1 = "99999999-9999-9999-9999-999999999999"
	fG2 = "88888888-8888-8888-8888-888888888888"

	fBacklog = "11111111-1111-1111-1111-111111111111"
	fDoing   = "22222222-2222-2222-2222-222222222222"
	fDone    = "33333333-3333-3333-3333-333333333333"
	fTriage  = "44444444-4444-4444-4444-444444444444"

	fTickA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	fTickB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	fTickC = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	fTickD = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	fTickE = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	fTickF = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	fTickG = "77777777-7777-7777-7777-777777777777"
)

const funnelTestSeed = `
INSERT INTO workflowstates(id, ticket_kind, name, category, kind) VALUES
 ('` + fBacklog + `', 'bugs', 'Backlog', 'open', 'initial'),
 ('` + fDoing + `', 'bugs', 'Doing', 'in_progress', 'human'),
 ('` + fDone + `', 'bugs', 'Done', 'done', 'terminal'),
 ('` + fTriage + `', NULL, 'Triage', 'open', 'human');
INSERT INTO workflowtransitions(from_state_id, to_state_id) VALUES
 ('` + fBacklog + `', '` + fDoing + `'),
 ('` + fDoing + `', '` + fBacklog + `'),
 ('` + fDoing + `', '` + fDone + `');
INSERT INTO tickets(id, group_id, kind, state_id) VALUES
 ('` + fTickA + `', '` + fG1 + `', 'bugs', '` + fDone + `'),
 ('` + fTickB + `', '` + fG1 + `', 'bugs', '` + fDoing + `'),
 ('` + fTickC + `', '` + fG1 + `', 'bugs', '` + fDoing + `'),
 ('` + fTickE + `', '` + fG2 + `', 'bugs', '` + fBacklog + `'),
 ('` + fTickF + `', '` + fG1 + `', 'templatetickets', '` + fTriage + `'),
 ('` + fTickG + `', '` + fG1 + `', 'bugs', NULL);
INSERT INTO auditevents(resource_type, action, resource_id, group_id, occurred_at, result, before, after) VALUES
 -- A: Backlog 8-01 -> Doing 8-02 -> Done 8-04, plus an ignored denied move.
 ('tickets', 'create', '` + fTickA + `', '` + fG1 + `', '2026-08-01T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickA + `', '` + fG1 + `', '2026-08-02T00:00:00Z', 'ok',
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}', '{"state_id": "` + fDoing + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickA + `', '` + fG1 + `', '2026-08-04T00:00:00Z', 'ok',
  '{"state_id": "` + fDoing + `", "kind": "bugs"}', '{"state_id": "` + fDone + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickA + `', '` + fG1 + `', '2026-08-04T01:00:00Z', 'denied',
  '{"state_id": "` + fDone + `", "kind": "bugs"}', '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 -- B: entered Backlog before the window, still in Doing at window end.
 ('tickets', 'create', '` + fTickB + `', '` + fG1 + `', '2026-07-15T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickB + `', '` + fG1 + `', '2026-08-10T00:00:00Z', 'ok',
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}', '{"state_id": "` + fDoing + `", "kind": "bugs"}'),
 -- C: re-entry Doing -> Backlog -> Doing.
 ('tickets', 'create', '` + fTickC + `', '` + fG1 + `', '2026-08-05T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fDoing + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickC + `', '` + fG1 + `', '2026-08-06T00:00:00Z', 'ok',
  '{"state_id": "` + fDoing + `", "kind": "bugs"}', '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 ('tickets', 'update', '` + fTickC + `', '` + fG1 + `', '2026-08-08T00:00:00Z', 'ok',
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}', '{"state_id": "` + fDoing + `", "kind": "bugs"}'),
 -- D: deleted mid-window; the delete closes its Backlog period (no ticket row).
 ('tickets', 'create', '` + fTickD + `', '` + fG1 + `', '2026-08-03T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 ('tickets', 'delete', '` + fTickD + `', '` + fG1 + `', '2026-08-05T00:00:00Z', 'ok',
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}', NULL),
 -- E: out-of-scope group; must never leak into G1 results.
 ('tickets', 'create', '` + fTickE + `', '` + fG2 + `', '2026-08-01T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fBacklog + `", "kind": "bugs"}'),
 -- F: template-owned state dwell.
 ('tickets', 'create', '` + fTickF + `', '` + fG1 + `', '2026-08-02T00:00:00Z', 'ok', NULL,
  '{"state_id": "` + fTriage + `", "kind": "templatetickets"}');
`

// funnelTestPool creates the scratch database, seeds it, and returns a
// pool into it. The database is dropped on cleanup.
func funnelTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("CODEGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/codegen_engine_test?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Skipf("bad test DSN: %v", err)
	}
	cfg.ConnConfig.Database = "postgres"
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	// Registered first so it runs last: the drop below reuses admin.
	t.Cleanup(admin.Close)
	if err := admin.Ping(ctx); err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS omni_funnel_test`); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE omni_funnel_test`); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), `DROP DATABASE IF EXISTS omni_funnel_test`); err != nil {
			t.Errorf("drop scratch db: %v", err)
		}
	})
	cfg.ConnConfig.Database = "omni_funnel_test"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, funnelTestDDL); err != nil {
		t.Fatalf("scratch DDL: %v", err)
	}
	if _, err := pool.Exec(ctx, funnelTestSeed); err != nil {
		t.Fatalf("scratch seed: %v", err)
	}
	return pool
}

func funnelWindow(t *testing.T) (from, to time.Time) {
	t.Helper()
	var err error
	from, to, err = parseFunnelWindow("2026-08-01T00:00:00Z", "2026-09-01T00:00:00Z", time.Now().UTC())
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	return from, to
}

// funnelKindPred scopes a dwell/count question to one ticket kind, the
// same population filter the resolver passes the engine.
func funnelKindPred(kind string) *engine.Predicate {
	if kind == "" {
		return nil
	}
	return &engine.Predicate{Op: engine.OpEq, Column: "kind", Value: kind}
}

// queryEngineGroups runs the generic dwell builder against the scratch
// DB: the audit half of every funnel question.
func queryEngineGroups(t *testing.T, pool *pgxpool.Pool, kind string, groups, values []string) []engine.DwellGroup {
	t.Helper()
	from, to := funnelWindow(t)
	src := engine.NewPgxSource(pool)
	out, err := src.DwellGroups(context.Background(), funnelTicketsDef(), "state_id", engine.DwellQueryOpt{
		Start: from, End: to,
		Predicate:  funnelKindPred(kind),
		Values:     values,
		GroupScope: groups,
	})
	if err != nil {
		t.Fatalf("DwellGroups: %v", err)
	}
	return out
}

// queryEngineFlows runs the generic flows builder: the flow half.
func queryEngineFlows(t *testing.T, pool *pgxpool.Pool, kind string, groups, values []string) []engine.DwellFlow {
	t.Helper()
	from, to := funnelWindow(t)
	src := engine.NewPgxSource(pool)
	out, err := src.DwellFlows(context.Background(), funnelTicketsDef(), "state_id", engine.DwellQueryOpt{
		Start: from, End: to,
		Predicate:  funnelKindPred(kind),
		Values:     values,
		GroupScope: groups,
	})
	if err != nil {
		t.Fatalf("DwellFlows: %v", err)
	}
	return out
}

// queryLiveCounts runs the generated GroupBy the resolver merges with
// dwell stats: the stock half. NULL-keyed rows are returned under the
// "" key with isNull.
func queryLiveCounts(t *testing.T, pool *pgxpool.Pool, kind string, groups []string) (counts map[string]int, nulls int) {
	t.Helper()
	src := engine.NewPgxSource(pool)
	rows, err := src.GroupBy(context.Background(), funnelTicketsDef(), []string{"state_id"}, nil, nil, engine.ListOptions{
		Predicate:  funnelKindPred(kind),
		GroupScope: groups,
	})
	if err != nil {
		t.Fatalf("GroupBy: %v", err)
	}
	counts = map[string]int{}
	for _, row := range rows {
		key, isNull := engine.DwellKey(row["state_id"])
		// pgx scans COUNT(*)::int as int32, not int — the shim's
		// toIntShim normalises the family.
		n := toIntShim(row["count"])
		if isNull {
			nulls += n
			continue
		}
		counts[key] = n
	}
	return counts, nulls
}

// queryUnassigned runs the generated Aggregate behind
// unassignedCountNow: live NULL-state rows under the same scope.
func queryUnassigned(t *testing.T, pool *pgxpool.Pool, kind string, groups []string) int {
	t.Helper()
	src := engine.NewPgxSource(pool)
	pred := &engine.Predicate{Op: engine.OpIsNull, Column: "state_id", Value: true}
	if kp := funnelKindPred(kind); kp != nil {
		pred = &engine.Predicate{Op: engine.OpAnd, Sub: []engine.Predicate{*pred, *kp}}
	}
	agg, err := src.Aggregate(context.Background(), funnelTicketsDef(), nil, nil, engine.ListOptions{
		Predicate:  pred,
		GroupScope: groups,
	})
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	return toIntShim(agg["count"])
}

func groupByValue(t *testing.T, groups []engine.DwellGroup, value string) engine.DwellGroup {
	t.Helper()
	for _, g := range groups {
		if g.Value != nil && *g.Value == value {
			return g
		}
	}
	t.Fatalf("no dwell group %s in %v", value, groups)
	return engine.DwellGroup{}
}

func mustFloat(t *testing.T, stage, field string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s %s = null, want %v", stage, field, want)
		return
	}
	if math.Abs(*got-want) > 0.5 {
		t.Errorf("%s %s = %v, want %v", stage, field, *got, want)
	}
}

func TestTicketFunnel_Integration(t *testing.T) {
	pool := funnelTestPool(t)
	g1 := []string{fG1}

	t.Run("unfiltered dwell", func(t *testing.T) {
		groups := queryEngineGroups(t, pool, "", g1, nil)
		if len(groups) != 4 {
			t.Fatalf("groups = %d, want 4 (Backlog, Doing, Done, Triage)", len(groups))
		}
		sb := groupByValue(t, groups, fBacklog)
		if sb.Touched != 4 {
			t.Errorf("Backlog touched = %d, want 4", sb.Touched)
		}
		// Periods: A 1d, B 9d (clipped 8-01→8-10), C 2d, D 2d.
		mustFloat(t, "Backlog", "avg", sb.AvgSecs, 302400)
		mustFloat(t, "Backlog", "p50", sb.P50Secs, 172800)
		mustFloat(t, "Backlog", "p90", sb.P90Secs, 596160)

		sd := groupByValue(t, groups, fDoing)
		if sd.Touched != 3 {
			t.Errorf("Doing touched = %d, want 3", sd.Touched)
		}
		// Periods: A 2d, B 22d (clipped 8-10→9-01), C 1d + 24d (re-entry).
		mustFloat(t, "Doing", "avg", sd.AvgSecs, 1058400)
		mustFloat(t, "Doing", "p50", sd.P50Secs, 1036800)
		mustFloat(t, "Doing", "p90", sd.P90Secs, 2021760)

		sn := groupByValue(t, groups, fDone)
		if sn.Touched != 1 {
			t.Errorf("Done touched = %d, want 1", sn.Touched)
		}
		mustFloat(t, "Done", "avg", sn.AvgSecs, 2419200)

		st := groupByValue(t, groups, fTriage)
		if st.Touched != 1 {
			t.Errorf("Triage touched = %d, want 1", st.Touched)
		}
		mustFloat(t, "Triage", "avg", st.AvgSecs, 2592000)

		counts, nulls := queryLiveCounts(t, pool, "", g1)
		if counts[fBacklog] != 0 || counts[fDoing] != 2 || counts[fDone] != 1 || counts[fTriage] != 1 {
			t.Errorf("counts = %v; want Backlog 0 Doing 2 Done 1 Triage 1", counts)
		}
		if nulls != 1 {
			t.Errorf("nulls = %d, want 1", nulls)
		}
		if n := queryUnassigned(t, pool, "", g1); n != 1 {
			t.Errorf("unassigned = %d, want 1", n)
		}
	})

	t.Run("flows", func(t *testing.T) {
		// In-window moves only: A's create (null from), B's pre-window
		// create, D's delete (null to) and A's denied move are all
		// excluded. Backlog→Doing fires for A, B and C's re-entry.
		flows := queryEngineFlows(t, pool, "", g1, nil)
		got := map[[2]string]int{}
		for _, f := range flows {
			got[[2]string{f.From, f.To}] += f.Count
		}
		want := map[[2]string]int{
			{fBacklog, fDoing}: 3,
			{fDoing, fDone}:    1,
			{fDoing, fBacklog}: 1,
		}
		if len(got) != len(want) {
			t.Fatalf("flows = %v; want %v", got, want)
		}
		for k, n := range want {
			if got[k] != n {
				t.Errorf("flows%v = %d, want %d (full map %v)", k, got[k], n, got)
			}
		}
		// Stay before the move, whole (B entered Backlog before the
		// window): Backlog→Doing is A 1d, B 26d, C 2d; Doing→Done is A
		// 2d; Doing→Backlog is C 1d.
		const day = 86400.0
		wantAvg := map[[2]string]float64{
			{fBacklog, fDoing}: 29 * day / 3,
			{fDoing, fDone}:    2 * day,
			{fDoing, fBacklog}: day,
		}
		for _, f := range flows {
			w := wantAvg[[2]string{f.From, f.To}]
			if f.AvgSecs == nil || math.Abs(*f.AvgSecs-w) > 1 {
				t.Errorf("avg stay %s→%s = %v, want %v", f.From, f.To, f.AvgSecs, w)
			}
		}
	})

	t.Run("kind bugs scopes trail and stock", func(t *testing.T) {
		groups := queryEngineGroups(t, pool, "bugs", g1, nil)
		if len(groups) != 3 {
			t.Fatalf("groups = %d, want 3 (template state excluded by the trail prefilter)", len(groups))
		}
		if sb := groupByValue(t, groups, fBacklog); sb.Touched != 4 {
			t.Errorf("Backlog touched = %d, want 4", sb.Touched)
		}
		counts, nulls := queryLiveCounts(t, pool, "bugs", g1)
		if counts[fDoing] != 2 || nulls != 1 {
			t.Errorf("counts = %v nulls = %d; want Doing 2, nulls 1", counts, nulls)
		}
		if n := queryUnassigned(t, pool, "bugs", g1); n != 1 {
			t.Errorf("unassigned = %d, want 1", n)
		}
	})

	t.Run("kind templatetickets is honest at engine level", func(t *testing.T) {
		// The engine answers the population question as asked: the
		// templatetickets rows did rest in Triage. The ticketFunnel
		// resolver still refuses a mixed-machine funnel at the
		// dimension layer (covered below) — that rule lives with the
		// workflow display, not the audit math.
		groups := queryEngineGroups(t, pool, "templatetickets", g1, nil)
		if len(groups) != 1 {
			t.Fatalf("groups = %d, want 1 (Triage)", len(groups))
		}
		if st := groupByValue(t, groups, fTriage); st.Touched != 1 {
			t.Errorf("Triage touched = %d, want 1", st.Touched)
		}
	})

	t.Run("values select by involvement, stats stay put", func(t *testing.T) {
		// Values keep every change touching the selection — so C's
		// Backlog excursion (between two Doing stays) and A's Done
		// arrival still appear — but Doing's own numbers are
		// identical to the unfiltered question: the filter hides
		// unrelated values, it never reshapes the selected ones.
		// (The resolver's stage LIST stays exactly the selection;
		// that is the dimension's job, covered below.)
		groups := queryEngineGroups(t, pool, "", g1, []string{fDoing})
		if len(groups) != 3 {
			t.Fatalf("groups = %d, want 3 (Doing plus its boundary neighbours)", len(groups))
		}
		sd := groupByValue(t, groups, fDoing)
		if sd.Touched != 3 {
			t.Errorf("Doing touched = %d, want 3", sd.Touched)
		}
		mustFloat(t, "Doing", "avg", sd.AvgSecs, 1058400)
		sb := groupByValue(t, groups, fBacklog)
		if sb.Touched != 1 {
			t.Errorf("Backlog touched = %d, want 1 (C's excursion)", sb.Touched)
		}
		mustFloat(t, "Backlog", "avg", sb.AvgSecs, 172800)
	})

	t.Run("values with kind cover one template", func(t *testing.T) {
		groups := queryEngineGroups(t, pool, "templatetickets", g1, []string{fTriage})
		if len(groups) != 1 || groups[0].Touched != 1 {
			t.Errorf("groups = %+v; want Triage touched 1", groups)
		}
	})

	t.Run("values outside the population stay empty", func(t *testing.T) {
		// Triage selected, bugs population: the trail prefilter keeps
		// only bugs events, none of which touch Triage.
		groups := queryEngineGroups(t, pool, "bugs", g1, []string{fTriage})
		if len(groups) != 0 {
			t.Errorf("groups = %+v; want empty", groups)
		}
	})

	t.Run("other group isolated", func(t *testing.T) {
		groups := queryEngineGroups(t, pool, "", []string{fG2}, nil)
		sb := groupByValue(t, groups, fBacklog)
		if sb.Touched != 1 {
			t.Errorf("G2 Backlog touched = %d, want 1", sb.Touched)
		}
		mustFloat(t, "G2 Backlog", "avg", sb.AvgSecs, 2678400)
		counts, nulls := queryLiveCounts(t, pool, "", []string{fG2})
		if counts[fBacklog] != 1 || nulls != 0 {
			t.Errorf("G2 counts = %v nulls = %d; want Backlog 1, nulls 0", counts, nulls)
		}
		if n := queryUnassigned(t, pool, "", []string{fG2}); n != 0 {
			t.Errorf("G2 unassigned = %d, want 0", n)
		}
	})

	t.Run("resolver end to end", func(t *testing.T) {
		src := engine.NewPgxSource(pool)
		f := ticketFunnelQuery(src, allowAllEngine(), func(ctx context.Context) (engine.GroupSet, error) {
			return engine.GroupSet{Direct: []string{fG1}, Visible: []string{fG1}}, nil
		}, funnelTicketsDef())
		ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
		got, err := f.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{
			"from": "2026-08-01T00:00:00Z", "to": "2026-09-01T00:00:00Z", "ticketKind": "bugs",
		}})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("result is %T, want map", got)
		}
		stages, ok := m["stages"].([]any)
		if !ok || len(stages) != 3 {
			t.Fatalf("stages = %v; want 3 typed states", m["stages"])
		}
		first, _ := stages[0].(map[string]any)
		if first["name"] != "Backlog" || first["countNow"] != 0 || first["touchedInPeriod"] != 4 {
			t.Errorf("first stage = %v; want Backlog count 0 touched 4", first)
		}
		if first["avgSecs"] == nil || first["p50Secs"] == nil || first["p90Secs"] == nil {
			t.Errorf("first stage missing dwell: %v", first)
		}
		// Age of the tickets in each state now, from each one's last entry:
		// Doing holds B (in 8-10) and C (back in 8-08), Done holds A (in
		// 8-04), Backlog holds nobody in G1.
		since := func(d string) float64 {
			t0, _ := time.Parse(time.RFC3339, d+"T00:00:00Z")
			return time.Since(t0).Seconds()
		}
		for i, want := range []any{nil, since("2026-08-09"), since("2026-08-04")} {
			st, _ := stages[i].(map[string]any)
			got := st["currentAvgSecs"]
			if want == nil {
				if got != nil {
					t.Errorf("%v currentAvgSecs = %v, want null (no tickets)", st["name"], got)
				}
				continue
			}
			g, ok := got.(float64)
			if !ok || math.Abs(g-want.(float64)) > 120 {
				t.Errorf("%v currentAvgSecs = %v, want ~%v", st["name"], got, want)
			}
		}
		for i, want := range []string{"Backlog", "Doing", "Done"} {
			st, _ := stages[i].(map[string]any)
			if st["name"] != want || st["rank"] != i {
				t.Errorf("stage %d = %v rank %v; want %s rank %d (the Doing->Backlog loop must not stretch the axis)", i, st["name"], st["rank"], want, i)
			}
		}
		if m["unassignedCountNow"] != 1 {
			t.Errorf("unassigned = %v, want 1", m["unassignedCountNow"])
		}
		links, ok := m["links"].([]any)
		if !ok || len(links) != 3 {
			t.Fatalf("links = %v; want 3 distinct moves", m["links"])
		}
		total := 0
		for _, l := range links {
			lm, _ := l.(map[string]any)
			n, _ := lm["count"].(int)
			total += n
			if lm["fromStateId"] == nil || lm["toStateId"] == nil {
				t.Errorf("link = %v; want non-null endpoints", lm)
			}
		}
		if total != 5 {
			t.Errorf("link moves total = %d, want 5", total)
		}
		if m["from"] != "2026-08-01T00:00:00Z" || m["to"] != "2026-09-01T00:00:00Z" {
			t.Errorf("window echo = %v / %v", m["from"], m["to"])
		}
	})

	t.Run("resolver refuses mixed-machine funnel", func(t *testing.T) {
		// ticketKind=templatetickets without stateIds: the legacy
		// dimension rule selects no states (template workflows are
		// per-template, not per-kind).
		src := engine.NewPgxSource(pool)
		f := ticketFunnelQuery(src, allowAllEngine(), func(ctx context.Context) (engine.GroupSet, error) {
			return engine.GroupSet{Direct: []string{fG1}, Visible: []string{fG1}}, nil
		}, funnelTicketsDef())
		ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
		got, err := f.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{
			"from": "2026-08-01T00:00:00Z", "to": "2026-09-01T00:00:00Z", "ticketKind": "templatetickets",
		}})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		m, _ := got.(map[string]any)
		if stages, _ := m["stages"].([]any); len(stages) != 0 {
			t.Errorf("stages = %v; want empty without stateIds", stages)
		}
	})

	t.Run("resolver stateIds single", func(t *testing.T) {
		src := engine.NewPgxSource(pool)
		f := ticketFunnelQuery(src, allowAllEngine(), func(ctx context.Context) (engine.GroupSet, error) {
			return engine.GroupSet{Direct: []string{fG1}, Visible: []string{fG1}}, nil
		}, funnelTicketsDef())
		ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
		got, err := f.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{
			"from": "2026-08-01T00:00:00Z", "to": "2026-09-01T00:00:00Z",
			"stateIds": []any{fDoing},
		}})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		m, _ := got.(map[string]any)
		stages, _ := m["stages"].([]any)
		if len(stages) != 1 {
			t.Fatalf("stages = %d, want 1", len(stages))
		}
		sd, _ := stages[0].(map[string]any)
		if sd["touchedInPeriod"] != 3 || sd["countNow"] != 2 {
			t.Errorf("Doing = %v; want touched 3, count 2", sd)
		}
		if m["unassignedCountNow"] != 0 {
			t.Errorf("unassigned = %v, want 0 when states selected", m["unassignedCountNow"])
		}
	})
}

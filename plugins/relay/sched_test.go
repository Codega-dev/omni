package main

import (
	"context"
	"testing"
	"time"
)

// Cron is validated at write time: bad expressions fail the call and
// never fester in the table as timers that will never fire.
func TestParseCronRejects(t *testing.T) {
	bad := []struct {
		name string
		expr string
	}{
		{"empty", ""},
		{"four fields", "0 9 * *"},
		{"six fields", "0 0 9 * * *"},
		{"minute out of range", "60 9 * * *"},
		{"hour out of range", "0 24 * * *"},
		{"day-of-month zero", "0 9 0 * *"},
		{"day-of-month 32", "0 9 32 * *"},
		{"month 13", "0 9 * 13 *"},
		{"gibberish", "nope nope nope nope nope"},
		{"bad step", "*/0 9 * * *"},
		{"bad range", "9-5 9 * * *"},
		{"bad list member", "1,2,x * * * *"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCron(tc.expr); err == nil {
				t.Errorf("ParseCron(%q) accepted; want rejection at write time", tc.expr)
			}
		})
	}
}

func TestParseCronAccepts(t *testing.T) {
	good := []string{
		"* * * * *",
		"0 9 * * MON",
		"*/15 9-17 * * MON-FRI",
		"0 0 1 JAN,JUL *",
		"30 3 * * 0",
		"0 0 * * 7", // Sunday as 7
		"5 4,16 * * *",
		"0 9 1-7 * MON", // first Monday-ish (dom OR dow)
	}
	for _, expr := range good {
		t.Run(expr, func(t *testing.T) {
			if _, err := ParseCron(expr); err != nil {
				t.Errorf("ParseCron(%q) = %v; want accept", expr, err)
			}
		})
	}
}

func TestNextFire(t *testing.T) {
	// Sunday 2026-09-06 10:00 UTC.
	sunday := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		expr string
		from time.Time
		want time.Time
	}{
		{
			"every minute",
			"* * * * *", sunday,
			time.Date(2026, 9, 6, 10, 1, 0, 0, time.UTC),
		},
		{
			"monday 9am from sunday",
			"0 9 * * MON", sunday,
			time.Date(2026, 9, 7, 9, 0, 0, 0, time.UTC),
		},
		{
			"daily 3am rolls to tomorrow when past",
			"0 3 * * *", sunday,
			time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC),
		},
		{
			"quarter-hour steps",
			"*/15 * * * *", sunday,
			time.Date(2026, 9, 6, 10, 15, 0, 0, time.UTC),
		},
		{
			"dom OR dow fires on either",
			"0 0 1 * SUN", time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC),
			time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC), // next Sunday (the 1st already passed)
		},
		{
			"month names",
			"0 0 1 JAN *", sunday,
			time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NextFireAfter(tc.expr, tc.from)
			if err != nil {
				t.Fatalf("NextFireAfter = %v", err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("next fire = %s, want %s", got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
		})
	}
}

// Converge: file-declared schedules converge by name (created, updated,
// dropped when their line disappears) while API-created ones survive
// restarts untouched.
func TestConvergeFileSchedules(t *testing.T) {
	ctx := context.Background()

	t.Run("creates config rows", func(t *testing.T) {
		store := newFakeStore()
		raw := `[{"name": "nightly", "handler": "search.source.sync", "cron": "0 3 * * *"}]`
		if err := convergeFileSchedules(ctx, store, raw); err != nil {
			t.Fatalf("converge: %v", err)
		}
		s, ok, err := store.GetSchedule(ctx, "nightly")
		if err != nil || !ok {
			t.Fatalf("schedule missing: ok=%v err=%v", ok, err)
		}
		if s.Origin != OriginConfig {
			t.Errorf("origin = %s, want config", s.Origin)
		}
		if s.NextFire == nil || s.NextFire.Before(time.Now().UTC()) {
			t.Errorf("next_fire = %v; want a future fire", s.NextFire)
		}
	})

	t.Run("drops removed config rows, keeps api rows", func(t *testing.T) {
		store := newFakeStore()
		now := time.Now().UTC()
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "gone", Handler: "h", Cron: "0 1 * * *", Origin: OriginConfig}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "api-one", Handler: "h", Cron: "0 2 * * *", Origin: OriginAPI}, now); err != nil {
			t.Fatal(err)
		}
		if err := convergeFileSchedules(ctx, store, `[{"name": "kept", "handler": "h", "cron": "0 3 * * *"}]`); err != nil {
			t.Fatalf("converge: %v", err)
		}
		if _, ok, _ := store.GetSchedule(ctx, "gone"); ok {
			t.Error("removed config schedule survived converge")
		}
		if _, ok, _ := store.GetSchedule(ctx, "api-one"); !ok {
			t.Error("api schedule was touched by converge")
		}
		if _, ok, _ := store.GetSchedule(ctx, "kept"); !ok {
			t.Error("declared schedule missing after converge")
		}
	})

	t.Run("empty declaration only prunes orphans", func(t *testing.T) {
		store := newFakeStore()
		now := time.Now().UTC()
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "orphan", Handler: "h", Cron: "0 1 * * *", Origin: OriginConfig}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "api-one", Handler: "h", Cron: "0 2 * * *", Origin: OriginAPI}, now); err != nil {
			t.Fatal(err)
		}
		if err := convergeFileSchedules(ctx, store, ""); err != nil {
			t.Fatalf("converge: %v", err)
		}
		if _, ok, _ := store.GetSchedule(ctx, "orphan"); ok {
			t.Error("orphaned config row survived empty converge")
		}
		if _, ok, _ := store.GetSchedule(ctx, "api-one"); !ok {
			t.Error("api row dropped by empty converge")
		}
	})

	t.Run("bad declaration fails the call", func(t *testing.T) {
		store := newFakeStore()
		cases := []struct {
			name string
			raw  string
		}{
			{"malformed json", `{oops`},
			{"bad cron", `[{"name": "n", "handler": "h", "cron": "61 * * * *"}]`},
			{"missing handler", `[{"name": "n", "cron": "0 1 * * *"}]`},
			{"duplicate name", `[{"name": "n", "handler": "h", "cron": "0 1 * * *"}, {"name": "n", "handler": "h", "cron": "0 2 * * *"}]`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := convergeFileSchedules(ctx, store, tc.raw); err == nil {
					t.Error("want error, got nil")
				}
			})
		}
	})
}

func TestScheduleValidationAtWrite(t *testing.T) {
	if err := validateSchedule("", "h", "0 1 * * *"); err == nil {
		t.Error("empty name accepted")
	}
	if err := validateSchedule("n", "", "0 1 * * *"); err == nil {
		t.Error("empty handler accepted")
	}
	if err := validateSchedule("n", "h", "bad expr"); err == nil {
		t.Error("bad cron accepted")
	}
	if err := validateSchedule("n", "h", "0 1 * * *"); err != nil {
		t.Errorf("good schedule rejected: %v", err)
	}
}

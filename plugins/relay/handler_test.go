package main

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"
)

func testEngine() *engine {
	return newEngine(newFakeStore(), (&stubCaller{}).call, &fakeComments{}, Config{
		Workers: 2, PollInterval: 15 * time.Second, RetentionDays: 30, MaxAttempts: 5,
	})
}

func callHandler(t *testing.T, fn func(context.Context, []byte) ([]byte, error), req any) map[string]any {
	t.Helper()
	var body []byte
	if req != nil {
		var err error
		body, err = json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
	}
	raw, err := fn(context.Background(), body)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func TestJobsEnqueueHandler(t *testing.T) {
	t.Run("round-trips an echo-shaped job", func(t *testing.T) {
		eng := testEngine()
		out := callHandler(t, eng.jobsEnqueue, map[string]any{
			"handler": "echo", "body": map[string]any{"msg": "hi"}, "key": "echo-1",
		})
		if out["job_id"] == "" || out["deduped"] == true {
			t.Fatalf("enqueue = %v; want fresh job_id", out)
		}
		again := callHandler(t, eng.jobsEnqueue, map[string]any{"handler": "echo", "key": "echo-1"})
		if again["job_id"] != out["job_id"] || again["deduped"] != true {
			t.Fatalf("re-enqueue = %v; want converged same id", again)
		}
	})

	t.Run("bad calls fail", func(t *testing.T) {
		eng := testEngine()
		for _, req := range []map[string]any{
			{"handler": ""},
			{"handler": "h", "run_at": "not-a-time"},
			{"handler": "h", "retries": -1},
		} {
			body, _ := json.Marshal(req)
			if _, err := eng.jobsEnqueue(context.Background(), body); err == nil {
				t.Errorf("enqueue %v accepted", req)
			}
		}
	})
}

func TestJobsCancelAndList(t *testing.T) {
	eng := testEngine()
	ctx := context.Background()
	out := callHandler(t, eng.jobsEnqueue, map[string]any{"handler": "h", "key": "c-1"})
	if out["job_id"] == "" {
		t.Fatalf("enqueue = %v", out)
	}

	t.Run("list is read-only", func(t *testing.T) {
		before := callHandler(t, eng.jobsList, map[string]any{"status": "queued"})
		after := callHandler(t, eng.jobsList, map[string]any{"status": "queued"})
		if len(before["jobs"].([]any)) != 1 || len(after["jobs"].([]any)) != 1 {
			t.Fatalf("list mutated state: %v / %v", before, after)
		}
	})

	t.Run("cancel by key", func(t *testing.T) {
		res := callHandler(t, eng.jobsCancel, map[string]any{"key": "c-1"})
		if res["ok"] != true {
			t.Fatalf("cancel = %v", res)
		}
		if _, err := eng.store.ClaimDue(ctx, time.Now().UTC(), 10); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancel needs an id or key", func(t *testing.T) {
		if _, err := eng.jobsCancel(ctx, []byte(`{}`)); err == nil {
			t.Error("empty cancel accepted")
		}
	})
}

func TestSchedulesHandlers(t *testing.T) {
	t.Run("create validates cron at write", func(t *testing.T) {
		eng := testEngine()
		body, _ := json.Marshal(map[string]any{"name": "bad", "handler": "h", "cron": "99 * * * *"})
		if _, err := eng.schedulesCreate(context.Background(), body); err == nil {
			t.Fatal("bad cron accepted at write time")
		}
	})

	t.Run("create update delete list", func(t *testing.T) {
		eng := testEngine()
		created := callHandler(t, eng.schedulesCreate, map[string]any{
			"name": "nightly", "handler": "search.source.sync", "cron": "0 3 * * *",
		})
		sched := created["schedule"].(map[string]any)
		if sched["origin"] != OriginAPI || sched["next_fire_at"] == nil {
			t.Fatalf("schedule = %v", sched)
		}
		updated := callHandler(t, eng.schedulesUpdate, map[string]any{
			"name": "nightly", "cron": "0 4 * * *", "enabled": false,
		})
		if updated["schedule"].(map[string]any)["enabled"] != false {
			t.Fatalf("update = %v", updated)
		}
		listed := callHandler(t, eng.schedulesList, nil)
		if len(listed["schedules"].([]any)) != 1 {
			t.Fatalf("list = %v", listed)
		}
		deleted := callHandler(t, eng.schedulesDelete, map[string]any{"name": "nightly"})
		if deleted["ok"] != true {
			t.Fatalf("delete = %v", deleted)
		}
	})

	t.Run("update unknown fails", func(t *testing.T) {
		eng := testEngine()
		body, _ := json.Marshal(map[string]any{"name": "ghost", "cron": "0 1 * * *"})
		if _, err := eng.schedulesUpdate(context.Background(), body); err == nil {
			t.Error("update of unknown schedule accepted")
		}
	})
}

func TestLoadRelayConfig(t *testing.T) {
	t.Run("missing DB URL falls back to the dev default", func(t *testing.T) {
		cfg, reason := loadRelayConfigFrom(map[string]string{}, "")
		if reason != "" {
			t.Fatalf("reason = %q; want clean load via the dev default", reason)
		}
		if cfg.DatabaseURL != defaultDatabaseURL {
			t.Fatalf("DatabaseURL = %q; want the dev default %q", cfg.DatabaseURL, defaultDatabaseURL)
		}
	})
	t.Run("default database is per project, explicit URL wins", func(t *testing.T) {
		cfg, reason := loadRelayConfigFrom(map[string]string{}, "codega")
		if reason != "" {
			t.Fatalf("reason = %q; want clean load", reason)
		}
		u, err := url.Parse(cfg.DatabaseURL)
		if err != nil || u.Path != "/omni_codega_relay" {
			t.Fatalf("DatabaseURL = %q; want database omni_codega_relay", cfg.DatabaseURL)
		}
		cfg, _ = loadRelayConfigFrom(map[string]string{"RELAY_DATABASE_URL": "postgres:///ini-db"}, "codega")
		if cfg.DatabaseURL != "postgres:///ini-db" {
			t.Fatalf("DatabaseURL = %q; an explicit URL must be untouched", cfg.DatabaseURL)
		}
	})
	t.Run("database URL ignores env, reads ini", func(t *testing.T) {
		t.Setenv("RELAY_DATABASE_URL", "postgres:///env-db")
		cfg, reason := loadRelayConfigFrom(
			map[string]string{"RELAY_DATABASE_URL": "postgres:///ini-db"}, "",
		)
		if reason != "" {
			t.Fatalf("reason = %q; want clean load", reason)
		}
		if cfg.DatabaseURL != "postgres:///ini-db" {
			t.Fatalf("DatabaseURL = %q; want the ini value, not the env", cfg.DatabaseURL)
		}
	})
	t.Run("ini peer URL needs no secret", func(t *testing.T) {
		cfg, reason := loadRelayConfigFrom(
			map[string]string{"RELAY_DATABASE_URL": "postgres:///omni_relay?host=/var/run/postgresql&user=omni-relay"}, "",
		)
		if reason != "" {
			t.Fatalf("reason = %q; want clean load", reason)
		}
		if cfg.Endpoint != defaultEndpoint {
			t.Fatalf("Endpoint = %q; want dev default %q", cfg.Endpoint, defaultEndpoint)
		}
		if cfg.Workers != defaultWorkers || cfg.MaxAttempts != defaultMaxAttempts {
			t.Fatalf("defaults lost: %+v", cfg)
		}
	})
	t.Run("config ignores env, reads ini", func(t *testing.T) {
		// Non-secret config comes from the ini map only. Setting the
		// same keys in the process environment must not change the
		// result — that is the rule-3 regression guard.
		t.Setenv("RELAY_WORKERS", "99")
		t.Setenv("RELAY_POLL_INTERVAL", "1h")
		cfg, reason := loadRelayConfigFrom(map[string]string{
			"RELAY_DATABASE_URL": "postgres:///x",
			"RELAY_WORKERS":      "2",
		}, "")
		if reason != "" {
			t.Fatalf("reason = %q; want clean load", reason)
		}
		if cfg.Workers != 2 {
			t.Fatalf("Workers = %d; want ini value 2, not env 99", cfg.Workers)
		}
	})
	t.Run("bad values report", func(t *testing.T) {
		for key, val := range map[string]string{
			"RELAY_WORKERS": "0", "RELAY_POLL_INTERVAL": "-5s",
			"RELAY_RETENTION_DAYS": "x", "RELAY_MAX_ATTEMPTS": "0",
		} {
			values := map[string]string{"RELAY_DATABASE_URL": "postgres:///x", key: val}
			if _, reason := loadRelayConfigFrom(values, ""); reason == "" {
				t.Errorf("%s=%q accepted", key, val)
			}
		}
	})
}

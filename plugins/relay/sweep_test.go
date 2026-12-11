package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"
)

// fireSchedules enqueues one job per due schedule with a deterministic
// fire key (name + minute), so a crash between enqueue and
// RecordScheduleFire re-fires into the same key — a no-op, never a
// duplicate. Disabled schedules and future schedules never fire.
func TestFireSchedules(t *testing.T) {
	ctx := context.Background()

	setup := func() (*fakeStore, *engine) {
		store := newFakeStore()
		eng := newEngine(store, (&stubCaller{}).call, &fakeComments{}, Config{Workers: 2, MaxAttempts: 3})
		return store, eng
	}

	t.Run("due schedule fires once with a stable key", func(t *testing.T) {
		store, eng := setup()
		past := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
		if _, err := store.UpsertSchedule(ctx, Schedule{
			Name: "nightly", Handler: "search.source.sync",
			Body: json.RawMessage(`{"full":true}`),
			Cron: "0 3 * * *", Origin: OriginAPI, Enabled: true,
			NextFire: &past,
		}, past); err != nil {
			t.Fatal(err)
		}
		eng.fireSchedules(ctx)

		queued, err := store.List(ctx, ListFilter{Status: "queued"})
		if err != nil || len(queued) != 1 {
			t.Fatalf("queued = %v err = %v; want exactly the fired job", queued, err)
		}
		wantKey := "relay-sched:nightly:" + strconv.FormatInt(past.Unix()/60, 10)
		if queued[0].Key != wantKey {
			t.Errorf("fire key = %q, want %q", queued[0].Key, wantKey)
		}
		if queued[0].Handler != "search.source.sync" || string(queued[0].Body) != `{"full":true}` {
			t.Errorf("fired job = %+v; want the schedule's handler and body", queued[0])
		}
		s, _, _ := store.GetSchedule(ctx, "nightly")
		if s.LastFired == nil {
			t.Fatal("last_fired_at not recorded")
		}
		if s.NextFire == nil || !s.NextFire.After(time.Now().UTC()) {
			t.Errorf("next_fire_at = %v; want a future fire", s.NextFire)
		}

		// Firing again immediately enqueues nothing new: same minute,
		// same key — and the recomputed next fire is in the future.
		eng.fireSchedules(ctx)
		queued, _ = store.List(ctx, ListFilter{Status: "queued"})
		if len(queued) != 1 {
			t.Fatalf("second fire created %d jobs; want still 1", len(queued))
		}
	})

	t.Run("disabled and future schedules never fire", func(t *testing.T) {
		store, eng := setup()
		now := time.Now().UTC()
		past := now.Add(-time.Minute)
		future := now.Add(time.Hour)
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "off", Handler: "h", Cron: "* * * * *", Enabled: false, NextFire: &past}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSchedule(ctx, Schedule{Name: "later", Handler: "h", Cron: "* * * * *", Enabled: true, NextFire: &future}, now); err != nil {
			t.Fatal(err)
		}
		eng.fireSchedules(ctx)
		if queued, _ := store.List(ctx, ListFilter{Status: "queued"}); len(queued) != 0 {
			t.Fatalf("fired %d job(s) for disabled/future schedules", len(queued))
		}
	})
}

// sweepOnce drains due jobs to completion through the fake target: the
// claim → dispatch → complete path, with no live server anywhere.
func TestSweepOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("due jobs complete", func(t *testing.T) {
		store := newFakeStore()
		eng := newEngine(store, (&stubCaller{}).call, &fakeComments{}, Config{Workers: 2, MaxAttempts: 3})
		if _, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "echo", RunAt: now.Add(-time.Minute)}, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "echo", RunAt: now.Add(time.Hour)}, now); err != nil {
			t.Fatal(err)
		}
		eng.sweepOnce(ctx)
		done, _ := store.List(ctx, ListFilter{Status: "done"})
		if len(done) != 1 {
			t.Fatalf("done = %d; want only the due job", len(done))
		}
		queued, _ := store.List(ctx, ListFilter{Status: "queued"})
		if len(queued) != 1 {
			t.Fatalf("queued = %d; the future job must wait for its time", len(queued))
		}
	})

	t.Run("failing jobs park, then die at budget across sweeps", func(t *testing.T) {
		store := newFakeStore()
		stub := &stubCaller{err: &CallError{Handler: "h", Status: 503, Retryable: true, Err: errors.New("server 503: down")}}
		eng := newEngine(store, stub.call, &fakeComments{}, Config{Workers: 1, MaxAttempts: 2})
		// The budget lives on the row: the handler edge defaults it
		// from config, the sweep only enforces it.
		job, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "h", MaxMoves: 2}, now)
		if err != nil {
			t.Fatal(err)
		}
		eng.sweepOnce(ctx) // attempt 1 → backing_off
		if live, _ := store.List(ctx, ListFilter{Status: "backing_off"}); len(live) != 1 {
			t.Fatalf("job did not park after attempt 1: %v", live)
		}
		// Jump past the park and sweep again: attempt 2 exhausts the
		// budget of 2 → dead.
		later := now.Add(2 * time.Hour)
		due, _ := store.ClaimDue(ctx, later, 10)
		if len(due) != 1 || due[0].ID != job.ID {
			t.Fatalf("parked job did not re-fire: %v", due)
		}
		eng.processJob(ctx, due[0])
		if dead, _ := store.List(ctx, ListFilter{Status: "dead"}); len(dead) != 1 {
			t.Fatalf("job did not die at budget: %v", dead)
		}
	})
}

// pruneOnce drops only terminal history older than the horizon. Live
// rows are never pruned, however old.
func TestPruneOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -60)

	store := newFakeStore()
	eng := newEngine(store, (&stubCaller{}).call, &fakeComments{}, Config{Workers: 1, RetentionDays: 30})

	finished, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "h"}, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimDue(ctx, old, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Complete(ctx, finished.ID, old); err != nil {
		t.Fatal(err)
	}
	stuck, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "h"}, old)
	if err != nil {
		t.Fatal(err)
	}
	_ = stuck // stays queued since before the horizon — still live

	eng.pruneOnce(ctx)
	remaining, _ := store.List(ctx, ListFilter{})
	if len(remaining) != 1 || remaining[0].ID != stuck.ID {
		t.Fatalf("remaining = %v; want only the live row", remaining)
	}
}

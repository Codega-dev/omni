package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Backoff math: a permanently failing job parks out of the drain path.
// Exponential from 30s, capped at an hour — the queue drains around it
// no matter how long it keeps failing.
func TestComputeBackoff(t *testing.T) {
	cases := []struct {
		name     string
		attempts int
		want     time.Duration
	}{
		{"first retry waits base", 1, 30 * time.Second},
		{"doubles", 2, 60 * time.Second},
		{"doubles again", 3, 2 * time.Minute},
		{"fourth", 4, 4 * time.Minute},
		{"caps at an hour", 10, time.Hour},
		{"never exceeds cap", 100, time.Hour},
		{"zero attempts clamps to base", 0, 30 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComputeBackoff(tc.attempts); got != tc.want {
				t.Errorf("ComputeBackoff(%d) = %s, want %s", tc.attempts, got, tc.want)
			}
		})
	}
}

// A failing job parks out of the drain path while backing off: the drain
// is empty until its park expires, then it re-fires exactly once.
func TestFailParksOutOfDrain(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	now := time.Now().UTC()

	job, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "billing.dunning.retry", MaxMoves: 5}, now)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, err := store.ClaimDue(ctx, now, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %d, err = %v; want 1 job", len(claimed), err)
	}
	failed, err := store.Fail(ctx, job.ID, "connection refused", now)
	if err != nil {
		t.Fatalf("fail: %v", err)
	}
	if failed.Status != JobBacking {
		t.Fatalf("status = %s, want backing_off", failed.Status)
	}
	if failed.NextRunAt == nil {
		t.Fatal("backing_off job has no next_run_at")
	}
	// Parked: the drain path is empty while the backoff runs.
	if due, _ := store.ClaimDue(ctx, now.Add(time.Second), 10); len(due) != 0 {
		t.Fatalf("drain holds %d job(s) during backoff; want 0 (mci lesson)", len(due))
	}
	// Expired: re-fires exactly once.
	due, err := store.ClaimDue(ctx, failed.NextRunAt.Add(time.Second), 10)
	if err != nil || len(due) != 1 || due[0].ID != job.ID {
		t.Fatalf("re-fire = %v, err = %v; want the parked job", due, err)
	}
	if due[0].Attempts != 1 {
		t.Errorf("attempts = %d, want 1", due[0].Attempts)
	}
}

// The budget kills permanently failing jobs: attempts exhaust → dead,
// and the drain stays empty forever after.
func TestAttemptBudgetKills(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	now := time.Now().UTC()

	job, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "x", MaxMoves: 2}, now)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		now = now.Add(time.Hour)
		if _, err := store.ClaimDue(ctx, now, 10); err != nil {
			t.Fatalf("claim %d: %v", attempt, err)
		}
		var failed Job
		failed, err = store.Fail(ctx, job.ID, "boom", now)
		if err != nil {
			t.Fatalf("fail %d: %v", attempt, err)
		}
		job = failed
	}
	if job.Status != JobDead {
		t.Fatalf("status = %s, want dead after budget exhausted", job.Status)
	}
	if due, _ := store.ClaimDue(ctx, now.Add(1000*time.Hour), 10); len(due) != 0 {
		t.Fatalf("dead job re-fired %d time(s)", len(due))
	}
}

// Crash-mid-claim re-fires: a claimed row whose lease expired (orphaned
// by a crash between claim and completion) returns on the next sweep.
// A live claim (within lease) does NOT re-fire.
func TestClaimCrashRefires(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	now := time.Now().UTC()

	job, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "x"}, now)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	first, err := store.ClaimDue(ctx, now, 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("first claim = %d, err = %v", len(first), err)
	}
	// Live claim: no re-fire.
	if due, _ := store.ClaimDue(ctx, now.Add(claimLease-time.Second), 10); len(due) != 0 {
		t.Fatal("live claim re-fired within its lease")
	}
	// Crash: lease expired, nobody completed. Next sweep re-fires.
	after, err := store.ClaimDue(ctx, now.Add(claimLease+time.Second), 10)
	if err != nil || len(after) != 1 || after[0].ID != job.ID {
		t.Fatalf("post-crash claim = %v, err = %v; want the orphaned job", after, err)
	}
}

// Dedup by natural key: re-enqueueing an already-queued key is a no-op
// update (same id, attempts preserved, body converged) — never a
// duplicate. Re-enqueueing a terminal key returns the finished row and
// creates nothing, which is what terminates self-retriggering loops.
func TestEnqueueDedupByKey(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	now := time.Now().UTC()

	first, deduped, err := store.Enqueue(ctx, EnqueueParams{
		Handler: "billing.dunning.retry", Key: "inv-123",
		Body: json.RawMessage(`{"step":1}`), MaxMoves: 3,
	}, now)
	if err != nil || deduped {
		t.Fatalf("first enqueue deduped=%v err=%v; want fresh", deduped, err)
	}
	second, deduped, err := store.Enqueue(ctx, EnqueueParams{
		Handler: "billing.dunning.retry", Key: "inv-123",
		Body: json.RawMessage(`{"step":2}`), MaxMoves: 3,
	}, now)
	if err != nil || !deduped {
		t.Fatalf("second enqueue deduped=%v err=%v; want converged", deduped, err)
	}
	if second.ID != first.ID {
		t.Fatalf("dedup created %s alongside %s", second.ID, first.ID)
	}
	if string(second.Body) != `{"step":2}` {
		t.Errorf("converged body = %s, want the latest", second.Body)
	}
	if live, _ := store.List(ctx, ListFilter{Status: "queued"}); len(live) != 1 {
		t.Fatalf("%d queued rows for one key; want 1", len(live))
	}
	// Finish it, then re-enqueue the same key: terminal wins, nothing new.
	if _, err := store.ClaimDue(ctx, now, 10); err != nil {
		t.Fatalf("claim: %v", err)
	}
	done, err := store.Complete(ctx, first.ID, now)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	third, deduped, err := store.Enqueue(ctx, EnqueueParams{Handler: "billing.dunning.retry", Key: "inv-123"}, now)
	if err != nil || !deduped || third.ID != done.ID || third.Status != JobDone {
		t.Fatalf("post-completion enqueue = %+v deduped=%v err=%v; want the done row", third, deduped, err)
	}
	if live, _ := store.List(ctx, ListFilter{Status: "queued"}); len(live) != 0 {
		t.Fatal("re-enqueue after completion created dispatchable work")
	}
}

func TestValidateEnqueue(t *testing.T) {
	cases := []struct {
		name    string
		params  EnqueueParams
		wantErr string
	}{
		{"empty handler", EnqueueParams{}, "handler is required"},
		{"blank handler", EnqueueParams{Handler: "  "}, "handler is required"},
		{"non-JSON body", EnqueueParams{Handler: "h", Body: json.RawMessage("{oops")}, "body must be JSON"},
		{"negative retries", EnqueueParams{Handler: "h", MaxMoves: -1}, "retries must be >= 0"},
		{"junk ticket id", EnqueueParams{Handler: "h", TicketID: "not-a-uuid"}, "ticket_id must be a uuid"},
		{"ok minimal", EnqueueParams{Handler: "h"}, ""},
		{"ok full", EnqueueParams{Handler: "h", Body: json.RawMessage(`{}`), Key: "k", MaxMoves: 3, TicketID: "123e4567-e89b-12d3-a456-426614174000", Quiet: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateEnqueue(tc.params, defaultMaxAttempts)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want containing %q", err, tc.wantErr)
				}
			}
		})
	}
}

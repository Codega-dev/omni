package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// Dispatch classification: 502/503/504 (plus 429 and other 5xx) → retry
// with backoff; 4xx handler errors → dead-letter, never infinite retry.
// A 4xx means the target understood the call and refused it.
func TestRetryableStatus(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{400, false}, {401, false}, {403, false}, {404, false}, {422, false},
		{429, true},
		{500, true}, {502, true}, {503, true}, {504, true}, {599, true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d", tc.status), func(t *testing.T) {
			if got := retryableStatus(tc.status); got != tc.want {
				t.Errorf("retryableStatus(%d) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

// stubCaller is a fake target handler: scripted outcome per call, with
// the request envelope captured for assertion.
type stubCaller struct {
	calls []json.RawMessage
	err   error
}

func (s *stubCaller) call(_ context.Context, _ string, body, _ any) error {
	raw, _ := json.Marshal(body)
	s.calls = append(s.calls, raw)
	return s.err
}

func (s *stubCaller) lastEnvelope(t *testing.T) envelope {
	t.Helper()
	if len(s.calls) == 0 {
		t.Fatal("no calls captured")
	}
	var env envelope
	if err := json.Unmarshal(s.calls[len(s.calls)-1], &env); err != nil {
		t.Fatalf("envelope decode: %v", err)
	}
	return env
}

// Every invocation carries its idempotency key in the body; targets use
// the SDK Deduper exactly as event handlers do.
func TestDispatchEnvelope(t *testing.T) {
	t.Run("explicit key travels", func(t *testing.T) {
		stub := &stubCaller{}
		job := Job{ID: "job-1", Handler: "billing.dunning.retry", Key: "inv-123", Attempts: 2, Body: json.RawMessage(`{"a":1}`)}
		if err := dispatchJob(context.Background(), stub.call, job); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		env := stub.lastEnvelope(t)
		if env.IdempotencyKey != "inv-123" {
			t.Errorf("idempotency_key = %q, want inv-123", env.IdempotencyKey)
		}
		if env.JobID != "job-1" || env.Attempt != 3 || env.Handler != "billing.dunning.retry" {
			t.Errorf("envelope = %+v; want job/job-1 attempt 3", env)
		}
	})

	t.Run("unkeyed jobs get a stable per-job key", func(t *testing.T) {
		stub := &stubCaller{}
		job := Job{ID: "job-9", Handler: "h", Attempts: 1}
		if err := dispatchJob(context.Background(), stub.call, job); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		env := stub.lastEnvelope(t)
		if env.IdempotencyKey != "relay-job-job-9" {
			t.Errorf("idempotency_key = %q, want relay-job-job-9", env.IdempotencyKey)
		}
	})
}

// The fake target asserts the full contract: the envelope carries the
// idempotency key, and the server-vouched identity arrives as kind=plugin
// (never from the request body).
func TestHandlerEnvelopeIdentity(t *testing.T) {
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		Kind: "plugin", UserID: "plugin-relay@localhost",
	})
	var gotKey, gotKind string
	fn := plugin.HandleFunc(func(ctx context.Context, body []byte) ([]byte, error) {
		var env envelope
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, err
		}
		gotKey = env.IdempotencyKey
		if id, ok := plugin.IdentityFromContext(ctx); ok {
			gotKind = id.Kind
		}
		return json.Marshal(map[string]any{"ok": true})
	})
	env := envelope{JobID: "j", IdempotencyKey: "k-1", Handler: "h", Body: json.RawMessage(`{}`), Attempt: 1}
	raw, _ := json.Marshal(env)
	if _, err := fn(ctx, raw); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if gotKey != "k-1" {
		t.Errorf("idempotency key = %q, want k-1", gotKey)
	}
	if gotKind != "plugin" {
		t.Errorf("identity kind = %q, want plugin", gotKind)
	}
}

// End-to-end through the engine: retryable failures back off with a
// next-retry time, handler errors dead-letter at once even with budget
// left, and success completes.
func TestProcessJobClassification(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	newSetup := func() (*fakeStore, *fakeComments, *engine) {
		store := newFakeStore()
		comments := &fakeComments{}
		eng := newEngine(store, nil, comments, Config{Workers: 2, MaxAttempts: 3})
		return store, comments, eng
	}

	t.Run("503 retries with backoff", func(t *testing.T) {
		store, _, eng := newSetup()
		job, _, _ := store.Enqueue(ctx, EnqueueParams{Handler: "h", MaxMoves: 3}, now)
		claimed, _ := store.ClaimDue(ctx, now, 1)
		eng.call = (&stubCaller{err: &CallError{Handler: "h", Status: 503, Retryable: true, Err: fmt.Errorf("server 503: down")}}).call
		eng.processJob(ctx, claimed[0])
		after, _ := store.List(ctx, ListFilter{})
		var cur Job
		for _, j := range after {
			if j.ID == job.ID {
				cur = j
			}
		}
		if cur.Status != JobBacking || cur.NextRunAt == nil {
			t.Fatalf("status = %s next=%v; want backing_off with a retry time", cur.Status, cur.NextRunAt)
		}
	})

	t.Run("400 dead-letters despite budget", func(t *testing.T) {
		store, _, eng := newSetup()
		job, _, _ := store.Enqueue(ctx, EnqueueParams{Handler: "h", MaxMoves: 5}, now)
		claimed, _ := store.ClaimDue(ctx, now, 1)
		eng.call = (&stubCaller{err: &CallError{Handler: "h", Status: 400, Err: fmt.Errorf("server 400: bad args")}}).call
		eng.processJob(ctx, claimed[0])
		after, _ := store.List(ctx, ListFilter{})
		var cur Job
		for _, j := range after {
			if j.ID == job.ID {
				cur = j
			}
		}
		if cur.Status != JobDead {
			t.Fatalf("status = %s, want dead (never infinite retry)", cur.Status)
		}
		if cur.Attempts != 0 {
			t.Errorf("attempts = %d; a dead-lettered job spends no budget", cur.Attempts)
		}
	})

	t.Run("transport failure retries", func(t *testing.T) {
		store, _, eng := newSetup()
		job, _, _ := store.Enqueue(ctx, EnqueueParams{Handler: "h", MaxMoves: 5}, now)
		claimed, _ := store.ClaimDue(ctx, now, 1)
		eng.call = (&stubCaller{err: &CallError{Handler: "h", Retryable: true, Err: fmt.Errorf("connection refused")}}).call
		eng.processJob(ctx, claimed[0])
		after, _ := store.List(ctx, ListFilter{})
		for _, j := range after {
			if j.ID == job.ID && j.Status != JobBacking {
				t.Fatalf("status = %s, want backing_off", j.Status)
			}
		}
	})

	t.Run("success completes", func(t *testing.T) {
		store, _, eng := newSetup()
		job, _, _ := store.Enqueue(ctx, EnqueueParams{Handler: "h", MaxMoves: 5}, now)
		claimed, _ := store.ClaimDue(ctx, now, 1)
		eng.call = (&stubCaller{}).call
		eng.processJob(ctx, claimed[0])
		after, _ := store.List(ctx, ListFilter{})
		for _, j := range after {
			if j.ID == job.ID && j.Status != JobDone {
				t.Fatalf("status = %s, want done", j.Status)
			}
		}
	})
}

// Cycle termination: a handler that re-enqueues itself must terminate at
// budget. Machinery, not the graph: idempotency keys converge the
// re-enqueue onto the finished row (no new work), and attempt budgets
// kill the retry loop loudly.
func TestSelfReenqueueTerminates(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	now := time.Now().UTC()

	t.Run("same-key re-enqueue after success creates no work", func(t *testing.T) {
		dispatches := 0
		call := func(_ context.Context, _ string, body, _ any) error {
			dispatches++
			// The handler does its step, then chains by re-enqueueing
			// itself with the same key.
			_, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "sweep", Key: "nightly"}, now)
			return err
		}
		eng := newEngine(store, call, &fakeComments{}, Config{Workers: 1, MaxAttempts: 3})

		if _, _, err := store.Enqueue(ctx, EnqueueParams{Handler: "sweep", Key: "nightly"}, now); err != nil {
			t.Fatal(err)
		}
		// Run the sweep until the drain is empty, bounded loudly.
		for i := 0; i < 10; i++ {
			due, _ := store.ClaimDue(ctx, now.Add(time.Duration(i)*time.Hour), 10)
			if len(due) == 0 {
				break
			}
			for _, j := range due {
				eng.processJob(ctx, j)
			}
			now = now.Add(time.Hour)
		}
		if dispatches != 1 {
			t.Fatalf("dispatches = %d, want exactly 1: the loop did not terminate", dispatches)
		}
		if live, _ := store.List(ctx, ListFilter{Status: "queued"}); len(live) != 0 {
			t.Fatal("queued work remains after the self-re-enqueueing run")
		}
	})

	t.Run("always-failing handler dies at budget", func(t *testing.T) {
		dispatches := 0
		call := func(_ context.Context, _ string, _, _ any) error {
			dispatches++
			return &CallError{Handler: "flaky", Status: http.StatusBadGateway, Retryable: true, Err: errors.New("down")}
		}
		_ = call
		store2 := newFakeStore()
		eng := newEngine(store2, call, &fakeComments{}, Config{Workers: 1, MaxAttempts: 3})
		job, _, err := store2.Enqueue(ctx, EnqueueParams{Handler: "flaky", MaxMoves: 3}, now)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			due, _ := store2.ClaimDue(ctx, now, 10)
			if len(due) == 0 {
				now = now.Add(2 * time.Hour) // jump past the backoff park
				due, _ = store2.ClaimDue(ctx, now, 10)
				if len(due) == 0 {
					break
				}
			}
			for _, j := range due {
				eng.processJob(ctx, j)
			}
		}
		if dispatches != 3 {
			t.Fatalf("dispatches = %d, want 3 (the budget), then dead", dispatches)
		}
		after, _ := store2.List(ctx, ListFilter{})
		for _, j := range after {
			if j.ID == job.ID && j.Status != JobDead {
				t.Fatalf("status = %s, want dead", j.Status)
			}
		}
	})
}

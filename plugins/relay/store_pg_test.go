package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const testPGAdminDSN = "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"

// openTestPGStore creates a scratch database, runs openPGStore on it, and
// drops it on cleanup. It skips when Postgres is absent or the database
// cannot be created.
func openTestPGStore(t *testing.T) *pgStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, testPGAdminDSN)
	if err != nil {
		t.Skipf("no Postgres at %s: %v", testPGAdminDSN, err)
	}
	defer admin.Close(ctx)

	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "omni_relay_test_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Skipf("cannot create scratch database: %v", err)
	}
	u, err := url.Parse(testPGAdminDSN)
	if err != nil {
		dropTestPGDatabase(name)
		t.Fatalf("parse admin DSN: %v", err)
	}
	u.Path = "/" + name
	dsn := u.String()

	octx, ocancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer ocancel()
	store, err := openPGStore(octx, dsn)
	if err != nil {
		dropTestPGDatabase(name)
		t.Fatalf("openPGStore scratch database: %v", err)
	}
	t.Cleanup(func() {
		store.Close()
		dropTestPGDatabase(name)
	})
	return store
}

func dropTestPGDatabase(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, testPGAdminDSN)
	if err != nil {
		return
	}
	defer c.Close(ctx)
	_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}

func testCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func mustEnqueue(t *testing.T, s *pgStore, p EnqueueParams, now time.Time) Job {
	t.Helper()
	if len(p.Body) == 0 {
		p.Body = json.RawMessage(`{}`)
	}
	ctx, cancel := testCtx()
	defer cancel()
	j, _, err := s.Enqueue(ctx, p, now)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	return j
}

// normJSON canonicalizes a JSON document so Postgres' whitespace
// normalization does not fail string comparisons.
func normJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("invalid JSON %q: %v", string(raw), err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(b)
}

func TestPGStore_ClaimDue(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()

	dueQueued := mustEnqueue(t, s, EnqueueParams{Handler: "h", Body: json.RawMessage(`{"q":1}`), RunAt: now.Add(-2 * time.Minute)}, now)
	_ = mustEnqueue(t, s, EnqueueParams{Handler: "h", RunAt: now.Add(time.Hour)}, now)

	backingDueBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	backingFutureBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	claimedExpiredBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	claimedFreshBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)

	ctx, cancel := testCtx()
	defer cancel()

	backingDue, err := s.Fail(ctx, backingDueBase.ID, "boom", now.Add(-10*time.Minute))
	if err != nil {
		t.Fatalf("Fail backingDue: %v", err)
	}
	if backingDue.Status != JobBacking || backingDue.NextRunAt == nil {
		t.Fatalf("backingDue setup: status=%s next=%v", backingDue.Status, backingDue.NextRunAt)
	}
	backingFuture, err := s.Fail(ctx, backingFutureBase.ID, "boom", now)
	if err != nil {
		t.Fatalf("Fail backingFuture: %v", err)
	}
	if backingFuture.NextRunAt == nil || !backingFuture.NextRunAt.After(now) {
		t.Fatalf("backingFuture setup: next=%v", backingFuture.NextRunAt)
	}

	expiredAt := now.Add(-claimLease).Add(-time.Minute)
	if _, err := s.pool.Exec(ctx, `UPDATE relay_jobs SET status = 'claimed', updated_at = $2 WHERE id = $1::uuid`,
		claimedExpiredBase.ID, expiredAt); err != nil {
		t.Fatalf("setup claimedExpired: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE relay_jobs SET status = 'claimed', updated_at = $2 WHERE id = $1::uuid`,
		claimedFreshBase.ID, now); err != nil {
		t.Fatalf("setup claimedFresh: %v", err)
	}

	got, err := s.ClaimDue(ctx, now, 10)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	want := map[string]bool{dueQueued.ID: true, backingDue.ID: true, claimedExpiredBase.ID: true}
	if len(got) != len(want) {
		ids := make([]string, 0, len(got))
		for _, j := range got {
			ids = append(ids, j.ID)
		}
		t.Fatalf("ClaimDue returned %d jobs, want %d: %v", len(got), len(want), ids)
	}
	for _, j := range got {
		if !want[j.ID] {
			t.Fatalf("ClaimDue returned unexpected job %s", j.ID)
		}
		if j.Status != JobClaimed {
			t.Fatalf("job %s: status=%s, want claimed", j.ID, j.Status)
		}
		if j.ID == "" || j.Handler == "" || j.CreatedAt.IsZero() || j.UpdatedAt.IsZero() {
			t.Fatalf("job %s: fields not scanned: %+v", j.ID, j)
		}
		if len(j.Body) == 0 || !json.Valid(j.Body) {
			t.Fatalf("job %s: body not scanned: %q", j.ID, string(j.Body))
		}
	}

	again, err := s.ClaimDue(ctx, now, 10)
	if err != nil {
		t.Fatalf("second ClaimDue: %v", err)
	}
	for _, j := range again {
		if want[j.ID] {
			t.Fatalf("second ClaimDue re-claimed fresh claim %s", j.ID)
		}
	}
	if len(again) != 0 {
		t.Fatalf("second ClaimDue at same instant returned %d jobs, want 0", len(again))
	}
}

func TestPGStore_EnqueueIdempotency(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()
	ctx, cancel := testCtx()
	defer cancel()

	first, dedup, err := s.Enqueue(ctx, EnqueueParams{
		Handler: "h1", Body: json.RawMessage(`{"a":1}`), Key: "k1",
		TicketID: "123e4567-e89b-12d3-a456-426614174000", Quiet: true,
	}, now)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if dedup {
		t.Fatalf("first Enqueue reported dedup")
	}
	if first.ID == "" || first.Status != JobQueued || first.Key != "k1" || first.MaxMoves != defaultMaxAttempts {
		t.Fatalf("first Enqueue row: %+v", first)
	}
	if first.TicketID != "123e4567-e89b-12d3-a456-426614174000" || !first.Quiet {
		t.Fatalf("first Enqueue ticket/quiet not scanned: %+v", first)
	}

	second, dedup, err := s.Enqueue(ctx, EnqueueParams{
		Handler: "h1", Body: json.RawMessage(`{"a":2}`), Key: "k1",
		RunAt: now.Add(-time.Minute),
	}, now)
	if err != nil {
		t.Fatalf("re-Enqueue: %v", err)
	}
	if !dedup || second.ID != first.ID {
		t.Fatalf("re-Enqueue: dedup=%v id=%s want %s", dedup, second.ID, first.ID)
	}
	if normJSON(t, second.Body) != normJSON(t, json.RawMessage(`{"a":2}`)) {
		t.Fatalf("re-Enqueue did not converge body: %s", string(second.Body))
	}

	claimed, err := s.ClaimDue(ctx, now, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != first.ID {
		t.Fatalf("ClaimDue for complete setup: %v %+v", err, claimed)
	}
	done, err := s.Complete(ctx, first.ID, now)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if done.Status != JobDone {
		t.Fatalf("Complete status=%s", done.Status)
	}

	third, dedup, err := s.Enqueue(ctx, EnqueueParams{Handler: "h1", Key: "k1"}, now)
	if err != nil {
		t.Fatalf("Enqueue terminal key: %v", err)
	}
	if !dedup || third.ID != first.ID || third.Status != JobDone {
		t.Fatalf("terminal re-Enqueue: dedup=%v %+v", dedup, third)
	}
	listed, err := s.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	n := 0
	for _, j := range listed {
		if j.Key == "k1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("key k1 has %d rows, want 1", n)
	}
}

func TestPGStore_CancelList(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()
	ctx, cancel := testCtx()
	defer cancel()

	a := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	b := mustEnqueue(t, s, EnqueueParams{Handler: "special", Key: "cancel-key"}, now)
	_ = mustEnqueue(t, s, EnqueueParams{Handler: "special"}, now)

	ok, err := s.Cancel(ctx, a.ID)
	if err != nil || !ok {
		t.Fatalf("Cancel by id: ok=%v err=%v", ok, err)
	}
	ok, err = s.Cancel(ctx, a.ID)
	if err != nil || ok {
		t.Fatalf("Cancel terminal: ok=%v err=%v", ok, err)
	}
	ok, err = s.Cancel(ctx, "cancel-key")
	if err != nil || !ok {
		t.Fatalf("Cancel by key: ok=%v err=%v", ok, err)
	}
	ok, err = s.Cancel(ctx, "does-not-exist")
	if err != nil || ok {
		t.Fatalf("Cancel unknown: ok=%v err=%v", ok, err)
	}

	cancelled, err := s.List(ctx, ListFilter{Status: string(JobCancelled)})
	if err != nil {
		t.Fatalf("List cancelled: %v", err)
	}
	if len(cancelled) != 2 {
		t.Fatalf("cancelled count=%d, want 2", len(cancelled))
	}
	byHandler, err := s.List(ctx, ListFilter{Handler: "special"})
	if err != nil {
		t.Fatalf("List handler: %v", err)
	}
	if len(byHandler) != 2 {
		t.Fatalf("handler=special count=%d, want 2", len(byHandler))
	}
	foundB := false
	for _, j := range byHandler {
		if j.ID == b.ID {
			foundB = true
		}
		if j.Handler == "" || j.CreatedAt.IsZero() {
			t.Fatalf("List row not scanned: %+v", j)
		}
	}
	if !foundB {
		t.Fatalf("List handler missing job %s", b.ID)
	}
	limited, err := s.List(ctx, ListFilter{Limit: 1})
	if err != nil || len(limited) != 1 {
		t.Fatalf("List limit: %v %+v", err, limited)
	}
}

func TestPGStore_CompleteFailKill(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()
	ctx, cancel := testCtx()
	defer cancel()

	due := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now.Add(-time.Minute))
	claimed, err := s.ClaimDue(ctx, now, 10)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != due.ID || claimed[0].Status != JobClaimed {
		t.Fatalf("ClaimDue row: %+v", claimed)
	}
	done, err := s.Complete(ctx, due.ID, now)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if done.Status != JobDone || done.ID != due.ID {
		t.Fatalf("Complete row: %+v", done)
	}
	if _, err := s.Complete(ctx, due.ID, now); err == nil {
		t.Fatalf("second Complete succeeded, want error")
	}

	backoffBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	failed, err := s.Fail(ctx, backoffBase.ID, "boom", now)
	if err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if failed.Status != JobBacking || failed.Attempts != 1 || failed.NextRunAt == nil || failed.LastError != "boom" {
		t.Fatalf("Fail row: %+v next=%v", failed, failed.NextRunAt)
	}

	doomedBase := mustEnqueue(t, s, EnqueueParams{Handler: "h", MaxMoves: 1}, now)
	doomed, err := s.Fail(ctx, doomedBase.ID, "boom", now)
	if err != nil {
		t.Fatalf("Fail exhausted: %v", err)
	}
	if doomed.Status != JobDead || doomed.NextRunAt != nil {
		t.Fatalf("Fail exhausted row: %+v", doomed)
	}

	killBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)
	killed, err := s.Kill(ctx, killBase.ID, "4xx refused", now)
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if killed.Status != JobDead || killed.LastError != "4xx refused" || killed.NextRunAt != nil {
		t.Fatalf("Kill row: %+v", killed)
	}
	if _, err := s.Kill(ctx, killBase.ID, "again", now); err == nil {
		t.Fatalf("Kill terminal succeeded, want error")
	}
	if _, err := s.Fail(ctx, "00000000-0000-0000-0000-000000000000", "boom", now); err == nil {
		t.Fatalf("Fail unknown succeeded, want error")
	}
}

func TestPGStore_Schedules(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()
	ctx, cancel := testCtx()
	defer cancel()

	created, err := s.UpsertSchedule(ctx, Schedule{
		Name: "nightly", Handler: "h", Body: json.RawMessage(`{"n":1}`),
		Cron: "* * * * *", Enabled: true,
	}, now)
	if err != nil {
		t.Fatalf("UpsertSchedule: %v", err)
	}
	if created.Name != "nightly" || created.Handler != "h" || created.Origin != OriginAPI || !created.Enabled {
		t.Fatalf("UpsertSchedule row: %+v", created)
	}

	got, found, err := s.GetSchedule(ctx, "nightly")
	if err != nil || !found || got.Handler != "h" || normJSON(t, got.Body) != normJSON(t, json.RawMessage(`{"n":1}`)) {
		t.Fatalf("GetSchedule: found=%v err=%v %+v", found, err, got)
	}
	if _, found, err := s.GetSchedule(ctx, "missing"); err != nil || found {
		t.Fatalf("GetSchedule missing: found=%v err=%v", found, err)
	}

	firedAt := now.Add(time.Minute).Truncate(time.Millisecond)
	nextFire := now.Add(2 * time.Minute).Truncate(time.Millisecond)
	if err := s.RecordScheduleFire(ctx, "nightly", firedAt, nextFire); err != nil {
		t.Fatalf("RecordScheduleFire: %v", err)
	}
	fired, found, err := s.GetSchedule(ctx, "nightly")
	if err != nil || !found || fired.LastFired == nil || !fired.LastFired.Equal(firedAt) {
		t.Fatalf("after fire: found=%v err=%v %+v", found, err, fired)
	}
	if fired.NextFire == nil || !fired.NextFire.Equal(nextFire) {
		t.Fatalf("after fire next: %+v", fired)
	}

	updated, err := s.UpsertSchedule(ctx, Schedule{
		Name: "nightly", Handler: "h2", Body: json.RawMessage(`{}`),
		Cron: "* * * * *", Enabled: false,
	}, now)
	if err != nil {
		t.Fatalf("UpsertSchedule converge: %v", err)
	}
	if updated.Handler != "h2" || updated.Enabled {
		t.Fatalf("converge row: %+v", updated)
	}
	kept, _, _ := s.GetSchedule(ctx, "nightly")
	if kept.LastFired == nil || !kept.LastFired.Equal(firedAt) {
		t.Fatalf("converge dropped last_fired_at: %+v", kept)
	}

	explicit := now.Add(3 * time.Minute).Truncate(time.Millisecond)
	if _, err := s.UpsertSchedule(ctx, Schedule{
		Name: "nightly", Handler: "h2", Body: json.RawMessage(`{}`),
		Cron: "* * * * *", LastFired: &explicit,
	}, now); err != nil {
		t.Fatalf("UpsertSchedule explicit fire: %v", err)
	}
	overwritten, _, _ := s.GetSchedule(ctx, "nightly")
	if overwritten.LastFired == nil || !overwritten.LastFired.Equal(explicit) {
		t.Fatalf("explicit last_fired_at not stored: %+v", overwritten)
	}

	if _, err := s.UpsertSchedule(ctx, Schedule{
		Name: "aaa", Handler: "h", Body: json.RawMessage(`{}`), Cron: "* * * * *",
	}, now); err != nil {
		t.Fatalf("UpsertSchedule aaa: %v", err)
	}
	all, err := s.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(all) != 2 || all[0].Name != "aaa" || all[1].Name != "nightly" {
		t.Fatalf("ListSchedules order: %+v", all)
	}

	ok, err := s.DeleteSchedule(ctx, "aaa")
	if err != nil || !ok {
		t.Fatalf("DeleteSchedule: ok=%v err=%v", ok, err)
	}
	ok, err = s.DeleteSchedule(ctx, "aaa")
	if err != nil || ok {
		t.Fatalf("DeleteSchedule again: ok=%v err=%v", ok, err)
	}
	if _, found, _ := s.GetSchedule(ctx, "aaa"); found {
		t.Fatalf("deleted schedule still found")
	}
}

func TestPGStore_Prune(t *testing.T) {
	s := openTestPGStore(t)
	now := time.Now().UTC()
	ctx, cancel := testCtx()
	defer cancel()

	old := now.Add(-48 * time.Hour)
	horizon := now.Add(-24 * time.Hour)

	doneBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, old)
	claimed, err := s.ClaimDue(ctx, old, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimDue setup: %v %+v", err, claimed)
	}
	if _, err := s.Complete(ctx, doneBase.ID, old); err != nil {
		t.Fatalf("Complete setup: %v", err)
	}

	deadBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, old)
	if _, err := s.Kill(ctx, deadBase.ID, "refused", old); err != nil {
		t.Fatalf("Kill setup: %v", err)
	}

	cancelBase := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, old)
	if _, err := s.pool.Exec(ctx, `UPDATE relay_jobs SET status = 'cancelled', updated_at = $2 WHERE id = $1::uuid`,
		cancelBase.ID, old); err != nil {
		t.Fatalf("setup cancelled: %v", err)
	}

	live := mustEnqueue(t, s, EnqueueParams{Handler: "h"}, now)

	n, err := s.Prune(ctx, horizon)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n != 3 {
		t.Fatalf("Prune deleted %d, want 3", n)
	}
	remaining, err := s.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("List after prune: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != live.ID {
		t.Fatalf("remaining after prune: %+v", remaining)
	}

	n, err = s.Prune(ctx, old.Add(-time.Hour))
	if err != nil || n != 0 {
		t.Fatalf("Prune nothing: n=%d err=%v", n, err)
	}
}

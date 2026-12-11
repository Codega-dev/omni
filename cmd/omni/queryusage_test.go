package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/ratelimit"
)

type fakeUsageRow struct {
	user         string
	group        string
	minute       time.Time
	requests     int
	queryMS      int64
	pluginWaitMS int64
}

type fakeUsageDB struct {
	mu    sync.Mutex
	rows  []fakeUsageRow
	calls int
	err   error
}

func testUsageLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	default:
		return 0
	}
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	default:
		return 0
	}
}

func (f *fakeUsageDB) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return pgconn.CommandTag{}, f.err
	}
	f.rows = append(f.rows, fakeUsageRow{
		user:         args[0].(string),
		group:        args[1].(string),
		minute:       args[2].(time.Time),
		requests:     toInt(args[3]),
		queryMS:      toInt64(args[4]),
		pluginWaitMS: toInt64(args[5]),
	})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (f *fakeUsageDB) snapshot() []fakeUsageRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeUsageRow(nil), f.rows...)
}

func findRow(rows []fakeUsageRow, user string, minute time.Time) *fakeUsageRow {
	for i := range rows {
		if rows[i].user == user && rows[i].minute.Equal(minute) {
			return &rows[i]
		}
	}
	return nil
}

func TestUsageLedgerSumsPerUserGroupMinute(t *testing.T) {
	clk := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	db := &fakeUsageDB{}
	l := newUsageLedger(db, func() time.Time { return clk }, testUsageLogger())
	ctx := context.Background()

	l.Add("u", "g", 100*time.Millisecond, 20*time.Millisecond)
	l.Add("u", "g", 200*time.Millisecond, 30*time.Millisecond)
	l.Add("u", "g", 300*time.Millisecond, 50*time.Millisecond)
	clk = time.Date(2026, 3, 4, 12, 1, 30, 0, time.UTC)
	l.Add("u", "g", 400*time.Millisecond, 60*time.Millisecond)
	clk = time.Date(2026, 3, 4, 12, 2, 1, 0, time.UTC)

	if err := l.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	rows := db.snapshot()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	m0 := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	m1 := time.Date(2026, 3, 4, 12, 1, 0, 0, time.UTC)
	r0 := findRow(rows, "u", m0)
	if r0 == nil {
		t.Fatalf("no row for minute %v", m0)
	}
	if r0.requests != 3 || r0.queryMS != 600 || r0.pluginWaitMS != 100 || r0.group != "g" {
		t.Errorf("first minute row = %+v, want requests=3 query=600 wait=100 group=g", *r0)
	}
	r1 := findRow(rows, "u", m1)
	if r1 == nil {
		t.Fatalf("no row for minute %v", m1)
	}
	if r1.requests != 1 || r1.queryMS != 400 || r1.pluginWaitMS != 60 {
		t.Errorf("second minute row = %+v, want requests=1 query=400 wait=60", *r1)
	}

	calls := db.calls
	if err := l.Flush(ctx); err != nil {
		t.Fatalf("second Flush: %v", err)
	}
	if db.calls != calls {
		t.Errorf("second Flush made %d inserts, want 0", db.calls-calls)
	}
	if got := len(db.snapshot()); got != 2 {
		t.Errorf("rows after second Flush = %d, want 2", got)
	}
}

func TestUsageLedgerFlushWritesClosedMinutesOnly(t *testing.T) {
	clk := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	db := &fakeUsageDB{}
	l := newUsageLedger(db, func() time.Time { return clk }, testUsageLogger())
	ctx := context.Background()

	l.Add("u", "g", 100*time.Millisecond, 10*time.Millisecond)
	if err := l.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := len(db.snapshot()); got != 0 {
		t.Fatalf("Flush in the current minute wrote %d rows, want 0", got)
	}
	clk = time.Date(2026, 3, 4, 12, 1, 1, 0, time.UTC)
	if err := l.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := len(db.snapshot()); got != 1 {
		t.Fatalf("rows after the minute closed = %d, want 1", got)
	}
}

func TestUsageLedgerKeepsSumWhenInsertFails(t *testing.T) {
	clk := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	db := &fakeUsageDB{}
	l := newUsageLedger(db, func() time.Time { return clk }, testUsageLogger())
	ctx := context.Background()

	l.Add("u", "g", 100*time.Millisecond, 10*time.Millisecond)
	clk = time.Date(2026, 3, 4, 12, 1, 1, 0, time.UTC)
	db.err = errors.New("boom")
	if err := l.Flush(ctx); err == nil {
		t.Fatal("Flush with a failing insert should return an error")
	}
	if got := len(db.snapshot()); got != 0 {
		t.Fatalf("failed Flush wrote %d rows, want 0", got)
	}
	db.err = nil
	if err := l.Flush(ctx); err != nil {
		t.Fatalf("retry Flush: %v", err)
	}
	rows := db.snapshot()
	if len(rows) != 1 {
		t.Fatalf("rows after retry = %d, want 1", len(rows))
	}
	if rows[0].requests != 1 || rows[0].queryMS != 100 || rows[0].pluginWaitMS != 10 {
		t.Errorf("row = %+v, want requests=1 query=100 wait=10", rows[0])
	}

	// A sum older than an hour that still cannot be written is dropped.
	clk2 := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	db2 := &fakeUsageDB{}
	l2 := newUsageLedger(db2, func() time.Time { return clk2 }, testUsageLogger())
	l2.Add("old", "g", 100*time.Millisecond, 10*time.Millisecond)
	clk2 = clk2.Add(2 * time.Hour)
	db2.err = errors.New("still down")
	if err := l2.Flush(ctx); err == nil {
		t.Fatal("Flush of an old sum should return the write error")
	}
	db2.err = nil
	if err := l2.Flush(ctx); err != nil {
		t.Fatalf("Flush after drop: %v", err)
	}
	if got := len(db2.snapshot()); got != 0 {
		t.Errorf("old sum should have been dropped, got %d rows", got)
	}
}

func TestUsageLedgerEmptyGroupIsNull(t *testing.T) {
	clk := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	db := &fakeUsageDB{}
	l := newUsageLedger(db, func() time.Time { return clk }, testUsageLogger())

	l.Add("u", "", 100*time.Millisecond, 10*time.Millisecond)
	clk = time.Date(2026, 3, 4, 12, 1, 1, 0, time.UTC)
	if err := l.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	rows := db.snapshot()
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].group != "" {
		t.Errorf("group argument = %q, want %q (the SQL turns it into null)", rows[0].group, "")
	}
}

func TestRateLimitRecordsUsage(t *testing.T) {
	clk := time.Date(2026, 3, 4, 12, 0, 10, 0, time.UTC)
	now := func() time.Time { return clk }
	db := &limitsDB{
		userPlan:  map[string]string{"u": "", "svc": "pu"},
		members:   map[string][]string{"u": {"g"}},
		groupPlan: map[string]string{"g": "gp"},
		plans: map[string]planRow{
			"gp": {i64(100000), i64(100000)},
			"pu": {i64(-1), nil},
		},
	}
	usage := &fakeUsageDB{}
	ledger := newUsageLedger(usage, now, testUsageLogger())
	limiter := newRateLimiter(db, now, ledger)
	handler := limiter.middleware(0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk = clk.Add(3 * time.Second)
		ratelimit.Exclude(r.Context(), 2*time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	do := func(user string) {
		req := httptest.NewRequest("POST", "/query", nil)
		if user != "" {
			req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: user}))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request as %q = %d, want 200", user, rec.Code)
		}
	}

	do("u")
	do("svc")
	do("")

	clk = time.Date(2026, 3, 4, 12, 1, 1, 0, time.UTC)
	if err := ledger.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	rows := usage.snapshot()
	if len(rows) != 2 {
		t.Fatalf("rows = %d (%+v), want 2 (u and svc; anonymous is not recorded)", len(rows), rows)
	}
	minute := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	ru := findRow(rows, "u", minute)
	if ru == nil {
		t.Fatalf("no usage row for u in %+v", rows)
	}
	if ru.requests != 1 || ru.queryMS != 1000 || ru.pluginWaitMS != 2000 || ru.group != "g" {
		t.Errorf("u row = %+v, want requests=1 query=1000 wait=2000 group=g", *ru)
	}
	rs := findRow(rows, "svc", minute)
	if rs == nil {
		t.Fatalf("no usage row for svc in %+v (unlimited callers are recorded too)", rows)
	}
	if rs.requests != 1 || rs.queryMS != 1000 || rs.pluginWaitMS != 2000 {
		t.Errorf("svc row = %+v, want requests=1 query=1000 wait=2000", *rs)
	}
}

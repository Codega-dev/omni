// The query-time ledger records billable query time per user, billing group
// and minute. The rate limiter keeps its budgets in memory and forgets them;
// what the owner bills has to be written down, but one row per request would
// be far too many rows — so the ledger sums in memory and writes one row per
// (user, group, minute) after the minute ends.
//
// Loss bound: the server has no graceful shutdown, so a stop loses at most
// the minute in progress and one tick.
package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// usageDB is the slice of pgxpool.Pool the ledger needs; tests substitute a
// fake.
type usageDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// usageKey names one in-memory sum: the user, the billing group ("" = none)
// and the UTC minute the requests finished in.
type usageKey struct {
	user   string
	group  string
	minute time.Time
}

// usageSum is the running total for one key.
type usageSum struct {
	requests     int
	queryMS      int64
	pluginWaitMS int64
}

// usageLedger sums charged query time in memory per user, billing group and
// UTC minute, and flushes finished minutes to the queryusage table. It is
// safe for concurrent use.
type usageLedger struct {
	db  usageDB
	now func() time.Time
	log *slog.Logger

	mu   sync.Mutex
	sums map[usageKey]*usageSum
}

// newUsageLedger builds a ledger over db. now is the clock (UTC minutes are
// derived from it); log reports dropped sums.
func newUsageLedger(db usageDB, now func() time.Time, log *slog.Logger) *usageLedger {
	if log == nil {
		log = slog.Default()
	}
	return &usageLedger{db: db, now: now, log: log, sums: map[usageKey]*usageSum{}}
}

// durationMS rounds d to the nearest millisecond, clamping negatives to 0.
func durationMS(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + 500*time.Microsecond) / time.Millisecond)
}

// Add adds one request to the in-memory sum for the key (user, group, the
// current UTC minute): requests + 1, the two durations in milliseconds
// rounded to the nearest. An empty userID is ignored. It only touches memory,
// never the database.
func (l *usageLedger) Add(userID, groupID string, charged, pluginWait time.Duration) {
	if userID == "" {
		return
	}
	minute := l.now().UTC().Truncate(time.Minute)
	qms := durationMS(charged)
	wms := durationMS(pluginWait)
	l.mu.Lock()
	defer l.mu.Unlock()
	k := usageKey{user: userID, group: groupID, minute: minute}
	s := l.sums[k]
	if s == nil {
		s = &usageSum{}
		l.sums[k] = s
	}
	s.requests++
	s.queryMS += qms
	s.pluginWaitMS += wms
}

// usageInsert is the single row Flush writes per finished minute.
const usageInsert = `INSERT INTO queryusage (user_id, group_id, minute, requests, query_ms, plugin_wait_ms) VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6)`

// Flush writes one row per sum whose minute is before the current minute and
// removes each sum only after its insert succeeds. A failed insert keeps the
// sum for the next Flush and is returned after the rest were tried. A sum
// older than one hour that still cannot be written is dropped, and the number
// dropped is logged.
func (l *usageLedger) Flush(ctx context.Context) error {
	current := l.now().UTC().Truncate(time.Minute)
	type pending struct {
		key usageKey
		sum usageSum
	}
	var work []pending
	l.mu.Lock()
	for k, s := range l.sums {
		if k.minute.Before(current) {
			work = append(work, pending{key: k, sum: *s})
		}
	}
	l.mu.Unlock()

	var errs []error
	dropped := 0
	for _, p := range work {
		_, err := l.db.Exec(ctx, usageInsert,
			p.key.user, p.key.group, p.key.minute, p.sum.requests, p.sum.queryMS, p.sum.pluginWaitMS)
		l.mu.Lock()
		if err == nil {
			if cur, ok := l.sums[p.key]; ok {
				cur.requests -= p.sum.requests
				cur.queryMS -= p.sum.queryMS
				cur.pluginWaitMS -= p.sum.pluginWaitMS
				if cur.requests <= 0 {
					delete(l.sums, p.key)
				}
			}
			l.mu.Unlock()
			continue
		}
		if l.now().UTC().Sub(p.key.minute) > time.Hour {
			delete(l.sums, p.key)
			dropped++
			l.mu.Unlock()
			errs = append(errs, err)
			continue
		}
		l.mu.Unlock()
		errs = append(errs, err)
	}
	if dropped > 0 {
		l.log.Error("query usage: dropped unwritable sums", "count", dropped)
	}
	return errors.Join(errs...)
}

// Run calls Flush on a ticker until ctx ends, logging an error at most once
// a minute.
func (l *usageLedger) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var lastErrLog time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := l.Flush(ctx); err != nil {
				now := l.now()
				if now.Sub(lastErrLog) >= time.Minute {
					l.log.Error("query usage: flush failed", "error", err)
					lastErrLog = now
				}
			}
		}
	}
}

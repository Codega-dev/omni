package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Job statuses. Claim-then-run: a crash between claim and completion
// re-fires on the next sweep (at-least-once, always). A permanently
// failing job parks in backing_off — out of the drain path — while its
// backoff runs, so it never holds the queue non-empty.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobClaimed   JobStatus = "claimed"
	JobBacking   JobStatus = "backing_off"
	JobDone      JobStatus = "done"
	JobDead      JobStatus = "dead"
	JobCancelled JobStatus = "cancelled"
)

// Terminal reports whether the job will never dispatch again.
func (s JobStatus) Terminal() bool {
	switch s {
	case JobDone, JobDead, JobCancelled:
		return true
	}
	return false
}

// Backoff bounds. Exponential from a 30s base, capped at an hour: a
// permanently failing job backs further and further out of the way but
// still retries within a human-meaningful horizon.
const (
	baseBackoff = 30 * time.Second
	maxBackoff  = time.Hour
)

// claimLease is how long a claim lives before the sweep treats it as
// orphaned (crash between claim and completion) and re-fires it. It is
// measured against updated_at — no extra lease column, no scheduler
// state outside the proposed tables. Longer than any sane single
// dispatch (the shim budget is 30s); shorter than any backoff that
// matters. A job running longer than this may dispatch twice
// concurrently — targets must be idempotent anyway (caller contract).
const claimLease = 60 * time.Second

// ComputeBackoff returns the park duration after the given number of
// completed attempts (1-based: the delay before retry N+1 grows with N).
// Exponential, capped: it cannot wedge the queue no matter how long a
// job keeps failing.
func ComputeBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := baseBackoff
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

// Job is one durable work item.
type Job struct {
	ID        string
	Handler   string
	Body      json.RawMessage
	RunAt     time.Time
	Status    JobStatus
	Attempts  int
	MaxMoves  int // per-job attempt budget (max_attempts)
	Key       string
	TicketID  string
	Quiet     bool
	LastError string
	NextRunAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// EnqueueParams is a validated enqueue request.
type EnqueueParams struct {
	Handler  string
	Body     json.RawMessage
	RunAt    time.Time
	Key      string
	MaxMoves int
	TicketID string
	Quiet    bool
}

// ValidateEnqueue rejects what must never fester: an empty handler, a
// non-JSON body, a non-positive budget. Bad calls fail here, never in
// the sweep.
func ValidateEnqueue(p EnqueueParams, defaultMax int) error {
	if strings.TrimSpace(p.Handler) == "" {
		return fmt.Errorf("relay.jobs.enqueue: handler is required")
	}
	if len(p.Body) > 0 && !json.Valid(p.Body) {
		return fmt.Errorf("relay.jobs.enqueue: body must be JSON")
	}
	if p.MaxMoves < 0 {
		return fmt.Errorf("relay.jobs.enqueue: retries must be >= 0")
	}
	if p.TicketID != "" && !isUUID(p.TicketID) {
		return fmt.Errorf("relay.jobs.enqueue: ticket_id must be a uuid")
	}
	return nil
}

// isUUID reports whether s is a canonical 8-4-4-4-12 hex uuid. The
// linked ticket id is stored as uuid (see relay.dsl); rejecting junk at
// the edge keeps the sweep's comment write from failing on every
// terminal job with a typo'd id.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// ListFilter scopes a read-only job listing. Status reads never mutate.
type ListFilter struct {
	Status  string
	Handler string
	Limit   int
}

// Store persists jobs and schedules. The pgStore in store_pg.go
// implements it against Postgres (SELECT … FOR UPDATE SKIP LOCKED for
// claims); the fakeStore in tests implements it in memory with the same
// predicate so claim logic is tested without a live server.
type Store interface {
	Enqueue(ctx context.Context, p EnqueueParams, now time.Time) (Job, bool, error)
	Cancel(ctx context.Context, idOrKey string) (bool, error)
	List(ctx context.Context, f ListFilter) ([]Job, error)
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]Job, error)
	Complete(ctx context.Context, id string, now time.Time) (Job, error)
	Fail(ctx context.Context, id, lastErr string, now time.Time) (Job, error)
	// Kill dead-letters a job at once, regardless of remaining budget:
	// a 4xx handler error means the target refused the call, and
	// retrying the same bytes on a timer cannot change that verdict.
	Kill(ctx context.Context, id, lastErr string, now time.Time) (Job, error)

	UpsertSchedule(ctx context.Context, s Schedule, now time.Time) (Schedule, error)
	DeleteSchedule(ctx context.Context, name string) (bool, error)
	ListSchedules(ctx context.Context) ([]Schedule, error)
	GetSchedule(ctx context.Context, name string) (Schedule, bool, error)
	RecordScheduleFire(ctx context.Context, name string, firedAt, nextFire time.Time) error
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// applyFailure is the pure failure transition both stores share:
// attempts increments, and the budget decides dead vs parked. A failing
// job parks out of the drain path with next_run_at set — the queue
// drains around it no matter how permanently it fails.
func applyFailure(j Job, lastErr string, now time.Time) Job {
	j.Attempts++
	j.LastError = lastErr
	j.UpdatedAt = now
	if j.Attempts >= j.MaxMoves {
		j.Status = JobDead
		j.NextRunAt = nil
		return j
	}
	next := now.Add(ComputeBackoff(j.Attempts))
	j.Status = JobBacking
	j.NextRunAt = &next
	return j
}

// drainReady is the pure drain predicate both stores share: queued rows
// whose time has come, backing_off rows whose park expired, and claimed
// rows whose lease expired (orphaned by a crash — re-fire). Status reads
// never mutate; claiming does, through ClaimDue only.
func drainReady(j Job, now time.Time) bool {
	switch j.Status {
	case JobQueued:
		return !j.RunAt.After(now)
	case JobBacking:
		return j.NextRunAt != nil && !j.NextRunAt.After(now)
	case JobClaimed:
		return now.Sub(j.UpdatedAt) >= claimLease
	}
	return false
}

// newID mints a job id for stores without a database default.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("relay: rand: " + err.Error())
	}
	var dst [32]byte
	hex.Encode(dst[:], b[:])
	return string(dst[:])
}

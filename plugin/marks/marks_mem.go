package marks

// In-memory marks Store: same predicates as the postgres store, no live
// server. Single-process only — two instances share nothing, so production
// bound handlers use the postgres store. Tests use this.

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type memRow struct {
	status   string
	attempts int
	owner    string
	err      string
	nextRun  time.Time
	updated  time.Time
}

// MemStore serializes claims on a mutex. now is injectable for lease
// tests; nil means time.Now.
type MemStore struct {
	mu   sync.Mutex
	rows map[Key]*memRow
	now  func() time.Time
}

func NewMemStore() *MemStore {
	return &MemStore{rows: map[Key]*memRow{}}
}

// NewMemStoreClock is NewMemStore whose due times, leases and stamps read
// now instead of the wall clock, so a test can step time through
// deferrals (the bound runner's sweep tests step the sweep interval).
func NewMemStoreClock(now func() time.Time) *MemStore {
	return &MemStore{rows: map[Key]*memRow{}, now: now}
}

func (s *MemStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now().UTC()
}

// latest returns the highest generation for (plugin, ticket, state).
// Callers hold s.mu.
func (s *MemStore) latest(plugin, ticket, state string) (Key, *memRow, bool) {
	found := false
	var bk Key
	var br *memRow
	for k, r := range s.rows {
		if k.Plugin != plugin || k.Ticket != ticket || k.State != state {
			continue
		}
		if !found || k.Generation > bk.Generation {
			bk, br, found = k, r, true
		}
	}
	return bk, br, found
}

// freshOpen reports whether an open row still holds its claim:
// claimed rows are fresh while inside the lease, backing_off and deferred
// rows while before their next run. threshold is now minus the lease.
func freshOpen(r *memRow, threshold, now time.Time) bool {
	switch r.status {
	case StatusClaimed:
		return r.updated.After(threshold)
	case StatusBackingOff, StatusDeferred:
		return r.nextRun.After(now)
	default:
		return false
	}
}

func (s *MemStore) Claim(ctx context.Context, plugin, ticket, state, owner string, lease time.Duration) (Claim, bool, error) {
	_ = ctx
	if plugin == "" || ticket == "" || state == "" {
		return Claim{}, false, fmt.Errorf("marks: claim needs plugin, ticket and state")
	}
	if lease <= 0 {
		return Claim{}, false, fmt.Errorf("marks: lease must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if k, r, ok := s.latest(plugin, ticket, state); ok {
		switch r.status {
		case StatusDone:
			// Completed lineage: the ticket moved on. Seeing it back
			// in-state means genuinely new work — next generation.
			nk := Key{plugin, ticket, state, k.Generation + 1}
			s.rows[nk] = &memRow{status: StatusClaimed, owner: owner, updated: now}
			return Claim{Key: nk}, true, nil
		case StatusDead:
			// Exhausted lineage parks until the ticket is observed
			// elsewhere (Reset on exit). Auto-advancing here would
			// retry forever across generations, defeating maxAttempts.
			return Claim{}, false, nil
		default:
			if freshOpen(r, now.Add(-lease), now) {
				return Claim{}, false, nil
			}
			// Expired open claim: adopt the same generation (attempts
			// were already spent by Fail; adoption must not spend).
			r.status = StatusClaimed
			r.owner = owner
			r.updated = now
			return Claim{Key: k, Attempt: r.attempts}, true, nil
		}
	}
	nk := Key{plugin, ticket, state, 0}
	s.rows[nk] = &memRow{status: StatusClaimed, owner: owner, updated: now}
	return Claim{Key: nk}, true, nil
}

func (s *MemStore) OpenClaim(ctx context.Context, ticket, state string, lease time.Duration) (OpenClaimInfo, bool, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	var bk Key
	var br *memRow
	found := false
	for k, r := range s.rows {
		if k.Ticket != ticket || k.State != state {
			continue
		}
		if r.status != StatusClaimed && r.status != StatusBackingOff && r.status != StatusDeferred {
			continue
		}
		if !found || r.updated.After(br.updated) {
			bk, br, found = k, r, true
		}
	}
	if !found {
		return OpenClaimInfo{}, false, nil
	}
	fresh := br.status == StatusClaimed && br.updated.After(now.Add(-lease)) ||
		br.status == StatusBackingOff && br.nextRun.After(now) ||
		br.status == StatusDeferred && br.nextRun.After(now)
	if !fresh {
		return OpenClaimInfo{}, false, nil
	}
	return OpenClaimInfo{
		Claim:    Claim{Key: bk, Attempt: br.attempts},
		Owner:    br.owner,
		Updated:  br.updated,
		Deferred: br.status == StatusDeferred,
	}, true, nil
}

func (s *MemStore) Renew(ctx context.Context, c Claim) (bool, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[c.Key]
	if !ok {
		return false, nil // reset or pruned: gone
	}
	if r.status != StatusClaimed {
		return false, nil // completed, failed, deferred, backing_off, dead
	}
	r.updated = s.clock()
	return true, nil
}

func (s *MemStore) Defer(ctx context.Context, c Claim, until time.Time, reason string) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[c.Key]
	if !ok {
		return nil // already pruned: deferring nothing is a no-op
	}
	if r.status == StatusDone || r.status == StatusDead {
		return nil // terminal lineage cannot wait: leave it parked
	}
	if len(reason) > 500 {
		reason = reason[:500]
	}
	r.status = StatusDeferred
	r.nextRun = until
	r.err = reason
	r.updated = s.clock()
	return nil
}

func (s *MemStore) Complete(ctx context.Context, c Claim) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[c.Key]
	if !ok {
		return nil // already pruned: completing nothing is a no-op
	}
	r.status = StatusDone
	r.updated = s.clock()
	return nil
}

func (s *MemStore) Fail(ctx context.Context, c Claim, maxAttempts int, problem error) (bool, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[c.Key]
	if !ok {
		return true, nil // lost row: treat as terminal, nothing to retry
	}
	if r.status == StatusDone || r.status == StatusDead {
		return true, nil
	}
	r.attempts++
	msg := ""
	if problem != nil {
		msg = problem.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}
	}
	r.err = msg
	now := s.clock()
	r.updated = now
	if maxAttempts > 0 && r.attempts >= maxAttempts {
		r.status = StatusDead
		return true, nil
	}
	r.status = StatusBackingOff
	r.nextRun = now.Add(ComputeBackoff(r.attempts))
	return false, nil
}

// Reset drops all lineage for (plugin, ticket, state): exits abandon
// lineages, so dead rows never veto genuinely new work on re-entry.
func (s *MemStore) Reset(ctx context.Context, plugin, ticket, state string) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.rows {
		if k.Plugin == plugin && k.Ticket == ticket && k.State == state {
			delete(s.rows, k)
		}
	}
	return nil
}

func (s *MemStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, r := range s.rows {
		if (r.status == StatusDone || r.status == StatusDead) && r.updated.Before(before) {
			delete(s.rows, k)
			n++
		}
	}
	return n, nil
}

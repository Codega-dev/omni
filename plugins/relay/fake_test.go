package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// fakeStore is the in-memory Store: same predicates as pgStore
// (drainReady, applyFailure, key convergence) without a live server.
// Claim logic is tested here, ever — no live server in unit tests.
type fakeStore struct {
	mu        sync.Mutex
	jobs      map[string]*Job
	schedules map[string]*Schedule
}

func newFakeStore() *fakeStore {
	return &fakeStore{jobs: map[string]*Job{}, schedules: map[string]*Schedule{}}
}

func (f *fakeStore) Enqueue(_ context.Context, p EnqueueParams, now time.Time) (Job, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body := p.Body
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	runAt := p.RunAt
	if runAt.IsZero() {
		runAt = now
	}
	maxMoves := p.MaxMoves
	if maxMoves < 1 {
		maxMoves = defaultMaxAttempts
	}
	if p.Key != "" {
		for _, j := range f.jobs {
			if j.Key == p.Key {
				if j.Status.Terminal() {
					return *j, true, nil
				}
				j.Body = body
				if j.Status == JobQueued {
					j.RunAt = runAt
				}
				j.MaxMoves = maxMoves
				j.TicketID = p.TicketID
				j.Quiet = p.Quiet
				j.UpdatedAt = now
				return *j, true, nil
			}
		}
	}
	j := &Job{
		ID: newID(), Handler: p.Handler, Body: body, RunAt: runAt,
		Status: JobQueued, MaxMoves: maxMoves, Key: p.Key,
		TicketID: p.TicketID, Quiet: p.Quiet,
		CreatedAt: now, UpdatedAt: now,
	}
	f.jobs[j.ID] = j
	return *j, false, nil
}

func (f *fakeStore) Cancel(_ context.Context, idOrKey string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j.ID == idOrKey || (j.Key != "" && j.Key == idOrKey) {
			if j.Status.Terminal() {
				return false, nil
			}
			j.Status = JobCancelled
			j.UpdatedAt = time.Now().UTC()
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeStore) List(_ context.Context, fl ListFilter) ([]Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Job
	for _, j := range f.jobs {
		if fl.Status != "" && string(j.Status) != fl.Status {
			continue
		}
		if fl.Handler != "" && j.Handler != fl.Handler {
			continue
		}
		out = append(out, *j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].UpdatedAt.After(out[b].UpdatedAt) })
	if fl.Limit > 0 && len(out) > fl.Limit {
		out = out[:fl.Limit]
	}
	return out, nil
}

func (f *fakeStore) ClaimDue(_ context.Context, now time.Time, limit int) ([]Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit < 1 {
		limit = 1
	}
	var due []*Job
	for _, j := range f.jobs {
		if drainReady(*j, now) {
			due = append(due, j)
		}
	}
	sort.Slice(due, func(a, b int) bool {
		ta := due[a].RunAt
		if due[a].NextRunAt != nil {
			ta = *due[a].NextRunAt
		}
		tb := due[b].RunAt
		if due[b].NextRunAt != nil {
			tb = *due[b].NextRunAt
		}
		return ta.Before(tb)
	})
	var out []Job
	for i, j := range due {
		if i >= limit {
			break
		}
		j.Status = JobClaimed
		j.UpdatedAt = now
		out = append(out, *j)
	}
	return out, nil
}

func (f *fakeStore) Complete(_ context.Context, id string, now time.Time) (Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return Job{}, fmt.Errorf("relay: complete %s: no rows", id)
	}
	if j.Status != JobClaimed {
		return Job{}, fmt.Errorf("relay: complete %s: not claimed", id)
	}
	j.Status = JobDone
	j.UpdatedAt = now
	return *j, nil
}

func (f *fakeStore) Fail(_ context.Context, id, lastErr string, now time.Time) (Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return Job{}, fmt.Errorf("relay: fail %s: no rows", id)
	}
	*j = applyFailure(*j, lastErr, now)
	return *j, nil
}

func (f *fakeStore) Kill(_ context.Context, id, lastErr string, now time.Time) (Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return Job{}, fmt.Errorf("relay: dead-letter %s: no rows", id)
	}
	if j.Status.Terminal() {
		return Job{}, fmt.Errorf("relay: dead-letter %s: already terminal", id)
	}
	j.Status = JobDead
	j.LastError = lastErr
	j.NextRunAt = nil
	j.UpdatedAt = now
	return *j, nil
}

func (f *fakeStore) UpsertSchedule(_ context.Context, s Schedule, now time.Time) (Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.Body == nil {
		s.Body = json.RawMessage("{}")
	}
	if s.Origin == "" {
		s.Origin = OriginAPI
	}
	if prev, ok := f.schedules[s.Name]; ok {
		s.CreatedAt = prev.CreatedAt
		if s.LastFired == nil {
			s.LastFired = prev.LastFired
		}
	} else if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	cp := s
	f.schedules[s.Name] = &cp
	return cp, nil
}

func (f *fakeStore) DeleteSchedule(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.schedules[name]; !ok {
		return false, nil
	}
	delete(f.schedules, name)
	return true, nil
}

func (f *fakeStore) ListSchedules(_ context.Context) ([]Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Schedule
	for _, s := range f.schedules {
		out = append(out, *s)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (f *fakeStore) GetSchedule(_ context.Context, name string) (Schedule, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.schedules[name]
	if !ok {
		return Schedule{}, false, nil
	}
	return *s, true, nil
}

func (f *fakeStore) RecordScheduleFire(_ context.Context, name string, firedAt, nextFire time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.schedules[name]
	if !ok {
		return fmt.Errorf("relay: record fire %q: unknown schedule", name)
	}
	s.LastFired = &firedAt
	s.NextFire = &nextFire
	s.UpdatedAt = firedAt
	return nil
}

func (f *fakeStore) Prune(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, j := range f.jobs {
		if j.Status.Terminal() && j.UpdatedAt.Before(before) {
			delete(f.jobs, id)
			n++
		}
	}
	return n, nil
}

// fakeComments records terminal reports for the comment-contract tests.
type fakeComments struct {
	mu    sync.Mutex
	posts []commentPost
	err   error
}

type commentPost struct {
	ticketID string
	body     string
}

func (f *fakeComments) PostTicketComment(_ context.Context, ticketID, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, commentPost{ticketID, body})
	return f.err
}

func (f *fakeComments) bodies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, p := range f.posts {
		out = append(out, p.body)
	}
	return out
}

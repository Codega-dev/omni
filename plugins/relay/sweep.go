package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"example.com/omni/plugin"
)

// engine is the relay runtime: one poll loop over its own tables plus
// event subscriptions that enqueue. It owns time the way search's
// sources.Manager owns sync loops — precedent, not invention.
type engine struct {
	store    Store
	call     PluginCaller
	comments CommentWriter
	cfg      Config
}

func newEngine(store Store, call PluginCaller, comments CommentWriter, cfg Config) *engine {
	if comments == nil {
		comments = discardComments{}
	}
	return &engine{store: store, call: call, comments: comments, cfg: cfg}
}

// discardComments drops terminal reports when no writer is wired (tests
// that pass nil). Production always wires the GraphQL writer in main.
type discardComments struct{}

func (discardComments) PostTicketComment(_ context.Context, _, _ string) error { return nil }

// registerHandlers announces the v1 handlers: relay.jobs.enqueue/cancel/
// list plus relay.schedules.create/update/delete/list.
func (e *engine) registerHandlers(p *plugin.Plugin) {
	p.Handle("relay.jobs.enqueue", e.jobsEnqueue)
	p.Handle("relay.jobs.cancel", e.jobsCancel)
	p.Handle("relay.jobs.list", e.jobsList)
	p.Handle("relay.schedules.create", e.schedulesCreate)
	p.Handle("relay.schedules.update", e.schedulesUpdate)
	p.Handle("relay.schedules.delete", e.schedulesDelete)
	p.Handle("relay.schedules.list", e.schedulesList)
}

// subscribeEvents wires v1 table-event subscriptions. A malformed
// RELAY_EVENT_RULES is fatal: starting while silently ignoring the
// operator's declared routing would drop events nobody notices missing.
// raw comes from the config file via Config — never the environment.
func (e *engine) subscribeEvents(p *plugin.Plugin, raw string) {
	rules, err := parseEventRules(raw)
	if err != nil {
		log.Fatalf("relay plugin: %v", err)
	}
	subscribeEventRules(p, e.store, rules, e.cfg.MaxAttempts)
}

// run owns the poll loop over relay's own tables. Poll granularity
// (~15s default) is documented; event-driven accuracy is not promised.
// Due items are claimed with SELECT … FOR UPDATE SKIP LOCKED semantics
// (see store_pg.go) — a crash between claim and completion re-fires on
// the next sweep.
func (e *engine) run(ctx context.Context) {
	t := time.NewTicker(e.cfg.PollInterval)
	defer t.Stop()
	var lastPrune time.Time
	for {
		e.sweepOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if time.Since(lastPrune) > 24*time.Hour {
			e.pruneOnce(ctx)
			lastPrune = time.Now()
		}
	}
}

// sweepOnce drains due jobs and fires due schedules. One sweep, one
// pass: work that becomes due mid-sweep waits for the next tick.
func (e *engine) sweepOnce(ctx context.Context) {
	e.fireSchedules(ctx)
	now := time.Now().UTC()
	jobs, err := e.store.ClaimDue(ctx, now, e.cfg.Workers)
	if err != nil {
		log.Printf("relay: claim: %v", err)
		return
	}
	if len(jobs) == 0 {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, e.cfg.Workers)
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(job Job) {
			defer wg.Done()
			defer func() { <-sem }()
			e.processJob(ctx, job)
		}(j)
	}
	wg.Wait()
}

// processJob dispatches one claimed job to completion or to its next
// state. Claim-then-run means this function may run twice for one job
// after a crash — the idempotency key in the envelope is what makes
// that safe, and non-idempotent targets are caller error.
func (e *engine) processJob(ctx context.Context, job Job) {
	dctx, cancel := context.WithTimeout(ctx, shimTimeout)
	defer cancel()
	err := dispatchJob(dctx, e.call, job)
	now := time.Now().UTC()
	if err == nil {
		done, cerr := e.store.Complete(ctx, job.ID, now)
		if cerr != nil {
			log.Printf("relay: complete %s: %v", job.ID, cerr)
			return
		}
		if rerr := maybeReportTerminal(ctx, e.comments, done); rerr != nil {
			log.Printf("relay: ticket comment for %s: %v", job.ID, rerr)
		}
		return
	}
	var callErr *CallError
	if errors.As(err, &callErr) && !callErr.Retryable {
		// 4xx handler error: the target refused the call. Dead-letter
		// at once — retrying the same bytes cannot change the verdict,
		// and an infinite retry would hold the ticket in limbo.
		dead, kerr := e.store.Kill(ctx, job.ID, err.Error(), now)
		if kerr != nil {
			log.Printf("relay: dead-letter %s: %v", job.ID, kerr)
			return
		}
		if rerr := maybeReportTerminal(ctx, e.comments, dead); rerr != nil {
			log.Printf("relay: ticket comment for %s: %v", job.ID, rerr)
		}
		return
	}
	// Retryable (transport failure, 429, 5xx): backoff parks the job out
	// of the drain path, or the budget kills it when exhausted.
	failed, ferr := e.store.Fail(ctx, job.ID, err.Error(), now)
	if ferr != nil {
		log.Printf("relay: fail %s: %v", job.ID, ferr)
		return
	}
	if rerr := maybeReportTerminal(ctx, e.comments, failed); rerr != nil {
		log.Printf("relay: ticket comment for %s: %v", job.ID, rerr)
	}
}

// fireSchedules enqueues one job per due schedule and advances its
// next_fire. The fire key derives from schedule name + fire minute, so a
// crash between enqueue and RecordScheduleFire re-fires into the same
// key — a no-op update, never a duplicate.
func (e *engine) fireSchedules(ctx context.Context) {
	now := time.Now().UTC()
	ss, err := e.store.ListSchedules(ctx)
	if err != nil {
		log.Printf("relay: schedules: list: %v", err)
		return
	}
	for _, s := range ss {
		if !s.Enabled || s.NextFire == nil || s.NextFire.After(now) {
			continue
		}
		fireMinute := s.NextFire.UTC().Truncate(time.Minute)
		key := fmt.Sprintf("relay-sched:%s:%d", s.Name, fireMinute.Unix()/60)
		body := s.Body
		if len(body) == 0 {
			body = json.RawMessage("{}")
		}
		if _, _, err := enqueueWithStore(ctx, e.store, EnqueueParams{
			Handler: s.Handler, Body: body, RunAt: now,
			Key: key, MaxMoves: e.cfg.MaxAttempts,
		}, now); err != nil {
			log.Printf("relay: schedule %q: enqueue: %v", s.Name, err)
			continue
		}
		next, err := NextFireAfter(s.Cron, now)
		if err != nil {
			// Validated at write time, so this means the row changed
			// underneath us — log loudly, keep the last fire recorded.
			log.Printf("relay: schedule %q: bad cron in table: %v", s.Name, err)
			continue
		}
		if err := e.store.RecordScheduleFire(ctx, s.Name, now, next); err != nil {
			log.Printf("relay: schedule %q: record fire: %v", s.Name, err)
		}
	}
}

// pruneOnce drops terminal job history older than the retention horizon.
// Live rows (queued/claimed/backing_off) are never pruned.
func (e *engine) pruneOnce(ctx context.Context) {
	before := time.Now().UTC().AddDate(0, 0, -e.cfg.RetentionDays)
	n, err := e.store.Prune(ctx, before)
	if err != nil {
		log.Printf("relay: prune: %v", err)
		return
	}
	if n > 0 {
		log.Printf("relay: pruned %d completed job(s) older than %s", n, before.Format("2006-01-02"))
	}
}

package main

import (
	"context"
	"sync"
	"time"
)

// lastBoundary returns the latest instant at or before now whose UTC
// time is hour:00:00.
func lastBoundary(now time.Time, hour int) time.Time {
	utc := now.UTC()
	b := time.Date(utc.Year(), utc.Month(), utc.Day(), hour, 0, 0, 0, time.UTC)
	if b.After(utc) {
		b = b.AddDate(0, 0, -1)
	}
	return b
}

// due reports whether a dataset is due to sync: true when it has no ok
// run (ok false), or its last ok run started before the latest
// boundary at or before now.
func due(now time.Time, last runRecord, ok bool, hour int) bool {
	return !ok || last.StartedAt.Before(lastBoundary(now, hour))
}

// scheduler checks the datasets at start and at the top of every hour,
// syncing the ones that are due, one after another in file order. A
// failed or missed sync is retried at the next hourly check. One sync
// runs per dataset at a time: a check skips a dataset already syncing,
// and the warehouse.sync handler refuses it.
type scheduler struct {
	runner  *syncer
	store   pointStore
	now     func() time.Time
	hour    int
	logf    func(format string, args ...any)
	mu      sync.Mutex
	running map[string]bool
}

// tryStart marks name as syncing and reports whether it was free.
func (c *scheduler) tryStart(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[name] {
		return false
	}
	c.running[name] = true
	return true
}

// finish clears the running mark of name.
func (c *scheduler) finish(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.running, name)
}

// check syncs every dataset that is due, in file order. A LastOK error
// counts as due: the sync then records the error.
func (c *scheduler) check(ctx context.Context, datasets []Dataset) {
	for _, d := range datasets {
		last, ok, err := c.store.LastOK(ctx, d.Name)
		if err != nil {
			c.logf("warehouse: %s: last ok: %v", d.Name, err)
			ok = false
		}
		if !due(c.now(), last, ok, c.hour) {
			continue
		}
		if !c.tryStart(d.Name) {
			c.logf("warehouse: %s: already syncing; skipped", d.Name)
			continue
		}
		c.runner.syncDataset(ctx, d)
		c.finish(d.Name)
	}
}

// run checks at start, then waits for the next top of the hour and
// checks again, until ctx ends.
func (c *scheduler) run(ctx context.Context, datasets []Dataset) {
	c.check(ctx, datasets)
	for {
		next := c.now().UTC().Truncate(time.Hour).Add(time.Hour)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			c.check(ctx, datasets)
		}
	}
}

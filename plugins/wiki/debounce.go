package main

import (
	"sync"
	"time"
)

// debouncer coalesces a burst of triggers into a single trailing-edge call of
// fn. Each trigger (re)arms a timer for wait; fn runs once the triggers go
// quiet for the full wait window. The wiki plugin's server backend emits a
// filesEvents notification per file create/update/delete, so a bulk upload of N
// files would otherwise fire N reloads — each a full List of the Files table.
// One debounced reload per burst collapses that to a single pass.
//
// **invariant:** fn runs on its own goroutine (time.AfterFunc), at most once per
// quiet window; fn must be safe to run again after it returns, since a trigger
// arriving after it fires arms a fresh window. reload swaps its state
// atomically, so a fresh run simply supersedes the previous result.
type debouncer struct {
	wait  time.Duration
	fn    func()
	mu    sync.Mutex
	timer *time.Timer
}

func newDebouncer(wait time.Duration, fn func()) *debouncer {
	return &debouncer{wait: wait, fn: fn}
}

// trigger (re)arms the debounce window. The first trigger after a quiet period
// starts the timer; each subsequent trigger before it fires pushes the deadline
// out by another wait.
func (d *debouncer) trigger() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
	}
	d.timer = time.AfterFunc(d.wait, d.fn)
}

package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestDebouncer_CoalescesBurst proves a burst of triggers collapses to a single
// trailing call — the property that turns one-reload-per-file into
// one-reload-per-burst on the wiki plugin's filesEvents.
func TestDebouncer_CoalescesBurst(t *testing.T) {
	var calls int32
	d := newDebouncer(40*time.Millisecond, func() { atomic.AddInt32(&calls, 1) })

	for i := 0; i < 20; i++ {
		d.trigger()
		time.Sleep(2 * time.Millisecond) // well inside the 40ms window
	}
	time.Sleep(120 * time.Millisecond) // let the trailing timer fire

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("burst of 20 triggers produced %d calls, want 1", got)
	}
}

// TestDebouncer_SeparateBurstsEachFire confirms triggers separated by more than
// the window are not swallowed — a later change still reloads.
func TestDebouncer_SeparateBurstsEachFire(t *testing.T) {
	var calls int32
	d := newDebouncer(20*time.Millisecond, func() { atomic.AddInt32(&calls, 1) })

	d.trigger()
	time.Sleep(60 * time.Millisecond)
	d.trigger()
	time.Sleep(60 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("two separated triggers produced %d calls, want 2", got)
	}
}

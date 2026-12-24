package main

import (
	"errors"
	"testing"
	"time"
)

func TestBackupPass_BacksOffAfterFailure(t *testing.T) {
	oldDump := dumpDBFunc
	defer func() { dumpDBFunc = oldDump }()
	dumps := 0
	fail := true
	dumpDBFunc = func() ([]byte, error) {
		dumps++
		if fail {
			return nil, errors.New("pg_dump: boom")
		}
		return []byte("dump"), nil
	}
	st := &localState{LastBackupAt: map[string]string{}}
	store := newFakeStore()
	b := &backupBackoff{}
	start := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)

	// Simulate an hour of one-minute ticks: attempts at 0,1,3,7,15,30,45 min.
	var attemptAt []int
	for m := 0; m < 60; m++ {
		before := dumps
		backupPass(store, st, b, start.Add(time.Duration(m)*time.Minute))
		if dumps > before {
			attemptAt = append(attemptAt, m)
			if dumps-before != 1 {
				t.Fatalf("tick %d: %d dumps, want one per attempt", m, dumps-before)
			}
		}
	}
	want := []int{0, 1, 3, 7, 15, 30, 45}
	if len(attemptAt) != len(want) {
		t.Fatalf("attempts at %v, want %v", attemptAt, want)
	}
	for i := range want {
		if attemptAt[i] != want[i] {
			t.Fatalf("attempts at %v, want %v", attemptAt, want)
		}
	}

	// A success returns to the normal schedule.
	fail = false
	st.LastBackupAt = map[string]string{}
	backupPass(store, st, b, start.Add(time.Hour))
	if b.wait != 0 || !b.nextAllowed.IsZero() {
		t.Fatalf("success did not reset backoff: wait=%v next=%v", b.wait, b.nextAllowed)
	}
	// With nothing recorded, the next pass dumps immediately (no wait).
	st.LastBackupAt = map[string]string{}
	before := dumps
	backupPass(store, st, b, start.Add(time.Hour).Add(time.Minute))
	if dumps <= before {
		t.Fatal("after success the normal schedule did not resume")
	}
}

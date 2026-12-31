package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// countingStore counts the list calls, which B2 caps per day.
type countingStore struct {
	*fakeStore
	lists int
}

func (c *countingStore) List(prefix string) ([]File, error) {
	c.lists++
	return c.fakeStore.List(prefix)
}

// TestHealthyDay_FewListCalls: in December 2026 production used up B2's
// daily cap of list calls every morning at about 06:30 UTC, and from then
// until midnight UTC no change log segment could be stored. The agent itself
// spent the calls: every minute it pruned two paused tiers and ran
// `pgbackrest info` (four list calls, counted against a real pgBackRest).
func TestHealthyDay_FewListCalls(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	oldDump, oldExists, oldUnit := dumpDBFunc, pgBackRestExists, pgUnitExists
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { dumpDBFunc, pgBackRestExists, pgUnitExists = oldDump, oldExists, oldUnit })

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now, newest := start, start.Add(-time.Hour)
	infos, backups := 0, 0
	withRunner(t, &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgbackrest" && contains(args, "info"):
			infos++
			return []byte(fmt.Sprintf(`[{"backup":[{"type":"full","timestamp":{"start":%d,"stop":%d}}]}]`,
				newest.Unix(), newest.Unix())), nil
		case name == "pgbackrest" && contains(args, "backup"):
			backups++
			newest = now
		}
		return nil, nil
	}})

	store := &countingStore{fakeStore: newFakeStore()}
	stamp := start.Format(time.RFC3339)
	st := &localState{RestoreCheckedAt: stamp, LastBackupAt: map[string]string{}, LastBackupKey: map[string]string{}}
	for _, tr := range gfsTiers {
		st.LastBackupAt[tr.name], st.LastBackupKey[tr.name] = stamp, "k"
	}
	dumps, bases := &backupBackoff{}, &backupBackoff{}
	for m := 0; m < 24*60; m++ {
		now = start.Add(time.Duration(m) * time.Minute)
		st.LastBackupAt["wal"] = now.Format(time.RFC3339)
		backupPass(store, st, dumps, now)
		pgBackRestBaseBackup(st, now, bases)
	}
	if backups != 1 {
		t.Errorf("base backups = %d, want the one that fell due", backups)
	}
	if store.lists == 0 {
		t.Error("the paused tiers were never pruned")
	}
	// The change log needs one list call per segment, at least 288 a day,
	// so the agent's own housekeeping has to stay far below 2,500.
	if n := store.lists + 4*infos; n > 200 {
		t.Errorf("%d list calls in a healthy day (%d prunes, %d pgbackrest info), want at most 200", n, store.lists, infos)
	}
}

// TestBackupPass_RefusedPruneIsNotAFailedBackup: with the list calls used up,
// uploads still work. The dump is stored, so the next one comes on schedule
// and every due tier gets its copy. Counting the refused prune as a failed
// backup stretched the 5-minute dumps to 15 minutes and more, and each gap
// wrote "Backups have stopped" and "running again" notices.
func TestBackupPass_RefusedPruneIsNotAFailedBackup(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	store := newFakeStore()
	store.listErr = errors.New("b2_list_file_names: 403: transaction_cap_exceeded")
	st := &localState{LastBackupAt: map[string]string{}}
	backoff := &backupBackoff{}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for m := 0; m < 60; m++ {
		backupPass(store, st, backoff, start.Add(time.Duration(m)*time.Minute))
	}
	frequent := 0
	for _, key := range store.uploaded {
		if strings.Contains(key, "/db/5min/") {
			frequent++
		}
	}
	if frequent != 12 {
		t.Errorf("%d five-minute dumps in an hour, want 12: %v", frequent, store.uploaded)
	}
	for _, tr := range gfsTiers {
		if st.LastBackupKey[tr.name] == "" {
			t.Errorf("no %s dump was stored", tr.name)
		}
	}
}

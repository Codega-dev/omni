package main

import (
	"errors"
	"fmt"
	"slices"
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

// TestRefusedDay_FewCalls: once B2 refuses the day's calls the agent must do
// less, not more. On 2027-01-01 it did more: from 06:13 UTC it took a full dump
// every 15 minutes, finished a change log segment every 2, and ran the daily
// cleanup of pgBackRest every minute.
func TestRefusedDay_FewCalls(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	oldDump, oldExists, oldUnit := dumpDBFunc, pgBackRestExists, pgUnitExists
	oldSwitch, oldArch, oldInt, oldDl := walSwitchFunc, walArchivedFunc, walPollInterval, walDeadline
	b2Limit.until, walPending.segment = time.Time{}, ""
	dumps := 0
	dumpDBFunc = func() ([]byte, error) { dumps++; return []byte("dump"), nil }
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	walPollInterval, walDeadline = 0, 0
	t.Cleanup(func() {
		dumpDBFunc, pgBackRestExists, pgUnitExists = oldDump, oldExists, oldUnit
		walSwitchFunc, walArchivedFunc, walPollInterval, walDeadline = oldSwitch, oldArch, oldInt, oldDl
		b2Limit.until, walPending.segment = time.Time{}, ""
	})

	refusal := errors.New(`b2_list_file_names: 403 : {"code": "transaction_cap_exceeded"}`)
	refused := true
	ran := 0
	withRunner(t, &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		if name != "pgbackrest" {
			return nil, nil
		}
		ran++
		if refused {
			return nil, errors.New("ERROR: [039]: <Message>Transaction cap exceeded, see the Caps &amp; Alerts page</Message>")
		}
		return []byte(`[{"backup":[{"type":"full","timestamp":{"start":1767225600,"stop":1767225600}}]}]`), nil
	}})
	segment, archived := 0, "0000"
	walSwitchFunc = func() (string, error) { segment++; return fmt.Sprintf("%04d", segment), nil }
	walArchivedFunc = func() (string, error) { return archived, nil }

	store := &countingStore{fakeStore: newFakeStore()}
	store.listErr = refusal
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := start.Format(time.RFC3339)
	st := &localState{RestoreCheckedAt: stamp, LastBackupAt: map[string]string{"wal": stamp}, LastBackupKey: map[string]string{}}
	for _, tr := range gfsTiers {
		st.LastBackupAt[tr.name], st.LastBackupKey[tr.name] = stamp, "k"
	}
	tierBackoff, pgBackoff := &backupBackoff{}, &backupBackoff{}
	minute := func(m int) {
		now := start.Add(time.Duration(m) * time.Minute)
		if pgBackRestWALDue(st, now) {
			pgBackRestWALCheck(st, now)
		}
		pgBackRestSchedule(st, now, pgBackoff)
		backupPass(store, st, tierBackoff, now)
	}
	for m := 1; m <= 18*60; m++ {
		minute(m)
	}
	if dumps < 17 || dumps > 19 {
		t.Errorf("%d full dumps in 18 refused hours, want one an hour", dumps)
	}
	if store.lists+ran > 40 {
		t.Errorf("B2 was asked %d times (%d prunes, %d pgBackRest) while it refused, want about one an hour", store.lists+ran, store.lists, ran)
	}
	if segment != 1 {
		t.Errorf("%d change log segments finished while none could be stored, want 1", segment)
	}
	if slices.ContainsFunc(store.uploaded, func(k string) bool { return strings.Contains(k, "/db/5min/") }) {
		t.Error("five-minute dumps were taken while the change log was stopped")
	}

	// B2 takes calls again: the change log is confirmed at once, the dumps
	// pause, and the cleanup that was held back runs within the hour.
	refused, store.listErr, archived = false, nil, "0001"
	walArchivedFunc = func() (string, error) { return fmt.Sprintf("%04d", segment), nil }
	before := dumps
	for m := 18*60 + 1; m <= 20*60; m++ {
		minute(m)
	}
	if last, _ := time.Parse(time.RFC3339, st.LastBackupAt["wal"]); start.Add(20*time.Hour).Sub(last) > 5*time.Minute {
		t.Errorf("the change log is confirmed up to %s only, two hours after it came back", st.LastBackupAt["wal"])
	}
	if dumps != before {
		t.Errorf("%d more full dumps after the change log came back", dumps-before)
	}
	if st.LastPgBackRestExpire == "" {
		t.Error("the cleanup held back during the outage never ran")
	}
}

// TestHealthyDay_ChangeLogAndHousekeeping bounds the whole day, the change log
// included: one segment every five minutes, and one list call for each.
func TestHealthyDay_ChangeLogAndHousekeeping(t *testing.T) {
	oldSwitch, oldArch := walSwitchFunc, walArchivedFunc
	t.Cleanup(func() { walSwitchFunc, walArchivedFunc = oldSwitch, oldArch; walPending.segment = "" })
	walPending.segment = ""
	segment := 0
	walSwitchFunc = func() (string, error) { segment++; return fmt.Sprintf("%04d", segment), nil }
	walArchivedFunc = func() (string, error) { return fmt.Sprintf("%04d", segment), nil }
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st := &localState{LastBackupAt: map[string]string{}}
	for m := 0; m < 24*60; m++ {
		if now := start.Add(time.Duration(m) * time.Minute); pgBackRestWALDue(st, now) {
			pgBackRestWALCheck(st, now)
		}
	}
	// With the 200 that TestHealthyDay_FewListCalls allows the rest, a day
	// stays under 500 calls.
	if segment < 280 || segment > 290 {
		t.Errorf("%d change log segments in a day, want one every five minutes", segment)
	}
}

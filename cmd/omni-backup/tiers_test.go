package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGFSTiers_IntervalsAndAges(t *testing.T) {
	want := []struct {
		name     string
		interval time.Duration
		maxAge   time.Duration
	}{
		{"5min", 5 * time.Minute, time.Hour},
		{"hourly", time.Hour, 24 * time.Hour},
		{"daily", 24 * time.Hour, 7 * 24 * time.Hour},
		{"weekly", 7 * 24 * time.Hour, 28 * 24 * time.Hour},
		{"monthly", 30 * 24 * time.Hour, 365 * 24 * time.Hour},
		{"yearly", 365 * 24 * time.Hour, 7 * 365 * 24 * time.Hour},
	}
	if len(gfsTiers) != len(want) {
		t.Fatalf("gfsTiers = %v, want %d tiers", gfsTiers, len(want))
	}
	for i, w := range want {
		if gfsTiers[i].name != w.name || gfsTiers[i].interval != w.interval || gfsTiers[i].maxAge != w.maxAge {
			t.Errorf("tier %d = %+v, want %s %v/%v", i, gfsTiers[i], w.name, w.interval, w.maxAge)
		}
	}
}

func TestBackupPass_EmptyStateOneDumpPerTier(t *testing.T) {
	dumps := 0
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { dumps++; return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	oldPrefix := cfg.B2Prefix
	cfg.B2Prefix = "backups"
	t.Cleanup(func() { cfg.B2Prefix = oldPrefix })

	store := newFakeStore()
	st := &localState{LastBackupAt: map[string]string{}, LastBackupKey: map[string]string{}, LastBackupHash: map[string]string{}, PathMtimes: map[string]string{}, AuditArchived: map[string]string{}}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	backupPass(store, st, &backupBackoff{}, now)

	if dumps != 1 {
		t.Fatalf("dumps = %d, want 1", dumps)
	}
	for _, name := range []string{"5min", "hourly", "daily", "weekly", "monthly", "yearly"} {
		prefix := "backups/db/" + name + "/"
		if len(store.objects) == 0 {
			t.Fatalf("no objects uploaded")
		}
		found := 0
		for k := range store.objects {
			if strings.HasPrefix(k, prefix) {
				found++
			}
		}
		if found != 1 {
			t.Errorf("objects under %s = %d, want 1", prefix, found)
		}
		if st.LastBackupKey[name] == "" {
			t.Errorf("LastBackupKey[%s] empty", name)
		}
		if _, ok := store.objects[st.LastBackupKey[name]]; !ok {
			t.Errorf("LastBackupKey[%s] = %q not in store", name, st.LastBackupKey[name])
		}
	}
}

func TestBackupPass_IdenticalDumpStoresAgain(t *testing.T) {
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return []byte("same"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	oldPrefix := cfg.B2Prefix
	cfg.B2Prefix = "backups"
	t.Cleanup(func() { cfg.B2Prefix = oldPrefix })

	store := newFakeStore()
	st := &localState{LastBackupAt: map[string]string{}, LastBackupKey: map[string]string{}, LastBackupHash: map[string]string{}, PathMtimes: map[string]string{}, AuditArchived: map[string]string{}}
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	backupPass(store, st, &backupBackoff{}, start)
	firstKeys := make(map[string]string)
	for k, v := range st.LastBackupKey {
		firstKeys[k] = v
	}
	// One hour later: 5min, hourly, daily, weekly, monthly, yearly all due
	// (lastBackupAt entries from the first pass, intervals <= 1h for most;
	// daily/weekly/monthly/yearly have long intervals so use a later time).
	later := start.Add(366 * 24 * time.Hour)
	backupPass(store, st, &backupBackoff{}, later)
	for name, key := range firstKeys {
		if st.LastBackupKey[name] == key {
			t.Errorf("%s: key unchanged %q after identical dump", name, key)
		}
		if st.LastBackupKey[name] == "" {
			t.Errorf("%s: no key after second pass", name)
		}
		found := false
		for _, u := range store.uploaded {
			if u == st.LastBackupKey[name] {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: new key %q was not uploaded", name, st.LastBackupKey[name])
		}
	}
}

func TestBackupPass_TierWithTimeButNoKeyIsDue(t *testing.T) {
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	oldPrefix := cfg.B2Prefix
	cfg.B2Prefix = "backups"
	t.Cleanup(func() { cfg.B2Prefix = oldPrefix })

	store := newFakeStore()
	st := &localState{
		LastBackupAt:  map[string]string{"yearly": "2026-12-16T12:00:00Z"},
		LastBackupKey: map[string]string{},
		PathMtimes:    map[string]string{},
		AuditArchived: map[string]string{},
	}
	now := time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC)
	backupPass(store, st, &backupBackoff{}, now)
	if st.LastBackupKey["yearly"] == "" {
		t.Fatal("yearly with time but no key did not store a copy")
	}
	if !strings.Contains(st.LastBackupKey["yearly"], "/db/yearly/") {
		t.Errorf("yearly key = %q, want under /db/yearly/", st.LastBackupKey["yearly"])
	}
}

func TestBackupPass_LoadedStateWithTimeButNoKey(t *testing.T) {
	var st localState
	if err := json.Unmarshal([]byte(`{"lastBackupAt":{"yearly":"2026-12-16T12:00:00Z"},"lastDumpHash":"abc","pathMtimes":{},"auditArchived":{}}`), &st); err != nil {
		t.Fatal(err)
	}
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	oldPrefix := cfg.B2Prefix
	cfg.B2Prefix = "backups"
	t.Cleanup(func() { cfg.B2Prefix = oldPrefix })
	store := newFakeStore()
	backupPass(store, &st, &backupBackoff{}, time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC))
	if st.LastBackupKey["yearly"] == "" {
		t.Fatal("yearly with time but no key did not store a copy")
	}
}

func TestPruneDBTier_KeepsNewest(t *testing.T) {
	store := newFakeStore()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	// Only object, older than maxAge.
	store.listFiles = []File{{FileName: "backups/db/daily/old.dump", UploadTimestamp: now.Add(-30 * 24 * time.Hour).UnixMilli()}}
	if err := pruneDBTier(store, tier{name: "daily", maxAge: 7 * 24 * time.Hour}, "backups/db/daily/", now); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 0 {
		t.Errorf("deleted %v, want nothing (only object is newest)", store.deleted)
	}

	// Expired plus a newer expired object: delete all but newest.
	store = newFakeStore()
	store.listFiles = []File{
		{FileName: "backups/db/daily/a.dump", UploadTimestamp: now.Add(-30 * 24 * time.Hour).UnixMilli()},
		{FileName: "backups/db/daily/b.dump", UploadTimestamp: now.Add(-20 * 24 * time.Hour).UnixMilli()},
		{FileName: "backups/db/daily/c.dump", UploadTimestamp: now.Add(-10 * 24 * time.Hour).UnixMilli()},
	}
	if err := pruneDBTier(store, tier{name: "daily", maxAge: 7 * 24 * time.Hour}, "backups/db/daily/", now); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 2 {
		t.Fatalf("deleted %v, want a and b", store.deleted)
	}
	for _, d := range store.deleted {
		if d == "c.dump" {
			t.Error("newest c.dump deleted")
		}
	}
	// Non-expired newest + expired older.
	store = newFakeStore()
	store.listFiles = []File{
		{FileName: "backups/db/daily/a.dump", UploadTimestamp: now.Add(-30 * 24 * time.Hour).UnixMilli()},
		{FileName: "backups/db/daily/c.dump", UploadTimestamp: now.Add(-time.Hour).UnixMilli()},
	}
	if err := pruneDBTier(store, tier{name: "daily", maxAge: 7 * 24 * time.Hour}, "backups/db/daily/", now); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "backups/db/daily/a.dump" {
		t.Errorf("deleted %v, want [backups/db/daily/a.dump]", store.deleted)
	}
}

func TestBackupPass_FailedUploadBacksOff(t *testing.T) {
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	oldPrefix := cfg.B2Prefix
	cfg.B2Prefix = "backups"
	t.Cleanup(func() { cfg.B2Prefix = oldPrefix })

	store := newFakeStore()
	store.uploadErr = errors.New("b2: 503")
	st := &localState{LastBackupAt: map[string]string{}, LastBackupKey: map[string]string{}, LastBackupHash: map[string]string{}, PathMtimes: map[string]string{}, AuditArchived: map[string]string{}}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	b := &backupBackoff{}
	backupPass(store, st, b, now)
	if b.wait == 0 || b.nextAllowed.IsZero() {
		t.Fatal("failed upload did not back off")
	}
	if len(store.uploaded) != 0 {
		t.Errorf("uploads recorded despite error: %v", store.uploaded)
	}
}

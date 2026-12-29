package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestWALConfirmedWhileADumpUploads: a dump upload holds backupMu for many
// minutes on a slow line. The change log is confirmed meanwhile, the state
// file (which /health/backup reads) says so, and the dump pass that saves
// its older copy of the state afterwards does not put the old time back.
func TestWALConfirmedWhileADumpUploads(t *testing.T) {
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(t.TempDir(), "state.json") })
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	oldSwitch, oldArch := walSwitchFunc, walArchivedFunc
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	walSwitchFunc = func() (string, error) { return "A", nil }
	walArchivedFunc = func() (string, error) { return "A", nil }
	pgBackRestSetupOK.Store(true)
	t.Cleanup(func() {
		pgBackRestExists, pgUnitExists = oldAvail, oldExists
		walSwitchFunc, walArchivedFunc = oldSwitch, oldArch
		pgBackRestSetupOK.Store(false)
		walConfirmedAt = ""
	})

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	stamp := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	st := &localState{RestoreCheckedAt: stamp(-time.Hour),
		LastBackupAt: map[string]string{"wal": stamp(-20 * time.Minute), "daily": stamp(-time.Hour)}}
	if err := saveState(st); err != nil {
		t.Fatal(err)
	}

	backupMu.Lock() // the upload
	done := make(chan struct{})
	go func() { walPass(now); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the change log check waited for the dump")
	}
	onDisk, err := loadState()
	if err != nil || onDisk.LastBackupAt["wal"] != stamp(0) || onDisk.LastBackupAt["daily"] != stamp(-time.Hour) {
		t.Errorf("state file = %v (%v), want wal at now and daily kept", onDisk, err)
	}
	if !backupsProven(st, now) {
		t.Error("backups are not proven although the change log was just confirmed")
	}
	st.LastBackupAt["daily"] = stamp(0)
	if err := saveState(st); err != nil {
		t.Fatal(err)
	}
	backupMu.Unlock()
	onDisk, _ = loadState()
	if onDisk.LastBackupAt["wal"] != stamp(0) || onDisk.LastBackupAt["daily"] != stamp(0) {
		t.Errorf("after the dump pass saved: %v, want both at now", onDisk.LastBackupAt)
	}

	// Not due again within five minutes, and nothing at all before setup.
	walSwitchFunc = func() (string, error) { t.Error("checked although not due"); return "A", nil }
	walPass(now.Add(time.Minute))
	pgBackRestSetupOK.Store(false)
	walPass(now.Add(time.Hour))
}

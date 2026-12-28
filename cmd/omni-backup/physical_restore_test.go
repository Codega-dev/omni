package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// physHarness replaces the physical-restore seams with a recorder and a
// fake unit/data-directory state, so tests can drive every step and its
// failure without a server, a unit, or a repository.
type physHarness struct {
	events    []string
	running   bool
	startN    int
	stopN     int
	renameN   int
	failAt    string // "", "stop", "move", "restore", "place", "start", "wait", "extupdate"
	installed string
	backup    usableBackup
	// dumpRestored records whether performRestoreFunc ran.
	dumpRestored bool
}

func (h *physHarness) record(ev string) { h.events = append(h.events, ev) }

func (h *physHarness) install(t *testing.T, dataDir string) {
	t.Helper()
	oldStop, oldStart, oldRunning, oldRename, oldRemove, oldMake, oldRestore, oldWait, oldExt, oldInstalled, oldPlace, oldUse, oldPerform, oldExists, oldNewest, oldRender := pgUnitStopFunc, pgUnitStartFunc, pgUnitRunningFunc, renameDataDirFunc, removeDataDirFunc, makeDataDirFunc, livePgBackRestRestoreFunc, waitLiveRecoveryFunc, liveExtensionUpdateFunc, installedTimescaleVersionFunc, placeTimescaleFunc, databaseInUseFunc, performRestoreFunc, pgBackRestExists, newestUsableBackupFunc, renderPgBackRestConfigFunc
	t.Cleanup(func() {
		pgUnitStopFunc, pgUnitStartFunc, pgUnitRunningFunc, renameDataDirFunc, removeDataDirFunc, makeDataDirFunc, livePgBackRestRestoreFunc, waitLiveRecoveryFunc, liveExtensionUpdateFunc, installedTimescaleVersionFunc, placeTimescaleFunc, databaseInUseFunc, performRestoreFunc, pgBackRestExists, newestUsableBackupFunc, renderPgBackRestConfigFunc = oldStop, oldStart, oldRunning, oldRename, oldRemove, oldMake, oldRestore, oldWait, oldExt, oldInstalled, oldPlace, oldUse, oldPerform, oldExists, oldNewest, oldRender
	})
	h.running = true
	pgUnitStopFunc = func() error {
		h.stopN++
		h.record("stop")
		if h.failAt == "stop" && h.stopN == 1 {
			return errors.New("stop failed")
		}
		h.running = false
		return nil
	}
	pgUnitStartFunc = func() error {
		h.startN++
		h.record("start")
		if h.failAt == "start" && h.startN == 1 {
			return errors.New("start failed")
		}
		h.running = true
		return nil
	}
	pgUnitRunningFunc = func() bool { return h.running }
	renameDataDirFunc = func(src, dst string) error {
		h.renameN++
		h.record("rename " + src + " -> " + dst)
		if h.failAt == "move" && h.renameN == 1 && src == dataDir {
			return errors.New("move failed")
		}
		return os.Rename(src, dst)
	}
	removeDataDirFunc = func(path string) error {
		h.record("remove " + path)
		return os.RemoveAll(path)
	}
	makeDataDirFunc = func(path string) error {
		h.record("mkdir " + path)
		return os.MkdirAll(path, 0700)
	}
	livePgBackRestRestoreFunc = func(label string) error {
		h.record("restore " + label)
		if h.failAt == "restore" {
			return errors.New("restore failed")
		}
		return nil
	}
	waitLiveRecoveryFunc = func() error {
		h.record("wait")
		if h.failAt == "wait" {
			return errors.New("wait failed")
		}
		return nil
	}
	liveExtensionUpdateFunc = func() error {
		h.record("extupdate")
		if h.failAt == "extupdate" {
			return errors.New("extupdate failed")
		}
		return nil
	}
	installedTimescaleVersionFunc = func() (string, error) { return h.installed, nil }
	placeTimescaleFunc = func(version string) (func(), error) {
		h.record("place " + version)
		if h.failAt == "place" {
			return nil, errors.New("place failed")
		}
		return func() { h.record("unplace") }, nil
	}
	databaseInUseFunc = func() (bool, error) { return false, nil }
	performRestoreFunc = func([]byte) error {
		h.dumpRestored = true
		h.record("dump-restore")
		return nil
	}
	pgBackRestExists = func() bool { return true }
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return h.backup, true, nil }
	renderPgBackRestConfigFunc = func() error {
		h.record("render-config")
		return nil
	}
}

// setupPhys sets cfg.PgDataDir to a fresh directory holding a sentinel
// file, and returns the harness and the data dir.
func setupPhys(t *testing.T, h *physHarness) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sentinel"), []byte("fresh"), 0600); err != nil {
		t.Fatal(err)
	}
	withCfg(t, func(c *Config) { c.PgDataDir = dir })
	h.install(t, dir)
	return dir
}

func TestPhysicalRestore_SuccessOrder(t *testing.T) {
	h := &physHarness{installed: "2.32.3", backup: usableBackup{Label: "20260103-120000F", TimescaleDB: "2.32.0"}}
	dir := setupPhys(t, h)
	backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
	if err := restoreIfNeeded(restoreStore{latest: backup}, &localState{}); err != nil {
		t.Fatal(err)
	}
	if h.dumpRestored {
		t.Fatal("dump was downloaded on a successful physical restore")
	}
	// The exact calls, in order: render-config, stop, move the fresh
	// directory to <dir>.fresh, mkdir the new data directory, restore
	// the backup's label, place the backup's TimescaleDB version,
	// start, wait, extension update, remove the moved-aside directory,
	// then the deferred unplace.
	want := []string{
		"render-config",
		"stop",
		"rename " + dir + " -> " + dir + ".fresh",
		"mkdir " + dir,
		"restore 20260103-120000F",
		"place 2.32.0",
		"start",
		"wait",
		"extupdate",
		"remove " + dir + ".fresh",
		"unplace",
	}
	if len(h.events) != len(want) {
		t.Fatalf("events %v, want exactly %v", h.events, want)
	}
	for i := range want {
		if h.events[i] != want[i] {
			t.Fatalf("events %v, want exactly %v", h.events, want)
		}
	}
	if h.startN != 1 || h.stopN != 1 {
		t.Fatalf("startN=%d stopN=%d, want 1 each", h.startN, h.stopN)
	}
	// The moved-aside fresh directory is gone and the new one is in place.
	if _, err := os.Stat(filepath.Join(dir, "sentinel")); err == nil {
		t.Error("fresh sentinel still in the data directory")
	}
	if _, err := os.Stat(dir + ".fresh"); !os.IsNotExist(err) {
		t.Errorf("moved-aside directory still exists: %v", err)
	}
	if !h.running {
		t.Error("unit not running after success")
	}
}

func TestPhysicalRestore_FailureFallsBackToDump(t *testing.T) {
	for _, failAt := range []string{"stop", "move", "restore", "place", "start", "wait", "extupdate"} {
		t.Run(failAt, func(t *testing.T) {
			h := &physHarness{failAt: failAt, installed: "2.32.3",
				backup: usableBackup{Label: "L1", TimescaleDB: "2.32.0"}}
			dir := setupPhys(t, h)
			backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
			if err := restoreIfNeeded(restoreStore{latest: backup}, &localState{}); err != nil {
				t.Fatal(err)
			}
			if !h.dumpRestored {
				t.Fatalf("events %v: dump was not restored after %s failure", h.events, failAt)
			}
			if h.startN < 1 {
				t.Fatalf("events %v: unit was not started after %s failure", h.events, failAt)
			}
			if !h.running {
				t.Fatalf("events %v: unit not running after %s failure", h.events, failAt)
			}
			// The fresh directory is back (or never left).
			if _, err := os.Stat(filepath.Join(dir, "sentinel")); err != nil {
				t.Errorf("events %v: fresh sentinel missing after %s failure: %v", h.events, failAt, err)
			}
			if _, err := os.Stat(dir + ".fresh"); !os.IsNotExist(err) {
				t.Errorf("events %v: moved-aside directory left after %s failure", h.events, failAt)
			}
			// The dump restore comes after the failed attempt.
			di := -1
			for i, ev := range h.events {
				if ev == "dump-restore" {
					di = i
				}
			}
			if di < 1 {
				t.Fatalf("events %v: dump restore not after the attempt", h.events)
			}
		})
	}
}

func TestPhysicalRestore_NewestTimescaleStopsWithExistingMessage(t *testing.T) {
	h := &physHarness{installed: "2.32.0", backup: usableBackup{Label: "L1", TimescaleDB: "2.32.3"}}
	dir := setupPhys(t, h)
	backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
	err := restoreIfNeeded(restoreStore{latest: backup}, &localState{})
	if err == nil || !strings.Contains(err.Error(), "the backup needs TimescaleDB 2.32.3 and this server has 2.32.0: update the TimescaleDB package, then start omni-backup again") {
		t.Fatalf("err = %v, want the existing newer-TimescaleDB message", err)
	}
	// The real start path must stop, not fall back to a dump.
	if h.dumpRestored {
		t.Errorf("events %v: dump restored after too-new TimescaleDB", h.events)
	}
	if !h.running {
		t.Error("unit not running after the failure")
	}
	// The version is read before the unit is stopped, so a too-new
	// backup fails without stopping or moving anything.
	if h.stopN != 0 || h.renameN != 0 {
		t.Errorf("events %v: unit stopped or directory moved before the version check", h.events)
	}
	if _, err := os.Stat(filepath.Join(dir, "sentinel")); err != nil {
		t.Errorf("fresh sentinel missing: %v", err)
	}
}

func TestPgBackRestRestoreCommand_RunuserAndFlags(t *testing.T) {
	name, args := pgBackRestRestoreCommand("LBL", "/var/lib/pgsql/18/data", true)
	if name != "runuser" || len(args) < 4 || args[0] != "-u" || args[1] != "postgres" || args[2] != "--" || args[3] != "pgbackrest" {
		t.Fatalf("root: %s %v", name, args)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--stanza=omni", "--set=LBL", "--pg1-path=/var/lib/pgsql/18/data"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %v missing %q", args, want)
		}
	}
	if !strings.Contains(joined, " restore ") && !strings.HasSuffix(joined, " restore") && !strings.Contains(joined, "restore") {
		t.Errorf("args %v missing restore command", args)
	}
	if strings.Contains(joined, "--backup-id") {
		t.Errorf("args %v must not use --backup-id", args)
	}
	name, args = pgBackRestRestoreCommand("LBL", "/data", false)
	if name != "pgbackrest" {
		t.Fatalf("non-root: %s %v", name, args)
	}
}

func TestRestoreIfNeeded_NoPgBackRestBinaryGoesToDump(t *testing.T) {
	oldUse, oldRestore, oldExists := databaseInUseFunc, performRestoreFunc, pgBackRestExists
	t.Cleanup(func() { databaseInUseFunc, performRestoreFunc, pgBackRestExists = oldUse, oldRestore, oldExists })
	databaseInUseFunc = func() (bool, error) { return false, nil }
	pgBackRestExists = func() bool { return false }
	restored := false
	performRestoreFunc = func([]byte) error { restored = true; return nil }
	backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
	if err := restoreIfNeeded(restoreStore{latest: backup}, &localState{}); err != nil || !restored {
		t.Errorf("err=%v restored=%v, want dump restore", err, restored)
	}
	// No dump: blank start.
	restored = false
	if err := restoreIfNeeded(restoreStore{}, &localState{}); err != nil || restored {
		t.Errorf("no dump: err=%v restored=%v, want blank start", err, restored)
	}
}

func TestRestoreIfNeeded_InfoStatus1And2GoToDump(t *testing.T) {
	for _, code := range []int{1, 2} {
		t.Run("status", func(t *testing.T) {
			r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
				if name == pgBin("psql") {
					return []byte("180001\n"), nil
				}
				if name == "pgbackrest" {
					return []byte(`[{"name":"omni","status":{"code":` + intToString(code) + `,"message":"no backup"},"db":[],"backup":[]}]`), nil
				}
				return nil, nil
			}}
			withRunner(t, r)
			oldUse, oldRestore, oldExists, oldRender := databaseInUseFunc, performRestoreFunc, pgBackRestExists, renderPgBackRestConfigFunc
			t.Cleanup(func() {
				databaseInUseFunc, performRestoreFunc, pgBackRestExists, renderPgBackRestConfigFunc = oldUse, oldRestore, oldExists, oldRender
			})
			databaseInUseFunc = func() (bool, error) { return false, nil }
			pgBackRestExists = func() bool { return true }
			renderPgBackRestConfigFunc = func() error { return nil }
			restored := false
			performRestoreFunc = func([]byte) error { restored = true; return nil }
			backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
			if err := restoreIfNeeded(restoreStore{latest: backup}, &localState{}); err != nil || !restored {
				t.Errorf("status %d: err=%v restored=%v, want dump restore", code, err, restored)
			}
			// No dump: blank start.
			restored = false
			if err := restoreIfNeeded(restoreStore{}, &localState{}); err != nil || restored {
				t.Errorf("status %d no dump: err=%v restored=%v, want blank start", code, err, restored)
			}
		})
	}
}

func intToString(n int) string {
	if n == 1 {
		return "1"
	}
	return "2"
}

func TestRestoreIfNeeded_InfoErrorStopsStart(t *testing.T) {
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		if name == pgBin("psql") {
			return []byte("180001\n"), nil
		}
		if name == "pgbackrest" {
			return nil, errors.New("B2 unreachable")
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldUse, oldRestore, oldExists, oldRender := databaseInUseFunc, performRestoreFunc, pgBackRestExists, renderPgBackRestConfigFunc
	t.Cleanup(func() {
		databaseInUseFunc, performRestoreFunc, pgBackRestExists, renderPgBackRestConfigFunc = oldUse, oldRestore, oldExists, oldRender
	})
	databaseInUseFunc = func() (bool, error) { return false, nil }
	pgBackRestExists = func() bool { return true }
	renderPgBackRestConfigFunc = func() error { return nil }
	restored := false
	performRestoreFunc = func([]byte) error { restored = true; return nil }
	backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
	if err := restoreIfNeeded(restoreStore{latest: backup}, &localState{}); err == nil || restored {
		t.Errorf("err=%v restored=%v, want start failure and no dump restore", err, restored)
	}
}

func TestRestoreIfNeeded_ListErrorStopsStart(t *testing.T) {
	oldUse, oldRestore, oldExists := databaseInUseFunc, performRestoreFunc, pgBackRestExists
	t.Cleanup(func() { databaseInUseFunc, performRestoreFunc, pgBackRestExists = oldUse, oldRestore, oldExists })
	databaseInUseFunc = func() (bool, error) { return false, nil }
	pgBackRestExists = func() bool { return false }
	restored := false
	performRestoreFunc = func([]byte) error { restored = true; return nil }
	if err := restoreIfNeeded(restoreStore{listErr: errors.New("503")}, &localState{}); err == nil || restored {
		t.Errorf("err=%v restored=%v, want start failure", err, restored)
	}
}

func TestRestoreIfNeeded_GuardNoStopNoRestore(t *testing.T) {
	for _, c := range []struct {
		name   string
		inUse  bool
		useErr error
	}{
		{name: "holds tables", inUse: true},
		{name: "cannot be asked", useErr: errors.New("down")},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &physHarness{installed: "2.32.3", backup: usableBackup{Label: "L1"}}
			setupPhys(t, h)
			databaseInUseFunc = func() (bool, error) { return c.inUse, c.useErr }
			backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
			err := restoreIfNeeded(restoreStore{latest: backup}, &localState{})
			if c.useErr != nil && err == nil {
				t.Fatal("cannot be asked: want error")
			}
			if c.useErr == nil && err != nil {
				t.Fatalf("holds tables: err = %v, want nil", err)
			}
			if h.stopN != 0 || h.dumpRestored {
				t.Errorf("events %v: unit stopped or dump restored", h.events)
			}
		})
	}
}

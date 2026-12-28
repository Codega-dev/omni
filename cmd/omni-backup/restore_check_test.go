package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setScratch(t *testing.T, dir string) {
	t.Helper()
	old := scratchDirFunc
	scratchDirFunc = func() string { return dir }
	t.Cleanup(func() { scratchDirFunc = old })
}

// restoreStub installs the runTestRestore seams, recording calls.
type restoreStub struct {
	scratch    string
	live       []string
	scratchTbl string
	replay     string
	waitErr    error
	free       uint64
	size       int64
	liveSeen   bool
	restoreArg []string
	stopped    bool
}

func (s *restoreStub) install(t *testing.T) {
	t.Helper()
	oldLive, oldSize, oldFree := liveTablesFunc, dbSizeFunc, freeBytesFunc
	oldInfo, oldRestore, oldPlace, oldWait := newestUsableBackupFunc, pgBackRestRestoreFunc, placeTimescaleFunc, scratchWaitFunc
	oldPsql, oldRun := scratchPsql, runScratchCmd
	liveTablesFunc = func() ([]string, error) { s.liveSeen = true; return s.live, nil }
	dbSizeFunc = func() (int64, error) { return s.size, nil }
	freeBytesFunc = func(string) (uint64, error) { return s.free, nil }
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return usableBackup{Label: "L1"}, true, nil }
	pgBackRestRestoreFunc = func(label, sc string) error { s.restoreArg = []string{label, sc}; return nil }
	placeTimescaleFunc = func(string) (func(), error) { return func() {}, nil }
	scratchWaitFunc = func(string, int) error { return s.waitErr }
	scratchPsql = func(_ string, _ int, _, sql string) (string, error) {
		if strings.Contains(sql, "pg_last_xact_replay") {
			return s.replay, nil
		}
		if strings.Contains(sql, "pg_tables") {
			return s.scratchTbl, nil
		}
		return "", nil
	}
	runScratchCmd = func(name string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-D "+s.scratch+" stop -m immediate" {
			s.stopped = true
		}
		return nil, nil
	}
	t.Cleanup(func() {
		liveTablesFunc, dbSizeFunc, freeBytesFunc = oldLive, oldSize, oldFree
		newestUsableBackupFunc, pgBackRestRestoreFunc, placeTimescaleFunc, scratchWaitFunc = oldInfo, oldRestore, oldPlace, oldWait
		scratchPsql, runScratchCmd = oldPsql, oldRun
	})
}

func TestRunTestRestore_FailureStopsAndRemovesScratch(t *testing.T) {
	dir := t.TempDir()
	scratch := filepath.Join(dir, "test-restore")
	setScratch(t, scratch)
	if err := os.MkdirAll(scratch, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "stale"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	withCfg(t, func(c *Config) { c.PGDatabase = "omni" })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	stub := &restoreStub{scratch: scratch, live: []string{"alpha"}, scratchTbl: "alpha", replay: "1766950000", waitErr: errors.New("recovery timeout"), free: 1000, size: 100}
	stub.install(t)
	st := &localState{LastBackupAt: map[string]string{"wal": now.Format(time.RFC3339)}}
	ran, err := runTestRestore(st, now)
	if !ran || err == nil {
		t.Fatalf("ran=%v err=%v want failure", ran, err)
	}
	if !stub.stopped {
		t.Error("failure: scratch server not stopped")
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Error("failure: scratch dir not removed")
	}
}

func TestRunTestRestore_TableCreatedDuringRestoreNotRequired(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "test-restore")
	setScratch(t, scratch)
	withCfg(t, func(c *Config) { c.PGDatabase = "omni" })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	// liveTables snapshot is taken before the restore; "newtable" only
	// exists in the scratch copy, so it must not be required.
	stub := &restoreStub{scratch: scratch, live: []string{"alpha"}, scratchTbl: "alpha\nnewtable", replay: "", free: 1000, size: 100}
	stub.install(t)
	st := &localState{LastBackupAt: map[string]string{"wal": now.Format(time.RFC3339)}}
	ran, err := runTestRestore(st, now)
	if !ran || err != nil {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if !stub.liveSeen {
		t.Error("live tables not recorded before restore")
	}
}

func TestRunScratchCtl_RunsAsPostgres(t *testing.T) {
	oldRun, oldNice := runScratchCmd, scratchNicePrefix
	var gotName string
	var gotArgs []string
	runScratchCmd = func(name string, args ...string) ([]byte, error) {
		// Emulate the real runScratchCmd root wrapping.
		n, a := asPostgresCmd(name, args, true)
		gotName, gotArgs = n, a
		return nil, nil
	}
	scratchNicePrefix = func() []string { return nil }
	t.Cleanup(func() { runScratchCmd, scratchNicePrefix = oldRun, oldNice })
	if err := runScratchCtl("/scratch", 55432); err != nil {
		t.Fatal(err)
	}
	if gotName != "runuser" || len(gotArgs) < 4 || gotArgs[0] != "-u" || gotArgs[1] != "postgres" || gotArgs[2] != "--" || gotArgs[3] != pgBin("pg_ctl") {
		t.Fatalf("got %s %v", gotName, gotArgs)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"-D /scratch", "start", "-p 55432", "-k /scratch", "listen_addresses=''", "archive_mode=off", "shared_buffers=64MB"} {
		if !strings.Contains(joined, want) {
			t.Errorf("cmd %q missing %q", joined, want)
		}
	}
}

func TestScratchPsql_RunsAsPostgres(t *testing.T) {
	oldRun := runScratchCmd
	var gotName string
	var gotArgs []string
	runScratchCmd = func(name string, args ...string) ([]byte, error) {
		n, a := asPostgresCmd(name, args, true)
		gotName, gotArgs = n, a
		return []byte(" f\n"), nil
	}
	t.Cleanup(func() { runScratchCmd = oldRun })
	v, err := scratchPsql("/scratch", 55432, "omni", "SELECT pg_is_in_recovery()")
	if err != nil || v != "f" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if gotName != "runuser" || len(gotArgs) < 4 || gotArgs[0] != "-u" || gotArgs[1] != "postgres" || gotArgs[2] != "--" || gotArgs[3] != pgBin("psql") {
		t.Fatalf("got %s %v", gotName, gotArgs)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"-h /scratch", "-p 55432", "-U postgres", "-d omni", "SELECT pg_is_in_recovery()"} {
		if !strings.Contains(joined, want) {
			t.Errorf("cmd %q missing %q", joined, want)
		}
	}
}

func TestRunTestRestore_DoesNotHoldBackupMuDuringRestore(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "test-restore")
	setScratch(t, scratch)
	withCfg(t, func(c *Config) { c.PGDatabase = "omni" })
	stub := &restoreStub{scratch: scratch, live: []string{"alpha"}, scratchTbl: "alpha", replay: "", free: 1000, size: 100}
	stub.install(t)
	oldRestore := pgBackRestRestoreFunc
	unlocked := false
	pgBackRestRestoreFunc = func(label, sc string) error {
		if backupMu.TryLock() {
			unlocked = true
			backupMu.Unlock()
		}
		return oldRestore(label, sc)
	}
	st := &localState{LastBackupAt: map[string]string{"wal": time.Now().Format(time.RFC3339)}}
	if _, err := runTestRestore(st, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !unlocked {
		t.Error("backupMu held during restore")
	}
}

func TestRecordRestoreCheck_Concurrent(t *testing.T) {
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(t.TempDir(), "state.json") })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	st := &localState{LastBackupAt: map[string]string{}}
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			if i%2 == 0 {
				recordRestoreCheckPass(st, now)
			} else {
				recordRestoreCheckFailure(st, now, errors.New("boom"))
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	// Lock is free afterwards and state is in one of the two recorded forms.
	if !backupMu.TryLock() {
		t.Fatal("backupMu still held")
	}
	backupMu.Unlock()
	if st.RestoreCheckedAt != "" && st.RestoreCheckError != "" {
		t.Errorf("mixed state %+v", st)
	}
}

func TestBackupsProven(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	mk := func(checked, wal string) *localState {
		return &localState{RestoreCheckedAt: checked, LastBackupAt: map[string]string{"wal": wal}}
	}
	if backupsProven(mk("", now.Format(time.RFC3339)), now) {
		t.Error("no test restore yet: proven")
	}
	if !backupsProven(mk(now.Add(-34*24*time.Hour).Format(time.RFC3339), now.Add(-14*time.Minute).Format(time.RFC3339)), now) {
		t.Error("34d old check, wal 14m: not proven")
	}
	if backupsProven(mk(now.Add(-36*24*time.Hour).Format(time.RFC3339), now.Format(time.RFC3339)), now) {
		t.Error("36d old check: proven")
	}
	if backupsProven(mk(now.Format(time.RFC3339), now.Add(-16*time.Minute).Format(time.RFC3339)), now) {
		t.Error("wal 16m: proven")
	}
	if backupsProven(mk("not-a-time", now.Format(time.RFC3339)), now) {
		t.Error("unparseable checked: proven")
	}
	if backupsProven(mk(now.Format(time.RFC3339), "junk"), now) {
		t.Error("unparseable wal: proven")
	}
	// A failed test restore after a passed one: RestoreCheckedAt cleared.
	// Point the state file at a temp dir so saveState cannot write
	// into the package directory.
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(t.TempDir(), "state.json") })
	st := mk(now.Format(time.RFC3339), now.Format(time.RFC3339))
	recordRestoreCheckFailure(st, now, errors.New("boom"))
	if backupsProven(st, now) {
		t.Error("failed after pass: proven")
	}
}

func TestRestoreCheckDue_Failure24h(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	failed := now.Add(-23 * time.Hour).Format(time.RFC3339)
	if restoreCheckDue("", "boom", failed, now) {
		t.Error("failure 23h old: due")
	}
	if !restoreCheckDue("", "boom", now.Add(-25*time.Hour).Format(time.RFC3339), now) {
		t.Error("failure 25h old: not due")
	}
	// Empty RestoreCheckedAt must not make it due: failure time alone decides.
	if restoreCheckDue("", "boom", failed, now) {
		t.Error("empty checkedAt made failure due")
	}
	if !restoreCheckDue("", "", "", now) {
		t.Error("never checked: not due")
	}
	if !restoreCheckDue(now.Add(-31*24*time.Hour).Format(time.RFC3339), "", "", now) {
		t.Error("31d old pass: not due")
	}
}

func TestRecordRestoreCheck_PassAndFail(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(dir, "state.json") })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	st := &localState{LastBackupAt: map[string]string{}, RestoreCheckError: "old", RestoreCheckFailedAt: "x"}
	recordRestoreCheckPass(st, now)
	if st.RestoreCheckedAt == "" || st.RestoreCheckError != "" || st.RestoreCheckFailedAt != "" {
		t.Fatalf("pass: %+v", st)
	}
	recordRestoreCheckFailure(st, now, errors.New("nope"))
	if st.RestoreCheckedAt != "" || st.RestoreCheckError != "nope" || st.RestoreCheckFailedAt == "" {
		t.Fatalf("fail: %+v", st)
	}
}

func TestScratchServerArgs(t *testing.T) {
	args := scratchServerArgs("/scratch", 55432)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p 55432", "-k /scratch", "listen_addresses=''", "archive_mode=off"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
}

func TestBackupPass_PausedTiersPruneOnly(t *testing.T) {
	old := dumpDBFunc
	dumps := 0
	dumpDBFunc = func() ([]byte, error) { dumps++; return []byte("dump"), nil }
	t.Cleanup(func() { dumpDBFunc = old })
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	store := newFakeStore()
	store.listFiles = []File{
		{FileName: "backups/db/5min/a.dump", UploadTimestamp: now.Add(-2 * time.Hour).UnixMilli()},
		{FileName: "backups/db/5min/b.dump", UploadTimestamp: now.Add(-90 * time.Minute).UnixMilli()},
		{FileName: "backups/db/hourly/a.dump", UploadTimestamp: now.Add(-25 * time.Hour).UnixMilli()},
		{FileName: "backups/db/hourly/b.dump", UploadTimestamp: now.Add(-24 * time.Hour).UnixMilli()},
	}
	st := &localState{
		RestoreCheckedAt: now.Add(-time.Hour).Format(time.RFC3339),
		LastBackupAt: map[string]string{
			"wal": now.Format(time.RFC3339), "5min": now.Add(-time.Minute).Format(time.RFC3339),
			"hourly": now.Add(-time.Minute).Format(time.RFC3339), "daily": now.Add(-25 * time.Hour).Format(time.RFC3339),
		},
		LastBackupKey: map[string]string{"5min": "k", "hourly": "k", "daily": "k"},
	}
	backupPass(store, st, &backupBackoff{}, now)
	if dumps != 1 {
		t.Fatalf("dumps=%d want 1 (daily only)", dumps)
	}
	for _, name := range []string{"5min", "hourly", "daily"} {
		if st.LastBackupKey[name] == "" {
			t.Errorf("%s key empty", name)
		}
	}
	if len(store.deleted) != 2 {
		t.Fatalf("deleted %v want 2 older expired", store.deleted)
	}
	for _, d := range store.deleted {
		if strings.HasSuffix(d, "/b.dump") {
			t.Errorf("newest %s deleted", d)
		}
	}
	// Unproven: frequent tiers run again.
	st.RestoreCheckedAt = ""
	dumps = 0
	store = newFakeStore()
	st.LastBackupAt["5min"] = now.Add(-6 * time.Minute).Format(time.RFC3339)
	backupPass(store, st, &backupBackoff{}, now.Add(6*time.Minute))
	if dumps != 1 {
		t.Fatalf("unproven dumps=%d want 1", dumps)
	}
	if len(store.uploaded) == 0 {
		t.Fatal("unproven: no upload")
	}
}

func TestRunTestRestore_PassAndCleanup(t *testing.T) {
	dir := t.TempDir()
	scratch := filepath.Join(dir, "test-restore")
	setScratch(t, scratch)
	// Leftover from a crash.
	if err := os.MkdirAll(scratch, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "stale"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	withCfg(t, func(c *Config) { c.PGDatabase = "omni" })
	var stopped bool
	oldRun := runScratchCmd
	runScratchCmd = func(name string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-D "+scratch+" stop -m immediate" {
			stopped = true
		}
		return nil, nil
	}
	t.Cleanup(func() { runScratchCmd = oldRun })
	oldLive, oldSize, oldFree := liveTablesFunc, dbSizeFunc, freeBytesFunc
	liveTablesFunc = func() ([]string, error) { return []string{"alpha", "beta"}, nil }
	dbSizeFunc = func() (int64, error) { return 100, nil }
	freeBytesFunc = func(string) (uint64, error) { return 1000, nil }
	oldInfo, oldRestore, oldPlace, oldWait := newestUsableBackupFunc, pgBackRestRestoreFunc, placeTimescaleFunc, scratchWaitFunc
	newestUsableBackupFunc = func() (usableBackup, bool, error) {
		return usableBackup{Label: "L1", Stop: now}, true, nil
	}
	var restoreArgs []string
	pgBackRestRestoreFunc = func(label, s string) error {
		restoreArgs = []string{label, s}
		return nil
	}
	placeTimescaleFunc = func(string) (func(), error) { return func() {}, nil }
	scratchWaitFunc = func(string, int) error { return nil }
	oldPsql := scratchPsql
	scratchPsql = func(s string, port int, db, sql string) (string, error) {
		switch {
		case strings.Contains(sql, "pg_last_xact_replay"):
			return strconv.FormatInt(now.Unix(), 10), nil
		case strings.Contains(sql, "pg_tables"):
			return "alpha\nbeta\n", nil
		}
		return "", nil
	}
	t.Cleanup(func() {
		liveTablesFunc, dbSizeFunc, freeBytesFunc = oldLive, oldSize, oldFree
		newestUsableBackupFunc, pgBackRestRestoreFunc, placeTimescaleFunc, scratchWaitFunc = oldInfo, oldRestore, oldPlace, oldWait
		scratchPsql = oldPsql
	})
	st := &localState{LastBackupAt: map[string]string{"wal": now.Format(time.RFC3339)}}
	ran, err := runTestRestore(st, now)
	if !ran || err != nil {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if restoreArgs[0] != "L1" || restoreArgs[1] != scratch {
		t.Fatalf("restore args %v", restoreArgs)
	}
	if !stopped {
		t.Error("scratch server not stopped")
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Error("scratch dir not removed")
	}
}

func TestRunTestRestore_MissingLiveTableFails(t *testing.T) {
	dir := t.TempDir()
	setScratch(t, filepath.Join(dir, "test-restore"))
	withCfg(t, func(c *Config) { c.PGDatabase = "omni" })
	oldRun := runScratchCmd
	runScratchCmd = func(string, ...string) ([]byte, error) { return nil, nil }
	t.Cleanup(func() { runScratchCmd = oldRun })
	oldLive, oldSize, oldFree := liveTablesFunc, dbSizeFunc, freeBytesFunc
	liveTablesFunc = func() ([]string, error) { return []string{"alpha"}, nil }
	dbSizeFunc = func() (int64, error) { return 1, nil }
	freeBytesFunc = func(string) (uint64, error) { return 1000, nil }
	oldInfo, oldRestore, oldWait, oldPsql := newestUsableBackupFunc, pgBackRestRestoreFunc, scratchWaitFunc, scratchPsql
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return usableBackup{Label: "L"}, true, nil }
	pgBackRestRestoreFunc = func(string, string) error { return nil }
	scratchWaitFunc = func(string, int) error { return nil }
	scratchPsql = func(_ string, _ int, _, sql string) (string, error) {
		if strings.Contains(sql, "pg_tables") {
			return "other\n", nil
		}
		return "1766950000", nil
	}
	t.Cleanup(func() {
		liveTablesFunc, dbSizeFunc, freeBytesFunc = oldLive, oldSize, oldFree
		newestUsableBackupFunc, pgBackRestRestoreFunc, scratchWaitFunc, scratchPsql = oldInfo, oldRestore, oldWait, oldPsql
	})
	st := &localState{LastBackupAt: map[string]string{"wal": time.Now().Format(time.RFC3339)}}
	if _, err := runTestRestore(st, time.Now()); err == nil {
		t.Fatal("missing live table: no error")
	}
}

func TestRunTestRestore_NoDiskDoesNotStart(t *testing.T) {
	setScratch(t, filepath.Join(t.TempDir(), "test-restore"))
	oldLive, oldSize, oldFree := liveTablesFunc, dbSizeFunc, freeBytesFunc
	liveTablesFunc = func() ([]string, error) { return []string{"a"}, nil }
	dbSizeFunc = func() (int64, error) { return 100, nil }
	freeBytesFunc = func(string) (uint64, error) { return 150, nil }
	oldInfo, oldRestore := newestUsableBackupFunc, pgBackRestRestoreFunc
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return usableBackup{Label: "L"}, true, nil }
	started := false
	pgBackRestRestoreFunc = func(string, string) error { started = true; return nil }
	t.Cleanup(func() {
		liveTablesFunc, dbSizeFunc, freeBytesFunc = oldLive, oldSize, oldFree
		newestUsableBackupFunc, pgBackRestRestoreFunc = oldInfo, oldRestore
	})
	st := &localState{LastBackupAt: map[string]string{}}
	if _, err := runTestRestore(st, time.Now()); err == nil {
		t.Fatal("no disk: no error")
	}
	if started {
		t.Error("restore started without disk")
	}
}

func TestTestRestorePass_NoBackRestRecordsNothing(t *testing.T) {
	oldExists := pgBackRestExists
	pgBackRestExists = func() bool { return false }
	t.Cleanup(func() { pgBackRestExists = oldExists })
	dir := t.TempDir()
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(dir, "state.json") })
	st := &localState{LastBackupAt: map[string]string{}}
	testRestorePass(st, time.Now())
	if st.RestoreCheckedAt != "" || st.RestoreCheckError != "" {
		t.Errorf("no pgBackRest recorded %+v", st)
	}
}

func TestTestRestorePass_NoUsableBackupRecordsNothing(t *testing.T) {
	oldExists := pgBackRestExists
	pgBackRestExists = func() bool { return true }
	t.Cleanup(func() { pgBackRestExists = oldExists })
	oldInfo := newestUsableBackupFunc
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return usableBackup{}, false, nil }
	t.Cleanup(func() { newestUsableBackupFunc = oldInfo })
	dir := t.TempDir()
	withCfg(t, func(c *Config) { c.StateFile = filepath.Join(dir, "state.json") })
	st := &localState{LastBackupAt: map[string]string{}}
	testRestorePass(st, time.Now())
	if st.RestoreCheckedAt != "" || st.RestoreCheckError != "" {
		t.Errorf("no usable backup recorded %+v", st)
	}
}

func TestAsPostgresCmd_RunuserWhenRoot(t *testing.T) {
	name, args := asPostgresCmd(pgBin("pg_ctl"), []string{"-D", "/scratch", "start"}, true)
	if name != "runuser" || len(args) < 4 || args[0] != "-u" || args[1] != "postgres" || args[2] != "--" {
		t.Fatalf("root: %s %v", name, args)
	}
	name, args = asPostgresCmd("psql", []string{"-c", "SELECT 1"}, false)
	if name != "psql" || len(args) != 2 {
		t.Fatalf("non-root: %s %v", name, args)
	}
}

func TestScratchDirFunc_BesideDataDir(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	cfg.PgDataDir = "/var/lib/pgsql/18/data"
	cfg.StateFile = "/var/lib/omni-backup/state.json"
	got := scratchDirFunc()
	if got != "/var/lib/pgsql/18/test-restore" {
		t.Errorf("scratchDirFunc() = %q, want /var/lib/pgsql/18/test-restore", got)
	}
	if strings.HasPrefix(got, filepath.Dir(cfg.StateFile)+string(filepath.Separator)) {
		t.Errorf("scratch %q is under the state file's directory %s", got, filepath.Dir(cfg.StateFile))
	}
}

func TestRunTestRestore_ChownFailureRecordsError(t *testing.T) {
	dir := t.TempDir()
	scratch := filepath.Join(dir, "test-restore")
	setScratch(t, scratch)
	withCfg(t, func(c *Config) {
		c.StateFile = filepath.Join(dir, "state.json")
		c.PGDatabase = "omni"
	})
	oldChown := chownFunc
	chownFunc = func(string, int, int) error { return errors.New("chown: permission denied") }
	t.Cleanup(func() { chownFunc = oldChown })
	oldLive, oldSize, oldFree := liveTablesFunc, dbSizeFunc, freeBytesFunc
	liveTablesFunc = func() ([]string, error) { return []string{"alpha"}, nil }
	dbSizeFunc = func() (int64, error) { return 100, nil }
	freeBytesFunc = func(string) (uint64, error) { return 1000, nil }
	oldInfo, oldRestore := newestUsableBackupFunc, pgBackRestRestoreFunc
	newestUsableBackupFunc = func() (usableBackup, bool, error) { return usableBackup{Label: "L1"}, true, nil }
	restored := false
	pgBackRestRestoreFunc = func(string, string) error { restored = true; return nil }
	t.Cleanup(func() {
		liveTablesFunc, dbSizeFunc, freeBytesFunc = oldLive, oldSize, oldFree
		newestUsableBackupFunc, pgBackRestRestoreFunc = oldInfo, oldRestore
	})
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	st := &localState{LastBackupAt: map[string]string{}}
	ran, err := runTestRestore(st, now)
	if !ran || err == nil {
		t.Fatalf("ran=%v err=%v, want a failed run", ran, err)
	}
	if restored {
		t.Error("pgbackrest restore started despite the chown failure")
	}
	if _, serr := os.Stat(scratch); !os.IsNotExist(serr) {
		t.Error("scratch directory left behind after chown failure")
	}
	recordRestoreCheckFailure(st, now, err)
	if st.RestoreCheckError == "" || st.RestoreCheckedAt != "" {
		t.Errorf("failure not recorded: %+v", st)
	}
}

func TestPgBackRestRestoreFunc_CommandLine(t *testing.T) {
	r := &fakeRunner{}
	withRunner(t, r)
	_ = pgBackRestRestoreFunc("LBL", "/scratch")
	cmds := r.all()
	if len(cmds) != 1 || !strings.Contains(cmds[0], "--set=LBL") || !strings.Contains(cmds[0], "--pg1-path=/scratch") || !strings.Contains(cmds[0], "--archive-mode=off") {
		t.Fatalf("cmds %v", cmds)
	}
}

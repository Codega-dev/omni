package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Test restore: prove a pgBackRest base backup + WAL can come back, into a
// scratch directory, without touching the live cluster.
// Every pg_ctl / psql against the scratch cluster runs as postgres through
// runuser -u postgres -- (they refuse root), like pgbackrest.

var (
	// runScratchCmd runs one command as postgres: directly when not root,
	// via runuser when root.
	runScratchCmd = func(name string, args ...string) ([]byte, error) {
		name, args = asPostgresCmd(name, args, os.Geteuid() == 0)
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}

	// scratchNicePrefix returns the nice/ionice wrapper for starting the
	// scratch server, or nil when no wrapper binary is present.
	scratchNicePrefix = func() []string {
		if _, err := exec.LookPath("nice"); err == nil {
			if _, err := exec.LookPath("ionice"); err == nil {
				return []string{"ionice", "-c", "3", "nice", "-n", "10"}
			}
			return []string{"nice", "-n", "10"}
		}
		return nil
	}

	freeBytesFunc = func(path string) (uint64, error) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err != nil {
			return 0, err
		}
		return st.Bavail * uint64(st.Bsize), nil
	}
	dbSizeFunc = func() (int64, error) {
		out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
			"SELECT pg_database_size(current_database())")
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	}
	liveTablesFunc = func() ([]string, error) {
		out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
			"SELECT tablename FROM pg_tables WHERE schemaname='public' ORDER BY tablename")
		if err != nil {
			return nil, err
		}
		var tables []string
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if l != "" {
				tables = append(tables, l)
			}
		}
		return tables, nil
	}
	// scratchPsql runs a query against the scratch cluster (as postgres).
	scratchPsql = func(scratch string, port int, db, sql string) (string, error) {
		out, err := runScratchCmd(pgBin("psql"), "-h", scratch, "-p", strconv.Itoa(port), "-U", "postgres", "-w",
			"-X", "-A", "-t", "-d", db, "-c", sql)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}

	scratchPortFunc = func() int { return 55432 }
	// scratchDirFunc puts the scratch cluster beside the data directory
	// (in the postgres-owned parent of cfg.PgDataDir), not under the
	// state file's directory: /var/lib/omni-backup is root:omni-app 0750,
	// which postgres cannot enter, so every scratch step run as postgres
	// would fail with permission denied there.
	scratchDirFunc = func() string {
		return filepath.Join(filepath.Dir(cfg.PgDataDir), "test-restore")
	}

	// placeTimescaleFunc / newestUsableBackupFunc / pgBackRestRestoreFunc
	// are seams for tests.
	placeTimescaleFunc     = placeTimescale
	newestUsableBackupFunc = newestUsableBackupFromInfo
	pgBackRestRestoreFunc  = func(label, scratch string) error {
		_, err := pgBackRestRun("--stanza="+pgBackRestStanza, "restore",
			"--set="+label, "--pg1-path="+scratch, "--archive-mode=off")
		return err
	}
	// scratchWaitFunc waits for recovery to finish; seam for tests.
	scratchWaitFunc = waitScratchReady
)

// restoreCheckDue reports whether a test restore is due. When
// restoreCheckError is set, only the failure time decides (24h); it does
// not fall through to an empty RestoreCheckedAt.
func restoreCheckDue(checkedAt, checkErr, failedAt string, now time.Time) bool {
	if checkErr != "" {
		if failedAt == "" {
			return false
		}
		t, err := time.Parse(time.RFC3339, failedAt)
		if err != nil {
			return false
		}
		return now.Sub(t) >= 24*time.Hour
	}
	if checkedAt == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, checkedAt)
	if err != nil {
		return true
	}
	return now.Sub(t) >= 30*24*time.Hour
}

func recordRestoreCheckPass(st *localState, now time.Time) {
	backupMu.Lock()
	defer backupMu.Unlock()
	st.RestoreCheckedAt = now.UTC().Format(time.RFC3339)
	st.RestoreCheckError = ""
	st.RestoreCheckFailedAt = ""
	if err := saveState(st); err != nil {
		log.Printf("restore-check: save state: %v", err)
	}
}

func recordRestoreCheckFailure(st *localState, now time.Time, err error) {
	backupMu.Lock()
	defer backupMu.Unlock()
	st.RestoreCheckedAt = ""
	st.RestoreCheckError = err.Error()
	st.RestoreCheckFailedAt = now.UTC().Format(time.RFC3339)
	if err := saveState(st); err != nil {
		log.Printf("restore-check: save state: %v", err)
	}
}

// scratchServerArgs builds the pg_ctl start overrides: a non-live port,
// no listening, scratch socket dir, archiving off, small buffers.
// max_connections stays the live cluster's: recovery refuses to start with
// a lower value than the server that wrote the change log.
func scratchServerArgs(scratch string, port int) []string {
	return []string{"-o", fmt.Sprintf("-p %d -k %s -c listen_addresses='' -c archive_mode=off -c shared_buffers=64MB", port, scratch)}
}

// scratchLogName is the scratch server's startup log, inside its directory.
const scratchLogName = "omni-test-restore.log"

// runScratchCtl starts the scratch server as postgres, under
// nice/ionice when available. The log file is required, not a nicety:
// without one the server keeps this command's output pipe open, and reading
// that output would wait until the server stops. pg_ctl returns once the
// server accepts connections, which is when the base backup is consistent.
func runScratchCtl(scratch string, port int) error {
	args := []string{"-D", scratch, "-l", filepath.Join(scratch, scratchLogName), "-t", "600", "start"}
	args = append(args, scratchServerArgs(scratch, port)...)
	if prefix := scratchNicePrefix(); len(prefix) > 0 {
		_, err := runScratchCmd(prefix[0], append(prefix[1:], append([]string{pgBin("pg_ctl")}, args...)...)...)
		return err
	}
	_, err := runScratchCmd(pgBin("pg_ctl"), args...)
	return err
}

// asPostgresCmd rewrites a command to run as postgres via runuser
// when root (pg_ctl, initdb and psql refuse to run as root).
func asPostgresCmd(name string, args []string, root bool) (string, []string) {
	if !root {
		return name, args
	}
	return "runuser", append([]string{"-u", "postgres", "--", name}, args...)
}

// scratchLogTail returns the end of the scratch server's startup log, for
// the recorded error: the directory is removed right after.
func scratchLogTail(scratch string) string {
	data, err := os.ReadFile(filepath.Join(scratch, scratchLogName))
	if err != nil || len(data) == 0 {
		return ""
	}
	if len(data) > 1000 {
		data = data[len(data)-1000:]
	}
	return ": " + strings.TrimSpace(string(data))
}

// scratchRecoveryTimeout bounds the replay of the change log written since
// the base backup: up to a day of it, fetched one segment at a time.
const scratchRecoveryTimeout = 30 * time.Minute

func waitScratchReady(scratch string, port int) error {
	deadline := time.Now().Add(scratchRecoveryTimeout)
	for time.Now().Before(deadline) {
		if v, err := scratchPsql(scratch, port, cfg.PGDatabase, "SELECT pg_is_in_recovery()"); err == nil && v == "f" {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("scratch server did not finish recovery within %s", scratchRecoveryTimeout)
}

// runTestRestore runs the test restore (outside backupMu). ran=false
// means no usable base backup: record nothing. It always stops the
// scratch server and removes the scratch directory.
func runTestRestore(st *localState, now time.Time) (ran bool, err error) {
	b, ok, err := newestUsableBackupFunc()
	if err != nil {
		return true, fmt.Errorf("newest usable backup: %w", err)
	}
	if !ok {
		return false, nil
	}
	// Before touching anything, record the live tables and wal time.
	liveTables, err := liveTablesFunc()
	if err != nil {
		return true, fmt.Errorf("list live tables: %w", err)
	}
	backupMu.Lock()
	walAt := newestWAL(st)
	backupMu.Unlock()

	size, err := dbSizeFunc()
	if err != nil {
		return true, fmt.Errorf("database size: %w", err)
	}
	scratch := scratchDirFunc()
	free, err := freeBytesFunc(filepath.Dir(scratch))
	if err != nil {
		return true, fmt.Errorf("free disk: %w", err)
	}
	if free < uint64(2*size) {
		return true, fmt.Errorf("free disk %d below twice database size %d", free, 2*size)
	}

	// Remove any scratch a crash left behind, then create it owned by
	// postgres with mode 0700.
	os.RemoveAll(scratch)
	if err := os.MkdirAll(scratch, 0700); err != nil {
		return true, fmt.Errorf("create scratch: %w", err)
	}
	u, err := postgresUserFunc()
	if err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("lookup postgres user: %w", err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("postgres uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("postgres gid %q: %w", u.Gid, err)
	}
	if err := chownFunc(scratch, uid, gid); err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("chown scratch: %w", err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("chmod scratch: %w", err)
	}

	if err := pgBackRestRestoreFunc(b.Label, scratch); err != nil {
		os.RemoveAll(scratch)
		return true, fmt.Errorf("pgbackrest restore: %w", err)
	}
	if b.TimescaleDB != "" {
		remove, err := placeTimescaleFunc(b.TimescaleDB)
		if err != nil {
			os.RemoveAll(scratch)
			return true, fmt.Errorf("place TimescaleDB %s: %w", b.TimescaleDB, err)
		}
		defer remove()
	}
	port := scratchPortFunc()
	// Also after a failed start: pg_ctl can give up on a server that is
	// still coming up.
	defer func() {
		_, _ = runScratchCmd(pgBin("pg_ctl"), "-D", scratch, "stop", "-m", "immediate")
		os.RemoveAll(scratch)
	}()
	if err := runScratchCtl(scratch, port); err != nil {
		return true, fmt.Errorf("start scratch: %w%s", err, scratchLogTail(scratch))
	}

	if err := scratchWaitFunc(scratch, port); err != nil {
		return true, err
	}
	replay, err := scratchPsql(scratch, port, cfg.PGDatabase, "SELECT extract(epoch from pg_last_xact_replay_timestamp())")
	if err != nil {
		return true, fmt.Errorf("replay time: %w", err)
	}
	scratchTables, err := scratchPsql(scratch, port, cfg.PGDatabase, "SELECT tablename FROM pg_tables WHERE schemaname='public'")
	if err != nil {
		return true, fmt.Errorf("scratch tables: %w", err)
	}
	present := map[string]bool{}
	for _, l := range strings.Split(scratchTables, "\n") {
		if l != "" {
			present[l] = true
		}
	}
	for _, t := range liveTables {
		if !present[t] {
			return true, fmt.Errorf("live table %s missing in restored database", t)
		}
	}
	if replay != "" {
		epoch, err := strconv.ParseFloat(replay, 64)
		if err != nil {
			return true, fmt.Errorf("parse replay epoch %q: %w", replay, err)
		}
		if wt, err := time.Parse(time.RFC3339, walAt); err == nil {
			if time.Unix(int64(epoch), 0).Before(wt.Add(-15 * time.Minute)) {
				return true, fmt.Errorf("replay %s more than 15m behind last wal confirmation %s", replay, walAt)
			}
		}
	}
	return true, nil
}

// testRestoreRunning is set while a test restore is in flight.
var testRestoreRunning atomic.Bool

// testRestorePassAsync runs testRestorePass in the background, one at a
// time. A test restore can take many minutes, and the loop that starts it
// also confirms the change log and takes the dumps: waiting for it would
// make healthy backups look stopped.
func testRestorePassAsync(st *localState, now time.Time) {
	if !testRestoreRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer testRestoreRunning.Store(false)
		defer func() {
			if r := recover(); r != nil {
				log.Printf("restore-check: panic: %v", r)
			}
		}()
		testRestorePass(st, now)
	}()
}

// testRestorePass runs a test restore when due. With no pgBackRest, or
// no usable base backup, it records nothing. The long restore runs
// outside backupMu; only the result recording takes the lock.
func testRestorePass(st *localState, now time.Time) {
	if !pgBackRestExists() {
		pgBackRestDisabled()
		return
	}
	backupMu.Lock()
	checkedAt, checkErr, failedAt := st.RestoreCheckedAt, st.RestoreCheckError, st.RestoreCheckFailedAt
	backupMu.Unlock()
	if !restoreCheckDue(checkedAt, checkErr, failedAt, now) {
		return
	}
	ran, err := runTestRestore(st, now)
	if !ran {
		return
	}
	if err != nil {
		log.Printf("restore-check: %v", err)
		recordRestoreCheckFailure(st, now, err)
		return
	}
	recordRestoreCheckPass(st, now)
}

// backupsProven is true only when a test restore passed within 35 days
// and the change log was confirmed within 15 minutes. Anything missing
// or unparseable means not proven.
func backupsProven(st *localState, now time.Time) bool {
	checked, err := time.Parse(time.RFC3339, st.RestoreCheckedAt)
	if err != nil || now.Sub(checked) > 35*24*time.Hour {
		return false
	}
	wal, ok := changeLogTime(st)
	return ok && now.Sub(wal) <= changeLogStoppedAfter
}

// changeLogStoppedAfter is the age at which the last confirmed time of the
// change log says that it no longer arrives: three missed checks.
const changeLogStoppedAfter = 15 * time.Minute

// changeLogTime is the time up to which the change log is known to be in B2;
// false where none was ever confirmed (no pgBackRest, or not set up yet).
func changeLogTime(st *localState) (time.Time, bool) {
	wal, err := time.Parse(time.RFC3339, newestWAL(st))
	return wal, err == nil
}

// changeLogStopped reports whether a change log that did arrive has stopped.
func changeLogStopped(st *localState, now time.Time) bool {
	wal, ok := changeLogTime(st)
	return ok && now.Sub(wal) > changeLogStoppedAfter
}

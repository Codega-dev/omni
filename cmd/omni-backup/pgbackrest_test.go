package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni/internal/b2"
)

// captureRun replaces runCmd with a recording fake, restoring it on cleanup.
type fakeRunner struct {
	mu    sync.Mutex
	cmds  [][]string
	lines []string // for log capture, appended by logCapture
	// respond scripts answers by command name + args substring.
	respond func(name string, args []string) ([]byte, error)
}

func (f *fakeRunner) run(name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, append([]string{name}, args...))
	f.mu.Unlock()
	if f.respond != nil {
		return f.respond(name, args)
	}
	return nil, nil
}

func (f *fakeRunner) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.cmds {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func withRunner(t *testing.T, r *fakeRunner) {
	t.Helper()
	old := runCmd
	runCmd = r.run
	t.Cleanup(func() { runCmd = old })
}

func withCfg(t *testing.T, mutate func(*Config)) {
	t.Helper()
	old := cfg
	cfg = old // copy
	mutate(&cfg)
	t.Cleanup(func() { cfg = old })
}

func setLogCapture(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	var mu sync.Mutex
	old := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&syncWriter{fn: func(s string) { mu.Lock(); lines = append(lines, s); mu.Unlock() }})
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(oldFlags) })
	return &lines
}

type syncWriter struct{ fn func(string) }

func (w *syncWriter) Write(p []byte) (int, error) { w.fn(string(p)); return len(p), nil }

func TestPgBackRestConfig_Renders(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2Bucket, c.B2Prefix, c.B2KeyID, c.B2AppKey = "bucket", "backups/dom", "kid", "appkey"
		c.PgDataDir = filepath.Join(dir, "data")
		c.PGHost = "/var/run/postgresql"
	})
	got := pgBackRestConfig("https://s3.example.com", "us-west-004")
	for _, want := range []string{
		"[global]", "repo1-type=s3", "repo1-s3-bucket=bucket",
		"repo1-s3-key=kid", "repo1-s3-key-secret=appkey",
		"repo1-s3-endpoint=s3.example.com\n", "repo1-s3-region=us-west-004",
		"repo1-path=/backups/dom/pgbackrest", "compress-type=zst",
		"repo1-bundle=y", "repo1-block=y",
		"archive-async=y", "spool-path=",
		"archive-push-queue-max=4294967296",
		"repo1-retention-full=2", "log-path=",
		"[omni]", "pg1-path=" + filepath.Join(dir, "data"),
		"pg1-socket-path=/var/run/postgresql", "pg1-user=postgres",
	} {
		if strings.Contains(got, "pg1-host") || strings.Contains(got, "pg1-archive") || strings.Contains(got, "repo1-archive-async") || strings.Contains(got, "repo1-archive-spool") || strings.Contains(got, "repo1-retention-wal") || strings.Contains(got, "repo1-log-path") || strings.Contains(got, "pg1-db-user") || strings.Contains(got, "repo1-compression") || strings.Contains(got, "repo1-block-incremental") || strings.Contains(got, "repo1-archive-push-queue-max") || strings.Contains(got, "://") {
			t.Errorf("config uses invalid option names:\n%s", got)
		}
		if !strings.Contains(got, want) {
			t.Errorf("config missing %q:\n%s", want, got)
		}
	}
}

func TestWritePgBackRestConfig_ModeAndNoRewrite(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) { c.PgBackRestConfig = filepath.Join(dir, "pgbackrest.conf") })
	if err := writePgBackRestConfig("a=1\n"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "pgbackrest.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode %o, want 0640", info.Mode().Perm())
	}
	mtime := info.ModTime()
	time.Sleep(10 * time.Millisecond)
	if err := writePgBackRestConfig("a=1\n"); err != nil {
		t.Fatal(err)
	}
	info2, _ := os.Stat(filepath.Join(dir, "pgbackrest.conf"))
	if !info2.ModTime().Equal(mtime) {
		t.Error("unchanged config was rewritten")
	}
	if err := writePgBackRestConfig("a=2\n"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "pgbackrest.conf")); string(b) != "a=2\n" {
		t.Errorf("changed config not written: %q", b)
	}
}

func TestWritePgBackRestConfig_ChownFailureLeavesNoFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pgbackrest.conf")
	withCfg(t, func(c *Config) { c.PgBackRestConfig = path })
	if err := writePgBackRestConfig("old=1\n"); err != nil {
		t.Fatal(err)
	}
	oldChown := chownFunc
	chownFunc = func(string, int, int) error { return errors.New("chown: permission denied") }
	t.Cleanup(func() { chownFunc = oldChown })
	if err := writePgBackRestConfig("new=1\n"); err == nil {
		t.Fatal("chown failure: no error")
	}
	if b, _ := os.ReadFile(path); string(b) != "old=1\n" {
		t.Errorf("target changed on failure: %q", b)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error(".tmp file left behind after chown failure")
	}
	// A failed postgres lookup is likewise an error, with no files left.
	oldLookup := postgresUserFunc
	postgresUserFunc = func() (*user.User, error) { return nil, errors.New("no such user") }
	t.Cleanup(func() { postgresUserFunc = oldLookup })
	if err := writePgBackRestConfig("new=1\n"); err == nil {
		t.Fatal("lookup failure: no error")
	}
	if b, _ := os.ReadFile(path); string(b) != "old=1\n" {
		t.Errorf("target changed on lookup failure: %q", b)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error(".tmp file left behind after lookup failure")
	}
}

func TestLiveRecoveryTimeout_Is30Minutes(t *testing.T) {
	if liveRecoveryTimeout != 30*time.Minute {
		t.Errorf("liveRecoveryTimeout = %s, want 30m", liveRecoveryTimeout)
	}
}

func TestPgBackRestSetup_NoSecretsOnCommandLine(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2KeyID, c.B2AppKey, c.B2Bucket, c.B2Prefix = "SECRET-KID-123", "SECRET-APP-456", "b", "backups"
		c.PgDataDir = filepath.Join(dir, "data")
		c.PgBackRestConfig = filepath.Join(dir, "pgbackrest.conf")
		c.PGHost, c.PGUser, c.PGDatabase = "/var/run/postgresql", "postgres", "omni"
	})
	logLines := setLogCapture(t)
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgbackrest" && contains(args, "info"):
			return []byte(`[]`), nil
		case name == "pgbackrest" && contains(args, "stanza-create"):
			return nil, errors.New("exists")
		case name == "pgbackrest" && contains(args, "stanza-upgrade"):
			return nil, nil
		case contains(args, "current_setting"):
			return []byte("on|" + pgBackRestArchiveCommand() + "|300"), nil
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })

	// Fake client: stub AuthorizeS3 via a local server is overkill; instead
	// exercise the pieces pgBackRestSetup runs by calling the helpers.
	_ = logLines
	if err := writePgBackRestConfig(pgBackRestConfig("https://s3.example.com", "us-west-004")); err != nil {
		t.Fatal(err)
	}
	if err := ensurePgBackRestStanza(); err != nil {
		t.Fatal(err)
	}
	if err := ensureArchiveSettings(); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.all() {
		if strings.Contains(c, "SECRET-KID-123") || strings.Contains(c, "SECRET-APP-456") {
			t.Errorf("secret on command line: %s", c)
		}
	}
	for _, l := range *logLines {
		if strings.Contains(l, "SECRET-KID-123") || strings.Contains(l, "SECRET-APP-456") {
			t.Errorf("secret in log: %s", l)
		}
	}
}

func TestEnsureArchiveSettings_RestartsOnceWhenOff(t *testing.T) {
	withCfg(t, func(c *Config) {
		c.PGHost, c.PGUser, c.PGDatabase, c.PgUnit = "/var/run/postgresql", "postgres", "omni", "postgresql-18.service"
	})
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case contains(args, "current_setting"):
			return []byte("off||0"), nil
		case contains(args, "ALTER SYSTEM"):
			return nil, nil
		case name == "systemctl" && contains(args, "restart"):
			return nil, nil
		case contains(args, "SELECT 1"):
			return nil, nil
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldWait := waitForPostgres
	waitForPostgres = func() error { return nil }
	t.Cleanup(func() { waitForPostgres = oldWait })
	if err := ensureArchiveSettings(); err != nil {
		t.Fatal(err)
	}
	restarts := 0
	for _, c := range r.all() {
		if strings.HasPrefix(c, "systemctl restart postgresql-18.service") {
			restarts++
		}
	}
	if restarts != 1 {
		t.Errorf("restarts = %d, want 1: %v", restarts, r.all())
	}
}

func TestEnsureArchiveSettings_NoRestartWhenOn(t *testing.T) {
	withCfg(t, func(c *Config) {
		c.PGHost, c.PGUser, c.PGDatabase, c.PgUnit = "/var/run/postgresql", "postgres", "omni", "postgresql-18.service"
	})
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		if contains(args, "current_setting") {
			return []byte("on|" + pgBackRestArchiveCommand() + "|300"), nil
		}
		return nil, nil
	}}
	withRunner(t, r)
	if err := ensureArchiveSettings(); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.all() {
		if strings.Contains(c, "systemctl restart") {
			t.Errorf("unexpected restart: %v", r.all())
		}
	}
}

func contains(args []string, s string) bool {
	for _, a := range args {
		if a == s || strings.Contains(a, s) {
			return true
		}
	}
	return false
}

func TestPgBackRestBaseBackupSchedule_15Days(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	// Fake pgbackrest state held only in this closure: info reports
	// exactly the backups the fake has taken, with their fake times.
	var taken []takenBackup
	var info []struct {
		Type string
		Time time.Time
	}
	now := time.Time{}
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgbackrest" && contains(args, "--output=json"):
			// Real pgBackRest shape: a top-level array of stanzas whose
			// "backup" entries carry epoch-second timestamps.
			entries := []map[string]any{}
			for _, b := range info {
				entries = append(entries, map[string]any{"type": b.Type,
					"timestamp": map[string]any{"start": b.Time.Unix(), "stop": b.Time.Unix()}})
			}
			doc, _ := json.Marshal([]map[string]any{{"name": "omni", "backup": entries}})
			return doc, nil
		case name == "pgbackrest" && contains(args, "backup"):
			kind := ""
			for _, a := range args {
				if strings.HasPrefix(a, "--type=") {
					kind = strings.TrimPrefix(a, "--type=")
				}
			}
			taken = append(taken, takenBackup{kind: kind, cmd: strings.Join(args, " ")})
			info = append(info, struct {
				Type string
				Time time.Time
			}{kind, now})
			return nil, nil
		case contains(args, "extversion"):
			return []byte("2.32.0"), nil
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })

	st := &localState{LastBackupAt: map[string]string{}}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for day := 0; day < 15; day++ {
		now = start.Add(time.Duration(day) * 24 * time.Hour)
		pgBackRestBaseBackup(st, now, &backupBackoff{})
	}
	want := make(map[int]string, 15)
	for d := 0; d < 15; d++ {
		if d == 0 || d == 7 || d == 14 {
			want[d] = "full"
		} else {
			want[d] = "incr"
		}
	}
	if len(taken) != 15 {
		t.Fatalf("backups = %v, want 15", taken)
	}
	for i, b := range taken {
		if b.kind != want[i] {
			t.Errorf("day %d: kind %q, want %q", i, b.kind, want[i])
		}
		if !strings.Contains(b.cmd, "timescaledb=2.32.0") {
			t.Errorf("day %d: no timescaledb annotation: %s", i, b.cmd)
		}
	}
	if st.LastBackupAt["base"] == "" {
		t.Error("lastBackupAt[base] not set")
	}
}

type takenBackup struct {
	kind string
	cmd  string
}

func TestPgBackRestWALCheck_AdvancesOnArchivedAndStaysOnMissing(t *testing.T) {
	oldSwitch, oldArch, oldInt, oldDl := walSwitchFunc, walArchivedFunc, walPollInterval, walDeadline
	t.Cleanup(func() {
		walSwitchFunc, walArchivedFunc, walPollInterval, walDeadline = oldSwitch, oldArch, oldInt, oldDl
	})
	walPollInterval = time.Millisecond
	walDeadline = 5 * time.Millisecond
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Case 1: finished segment archived.
	walSwitchFunc = func() (string, error) { return "00000001000000000000000A", nil }
	walArchivedFunc = func() (string, error) { return "00000001000000000000000A", nil }
	st := &localState{LastBackupAt: map[string]string{}}
	pgBackRestWALCheck(st, start)
	if st.LastBackupAt["wal"] != start.Format(time.RFC3339) {
		t.Errorf("wal = %q, want %s", st.LastBackupAt["wal"], start.Format(time.RFC3339))
	}

	// Case 2: nothing written since last confirmation: the segment
	// finished by the switch (0B) was already the last archived one
	// before the switch, and no later segment appears afterwards.
	// Only the early nothing-written branch can advance the time.
	walSwitchFunc = func() (string, error) { return "00000001000000000000000B", nil }
	calls := 0
	walArchivedFunc = func() (string, error) {
		calls++
		if calls == 1 {
			return "00000001000000000000000B", nil
		}
		return "", nil
	}
	st2 := &localState{LastBackupAt: map[string]string{}}
	pgBackRestWALCheck(st2, start)
	if st2.LastBackupAt["wal"] != start.Format(time.RFC3339) {
		t.Errorf("wal (nothing written) = %q", st2.LastBackupAt["wal"])
	}

	// Case 3: segment never arrives.
	walSwitchFunc = func() (string, error) { return "00000001000000000000000C", nil }
	walArchivedFunc = func() (string, error) { return "00000001000000000000000A", nil }
	st3 := &localState{LastBackupAt: map[string]string{"wal": "2026-01-01T11:00:00Z"}}
	pgBackRestWALCheck(st3, start)
	if st3.LastBackupAt["wal"] != "2026-01-01T11:00:00Z" {
		t.Errorf("wal advanced on missing segment: %q", st3.LastBackupAt["wal"])
	}
}

type fakeVersions struct {
	versions []b2.FileVersion // the merged listing a paged ListFileVersions returns
	seen     []string
	deleted  []string
}

func (f *fakeVersions) ListFileVersions(prefix string) ([]b2.FileVersion, error) {
	f.seen = append(f.seen, prefix)
	return f.versions, nil
}

func (f *fakeVersions) DeleteFile(fileID, fileName string) error {
	f.deleted = append(f.deleted, fileID+"|"+fileName)
	return nil
}

func TestSweepHiddenVersions_OnlyHiddenUnderPrefix(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups/dom" })
	// Realistic B2 answers: action + uploadTimestamp, newest first in the
	// listing. "a" has an old hidden upload (1) and a visible one (2);
	// "b" was hidden by a hide marker (4) so upload 3 is hidden too;
	// "c" was hidden then re-uploaded, so 6 is visible and 5 hidden.
	// (Paging through multiple B2 pages is covered in
	// internal/b2's TestListFileVersions_Pages; the fake here returns
	// the already-paged, merged listing.)
	f := &fakeVersions{versions: []b2.FileVersion{
		{FileID: "2", FileName: "backups/dom/pgbackrest/a", Action: "upload", UploadTime: 200},
		{FileID: "1", FileName: "backups/dom/pgbackrest/a", Action: "upload", UploadTime: 100},
		{FileID: "4", FileName: "backups/dom/pgbackrest/b", Action: "hide", UploadTime: 400},
		{FileID: "3", FileName: "backups/dom/pgbackrest/b", Action: "upload", UploadTime: 300},
		{FileID: "6", FileName: "backups/dom/pgbackrest/c", Action: "upload", UploadTime: 600},
		{FileID: "7", FileName: "backups/dom/pgbackrest/c", Action: "hide", UploadTime: 550},
		{FileID: "5", FileName: "backups/dom/pgbackrest/c", Action: "upload", UploadTime: 500},
		// Outside the prefix: a real scoped listing never returns
		// these; if one slips in the sweep must not delete it.
		{FileID: "8", FileName: "backups/dom/db/5min/x.dump", Action: "upload", UploadTime: 100},
		{FileID: "9", FileName: "backups/dom/audit/m.csv", Action: "upload", UploadTime: 100},
		{FileID: "10", FileName: "backups/dom/paths/etc/x", Action: "upload", UploadTime: 100},
	}}
	if err := sweepHiddenVersions(f, "backups/dom/pgbackrest/"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"1|backups/dom/pgbackrest/a",
		"3|backups/dom/pgbackrest/b",
		"5|backups/dom/pgbackrest/c",
	}
	if len(f.deleted) != len(want) {
		t.Fatalf("deleted = %v, want %v", f.deleted, want)
	}
	for i := range want {
		if f.deleted[i] != want[i] {
			t.Errorf("deleted[%d] = %q, want %q (all %v)", i, f.deleted[i], want[i], f.deleted)
		}
	}
	// The sweep lists only the pgbackrest prefix and touches nothing
	// under db/, audit/ or paths/ (those versions are never even seen
	// by a real ListFileVersions call scoped to the prefix).
	for _, p := range f.seen {
		if p != "backups/dom/pgbackrest/" {
			t.Errorf("listed prefix %q", p)
		}
	}
}

func TestPgBackRestDisabled_LogsOnce(t *testing.T) {
	withCfg(t, func(c *Config) { c.PgUnit = "postgresql-18.service" })
	logLines := setLogCapture(t)
	oldExists := pgBackRestExists
	pgBackRestExists = func() bool { return false }
	t.Cleanup(func() { pgBackRestExists = oldExists })
	pgBackRestDisabledLogged = sync.Once{}
	pgBackRestDisabled()
	pgBackRestDisabled()
	n := 0
	for _, l := range *logLines {
		if strings.Contains(l, "pgbackrest: not available") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("logged %d times, want once: %v", n, *logLines)
	}
}

// TestPgBackRestScheduleAsync_NoOverlapNoLock: a pass that is still running
// is not started a second time, it does not hold backupMu (a schema change's
// backup can take the lock meanwhile), and its keys reach st only under
// backupMu. Run with -race.
func TestPgBackRestScheduleAsync_NoOverlapNoLock(t *testing.T) {
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	oldSwitch, oldArch := walSwitchFunc, walArchivedFunc
	t.Cleanup(func() {
		pgBackRestExists, pgUnitExists = oldAvail, oldExists
		walSwitchFunc, walArchivedFunc = oldSwitch, oldArch
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	var switches int32
	walSwitchFunc = func() (string, error) {
		if atomic.AddInt32(&switches, 1) == 1 {
			close(entered)
		}
		<-release
		return "00000001000000000000000A", nil
	}
	walArchivedFunc = func() (string, error) { return "00000001000000000000000A", nil }
	withRunner(t, &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		if contains(args, "--output=json") {
			return []byte(`[{"name":"omni","backup":[]}]`), nil
		}
		return nil, nil
	}})
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })

	st := &localState{LastBackupAt: map[string]string{}}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pgBackRestScheduleAsync(st, now, &backupBackoff{})
	<-entered
	// Second call while the first is in flight: ignored.
	pgBackRestScheduleAsync(st, now.Add(time.Minute), &backupBackoff{})
	// The running pass does not hold backupMu.
	backupMu.Lock()
	st.LastBackupAt["5min"] = "x" // a dump tier writing while the pass runs
	backupMu.Unlock()
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for pgBackRestRunning.Load() {
		if time.Now().After(deadline) {
			t.Fatal("pass did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if n := atomic.LoadInt32(&switches); n != 1 {
		t.Errorf("WAL switches = %d, want 1 (no overlap)", n)
	}
	backupMu.Lock()
	defer backupMu.Unlock()
	if st.LastBackupAt["wal"] != now.Format(time.RFC3339) || st.LastBackupAt["5min"] != "x" {
		t.Errorf("state = %v, want wal merged and the tier key kept", st.LastBackupAt)
	}
}

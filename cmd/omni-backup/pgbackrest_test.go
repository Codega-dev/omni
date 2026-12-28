package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	})
	got := pgBackRestConfig("https://s3.example.com", "us-west-004")
	for _, want := range []string{
		"[global]", "repo1-type=s3", "repo1-s3-bucket=bucket",
		"repo1-s3-key=kid", "repo1-s3-key-secret=appkey",
		"repo1-s3-endpoint=https://s3.example.com", "repo1-s3-region=us-west-004",
		"repo1-path=backups/dom/pgbackrest", "repo1-compression=zstd",
		"repo1-bundle=yes", "repo1-block-incremental=yes",
		"repo1-archive-async=yes", "repo1-archive-queue-limit=4",
		"[omni]", "pg1-path=" + filepath.Join(dir, "data"),
	} {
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
			return []byte(`{"stanza-info":[]}`), nil
		case name == "pgbackrest" && contains(args, "stanza-create"):
			return nil, errors.New("exists")
		case name == "pgbackrest" && contains(args, "stanza-upgrade"):
			return nil, nil
		case contains(args, "current_setting"):
			return []byte("on|pgbackrest --stanza=omni archive-push --archive-async %p|300"), nil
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
			return []byte("on|pgbackrest --stanza=omni archive-push --archive-async %p|300"), nil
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
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgbackrest" && contains(args, "--output=json"):
			// Report the last backup we took (kept in a closure via a
			// package-level var set by the backup handler).
			return []byte(lastInfoJSON), nil
		case name == "pgbackrest" && contains(args, "backup"):
			recordBackup(args)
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

	st := &localState{LastBackupAt: map[string]string{}, LastPgBackRestExpire: time.Now().Format(time.RFC3339)}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for day := 0; day < 15; day++ {
		pgBackRestBaseBackup(st, start.Add(time.Duration(day)*24*time.Hour), &backupBackoff{})
	}
	type got struct{ day, kind string }
	_ = got{}
	want := map[int]string{0: "full", 7: "full", 14: "full"}
	for d := 0; d < 15; d++ {
		if d == 0 || d == 7 || d == 14 {
			continue
		}
		want[d] = "incr"
	}
	if len(backupsTaken) != 15 {
		t.Fatalf("backups = %v, want 15", backupsTaken)
	}
	for i, b := range backupsTaken {
		if b.kind != want[i] {
			t.Errorf("day %d: kind %q, want %q", i, b.kind, want[i])
		}
		if !strings.Contains(b.cmd, "timescaledb:2.32.0") {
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

var backupsTaken []takenBackup
var lastInfoJSON = `{"stanza-info":[{"backupInfo":[]}]}`

func recordBackup(args []string) {
	kind := ""
	for _, a := range args {
		if strings.HasPrefix(a, "--type=") {
			kind = strings.TrimPrefix(a, "--type=")
		}
	}
	backupsTaken = append(backupsTaken, takenBackup{kind: kind, cmd: strings.Join(args, " ")})
	// Feed info with the backup just taken at "now" approximated by a
	// fixed timeline: the test drives days in order, so track day by
	// counting backups. Day 0,7,14 are fulls; others incr.
	// We approximate "newest full" / "newest any" from the count so far.
	n := len(backupsTaken)
	_ = n
	// Build info JSON: fulls at days 0,7,14 (by index), any at latest day.
	var fulls, any_ string
	latest := fmt.Sprintf("2026-01-%02dT00:00:00Z", min(n, 15))
	_ = any_
	_ = fulls
	// Simplest: emit a full at the latest full day and an incr at latest day.
	day := n - 1
	fullDay := 0
	for d := day; d >= 0; d-- {
		if d == 0 || d == 7 || d == 14 {
			fullDay = d
			break
		}
	}
	lastInfoJSON = fmt.Sprintf(`{"stanza-info":[{"backupInfo":[{"type":"full","time":"2026-01-%02dT00:00:00Z"},{"type":"incr","time":%q}]}]}`, fullDay+1, latest)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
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

	// Case 2: nothing written since last confirmation.
	walSwitchFunc = func() (string, error) { return "00000001000000000000000B", nil }
	archived := "00000001000000000000000B"
	walArchivedFunc = func() (string, error) { return archived, nil }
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
	versions []b2.FileVersion
	pages    [][]b2.FileVersion // if set, ListFileVersions returns pages in order
	seen     []string
	deleted  []string
}

func (f *fakeVersions) ListFileVersions(prefix string) ([]b2.FileVersion, error) {
	f.seen = append(f.seen, prefix)
	if f.pages != nil {
		if len(f.pages) == 0 {
			return nil, nil
		}
		p := f.pages[0]
		f.pages = f.pages[1:]
		return p, nil
	}
	return f.versions, nil
}

func (f *fakeVersions) DeleteFile(fileID, fileName string) error {
	f.deleted = append(f.deleted, fileID+"|"+fileName)
	return nil
}

func TestSweepHiddenVersions_OnlyHiddenUnderPrefix(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups/dom" })
	f := &fakeVersions{versions: []b2.FileVersion{
		{FileID: "1", FileName: "backups/dom/pgbackrest/a", IsLatest: false},
		{FileID: "2", FileName: "backups/dom/pgbackrest/a", IsLatest: true},
		{FileID: "3", FileName: "backups/dom/pgbackrest/b", IsLatest: false},
		{FileID: "4", FileName: "backups/dom/db/5min/x.dump", IsLatest: false},
		{FileID: "5", FileName: "backups/dom/audit/m.csv", IsLatest: false},
		{FileID: "6", FileName: "backups/dom/paths/etc/x", IsLatest: false},
	}}
	if err := sweepHiddenVersions(f, "backups/dom/pgbackrest/"); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 2 || f.deleted[0] != "1|backups/dom/pgbackrest/a" || f.deleted[1] != "3|backups/dom/pgbackrest/b" {
		t.Errorf("deleted = %v", f.deleted)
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

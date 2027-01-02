package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireIntegration(t *testing.T) string {
	t.Helper()
	pbr, err := exec.LookPath("pgbackrest")
	if err != nil {
		t.Skip("pgbackrest not found in PATH")
	}
	if info, err := os.Stat(pbr); err != nil || info.Mode()&0111 == 0 {
		t.Skip("pgbackrest not executable: " + pbr)
	}
	bin := "/usr/pgsql-18/bin"
	for _, name := range []string{"initdb", "pg_ctl", "psql"} {
		p := filepath.Join(bin, name)
		info, err := os.Stat(p)
		if err != nil {
			t.Skip(name + " not found in " + bin)
		}
		if info.IsDir() || info.Mode()&0111 == 0 {
			t.Skip(name + " not executable in " + bin)
		}
	}
	return bin
}

// TestRestoreIntegration_PgBackRest runs the agent's own code against the
// real pgBackRest and PostgreSQL: archive settings, stanza, base backup,
// change log confirmation and test restore. The fakes in the other tests
// accept any command line, so only this test notices one the real programs
// refuse. The repository is a local directory instead of B2; everything else
// in the configuration is what the agent renders.
func TestRestoreIntegration_PgBackRest(t *testing.T) {
	bin := requireIntegration(t)
	root := t.TempDir()
	// A socket path is limited to about 100 characters, so not in root.
	sock, err := os.MkdirTemp("/tmp", "omnibk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sock) })
	data := filepath.Join(sock, "data")

	oldCfg, oldRun, oldWait := cfg, runCmd, scratchWaitFunc
	t.Cleanup(func() { cfg, runCmd, scratchWaitFunc = oldCfg, oldRun, oldWait })
	cfg.PGHost, cfg.PGUser, cfg.PGDatabase = sock, "postgres", "postgres"
	cfg.PgDataDir, cfg.PgUnit = data, "test-unit"
	cfg.PgBackRestConfig = filepath.Join(root, "pgbackrest.conf")
	cfg.B2Prefix, cfg.B2Bucket, cfg.B2KeyID, cfg.B2AppKey = "backups/dom", "bucket", "id", "key"

	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
	}
	pgCtl := filepath.Join(bin, "pg_ctl")
	startArgs := []string{"-D", data, "-l", filepath.Join(root, "log"), "-o", "-k " + sock + " -c listen_addresses=''"}
	run(filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "-A", "trust")
	run(pgCtl, append(startArgs, "start")...)
	t.Cleanup(func() { _ = exec.Command(pgCtl, "-D", data, "stop", "-m", "immediate").Run() })

	// The rendered configuration, with a local repository in place of B2.
	var conf []string
	for _, l := range strings.Split(pgBackRestConfig("https://s3.us-east-005.backblazeb2.com", ""), "\n") {
		switch {
		case l == "repo1-type=s3":
			l = "repo1-type=posix"
		case strings.HasPrefix(l, "repo1-s3-"):
			continue
		case strings.HasPrefix(l, "repo1-path="):
			p := strings.TrimPrefix(l, "repo1-path=")
			if !strings.HasPrefix(p, "/") {
				t.Fatalf("repository path %q does not start with /", p)
			}
			l = "repo1-path=" + root + p
		}
		conf = append(conf, l)
	}
	if err := os.WriteFile(cfg.PgBackRestConfig, []byte(strings.Join(conf, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	restarts := 0
	runCmd = func(name string, args ...string) ([]byte, error) {
		if name == "systemctl" && args[0] == "restart" {
			restarts++
			return exec.Command(pgCtl, append(startArgs, "-m", "fast", "restart")...).Output()
		}
		return oldRun(name, args...)
	}

	if err := pgBackRestSpoolDirOwned(); err != nil && os.Geteuid() == 0 {
		t.Fatal(err)
	}
	for _, dir := range []string{pgBackRestSpoolDir(), pgBackRestLogDir()} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			t.Fatal(err)
		}
	}
	// Twice: the second round is every later start of the agent.
	for i := 0; i < 2; i++ {
		if err := ensureArchiveSettings(); err != nil {
			t.Fatal(err)
		}
		if err := ensurePgBackRestStanza(); err != nil {
			t.Fatal(err)
		}
	}
	if restarts != 1 {
		t.Errorf("PostgreSQL restarted %d times, want 1", restarts)
	}
	if _, ok, err := newestUsableBackupFromInfo(); ok || err != nil {
		t.Fatalf("before the first backup: ok=%v err=%v, want no backup and no error", ok, err)
	}

	psql := func(sql string) {
		t.Helper()
		run(filepath.Join(bin, "psql"), "-h", sock, "-U", "postgres", "-w", "-X", "-c", sql)
	}
	psql("CREATE TABLE marker(id int PRIMARY KEY, v text)")
	if err := pgBackRestBackup("full", "2.32.3"); err != nil {
		t.Fatal(err)
	}
	if err := pgBackRestBackup("incr", "2.32.3"); err != nil {
		t.Fatal(err)
	}
	b, ok, err := newestUsableBackupFromInfo()
	if err != nil || !ok || b.TimescaleDB != "2.32.3" {
		t.Fatalf("newest backup %+v ok=%v err=%v, want one annotated 2.32.3", b, ok, err)
	}

	psql("INSERT INTO marker VALUES (2,'after')")
	st := &localState{}
	pgBackRestWALCheck(st, time.Now())
	if st.LastBackupAt["wal"] == "" {
		t.Fatal("the change log was not confirmed")
	}

	oldPlace := placeTimescaleFunc
	placeTimescaleFunc = func(string) (func(), error) { return func() {}, nil }
	t.Cleanup(func() { placeTimescaleFunc = oldPlace })
	row := ""
	scratchWaitFunc = func(scratch string, port int) error {
		if err := oldWait(scratch, port); err != nil {
			return err
		}
		var err error
		row, err = scratchPsql(scratch, port, "postgres", "SELECT v FROM marker WHERE id=2")
		return err
	}
	ran, err := runTestRestore(st, time.Now())
	if err != nil || !ran {
		t.Fatalf("test restore: ran=%v err=%v", ran, err)
	}
	if row != "after" {
		t.Errorf("row written after the base backup: got %q, want after", row)
	}
	if _, err := os.Stat(scratchDirFunc()); !os.IsNotExist(err) {
		t.Errorf("the scratch directory is still there: %v", err)
	}
	if err := pgBackRestExpire(); err != nil {
		t.Errorf("expire: %v", err)
	}
}

package main

import (
	"fmt"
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

func itRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(dir, name), args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}

func itPsql(t *testing.T, bin, data string, port int, sql string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(bin, "psql"), "-h", data, "-p", fmt.Sprint(port), "-U", "postgres", "-w", "-X", "-A", "-t", "-d", "postgres", "-c", sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRestoreIntegration_PgBackRest(t *testing.T) {
	bin := requireIntegration(t)
	root := t.TempDir()
	data := filepath.Join(root, "data")
	repo := filepath.Join(root, "repo")
	conf := filepath.Join(root, "pgbackrest.conf")
	port, port2 := 56432, 56433

	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	itRun(t, bin, "initdb", "-D", data, "-U", "postgres")
	itRun(t, bin, "pg_ctl", "-D", data, "-o", fmt.Sprintf("-p %d -k %s", port, data), "-l", filepath.Join(root, "log"), "start")
	t.Cleanup(func() {
		_ = exec.Command(filepath.Join(bin, "pg_ctl"), "-D", data, "stop", "-m", "immediate").Run()
	})

	if err := os.WriteFile(conf, []byte(fmt.Sprintf("[global]\nrepo1-type=posix\nrepo1-path=%s\nrepo1-retention-full=2\n[omni]\npg1-path=%s\npg1-port=%d\npg1-user=postgres\n", repo, data, port)), 0600); err != nil {
		t.Fatal(err)
	}
	pbr := func(args ...string) {
		t.Helper()
		cmd := exec.Command("pgbackrest", append([]string{"--config=" + conf, "--stanza=omni"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pgbackrest %v: %v: %s", args, err, out)
		}
	}
	pbr("stanza-create")
	itPsql(t, bin, data, port, "ALTER SYSTEM SET archive_mode=on")
	itPsql(t, bin, data, port, "ALTER SYSTEM SET archive_command='pgbackrest --config="+conf+" --stanza=omni archive-push %p'")
	itPsql(t, bin, data, port, "SELECT pg_reload_conf()")
	itPsql(t, bin, data, port, "CREATE TABLE marker(id int PRIMARY KEY, v text)")
	itPsql(t, bin, data, port, "INSERT INTO marker VALUES (1,'before')")
	pbr("backup", "--type=full")
	itPsql(t, bin, data, port, "INSERT INTO marker VALUES (2,'after')")
	itPsql(t, bin, data, port, "SELECT pg_switch_wal()")
	// Wait for the WAL to be archived.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if itPsql(t, bin, data, port, "SELECT COALESCE(last_archived_wal,'') FROM pg_stat_archiver") != "" {
			break
		}
		time.Sleep(time.Second)
	}
	out, err := exec.Command("pgbackrest", "--config="+conf, "--stanza=omni", "info", "--output=json").CombinedOutput()
	if err != nil {
		t.Fatalf("info: %v: %s", err, out)
	}
	b, ok, err := newestUsableBackup(out, "18")
	if err != nil || !ok {
		t.Fatalf("newestUsableBackup ok=%v err=%v", ok, err)
	}
	restore := filepath.Join(root, "restore")
	cmd := exec.Command("pgbackrest", "--config="+conf, "--stanza=omni", "restore",
		"--set="+b.Label, "--pg1-path="+restore, "--archive-mode=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore: %v: %s", err, out)
	}
	// Start the restored cluster through the step 2 code paths:
	// scratchServerArgs for the overrides, runScratchCtl for the start
	// (as postgres via runuser when root), scratchPsql for queries.
	if err := runScratchCtl(restore, port2); err != nil {
		t.Fatalf("start restored cluster: %v", err)
	}
	t.Cleanup(func() {
		_ = exec.Command(filepath.Join(bin, "pg_ctl"), "-D", restore, "stop", "-m", "immediate").Run()
	})
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if v, err := scratchPsql(restore, port2, "postgres", "SELECT pg_is_in_recovery()"); err == nil && v == "f" {
			break
		}
		time.Sleep(time.Second)
	}
	got, err := scratchPsql(restore, port2, "postgres", "SELECT v FROM marker WHERE id=2")
	if err != nil {
		t.Fatalf("query restored cluster: %v", err)
	}
	if got != "after" {
		t.Fatalf("row after base backup: got %q, want after", got)
	}
}

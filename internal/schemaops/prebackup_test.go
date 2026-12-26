package schemaops

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureMigrationBackup_ExplicitFlagNeedsNothing(t *testing.T) {
	// The flag IS the authorization: no daemon, no state, no
	// network — dev keeps working exactly as before.
	decision, err := EnsureMigrationBackup(context.Background(), true, BackupPolicy{
		SockPath: filepath.Join(t.TempDir(), "absent.sock"),
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatalf("explicit flag must never error: %v", err)
	}
	if !decision.Allow || decision.Cover != nil {
		t.Errorf("decision = %+v, want allow without cover", decision)
	}
}

func TestEnsureMigrationBackup_NoDaemonRefusesWithGuidance(t *testing.T) {
	dir := t.TempDir()
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  filepath.Join(dir, "absent.sock"),
		StatePath: filepath.Join(dir, "absent-state.json"),
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("absent daemon must fall back, not error: %v", err)
	}
	if decision.Allow {
		t.Error("absent daemon must not authorize destructive ops")
	}
	for _, want := range []string{"--allow-destructive", "no backup state"} {
		if !strings.Contains(decision.Reason, want) {
			t.Errorf("reason %q lacks %q", decision.Reason, want)
		}
	}
}

func TestEnsureMigrationBackup_NoDaemonNamesLastBackup(t *testing.T) {
	dir := t.TempDir()
	state := `{"lastBackupAt": {"hourly": "` + time.Now().Add(-90*time.Minute).UTC().Format(time.RFC3339) + `"}}`
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  filepath.Join(dir, "absent.sock"),
		StatePath: statePath,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("absent daemon must fall back, not error: %v", err)
	}
	if decision.Allow {
		t.Error("absent daemon must not authorize destructive ops")
	}
	if !strings.Contains(decision.Reason, "last backup") {
		t.Errorf("reason %q should name the last backup (daemon down, not never-configured)", decision.Reason)
	}
}

// fakeBackupDaemon serves one canned /backup response over a unix
// socket. The socket lives directly under os.TempDir with a short
// name: Windows AF_UNIX paths have a ~108-char limit and the
// per-test temp dirs exceed it.
func fakeBackupDaemon(t *testing.T, status int, body string) string {
	t.Helper()
	sock := filepath.Join(os.TempDir(),
		fmt.Sprintf("ob-test-%d-%d.sock", os.Getpid(), time.Now().UnixNano()%1000000))
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(sock) })
	mux := http.NewServeMux()
	mux.HandleFunc("/backup", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	go func() { _ = http.Serve(ln, mux) }()
	return sock
}

func TestEnsureMigrationBackup_TriggerAuthorizes(t *testing.T) {
	sock := fakeBackupDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/2026-09-23T1204.dump","hash":"abc","at":"2026-09-23T12:04:00Z","uploaded":true}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock,
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if !decision.Allow {
		t.Error("successful trigger must authorize")
	}
	if decision.Cover == nil || decision.Cover.Key != "backups/db/pre-migration/2026-09-23T1204.dump" {
		t.Errorf("cover = %+v, want the daemon's key", decision.Cover)
	}
	if !strings.Contains(decision.Reason, "backups/db/pre-migration/2026-09-23T1204.dump") {
		t.Errorf("reason %q should name the covering backup", decision.Reason)
	}
}

func TestEnsureMigrationBackup_BrokenDaemonFailsClosed(t *testing.T) {
	sock := fakeBackupDaemon(t, http.StatusInternalServerError, "pg_dump: connection refused")
	_, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock,
		Timeout:  10 * time.Second,
	})
	if err == nil {
		t.Fatal("a reachable-but-broken daemon must hard-fail, never fall back to unprotected apply")
	}
	if !strings.Contains(err.Error(), "covering backup") {
		t.Errorf("error %q should say what was refused", err.Error())
	}
}

func TestEnsureMigrationBackup_EmptyKeyFailsClosed(t *testing.T) {
	sock := fakeBackupDaemon(t, http.StatusOK, `{"key":"","hash":"abc"}`)
	_, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock,
		Timeout:  10 * time.Second,
	})
	if err == nil {
		t.Fatal("a keyless success must fail closed")
	}
}

func TestIsDialError(t *testing.T) {
	// A real refused dial classifies as absent-subsystem.
	conn, err := net.DialTimeout("unix", filepath.Join(t.TempDir(), "absent.sock"), 5*time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("dial to an absent socket unexpectedly succeeded")
	}
	if !isDialError(err) {
		t.Errorf("refused dial %v must classify as dial error", err)
	}
	// Everything else — including daemon-side failures — is not
	// a dial error and must fail closed, never fall back.
	if isDialError(&backupServerError{msg: "pg_dump failed"}) {
		t.Error("daemon-side failure must not classify as dial error")
	}
	if isDialError(nil) {
		t.Error("nil must not classify as dial error")
	}
}

// writeBackupState writes a daemon state file for fast-path tests.
func writeBackupState(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnsureMigrationBackup_CitesFreshTierBackup(t *testing.T) {
	// No listener anywhere: an absent socket plus a fresh state
	// proves the fast path performs zero socket traffic. If the
	// code dialed, this would refuse instead of authorize.
	at := time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	state := writeBackupState(t, `{"lastBackupAt": {"hourly": "`+at+`"},
		"lastBackupKey": {"hourly": "backups/db/hourly/x.dump"},
		"lastBackupHash": {"hourly": "deadbeef"}}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  filepath.Join(t.TempDir(), "absent.sock"),
		StatePath: state,
		MaxAge:    15 * time.Minute,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("fast path must not error: %v", err)
	}
	if !decision.Allow {
		t.Fatalf("fresh tier backup must authorize: %q", decision.Reason)
	}
	if decision.Cover == nil || decision.Cover.Key != "backups/db/hourly/x.dump" {
		t.Errorf("cover = %+v, want the cited tier key", decision.Cover)
	}
	if decision.Cover.Uploaded {
		t.Error("cited cover must report uploaded=false (nothing new landed)")
	}
	if !strings.Contains(decision.Reason, "no new dump") {
		t.Errorf("reason %q should say no dump was taken", decision.Reason)
	}
}

func TestEnsureMigrationBackup_CitesNewestPreMigration(t *testing.T) {
	// The pre-migration record wins when it is the newest backup.
	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	fresh := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	state := writeBackupState(t, `{"lastBackupAt": {"hourly": "`+old+`"},
		"lastBackupKey": {"hourly": "backups/db/hourly/old.dump"},
		"preMigration": {"key": "backups/db/pre-migration/new.dump", "hash": "h", "at": "`+fresh+`"}}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  filepath.Join(t.TempDir(), "absent.sock"),
		StatePath: state,
		MaxAge:    15 * time.Minute,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("fast path must not error: %v", err)
	}
	if !decision.Allow || decision.Cover == nil || decision.Cover.Key != "backups/db/pre-migration/new.dump" {
		t.Errorf("decision = %+v, want the newest (pre-migration) key cited", decision)
	}
}

func TestEnsureMigrationBackup_StaleStateTriggersSlowPath(t *testing.T) {
	at := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	state := writeBackupState(t, `{"lastBackupAt": {"hourly": "`+at+`"},
		"lastBackupKey": {"hourly": "backups/db/hourly/old.dump"}}`)
	sock := fakeBackupDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/fresh.dump","hash":"h","at":"`+time.Now().UTC().Format(time.RFC3339)+`","uploaded":true}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  sock,
		StatePath: state,
		MaxAge:    15 * time.Minute,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("slow path: %v", err)
	}
	if !decision.Allow || decision.Cover == nil || decision.Cover.Key != "backups/db/pre-migration/fresh.dump" {
		t.Errorf("decision = %+v, want the triggered backup", decision)
	}
	if !decision.Cover.Uploaded {
		t.Error("triggered cover must report uploaded=true")
	}
}

func TestEnsureMigrationBackup_KeylessBackupNeverCites(t *testing.T) {
	// Pre-upgrade state: timestamps but no keys. Citing would be
	// blind (which artifact?), so the slow path must mint one.
	at := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	state := writeBackupState(t, `{"lastBackupAt": {"hourly": "`+at+`"}}`)
	sock := fakeBackupDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/minted.dump","hash":"h","at":"`+at+`","uploaded":true}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath:  sock,
		StatePath: state,
		MaxAge:    15 * time.Minute,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("slow path: %v", err)
	}
	if !decision.Allow || decision.Cover == nil || decision.Cover.Key != "backups/db/pre-migration/minted.dump" {
		t.Errorf("decision = %+v, want the minted key, never a blind cite", decision)
	}
}

func TestEnsureMigrationBackup_RpoBoundary(t *testing.T) {
	// 14m59s cites, 15m01s triggers — the threshold is real, not
	// decorative.
	fresh := time.Now().Add(-14*time.Minute - 59*time.Second).UTC().Format(time.RFC3339)
	stale := time.Now().Add(-15*time.Minute - time.Second).UTC().Format(time.RFC3339)
	mk := func(at string) string {
		return writeBackupState(t, `{"lastBackupAt": {"hourly": "`+at+`"},
			"lastBackupKey": {"hourly": "backups/db/hourly/x.dump"}}`)
	}
	absent := filepath.Join(t.TempDir(), "absent.sock")

	d, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: absent, StatePath: mk(fresh), MaxAge: 15 * time.Minute, Timeout: 5 * time.Second,
	})
	if err != nil || !d.Allow {
		t.Errorf("just-inside RPO must cite: decision=%+v err=%v", d, err)
	}

	sock := fakeBackupDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/triggered.dump","hash":"h","at":"`+time.Now().UTC().Format(time.RFC3339)+`","uploaded":true}`)
	d2, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock, StatePath: mk(stale), MaxAge: 15 * time.Minute, Timeout: 10 * time.Second,
	})
	if err != nil || !d2.Allow || d2.Cover == nil || d2.Cover.Key != "backups/db/pre-migration/triggered.dump" {
		t.Errorf("just-outside RPO must trigger: decision=%+v err=%v", d2, err)
	}
}

func TestEnsureMigrationBackup_CustomMaxAge(t *testing.T) {
	at := time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	mk := func() string {
		return writeBackupState(t, `{"lastBackupAt": {"hourly": "`+at+`"},
			"lastBackupKey": {"hourly": "backups/db/hourly/x.dump"}}`)
	}
	absent := filepath.Join(t.TempDir(), "absent.sock")

	// A 1-minute RPO does not accept a 5-minute-old backup: with
	// no daemon, that refuses (proving the custom age was read —
	// the default 15m would have cited).
	d, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: absent, StatePath: mk(), MaxAge: time.Minute, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("refusal must not error: %v", err)
	}
	if d.Allow {
		t.Error("5-minute-old backup under a 1-minute RPO must not cite")
	}
}

func TestEnsureMigrationBackup_CorruptStateFallsThrough(t *testing.T) {
	state := writeBackupState(t, `{"lastBackupAt": {"hourly": "not-a-time"`)
	sock := fakeBackupDaemon(t, http.StatusOK,
		`{"key":"backups/db/pre-migration/k.dump","hash":"h","at":"2026-09-23T12:00:00Z","uploaded":true}`)
	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock, StatePath: state, MaxAge: 15 * time.Minute, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("corrupt state must fall through to trigger, not error: %v", err)
	}
	if !decision.Allow || decision.Cover == nil {
		t.Errorf("decision = %+v, want the triggered cover", decision)
	}
}

// TestDefaultBackupPolicy_IniDefaults: with no ini file readable the
// hardcoded daemon-matching defaults apply — and the environment is
// never consulted (setting the old env keys must not move the policy).
func TestDefaultBackupPolicy_IniDefaults(t *testing.T) {
	if _, err := os.Stat("/etc/omni/omni.ini"); err == nil {
		t.Skip("production ini present — defaults are overlaid there")
	}
	t.Setenv("OMNI_BACKUP_SOCK", "/tmp/ignored.sock")
	t.Setenv("OMNI_BACKUP_STATE", "/tmp/ignored-state.json")
	t.Setenv("OMNI_BACKUP_TIMEOUT", "1ns")
	t.Setenv("OMNI_BACKUP_MAX_AGE", "1ns")
	p := DefaultBackupPolicy()
	if p.SockPath != "/var/run/omni-backup.sock" {
		t.Errorf("SockPath = %q", p.SockPath)
	}
	if p.StatePath != "/var/lib/omni-backup/state.json" {
		t.Errorf("StatePath = %q", p.StatePath)
	}
	if p.MaxAge != 15*time.Minute {
		t.Errorf("MaxAge = %v, want 15m", p.MaxAge)
	}
	if p.Timeout != 10*time.Minute {
		t.Errorf("Timeout = %v, want 10m", p.Timeout)
	}
}

// The daemon takes one backup at a time, so a trigger queues behind a
// scheduled one. When that one lands fresh, the migration goes ahead on it
// and withdraws the trigger instead of waiting for a second dump.
func TestEnsureMigrationBackup_CitesBackupThatLandsWhileQueued(t *testing.T) {
	defer func(d time.Duration) { backupPoll = d }(backupPoll)
	backupPoll = 10 * time.Millisecond

	stale := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	state := writeBackupState(t, `{"lastBackupAt": {"5min": "`+stale+`"},
		"lastBackupKey": {"5min": "backups/db/5min/old.dump"}}`)

	sock := filepath.Join(os.TempDir(), fmt.Sprintf("ob-queue-%d.sock", os.Getpid()))
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(sock) })
	withdrawn := make(chan struct{})
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Queued; meanwhile the scheduled backup finishes.
			at := time.Now().Add(-6 * time.Minute).UTC().Format(time.RFC3339)
			next := state + ".next"
			_ = os.WriteFile(next, []byte(`{"lastBackupAt": {"5min": "`+at+`"},
				"lastBackupKey": {"5min": "backups/db/5min/landed.dump"}}`), 0600)
			_ = os.Rename(next, state)
			<-r.Context().Done()
			close(withdrawn)
		}))
	}()

	decision, err := EnsureMigrationBackup(context.Background(), false, BackupPolicy{
		SockPath: sock, StatePath: state, MaxAge: 15 * time.Minute, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Allow || decision.Cover == nil || decision.Cover.Key != "backups/db/5min/landed.dump" {
		t.Errorf("decision = %+v, want the scheduled backup that landed", decision)
	}
	select {
	case <-withdrawn:
	case <-time.After(5 * time.Second):
		t.Error("the queued trigger was not withdrawn")
	}
}

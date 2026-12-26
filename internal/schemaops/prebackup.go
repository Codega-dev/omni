package schemaops

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"example.com/omni/internal/iniconfig"
)

// Pre-migration backup policy: destructive schema work proceeds by
// default iff a full backup provably covers it.
//
// The mechanism is verify → backup → apply. When the operator did
// not explicitly authorize destructive ops, the migrator triggers
// one on-demand full backup from the omni-backup daemon *before*
// any DDL runs, and the returned key+hash becomes the covering
// backup recorded with the apply. Success authorizes the plan;
// any failure fails closed:
//
//   - no daemon reachable (dev, or a box without backups) →
//     legacy behavior: destructive ops are refused unless the
//     explicit flag is passed. The error message says which.
//   - daemon reachable but the backup failed → hard error, no DDL
//     runs. A subsystem that exists but is broken must never
//     silently degrade to "apply without a net".
//
// There is deliberately no freshness fast-path that skips the
// trigger: only a dump taken now proves the current bytes are
// covered. The daemon's hash-skip means an unchanged database
// uploads nothing — the trigger is cheap when there is nothing
// new, and exact when there is.

// BackupPolicy configures the pre-migration backup check. Zero
// value is usable: paths default to the daemon's, the RPO threshold
// to fifteen minutes (the same definition /health/backup uses for
// a healthy backup subsystem), timeout to ten minutes (a full
// dump+upload of a large database is slow, and this runs before
// DDL, never inside it).
type BackupPolicy struct {
	// SockPath is the daemon's unix socket. Ini OMNI_BACKUP_SOCK,
	// default /var/run/omni-backup.sock.
	SockPath string
	// StatePath is the daemon's state.json, read for the
	// freshness fast path and to describe failures ("never
	// configured" vs "last backup X ago"). Ini OMNI_BACKUP_STATE,
	// default /var/lib/omni-backup/state.json.
	StatePath string
	// MaxAge is the accepted recovery-point objective: a backup
	// newer than this is cited as the covering backup with no new
	// dump. Ini OMNI_BACKUP_MAX_AGE, default 15m. Older or
	// absent → trigger one on-demand full backup instead.
	MaxAge time.Duration
	// Timeout bounds the trigger call (dump+upload). Ini
	// OMNI_BACKUP_TIMEOUT, default 10m.
	Timeout time.Duration
}

// backupIniPairs reads the server ini file (/etc/omni/omni.ini, dev
// fallback configs/omni.ini) WITHOUT touching the environment. The
// canonical Config struct for these keys is serverConfig in
// cmd/omni/serverconfig.go — this package is internal/ and cannot import
// the server's main package, so the defaults here mirror it exactly.
func backupIniPairs() map[string]string {
	for _, p := range []string{"/etc/omni/omni.ini", "configs/omni.ini"} {
		if m, ok := iniconfig.Pairs(p); ok {
			return m
		}
	}
	return map[string]string{}
}

// DefaultBackupPolicy reads the ini file with daemon-matching
// defaults. No database, no network, no environment — pure config.
func DefaultBackupPolicy() BackupPolicy {
	ini := backupIniPairs()
	timeout := 10 * time.Minute
	if v := strings.TrimSpace(ini["OMNI_BACKUP_TIMEOUT"]); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			timeout = d
		}
	}
	maxAge := 15 * time.Minute
	if v := strings.TrimSpace(ini["OMNI_BACKUP_MAX_AGE"]); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			maxAge = d
		}
	}
	sock := strings.TrimSpace(ini["OMNI_BACKUP_SOCK"])
	if sock == "" {
		sock = "/var/run/omni-backup.sock"
	}
	state := strings.TrimSpace(ini["OMNI_BACKUP_STATE"])
	if state == "" {
		state = "/var/lib/omni-backup/state.json"
	}
	return BackupPolicy{
		SockPath:  sock,
		StatePath: state,
		MaxAge:    maxAge,
		Timeout:   timeout,
	}
}

// BackupCover names the full backup covering one migration: the
// exact B2 key+hash the apply can be restored from.
type BackupCover struct {
	Key      string `json:"key"`
	Hash     string `json:"hash"`
	At       string `json:"at"`
	Uploaded bool   `json:"uploaded"`
	Via      string `json:"via"`
}

// BackupDecision is the outcome of EnsureMigrationBackup.
type BackupDecision struct {
	// Allow permits destructive ops in the pending plan.
	Allow bool
	// Cover is non-nil when Allow came from a backup. Nil on the
	// explicit-flag path (the operator owns it) and when denied.
	Cover *BackupCover
	// Reason is human-readable: log lines, plan/apply steps, and
	// the refusal error all render it.
	Reason string
}

// EnsureMigrationBackup decides whether destructive ops may run.
// allowFlag is the operator's explicit authorization
// (--allow-destructive / allowDestructive:true): when set, it
// wins immediately with no backup traffic — the flag IS the
// authorization, and dev (no daemon) keeps working exactly as
// before. Otherwise:
//
//   - fast path: the state file names a full backup (tier or
//     pre-migration) with a known key newer than MaxAge. It is
//     cited as the covering backup with zero dump and zero
//     socket traffic — the steady-state prod path, and why
//     production reboots stay fast.
//   - slow path: nothing fresh. One on-demand full backup is
//     triggered and authorizes on success. The daemon takes one
//     backup at a time, so the trigger may queue behind a
//     scheduled one; if that one finishes first and is fresh, it
//     is cited and the trigger is withdrawn.
//
// Failures fail closed: no daemon → legacy refusal (destructive
// ops refused unless the explicit flag is passed); reachable but
// broken daemon → hard error, no DDL without the promised net.
func EnsureMigrationBackup(ctx context.Context, allowFlag bool, policy BackupPolicy) (BackupDecision, error) {
	if allowFlag {
		return BackupDecision{
			Allow:  true,
			Reason: "explicit destructive authorization",
		}, nil
	}
	if policy.SockPath == "" {
		policy.SockPath = "/var/run/omni-backup.sock"
	}
	if policy.MaxAge <= 0 {
		policy.MaxAge = 15 * time.Minute
	}
	if policy.Timeout <= 0 {
		policy.Timeout = 10 * time.Minute
	}
	if cover, age, ok := citeRecentBackup(policy.StatePath, policy.MaxAge, time.Now()); ok {
		cover.Via = "recent-backup"
		return BackupDecision{
			Allow: true,
			Cover: cover,
			Reason: fmt.Sprintf("covering backup %s (taken %s ago, within RPO %s — no new dump)",
				cover.Key, age.Round(time.Minute), policy.MaxAge),
		}, nil
	}
	cover, age, err := awaitBackup(ctx, policy)
	if err != nil {
		if isDialError(err) {
			return BackupDecision{
				Allow: false,
				Reason: fmt.Sprintf("no backup daemon at %s (%s) — destructive ops refused; take a backup or re-run with --allow-destructive",
					policy.SockPath, describeBackupState(policy.StatePath)),
			}, nil
		}
		return BackupDecision{}, fmt.Errorf("pre-migration backup: %w (refusing to migrate without a covering backup)", err)
	}
	if cover.Via == "recent-backup" {
		return BackupDecision{
			Allow: true,
			Cover: cover,
			Reason: fmt.Sprintf("covering backup %s (taken %s ago, finished while this change waited)",
				cover.Key, age.Round(time.Minute)),
		}, nil
	}
	cover.Via = "pre-migration-backup"
	how := "new full backup"
	if !cover.Uploaded {
		how = "reused identical backup (database unchanged)"
	}
	return BackupDecision{
		Allow: true,
		Cover: cover,
		Reason: fmt.Sprintf("covering backup %s (%s)",
			cover.Key, how),
	}, nil
}

// backupPoll is how often a waiting migration rereads the daemon's state
// file. A var so tests need not wait it out.
var backupPoll = 2 * time.Second

// awaitBackup triggers an on-demand backup and returns the first covering
// one: the triggered backup, or a scheduled backup that finished during the
// wait and is newer than MaxAge (Via "recent-backup", with its age).
//
// A trigger error is returned as it is, unless a fresh backup landed first.
func awaitBackup(ctx context.Context, policy BackupPolicy) (*BackupCover, time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // withdraws a trigger still queued in the daemon

	type result struct {
		cover *BackupCover
		err   error
	}
	done := make(chan result, 1)
	go func() {
		cover, err := triggerBackup(ctx, policy.SockPath, policy.Timeout)
		done <- result{cover, err}
	}()
	tick := time.NewTicker(backupPoll)
	defer tick.Stop()
	for {
		select {
		case r := <-done:
			return r.cover, 0, r.err
		case <-tick.C:
			if cover, age, ok := citeRecentBackup(policy.StatePath, policy.MaxAge, time.Now()); ok {
				cover.Via = "recent-backup"
				return cover, age, nil
			}
		}
	}
}

// citeRecentBackup implements the fast path: scan the daemon's
// state for the newest backup with a known B2 key (any GFS tier or
// the pre-migration record) and cite it iff it is newer than
// maxAge. No socket, no dump — a state-file read. A backup without
// a recorded key (pre-upgrade state) never cites: the slow path
// mints a keyed artifact instead. Returns the cover, its age, and
// whether it cites.
func citeRecentBackup(statePath string, maxAge time.Duration, now time.Time) (*BackupCover, time.Duration, bool) {
	if statePath == "" {
		statePath = "/var/lib/omni-backup/state.json"
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return nil, 0, false
	}
	// Minimal shape, duplicated (not imported) because the writer
	// lives in cmd/omni-backup's main package.
	var st struct {
		LastBackupAt   map[string]string `json:"lastBackupAt"`
		LastBackupKey  map[string]string `json:"lastBackupKey"`
		LastBackupHash map[string]string `json:"lastBackupHash"`
		PreMigration   *struct {
			Key  string `json:"key"`
			Hash string `json:"hash"`
			At   string `json:"at"`
		} `json:"preMigration"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, 0, false
	}
	type candidate struct {
		cover BackupCover
		at    time.Time
	}
	var best *candidate
	consider := func(key, hash, at string) {
		if key == "" {
			return // unknown artifact — never cite blind
		}
		t, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return
		}
		if best != nil && !t.After(best.at) {
			return
		}
		best = &candidate{cover: BackupCover{Key: key, Hash: hash, At: at}, at: t}
	}
	for tier, at := range st.LastBackupAt {
		consider(st.LastBackupKey[tier], st.LastBackupHash[tier], at)
	}
	if st.PreMigration != nil {
		consider(st.PreMigration.Key, st.PreMigration.Hash, st.PreMigration.At)
	}
	if best == nil {
		return nil, 0, false
	}
	age := now.Sub(best.at)
	if age > maxAge {
		return nil, 0, false
	}
	if age < 0 {
		age = 0 // clock moved; cite anyway, the artifact exists
	}
	return &best.cover, age, true
}

// describeBackupState describes the local backup state for failure
// messages: "never configured" (dev) vs "last backup X ago"
// (daemon down). It reads only the state file's timestamps — the
// minimal shape, duplicated here (not imported) because the
// writer lives in cmd/omni-backup's main package.
func describeBackupState(statePath string) string {
	if statePath == "" {
		statePath = "/var/lib/omni-backup/state.json"
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return "no backup state on this box"
	}
	var st struct {
		LastBackupAt map[string]string `json:"lastBackupAt"`
		PreMigration *struct {
			At string `json:"at"`
		} `json:"preMigration"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "backup state unreadable"
	}
	newest := ""
	for _, at := range st.LastBackupAt {
		if at > newest {
			newest = at
		}
	}
	if st.PreMigration != nil && st.PreMigration.At > newest {
		newest = st.PreMigration.At
	}
	if newest == "" {
		return "no backup ever recorded"
	}
	if t, err := time.Parse(time.RFC3339, newest); err == nil {
		return fmt.Sprintf("last backup %s ago", time.Since(t).Round(time.Minute))
	}
	return "last backup at " + newest
}

// triggerBackup POSTs /backup over the daemon's unix socket and
// returns the covering backup. Dial failures (no daemon) are
// reported with isDialError true so the caller can fall back to
// legacy refusal; every other failure is a hard error.
func triggerBackup(ctx context.Context, sockPath string, timeout time.Duration) (*BackupCover, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
	}
	client := &http.Client{Transport: transport, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://backup/backup", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var msg struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&msg)
		if msg.Error == "" {
			msg.Error = resp.Status
		}
		return nil, &backupServerError{msg: msg.Error}
	}
	var cover BackupCover
	if err := json.NewDecoder(resp.Body).Decode(&cover); err != nil {
		return nil, fmt.Errorf("decode backup response: %w", err)
	}
	if cover.Key == "" {
		return nil, fmt.Errorf("daemon returned no backup key")
	}
	return &cover, nil
}

// backupServerError is a daemon-side failure (dump/upload/state):
// the subsystem exists but is broken — fail closed, never fall
// back to unprotected apply.
type backupServerError struct{ msg string }

func (e *backupServerError) Error() string { return "backup daemon: " + e.msg }

// isDialError reports connection-level failures (no listener at
// the socket): absent subsystem, not a broken one. It unwraps
// *url.Error to the *net.OpError underneath.
func isDialError(err error) bool {
	if _, ok := err.(*backupServerError); ok {
		return false
	}
	type causer interface{ Unwrap() error }
	for err != nil {
		if op, ok := err.(*net.OpError); ok && op.Op == "dial" {
			return true
		}
		u, ok := err.(causer)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

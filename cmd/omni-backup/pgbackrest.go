package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"example.com/omni/internal/b2"
)

// pgBackRest integration: WAL archiving and base backups to B2 over the S3
// API, alongside the GFS dump tiers. Every failure logs and is retried with
// the existing back-off; pgBackRest never blocks READY or the dump tiers.
//
// All external commands (pgbackrest, systemctl, psql) go through runCmd,
// which tests replace, so no test needs a real binary or database.

const (
	pgBackRestStanza    = "omni"
	pgBackRestQueueGiB  = 4
	pgBackRestStanzaID  = "omni"
	pgBackRestArchiveTO = 300
)

var (
	// runCmd runs one command and returns its combined output. Tests
	// replace it to capture command lines and script answers.
	runCmd = func(name string, args ...string) ([]byte, error) {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
	// pgBackRestExists reports whether the pgbackrest binary is present.
	pgBackRestExists = func() bool {
		_, err := exec.LookPath("pgbackrest")
		return err == nil
	}
	// pgUnitExists reports whether the PostgreSQL systemd unit exists.
	pgUnitExists = func(unit string) bool {
		_, err := exec.LookPath("systemctl")
		if err != nil {
			return false
		}
		_, err = runCmd("systemctl", "show", "--property=LoadState", "--value", unit)
		return err == nil
	}
	// waitForPostgres polls psql until it answers (or the deadline passes).
	waitForPostgres = func() error {
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if _, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-c", "SELECT 1"); err == nil {
				return nil
			}
			time.Sleep(2 * time.Second)
		}
		return fmt.Errorf("postgresql did not answer within 2m")
	}
	// pgBackRestSpoolDir is where asynchronous archiving stages WAL before
	// pgBackRest uploads it. Owned by postgres (the archive_command runs
	// as postgres), so the agent creates it with that ownership.
	pgBackRestSpoolDir = func() string { return filepath.Join(cfg.PgDataDir, "..", "pgbackrest-spool") }
)

// pgBackRestConfig renders pgBackRest's configuration: stanza omni, S3
// repository <prefix>/pgbackrest in the existing bucket, zstd, bundles and
// block incremental, asynchronous archiving with a postgres-owned spool,
// and a 4 GiB queue limit (a long B2 outage drops WAL instead of filling
// the disk; the next base backup starts a new usable range).
func pgBackRestConfig(s3URL, s3Region string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[global]\n")
	fmt.Fprintf(&b, "repo1-type=s3\n")
	fmt.Fprintf(&b, "repo1-s3-bucket=%s\n", cfg.B2Bucket)
	fmt.Fprintf(&b, "repo1-s3-key=%s\n", cfg.B2KeyID)
	fmt.Fprintf(&b, "repo1-s3-key-secret=%s\n", cfg.B2AppKey)
	fmt.Fprintf(&b, "repo1-s3-endpoint=%s\n", s3URL)
	fmt.Fprintf(&b, "repo1-s3-region=%s\n", s3Region)
	fmt.Fprintf(&b, "repo1-path=%s/pgbackrest\n", strings.TrimSuffix(cfg.B2Prefix, "/"))
	fmt.Fprintf(&b, "repo1-bundle=yes\n")
	fmt.Fprintf(&b, "repo1-block-incremental=yes\n")
	fmt.Fprintf(&b, "repo1-compression=zstd\n")
	fmt.Fprintf(&b, "archive-async=yes\n")
	fmt.Fprintf(&b, "spool-path=%s\n", pgBackRestSpoolDir())
	fmt.Fprintf(&b, "repo1-archive-push-queue-max=%d\n", pgBackRestQueueGiB<<30)
	fmt.Fprintf(&b, "repo1-retention-full=2\n")
	fmt.Fprintf(&b, "repo1-retention-full-type=count\n")
	fmt.Fprintf(&b, "repo1-retention-archive=7\n")
	fmt.Fprintf(&b, "log-path=%s\n", filepath.Join(cfg.PgDataDir, "..", "pgbackrest-log"))
	fmt.Fprintf(&b, "\n")
	fmt.Fprintf(&b, "[%s]\n", pgBackRestStanza)
	fmt.Fprintf(&b, "pg1-path=%s\n", cfg.PgDataDir)
	fmt.Fprintf(&b, "pg1-socket-path=%s\n", cfg.PGHost)
	fmt.Fprintf(&b, "pg1-port=5432\n")
	fmt.Fprintf(&b, "pg1-user=postgres\n")
	fmt.Fprintf(&b, "pg1-db-user=postgres\n")
	return b.String()
}

// pgBackRestConfigPath returns the path of pgBackRest's config file.
func pgBackRestConfigPath() string { return cfg.PgBackRestConfig }

// pgBackRestArchiveCommand is the archive_command PostgreSQL runs for each
// WAL segment. It carries no secret: pgBackRest reads the S3 credentials
// from its config file.
func pgBackRestArchiveCommand() string {
	return fmt.Sprintf("pgbackrest --stanza=%s archive-push --archive-async %%p", pgBackRestStanza)
}

// pgBackRestSpoolDirOwned ensures the spool directory exists, owned by
// postgres:postgres.
func pgBackRestSpoolDirOwned() error {
	dir := pgBackRestSpoolDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if u, err := user.Lookup("postgres"); err == nil {
		if uid, err1 := strconv.Atoi(u.Uid); err1 == nil {
			if gid, err2 := strconv.Atoi(u.Gid); err2 == nil {
				if err := os.Chown(dir, uid, gid); err != nil {
					return fmt.Errorf("chown spool %s: %w", dir, err)
				}
			}
		}
	}
	return nil
}

// pgBackRestAvailable reports whether pgBackRest and the PostgreSQL unit
// are present. On a development machine without them the agent runs as it
// does today.
func pgBackRestAvailable() bool {
	if !pgBackRestExists() {
		return false
	}
	return pgUnitExists(cfg.PgUnit)
}

// pgBackRestDisabledLogged guards the once-only "not available" log.
var pgBackRestDisabledLogged sync.Once

// pgBackRestDisabled logs once that pgBackRest is unavailable.
func pgBackRestDisabled() {
	pgBackRestDisabledLogged.Do(func() {
		log.Printf("pgbackrest: not available (no pgbackrest binary or PostgreSQL unit %s); running without WAL archiving", cfg.PgUnit)
	})
}

// pgBackRestB2 is the slice of the B2 client pgBackRest setup needs:
// sign in requesting the S3 address, then read it. *b2.Client
// satisfies it; tests substitute a fake.
type pgBackRestB2 interface {
	AuthorizeS3() error
	S3Endpoint() (string, string)
}

// pgBackRestSetup writes the config, ensures the spool directory, creates
// or upgrades the stanza, and ensures PostgreSQL has archiving on. It is
// called after the restore check, before READY, and is best-effort: a
// failure logs and the agent continues.
func pgBackRestSetup(client pgBackRestB2) {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return
	}
	if err := client.AuthorizeS3(); err != nil {
		log.Printf("pgbackrest: authorize for S3 endpoint: %v", err)
		return
	}
	s3URL, s3Region := client.S3Endpoint()
	if s3URL == "" {
		log.Printf("pgbackrest: sign-in returned no S3 address")
		return
	}
	if err := writePgBackRestConfig(pgBackRestConfig(s3URL, s3Region)); err != nil {
		log.Printf("pgbackrest: write config: %v", err)
		return
	}
	if err := pgBackRestSpoolDirOwned(); err != nil {
		log.Printf("pgbackrest: spool dir: %v", err)
	}
	if err := ensurePgBackRestStanza(); err != nil {
		log.Printf("pgbackrest: stanza: %v", err)
	}
	if err := ensureArchiveSettings(); err != nil {
		log.Printf("pgbackrest: archive settings: %v", err)
	}
}

// writePgBackRestConfig writes the config atomically (tmp file + rename),
// only when it changed, with owner root, group postgres, mode 0640.
func writePgBackRestConfig(content string) error {
	path := pgBackRestConfigPath()
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return nil // unchanged: do not rewrite
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o640); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o640); err != nil {
		return err
	}
	if u, err := user.Lookup("postgres"); err == nil {
		if uid, err1 := strconv.Atoi(u.Uid); err1 == nil {
			if gid, err2 := strconv.Atoi(u.Gid); err2 == nil {
				_ = os.Chown(tmp, 0, gid) // owner root, group postgres
				_ = uid
			}
		}
	}
	return os.Rename(tmp, path)
}

// ensurePgBackRestStanza creates the stanza when missing and upgrades it
// when the cluster identity changed (e.g. a box restored from a dump).
func ensurePgBackRestStanza() error {
	if _, err := runCmd("pgbackrest", "--stanza="+pgBackRestStanza, "info"); err == nil {
		return nil
	}
	if out, err := runCmd("pgbackrest", "--stanza="+pgBackRestStanza, "stanza-create"); err != nil {
		// A stanza may exist but be stale (cluster identity changed):
		// upgrade it.
		if _, err2 := runCmd("pgbackrest", "--stanza="+pgBackRestStanza, "stanza-upgrade"); err2 == nil {
			log.Printf("pgbackrest: stanza %s upgraded", pgBackRestStanza)
			return nil
		}
		return fmt.Errorf("stanza-create: %w: %s", err, out)
	}
	return nil
}

// pgArchiveSettings reports the current archive_mode, archive_command and
// archive_timeout, and whether they match what pgBackRest needs.
func pgArchiveSettings() (archiveMode, archiveCommand string, archiveTimeout int, ok bool, err error) {
	out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
		"SELECT current_setting('archive_mode'), current_setting('archive_command'), current_setting('archive_timeout')")
	if err != nil {
		return "", "", 0, false, err
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(fields) != 3 {
		return "", "", 0, false, fmt.Errorf("unexpected archive settings: %q", out)
	}
	var to int
	if _, serr := fmt.Sscanf(fields[2], "%d", &to); serr != nil {
		return "", "", 0, false, fmt.Errorf("archive_timeout %q: %v", fields[2], serr)
	}
	ok = fields[0] == "on" && fields[1] == pgBackRestArchiveCommand() && to == pgBackRestArchiveTO
	return fields[0], fields[1], to, ok, nil
}

// ensureArchiveSettings sets archive_mode=on, the pgBackRest archive
// command and archive_timeout=300. When a value needs a restart it
// restarts the PostgreSQL unit once, logs why first, and waits until the
// server answers. When the settings are already right it restarts nothing.
func ensureArchiveSettings() error {
	mode, cmd, to, ok, err := pgArchiveSettings()
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	log.Printf("pgbackrest: archive settings are archive_mode=%s archive_command=%q archive_timeout=%d; want on, %q, %d — restarting %s",
		mode, cmd, to, pgBackRestArchiveCommand(), pgBackRestArchiveTO, cfg.PgUnit)
	// One -c per statement: a multi-statement -c is one implicit
	// transaction, and ALTER SYSTEM cannot run inside a transaction.
	for _, stmt := range []string{
		"ALTER SYSTEM SET archive_mode = 'on'",
		fmt.Sprintf("ALTER SYSTEM SET archive_command = '%s'", pgBackRestArchiveCommand()),
		fmt.Sprintf("ALTER SYSTEM SET archive_timeout = %d", pgBackRestArchiveTO),
	} {
		if _, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-c", stmt); err != nil {
			return fmt.Errorf("set archive settings (%s): %w", stmt, err)
		}
	}
	if _, err := runCmd("systemctl", "restart", cfg.PgUnit); err != nil {
		return fmt.Errorf("restart %s: %w", cfg.PgUnit, err)
	}
	return waitForPostgres()
}

// pgBackRestBackup takes a base backup. kind is "full" or "incr". Each
// carries an annotation "timescaledb" with the installed extension
// version. Retention is handled by pgBackRest (2 fulls + incrementals,
// WAL for 7 days).
func pgBackRestBackup(kind string, version string) error {
	args := []string{"--stanza=" + pgBackRestStanza, "backup", "--type=" + kind,
		"--annotation=timescaledb:" + version}
	if _, err := runCmd("pgbackrest", args...); err != nil {
		return err
	}
	return nil
}

// pgBackRestExpire runs expire, then sweeps hidden B2 versions.
func pgBackRestExpire(client *b2.Client) error {
	if _, err := runCmd("pgbackrest", "--stanza="+pgBackRestStanza, "expire"); err != nil {
		return err
	}
	if client == nil {
		return nil
	}
	return sweepHiddenVersions(client, cfg.B2Prefix+"/pgbackrest/")
}

// walSwitchFunc asks PostgreSQL to finish the current WAL segment and
// returns the segment name it finished. walArchivedFunc returns the
// segment pg_stat_archiver names as last archived ("" when none).
// Variables so tests drive the confirmation without a database.
var (
	walSwitchFunc = func() (string, error) {
		// pg_switch_wal returns the LSN of the new segment; the segment
		// just finished is the one holding the LSN before the switch.
		out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
			"SELECT pg_walfile_name(pg_switch_wal() - '1 byte'::pg_lsn)")
		if err != nil {
			return "", err
		}
		f := strings.Fields(strings.TrimSpace(string(out)))
		if len(f) == 0 {
			return "", fmt.Errorf("pg_walfile_name(pg_switch_wal()): no segment in output")
		}
		return f[0], nil
	}
	walArchivedFunc = func() (string, error) {
		out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
			"SELECT COALESCE(last_archived_wal, '') FROM pg_stat_archiver")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	// walPollInterval / walDeadline bound the confirmation wait (a minute
	// in production). Tests shorten them.
	walPollInterval = 5 * time.Second
	walDeadline     = time.Minute
)

// pgBackRestWALCheck finishes the current WAL segment and checks
// pg_stat_archiver that it (or a later one) was archived. When it was, or
// when nothing was written since the last confirmation (the last archived
// segment already covers the switched one), lastBackupAt["wal"] becomes
// the time the check began. A segment not there within a minute leaves
// the time alone and is logged.
func pgBackRestWALCheck(st *localState, now time.Time) {
	start := now
	prev, _ := walArchivedFunc()
	switched, err := walSwitchFunc()
	if err != nil {
		log.Printf("pgbackrest: pg_switch_wal: %v", err)
		return
	}
	if prev != "" && switched <= prev {
		// Nothing written since the last confirmation: the segment
		// finished by the switch was already archived before it.
		if st.LastBackupAt == nil {
			st.LastBackupAt = map[string]string{}
		}
		st.LastBackupAt["wal"] = start.UTC().Format(time.RFC3339)
		return
	}
	deadline := start.Add(walDeadline)
	for {
		archived, _ := walArchivedFunc()
		if archived != "" && archived >= switched {
			if st.LastBackupAt == nil {
				st.LastBackupAt = map[string]string{}
			}
			st.LastBackupAt["wal"] = start.UTC().Format(time.RFC3339)
			return
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(walPollInterval)
	}
	log.Printf("pgbackrest: WAL segment %s not archived within %s; lastBackupAt[wal] unchanged", switched, walDeadline)
}

// pgBackRestTimescaleVersion returns the installed TimescaleDB extension
// version ("" when unknown).
func pgBackRestTimescaleVersion() string {
	out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
		"SELECT extversion FROM pg_extension WHERE extname='timescaledb'")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// pgBackRestBaseBackup decides whether a base backup is due: a full when
// none exists or the newest full is 7 days old, otherwise an incremental
// when the newest backup of either kind is 24 hours old. On success it
// sets lastBackupAt["base"].
func pgBackRestBaseBackup(st *localState, now time.Time, backoff *backupBackoff) {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return
	}
	if backoff != nil && !backoff.allowed(now) {
		return
	}
	lastFull, lastAny, err := pgBackRestLatestBackups()
	if err != nil {
		log.Printf("pgbackrest: info: %v", err)
		if backoff != nil {
			backoff.recordFailure(now)
		}
		return
	}
	kind := ""
	switch {
	case lastFull.IsZero() || now.Sub(lastFull) >= 7*24*time.Hour:
		kind = "full"
	case lastAny.IsZero() || now.Sub(lastAny) >= 24*time.Hour:
		kind = "incr"
	default:
		return
	}
	version := pgBackRestTimescaleVersion()
	if err := pgBackRestBackup(kind, version); err != nil {
		log.Printf("pgbackrest: backup %s: %v", kind, err)
		if backoff != nil {
			backoff.recordFailure(now)
		}
		return
	}
	if backoff != nil {
		backoff.recordSuccess()
	}
	if st.LastBackupAt == nil {
		st.LastBackupAt = map[string]string{}
	}
	st.LastBackupAt["base"] = now.UTC().Format(time.RFC3339)
	log.Printf("pgbackrest: base backup %s done (timescaledb %s)", kind, version)
}

// pgBackRestLatestBackups returns the times of the newest full and newest
// backup of any kind, as reported by `pgbackrest info`.
func pgBackRestLatestBackups() (full, any time.Time, err error) {
	out, err := runCmd("pgbackrest", "--stanza="+pgBackRestStanza, "info", "--output=json")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	// Parse the JSON answer for backup timestamps. A minimal scan: find
	// "type": "full" and "time" fields.
	// (Full JSON parsing lives in pgBackRestInfo; this keeps the seam
	// simple for tests.)
	full, any, err = parsePgBackRestInfo(out)
	return full, any, err
}

// pgBackRestClient is the B2 client the daily expire sweep uses; the
// agent sets it after Authorize. Nil in tests that do not exercise the
// sweep.
var pgBackRestClient *b2.Client

// pgBackRestSchedule runs the periodic pgBackRest duties: a 5-minute WAL
// check and a base-backup decision. Called from the agent loop.
func pgBackRestSchedule(st *localState, now time.Time, backoff *backupBackoff) {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return
	}
	// WAL check every 5 minutes, driven by the caller cadence.
	if pgBackRestWALDue(st, now) {
		pgBackRestWALCheck(st, now)
	}
	pgBackRestBaseBackup(st, now, backoff)
	// Daily expire + hidden-version sweep, after an expire.
	if pgBackRestExpireDue(st, now) {
		if err := pgBackRestExpire(pgBackRestClient); err != nil {
			log.Printf("pgbackrest: expire: %v", err)
		} else {
			st.LastPgBackRestExpire = now.UTC().Format(time.RFC3339)
		}
	}
}

// pgBackRestRunning is set while a scheduled pgBackRest pass is in flight,
// so a long base backup is never overlapped by the next minute's pass.
var pgBackRestRunning atomic.Bool

// pgBackRestScheduleAsync runs pgBackRestSchedule in the background without
// holding backupMu for its duration: a multi-hour base backup, or the WAL
// poll waiting up to a minute, must not make a schema change (the on-demand
// pre-migration backup) or the dump tiers wait. At most one pass runs at a
// time; a call while one is in flight does nothing.
//
// The pass works on a private copy of the state keys it owns (lastBackupAt
// "wal" and "base", lastPgBackRestExpire) and merges them into st under
// backupMu when it ends, so st is only ever touched under backupMu. backoff
// is the pgBackRest pass's own: it is read and written by the one running
// pass only, and a pgBackRest failure never delays a dump tier.
func pgBackRestScheduleAsync(st *localState, now time.Time, backoff *backupBackoff) {
	if !pgBackRestRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer pgBackRestRunning.Store(false)
		defer func() {
			if r := recover(); r != nil {
				log.Printf("pgbackrest: schedule panic: %v", r)
			}
		}()
		scratch := &localState{LastBackupAt: map[string]string{}}
		backupMu.Lock()
		for _, k := range []string{"wal", "base"} {
			if v, ok := st.LastBackupAt[k]; ok {
				scratch.LastBackupAt[k] = v
			}
		}
		scratch.LastPgBackRestExpire = st.LastPgBackRestExpire
		backupMu.Unlock()

		pgBackRestSchedule(scratch, now, backoff)

		backupMu.Lock()
		defer backupMu.Unlock()
		if st.LastBackupAt == nil {
			st.LastBackupAt = map[string]string{}
		}
		for _, k := range []string{"wal", "base"} {
			if v, ok := scratch.LastBackupAt[k]; ok {
				st.LastBackupAt[k] = v
			}
		}
		st.LastPgBackRestExpire = scratch.LastPgBackRestExpire
	}()
}

// pgBackRestWALDue reports whether a WAL check is due (5 minutes since the
// last confirmation, or never).
func pgBackRestWALDue(st *localState, now time.Time) bool {
	last, ok := st.LastBackupAt["wal"]
	if !ok {
		return true
	}
	t, err := time.Parse(time.RFC3339, last)
	if err != nil {
		return true
	}
	return now.Sub(t) >= 5*time.Minute
}

// pgBackRestExpireDue reports whether the daily expire is due.
func pgBackRestExpireDue(st *localState, now time.Time) bool {
	if st.LastPgBackRestExpire == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, st.LastPgBackRestExpire)
	if err != nil {
		return true
	}
	return now.Sub(t) >= 24*time.Hour
}

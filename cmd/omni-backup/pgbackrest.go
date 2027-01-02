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
		// pgBackRest refuses to run as root, and the agent is root: run it
		// as postgres (the owner of the data directory and spool). The
		// config file is root:postgres 0640, so postgres can read it.
		if name == "pgbackrest" && os.Geteuid() == 0 {
			args = append([]string{"-u", "postgres", "--", name}, args...)
			name = "runuser"
		}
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
	// pgBackRestLogDir is where pgBackRest writes its logs (as postgres).
	pgBackRestLogDir = func() string { return filepath.Join(cfg.PgDataDir, "..", "pgbackrest-log") }

	// postgresUserFunc looks up the postgres account. A variable so tests
	// can make the lookup fail; callers must treat a lookup error as fatal
	// rather than silently carrying on with the wrong ownership.
	postgresUserFunc = func() (*user.User, error) { return user.Lookup("postgres") }
	// chownFunc changes ownership. When not root, chown to any uid/gid
	// other than the caller's own fails, so a non-root caller (dev
	// workstations, tests) skips it: the caller created the file as
	// itself, and the ownership is already as good as it can be. When
	// root — the agent's production mode — the chown is required, and an
	// error is returned to the caller, never discarded.
	chownFunc = func(path string, uid, gid int) error {
		if os.Geteuid() != 0 {
			return nil
		}
		return os.Chown(path, uid, gid)
	}
)

// pgBackRestConfig renders pgBackRest's configuration: stanza omni, S3
// repository <prefix>/pgbackrest in the existing bucket, zstd, bundles and
// block incremental, asynchronous archiving with a postgres-owned spool,
// and a 4 GiB queue limit (a long B2 outage drops WAL instead of filling
// the disk; the next base backup starts a new usable range).
func pgBackRestConfig(s3URL, s3Region string) string {
	host, region := s3HostRegion(s3URL, s3Region)
	var b strings.Builder
	fmt.Fprintf(&b, "[global]\n")
	fmt.Fprintf(&b, "repo1-type=s3\n")
	fmt.Fprintf(&b, "repo1-s3-bucket=%s\n", cfg.B2Bucket)
	fmt.Fprintf(&b, "repo1-s3-key=%s\n", cfg.B2KeyID)
	fmt.Fprintf(&b, "repo1-s3-key-secret=%s\n", cfg.B2AppKey)
	fmt.Fprintf(&b, "repo1-s3-endpoint=%s\n", host)
	fmt.Fprintf(&b, "repo1-s3-region=%s\n", region)
	// pgBackRest refuses a repository path without a leading slash, and drops
	// that slash again in the object names, so the files land under
	// <prefix>/pgbackrest/ like every other backup.
	fmt.Fprintf(&b, "repo1-path=/%s/pgbackrest\n", strings.Trim(cfg.B2Prefix, "/"))
	fmt.Fprintf(&b, "repo1-bundle=y\n")
	fmt.Fprintf(&b, "repo1-block=y\n")
	fmt.Fprintf(&b, "compress-type=zst\n")
	fmt.Fprintf(&b, "archive-async=y\n")
	fmt.Fprintf(&b, "spool-path=%s\n", pgBackRestSpoolDir())
	fmt.Fprintf(&b, "archive-push-queue-max=%d\n", pgBackRestQueueGiB<<30)
	fmt.Fprintf(&b, "repo1-retention-full=2\n")
	fmt.Fprintf(&b, "log-path=%s\n", pgBackRestLogDir())
	fmt.Fprintf(&b, "\n")
	fmt.Fprintf(&b, "[%s]\n", pgBackRestStanza)
	fmt.Fprintf(&b, "pg1-path=%s\n", cfg.PgDataDir)
	fmt.Fprintf(&b, "pg1-socket-path=%s\n", cfg.PGHost)
	fmt.Fprintf(&b, "pg1-port=5432\n")
	fmt.Fprintf(&b, "pg1-user=postgres\n")
	return b.String()
}

// s3HostRegion turns B2's s3ApiUrl (https://s3.<region>.backblazeb2.com)
// into what pgBackRest wants: the bare host as endpoint, and the region.
// B2's sign-in may not carry a region; then it is the second label of the
// host.
func s3HostRegion(s3URL, region string) (host, reg string) {
	host = strings.TrimSpace(s3URL)
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host = strings.TrimRight(host, "/")
	reg = region
	if reg == "" {
		if parts := strings.Split(host, "."); len(parts) >= 3 && parts[0] == "s3" {
			reg = parts[1]
		}
	}
	return host, reg
}

// pgBackRestConfigPath returns the path of pgBackRest's config file.
func pgBackRestConfigPath() string { return cfg.PgBackRestConfig }

// pgBackRestArchiveCommand is the archive_command PostgreSQL runs for each
// WAL segment. It carries no secret: pgBackRest reads the S3 credentials
// from its config file.
func pgBackRestArchiveCommand() string {
	return fmt.Sprintf("pgbackrest --config=%s --stanza=%s archive-push %%p", pgBackRestConfigPath(), pgBackRestStanza)
}

// pgBackRestRun runs pgbackrest against the agent's config file.
func pgBackRestRun(args ...string) ([]byte, error) {
	return runCmd("pgbackrest", append([]string{"--config=" + pgBackRestConfigPath()}, args...)...)
}

// pgBackRestSpoolDirOwned ensures the spool directory exists, owned by
// postgres:postgres.
func pgBackRestSpoolDirOwned() error {
	var uid, gid = -1, -1
	if u, err := user.Lookup("postgres"); err == nil {
		if v, err := strconv.Atoi(u.Uid); err == nil {
			uid = v
		}
		if v, err := strconv.Atoi(u.Gid); err == nil {
			gid = v
		}
	}
	for _, dir := range []string{pgBackRestSpoolDir(), pgBackRestLogDir()} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		if uid >= 0 && gid >= 0 {
			if err := os.Chown(dir, uid, gid); err != nil {
				return fmt.Errorf("chown %s: %w", dir, err)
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

// pgBackRestSetupOK is set once setup has fully succeeded. Until then the
// background pass retries setup with the pgBackRest back-off.
var pgBackRestSetupOK atomic.Bool

// newS3Client returns a private B2 client for the S3 sign-in. Setup can run
// from the background pass, so it never shares the dump tiers' client.
var newS3Client = func() pgBackRestB2 { return b2.New(cfg.B2KeyID, cfg.B2AppKey, cfg.B2Bucket) }

// newSweepClient returns an authorized B2 client of its own for the
// hidden-version sweep. Tests replace it.
var newSweepClient = func() (hiddenVersionStore, error) {
	c := b2.New(cfg.B2KeyID, cfg.B2AppKey, cfg.B2Bucket)
	if err := c.Authorize(); err != nil {
		return nil, err
	}
	return c, nil
}

// pgBackRestSetup writes the config, ensures the spool directory, ensures
// PostgreSQL has archiving on, then creates or upgrades the stanza. It is
// called after the restore check, before READY, and again from the
// background pass until it succeeds. It is best-effort: a failure is
// returned for the caller to log and retry, and never stops the agent.
func pgBackRestSetup(client pgBackRestB2) error {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return nil
	}
	if err := client.AuthorizeS3(); err != nil {
		return fmt.Errorf("authorize for S3 endpoint: %w", err)
	}
	s3URL, s3Region := client.S3Endpoint()
	if s3URL == "" {
		return fmt.Errorf("sign-in returned no S3 address")
	}
	if err := writePgBackRestConfig(pgBackRestConfig(s3URL, s3Region)); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := pgBackRestSpoolDirOwned(); err != nil {
		log.Printf("pgbackrest: spool dir: %v", err)
	}
	// Online stanza-create checks that archive_mode is on and the archive
	// command is pgBackRest's, so the settings come first.
	if err := ensureArchiveSettings(); err != nil {
		return fmt.Errorf("archive settings: %w", err)
	}
	if err := ensurePgBackRestStanza(); err != nil {
		return fmt.Errorf("stanza: %w", err)
	}
	pgBackRestSetupOK.Store(true)
	return nil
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
	u, err := postgresUserFunc()
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("lookup postgres user: %w", err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("postgres gid %q: %w", u.Gid, err)
	}
	if err := chownFunc(tmp, 0, gid); err != nil { // owner root, group postgres
		os.Remove(tmp)
		return fmt.Errorf("chown %s: %w", tmp, err)
	}
	return os.Rename(tmp, path)
}

// ensurePgBackRestStanza creates the stanza when missing and upgrades it
// when the cluster identity changed (e.g. a box restored from a dump).
// stanza-create succeeds and changes nothing when the stanza exists and
// matches the cluster, so it runs every time. `info` cannot answer the
// question: it exits 0 for a missing stanza too.
func ensurePgBackRestStanza() error {
	if out, err := pgBackRestRun("--stanza="+pgBackRestStanza, "stanza-create"); err != nil {
		// A stanza may exist but be stale (cluster identity changed):
		// upgrade it.
		if _, err2 := pgBackRestRun("--stanza="+pgBackRestStanza, "stanza-upgrade"); err2 == nil {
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
	needRestart := mode != "on"
	if needRestart {
		log.Printf("pgbackrest: archive_mode is %s (changing it needs a restart); archive_command=%q archive_timeout=%d; want on, %q, %d — restarting %s",
			mode, cmd, to, pgBackRestArchiveCommand(), pgBackRestArchiveTO, cfg.PgUnit)
	} else {
		log.Printf("pgbackrest: archive_command=%q archive_timeout=%d; want %q, %d — reloading the configuration (no restart needed)",
			cmd, to, pgBackRestArchiveCommand(), pgBackRestArchiveTO)
	}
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
	if !needRestart {
		// archive_command and archive_timeout only need a reload.
		if _, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-c", "SELECT pg_reload_conf()"); err != nil {
			return fmt.Errorf("reload configuration: %w", err)
		}
		return nil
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
		"--annotation=timescaledb=" + version}
	if _, err := pgBackRestRun(args...); err != nil {
		return err
	}
	return nil
}

// pgBackRestExpire runs expire, then sweeps hidden B2 versions.
func pgBackRestExpire() error {
	if _, err := pgBackRestRun("--stanza="+pgBackRestStanza, "expire"); err != nil {
		return err
	}
	if pgBackRestClient == nil {
		return nil
	}
	// A private, separately authorized client: the dump loop's client is
	// not safe for concurrent use and re-authorizes under its own feet.
	client, err := newSweepClient()
	if err != nil {
		return fmt.Errorf("sweep sign-in: %w", err)
	}
	return sweepHiddenVersions(client, cfg.B2Prefix+"/pgbackrest/")
}

// walSwitchFunc asks PostgreSQL to finish the current WAL segment and
// returns the segment name it finished. walArchivedFunc returns the
// segment pg_stat_archiver names as last archived ("" when none).
// Variables so tests drive the confirmation without a database.
var (
	walSwitchFunc = func() (string, error) {
		// pg_switch_wal returns the end+1 location of the segment it
		// finished (or, when nothing was written since the last switch, the
		// start of the current one), so one byte before it lies in the
		// segment that must be archived.
		out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
			"SELECT pg_walfile_name(pg_switch_wal() - 1::numeric)")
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

// walPending is the segment the last check finished and did not see archived,
// with the time of that check; "" when there is none. Used by the one running
// check only. After a restart the next check finishes one segment more.
var walPending struct {
	segment string
	since   time.Time
}

// pgBackRestWALCheck finishes the current WAL segment and checks
// pg_stat_archiver that it (or a later one) was archived. When it was, or
// when nothing was written since the last confirmation (the last archived
// segment already covers the switched one), lastBackupAt["wal"] becomes
// the time the segment was finished. A segment not there within a minute
// leaves the time alone and is logged.
//
// While that segment is missing, later checks only look for it. PostgreSQL
// keeps every segment until it is archived, 16 MB each however little is in
// it, and pgBackRest gives up the change log when too many wait, so a check
// must not add one a minute to the queue.
func pgBackRestWALCheck(st *localState, now time.Time) {
	confirm := func(at time.Time) {
		if st.LastBackupAt == nil {
			st.LastBackupAt = map[string]string{}
		}
		st.LastBackupAt["wal"] = at.UTC().Format(time.RFC3339)
	}
	prev, _ := walArchivedFunc()
	if walPending.segment != "" {
		if prev == "" || prev < walPending.segment {
			return
		}
		log.Printf("pgbackrest: WAL segment %s is archived; the change log arrives again", walPending.segment)
		confirm(walPending.since)
		walPending.segment = ""
	}
	switched, err := walSwitchFunc()
	if err != nil {
		log.Printf("pgbackrest: pg_switch_wal: %v", err)
		return
	}
	if prev != "" && switched <= prev {
		// Nothing written since the last confirmation: the segment
		// finished by the switch was already archived before it.
		confirm(now)
		return
	}
	deadline := time.Now().Add(walDeadline)
	for {
		archived, _ := walArchivedFunc()
		if archived != "" && archived >= switched {
			confirm(now)
			return
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(walPollInterval)
	}
	walPending.segment, walPending.since = switched, now
	log.Printf("pgbackrest: WAL segment %s not archived within %s; lastBackupAt[wal] unchanged until it is", switched, walDeadline)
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

// pgBackRestNewest holds the times the last `pgbackrest info` named, zero
// before the first. Only the agent takes base backups, so they stay true
// until it takes another. Used by the one running pgBackRest pass only.
var pgBackRestNewest struct{ full, any time.Time }

// pgBackRestDueKind returns the kind of base backup that is due: a full when
// none exists or the newest full is 7 days old, otherwise an incremental
// when the newest backup of either kind is 24 hours old, otherwise "".
func pgBackRestDueKind(lastFull, lastAny, now time.Time) string {
	switch {
	case lastFull.IsZero() || now.Sub(lastFull) >= 7*24*time.Hour:
		return "full"
	case lastAny.IsZero() || now.Sub(lastAny) >= 24*time.Hour:
		return "incr"
	}
	return ""
}

// pgBackRestBaseBackup takes a base backup when one is due. On success it
// sets lastBackupAt["base"].
//
// The pass comes every minute and one `pgbackrest info` makes four list
// calls, which B2 caps per day, so the repository is asked only when the
// times known from the last answer say that a backup is due.
func pgBackRestBaseBackup(st *localState, now time.Time, backoff *backupBackoff) {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return
	}
	if b2Limit.reached(now) || backoff != nil && !backoff.allowed(now) {
		return
	}
	if pgBackRestDueKind(pgBackRestNewest.full, pgBackRestNewest.any, now) == "" {
		return
	}
	lastFull, lastAny, err := pgBackRestLatestBackups()
	if err != nil {
		b2Limit.note(err, now)
		log.Printf("pgbackrest: info: %v", err)
		if backoff != nil {
			backoff.recordFailure(now)
		}
		return
	}
	pgBackRestNewest.full, pgBackRestNewest.any = lastFull, lastAny
	kind := pgBackRestDueKind(lastFull, lastAny, now)
	if kind == "" {
		return
	}
	version := pgBackRestTimescaleVersion()
	if err := pgBackRestBackup(kind, version); err != nil {
		b2Limit.note(err, now)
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
	out, err := pgBackRestRun("--stanza="+pgBackRestStanza, "info", "--output=json")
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

// pgBackRestClient is set by the agent once signed in; it only marks that
// the sweep and setup retries are wanted (the sweep signs in with its own
// client). Nil in tests that do not exercise them.
var pgBackRestClient *b2.Client

// pgBackRestSchedule runs the periodic pgBackRest duties: setup until it
// succeeds, a base backup when one is due, and the daily expire. The change
// log check is separate (walconfirm.go), so a long base backup never delays
// it.
func pgBackRestSchedule(st *localState, now time.Time, backoff *backupBackoff) {
	if !pgBackRestAvailable() {
		pgBackRestDisabled()
		return
	}
	// Setup that failed at start (or was skipped) is retried here with the
	// pgBackRest back-off, until it succeeds.
	if pgBackRestClient != nil && !pgBackRestSetupOK.Load() {
		if b2Limit.reached(now) || backoff != nil && !backoff.allowed(now) {
			return
		}
		if err := pgBackRestSetup(newS3Client()); err != nil {
			b2Limit.note(err, now)
			log.Printf("pgbackrest: setup: %v (will retry)", err)
			if backoff != nil {
				backoff.recordFailure(now)
			}
			return
		}
		if backoff != nil {
			backoff.recordSuccess()
		}
	}
	pgBackRestBaseBackup(st, now, backoff)
	// Daily expire + hidden-version sweep, after an expire.
	if pgBackRestExpireDue(st, now) && !b2Limit.reached(now) && (backoff == nil || backoff.allowed(now)) {
		if err := pgBackRestExpire(); err != nil {
			b2Limit.note(err, now)
			log.Printf("pgbackrest: expire: %v", err)
			if backoff != nil {
				backoff.recordFailure(now)
			}
		} else {
			st.LastPgBackRestExpire = now.UTC().Format(time.RFC3339)
		}
	}
}

// pgBackRestRunning is set while a scheduled pgBackRest pass is in flight,
// so a long base backup is never overlapped by the next minute's pass.
var pgBackRestRunning atomic.Bool

// pgBackRestScheduleAsync runs pgBackRestSchedule in the background without
// holding backupMu for its duration: a multi-hour base backup must not make a schema change (the on-demand
// pre-migration backup) or the dump tiers wait. At most one pass runs at a
// time; a call while one is in flight does nothing.
//
// The pass works on a private copy of the state keys it owns (lastBackupAt
// "base", lastPgBackRestExpire) and merges them into st under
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
		for _, k := range []string{"base"} {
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
		for _, k := range []string{"base"} {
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

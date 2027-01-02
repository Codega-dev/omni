package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"example.com/omni/internal/b2"
)

// localState persists across restarts so we can detect whether a restore
// is needed on startup without re-downloading from B2 every time.
//
// **invariant:** LastBackupAt and PathMtimes are non-nil after loadState returns.
type localState struct {
	LastRestoreAt time.Time         `json:"lastRestoreAt"`
	LastBackupAt  map[string]string `json:"lastBackupAt"`
	PathMtimes    map[string]string `json:"pathMtimes"`
	// LastBackupKey names the B2 object each tier last uploaded
	// (tier → key), and LastBackupHash its dump sha256. Times say
	// a backup happened; only the key lets a migration cite the
	// exact artifact covering it. Both are best-effort history:
	// absent on pre-upgrade state files, which readers treat as
	// "unknown" and fall through to a fresh triggered backup.
	LastBackupKey  map[string]string `json:"lastBackupKey,omitempty"`
	LastBackupHash map[string]string `json:"lastBackupHash,omitempty"`
	// LastAuditArchive is the last daily cold-audit-month archival pass
	// (RFC3339). AuditArchived maps detached partition tables to the B2
	// keys holding their verified CSVs, so a re-upload never strands
	// hidden B2 versions and a restart never re-archives.
	LastPgBackRestExpire string `json:"lastPgBackRestExpire,omitempty"`
	// LastPausedPrune is when the paused dump tiers were last pruned (RFC3339).
	LastPausedPrune  string            `json:"lastPausedPrune,omitempty"`
	LastAuditArchive string            `json:"lastAuditArchive"`
	AuditArchived    map[string]string `json:"auditArchived"`
	// PreMigration names the most recent on-demand pre-migration
	// backup: the full dump taken immediately before a schema
	// migration, and the restore point that undoes it. The
	// migration records Key+Hash alongside the schema version, so
	// every applied schema names the exact artifact covering it.
	// Nil until the first triggered backup.
	PreMigration *PreMigrationRecord `json:"preMigration,omitempty"`
	// RestoreCheckedAt is when the last test restore passed (RFC3339);
	// RestoreCheckError is the last test-restore failure's message and
	// RestoreCheckFailedAt its time (RFC3339). A pass clears the error
	// and its time; a failure clears RestoreCheckedAt.
	RestoreCheckedAt     string `json:"restoreCheckedAt,omitempty"`
	RestoreCheckError    string `json:"restoreCheckError,omitempty"`
	RestoreCheckFailedAt string `json:"restoreCheckFailedAt,omitempty"`
}

// PreMigrationRecord is one on-demand pre-migration backup.
type PreMigrationRecord struct {
	Key  string `json:"key"`  // B2 key, e.g. backups/db/pre-migration/2026-09-23T1204.dump
	Hash string `json:"hash"` // sha256 of the dump bytes
	At   string `json:"at"`   // RFC3339 upload time (or reuse time on hash match)
}

func loadState() (*localState, error) {
	data, err := os.ReadFile(cfg.StateFile)
	if os.IsNotExist(err) {
		return &localState{
			LastBackupAt:  make(map[string]string),
			PathMtimes:    make(map[string]string),
			AuditArchived: make(map[string]string),
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var st localState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	if st.LastBackupAt == nil {
		st.LastBackupAt = make(map[string]string)
	}
	if st.PathMtimes == nil {
		st.PathMtimes = make(map[string]string)
	}
	if st.AuditArchived == nil {
		st.AuditArchived = make(map[string]string)
	}
	// LastBackupKey/Hash stay nil on pre-upgrade state files by
	// design: readers treat missing keys as "unknown" and fall
	// through to a fresh triggered backup. No backfill — the next
	// upload records them.
	return &st, nil
}

// saveState writes the state file. The caller holds backupMu, which guards
// st. The change log's time is confirmed outside that lock (walconfirm.go),
// so the newer one is taken over first.
func saveState(st *localState) error {
	stateFileMu.Lock()
	defer stateFileMu.Unlock()
	if at := newestWALLocked(st); at != "" {
		if st.LastBackupAt == nil {
			st.LastBackupAt = map[string]string{}
		}
		st.LastBackupAt["wal"] = at
	}
	return writeState(st)
}

func writeState(st *localState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	// Atomic write: a crash or a concurrent writer must never leave
	// a half-written state.json — the migration freshness check
	// reads this file, and a corrupt read fails closed (refuse
	// destructive work). Tmp file + rename is atomic on POSIX.
	// Mode 0644 so omni-app can read it through the 0750 root:omni-app
	// parent dir (omni.service reads state.json for /health/backup).
	tmp := cfg.StateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, cfg.StateFile)
}

// dbExistsSQL reports whether a database exists.
const dbExistsSQL = "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = '%s')"

// dbHasTablesSQL reports whether the database holds any table of its own
// (tables an extension created do not count).
const dbHasTablesSQL = `SELECT EXISTS (
  SELECT 1 FROM pg_class c
   WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
     AND NOT EXISTS (SELECT 1 FROM pg_depend d
                      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'))`

// databaseInUseFunc reports whether the database already holds tables. A
// variable so tests can answer without a server.
var databaseInUseFunc = func() (bool, error) {
	ask := func(db, sql string) (bool, error) {
		out, err := exec.Command(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w",
			"-X", "-A", "-t", "-d", db, "-c", sql).CombinedOutput()
		if err != nil {
			return false, fmt.Errorf("%w: %s", err, out)
		}
		switch v := strings.TrimSpace(string(out)); v {
		case "t":
			return true, nil
		case "f":
			return false, nil
		default:
			return false, fmt.Errorf("unexpected answer %q", v)
		}
	}
	exists, err := ask("postgres", fmt.Sprintf(dbExistsSQL, cfg.PGDatabase))
	if err != nil || !exists {
		return false, err
	}
	return ask(cfg.PGDatabase, dbHasTablesSQL)
}

// performRestoreFunc is performRestore; tests replace it.
var performRestoreFunc = performRestore

// restoreIfNeeded restores the newest backup into a box whose database is
// empty, and only then. It runs at every start of the agent, so on a live
// box it must do nothing: replacing a database in use would throw away
// everything written since the last backup. When it cannot tell, it does not
// restore.
//
// Order on an empty database: pgBackRest first (newest usable backup of the
// live server's major version), then the newest dump, then blank. An
// info error other than status 1/2 (B2 unreachable, bad credentials,
// malformed output) and a dump listing/download error stop the start:
// a new server never starts blank because B2 was unreachable.
func restoreIfNeeded(client blobStore, st *localState) error {
	inUse, err := databaseInUseFunc()
	if err != nil {
		return fmt.Errorf("cannot tell whether the database is empty, so not restoring: %w", err)
	}
	if inUse {
		log.Println("restore: the database already holds data, nothing to restore")
		return nil
	}
	done, err := tryPgBackRestRestore(st)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	return restoreDump(client, st)
}

// tryPgBackRestRestore attempts a physical restore from the newest
// usable pgBackRest backup. It returns nil when there is no pgBackRest
// binary, no usable backup (status 1/2), or the physical restore
// failed — in each case the caller falls back to the newest dump.
// An error from info (other than "no backup"), and a backup needing a
// newer TimescaleDB than this server has, is returned so the start
// fails. A failed physical restore has already put the fresh data
// directory back and started the unit.
func tryPgBackRestRestore(st *localState) (bool, error) {
	if !pgBackRestExists() {
		return false, nil
	}
	// info and restore need the config rendered first.
	if err := renderPgBackRestConfigFunc(); err != nil {
		return false, fmt.Errorf("render pgbackrest config: %w", err)
	}
	b, ok, err := newestUsableBackupFunc()
	if err != nil {
		return false, fmt.Errorf("newest usable pgbackrest backup: %w", err)
	}
	if !ok {
		return false, nil
	}
	log.Printf("restore: physical restore from pgbackrest backup %s", b.Label)
	if err := physicalRestore(b); err != nil {
		if errors.Is(err, errTimescaleTooNew) {
			// The backup needs a newer TimescaleDB than this box has:
			// stop with the existing message, do not fall back to a
			// dump that would mask the upgrade needed.
			return false, err
		}
		log.Printf("restore: physical restore failed (%v); falling back to the newest dump", err)
		return false, nil
	}
	st.LastRestoreAt = time.Now()
	log.Println("restore: complete")
	return true, nil
}

// restoreDump restores the newest dump across all tiers, or starts
// blank when there is none. A listing or download error stops the
// start.
func restoreDump(client blobStore, st *localState) error {
	// Find the most recent backup across all tiers.
	var latest *b2.File
	for _, t := range gfsTiers {
		f, err := client.LatestFile(cfg.B2Prefix + "/db/" + t.name + "/")
		if err != nil {
			// A tier that cannot be listed may hold the newest backup.
			return fmt.Errorf("look for %s backups: %w", t.name, err)
		}
		if f != nil && (latest == nil || f.UploadTimestamp > latest.UploadTimestamp) {
			latest = f
		}
	}
	if latest == nil {
		log.Println("restore: no backup found in B2, starting fresh")
		return nil
	}
	log.Printf("restore: downloading %s", latest.FileName)
	data, err := client.Download(latest.FileName)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if err := performRestoreFunc(data); err != nil {
		return err
	}
	st.LastRestoreAt = time.Now()
	log.Println("restore: complete")
	return nil
}

// ownBySQL gives every table, view, sequence and routine in public, except
// what an extension created, to the server's role. The server connects as that
// role and can use only what it owns, and the dump may come from a machine
// where another role owned everything.
const ownBySQL = `DO $$ DECLARE r record; BEGIN
  FOR r IN
    SELECT c.oid::regclass AS name, CASE c.relkind WHEN 'v' THEN 'VIEW'
             WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END AS kind
      FROM pg_class c
     WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'S')
       AND NOT EXISTS (SELECT 1 FROM pg_depend d
                        WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('e', 'a', 'i'))
  LOOP EXECUTE format('ALTER %s %s OWNER TO "omni-app"', r.kind, r.name); END LOOP;
  FOR r IN
    SELECT p.oid::regprocedure AS name FROM pg_proc p
     WHERE p.pronamespace = 'public'::regnamespace
       AND NOT EXISTS (SELECT 1 FROM pg_depend d
                        WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
  LOOP EXECUTE format('ALTER ROUTINE %s OWNER TO "omni-app"', r.name); END LOOP;
END $$`

// performRestore loads a dump into a side database and puts it in place of
// the (empty) one only when every step worked, so an interrupted restore is
// simply tried again at the next start.
func performRestore(data []byte) error {
	side := cfg.PGDatabase + "_restore"
	conn := []string{"-h", cfg.PGHost, "-U", cfg.PGUser, "-w"}
	psql := func(db, sql string) error {
		args := append(append([]string{}, conn...), "-X", "-v", "ON_ERROR_STOP=1", "-d", db, "-c", sql)
		if out, err := exec.Command(pgBin("psql"), args...).CombinedOutput(); err != nil {
			return fmt.Errorf("%q: %w: %s", sql, err, out)
		}
		return nil
	}
	want, err := dumpTimescaleVersion(data)
	if err != nil {
		return err
	}
	out, err := exec.Command(pgBin("psql"), append(append([]string{}, conn...), "-X", "-A", "-t", "-d", "postgres",
		"-c", "SELECT default_version FROM pg_available_extensions WHERE name = 'timescaledb'")...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("read the installed TimescaleDB version: %w: %s", err, out)
	}
	installed := strings.TrimSpace(string(out))
	if want == "" {
		want = installed
	}
	if want != installed {
		if newerVersion(want, installed) {
			return fmt.Errorf("the backup needs TimescaleDB %s and this server has %s: update the TimescaleDB package, then start omni-backup again", want, installed)
		}
		log.Printf("restore: the backup was taken with TimescaleDB %s and this server has %s: loading it under %s, then updating", want, installed, want)
		remove, err := placeTimescale(want)
		if err != nil {
			return err
		}
		defer remove()
	}
	for _, step := range [][2]string{
		{"postgres", "DROP DATABASE IF EXISTS " + side},
		{"postgres", "CREATE DATABASE " + side + ` OWNER "omni-app"`},
		{side, "CREATE EXTENSION IF NOT EXISTS ltree"},
		{side, "CREATE EXTENSION timescaledb VERSION '" + want + "'"},
		{side, "SELECT timescaledb_pre_restore()"},
	} {
		if err := psql(step[0], step[1]); err != nil {
			return fmt.Errorf("restore prepare: %w", err)
		}
	}
	var stderr bytes.Buffer
	cmd := exec.Command(pgBin("pg_restore"), append(append([]string{}, conn...), "-d", side, "--no-owner", "--no-acl")...)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_restore: %w: %s", err, stderr.String())
	}
	for _, step := range [][2]string{
		{side, "SELECT timescaledb_post_restore()"},
		// Nothing to do when the versions already match. It must be the first
		// command of its session, which psql -X -c makes it.
		{side, "ALTER EXTENSION timescaledb UPDATE"},
		{side, `GRANT ALL ON SCHEMA public TO "omni-app"`},
		{side, ownBySQL},
		{"postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname IN ('" + cfg.PGDatabase + "', '" + side + "') AND pid <> pg_backend_pid()"},
		{"postgres", "DROP DATABASE IF EXISTS " + cfg.PGDatabase},
		{"postgres", "ALTER DATABASE " + side + " RENAME TO " + cfg.PGDatabase},
	} {
		if err := psql(step[0], step[1]); err != nil {
			return fmt.Errorf("restore finish: %w", err)
		}
	}
	return nil
}

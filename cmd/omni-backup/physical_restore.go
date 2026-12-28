package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"time"
)

// errTimescaleTooNew marks a physical-restore failure that must stop the
// start, not fall back to the dump: the backup needs a newer TimescaleDB
// than this server has. tryPgBackRestRestore propagates it.
var errTimescaleTooNew = errors.New("timescaledb version too new")

// Physical restore into the live data directory. Used only by
// restoreIfNeeded, on an empty database, before the dump fallback.
// Every step runs through a seam variable so tests drive the order
// and each failure without a server, a unit, or a repository.

var (
	// pgUnitStopFunc stops the PostgreSQL unit.
	pgUnitStopFunc = func() error {
		_, err := runCmd("systemctl", "stop", cfg.PgUnit)
		return err
	}
	// pgUnitStartFunc starts the PostgreSQL unit.
	pgUnitStartFunc = func() error {
		_, err := runCmd("systemctl", "start", cfg.PgUnit)
		return err
	}
	// pgUnitRunningFunc reports whether the PostgreSQL unit is active.
	pgUnitRunningFunc = func() bool {
		_, err := runCmd("systemctl", "is-active", "--quiet", cfg.PgUnit)
		return err == nil
	}
	// renameDataDirFunc moves a data directory. removeDataDirFunc
	// deletes a (partial) data directory tree.
	renameDataDirFunc = os.Rename
	removeDataDirFunc = os.RemoveAll
	// makeDataDirFunc creates a fresh data directory at path, owned by
	// postgres with mode 0700, as pgBackRest restore expects.
	makeDataDirFunc = func(path string) error {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		if u, err := user.Lookup("postgres"); err == nil {
			if uid, e1 := strconv.Atoi(u.Uid); e1 == nil {
				if gid, e2 := strconv.Atoi(u.Gid); e2 == nil {
					_ = os.Chown(path, uid, gid)
				}
			}
		}
		return os.Chmod(path, 0700)
	}
	// livePgBackRestRestoreFunc restores label into cfg.PgDataDir with
	// pgBackRest's default type: replay all archived WAL and promote.
	livePgBackRestRestoreFunc = func(label string) error {
		name, args := pgBackRestRestoreCommand(label, cfg.PgDataDir, os.Geteuid() == 0)
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// liveRecoveryTimeout bounds how long a physical restore may replay
	// archived WAL before the agent falls back to the dump. Replaying up
	// to 7 days of WAL on the 1.4 GB database can take longer than the
	// 2 minutes this used to allow.
	liveRecoveryTimeout = 30 * time.Minute
	// waitLiveRecoveryFunc waits until pg_is_in_recovery() is false.
	waitLiveRecoveryFunc = func() error {
		deadline := time.Now().Add(liveRecoveryTimeout)
		for time.Now().Before(deadline) {
			if v, err := livePsql("SELECT pg_is_in_recovery()"); err == nil && v == "f" {
				return nil
			}
			time.Sleep(2 * time.Second)
		}
		return fmt.Errorf("restored server did not finish recovery within %s", liveRecoveryTimeout)
	}
	// liveExtensionUpdateFunc runs ALTER EXTENSION timescaledb UPDATE
	// against the live database.
	liveExtensionUpdateFunc = func() error {
		_, err := livePsql("ALTER EXTENSION timescaledb UPDATE")
		return err
	}
	// installedTimescaleVersionFunc returns the TimescaleDB version
	// installed on this box (the pg_available_extensions default).
	installedTimescaleVersionFunc = func() (string, error) {
		v, err := livePsql("SELECT default_version FROM pg_available_extensions WHERE name = 'timescaledb'")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(v), nil
	}
	// renderPgBackRestConfigFunc renders pgBackRest's config file
	// (sign in for the S3 address, write the config) without creating
	// the stanza or changing archive settings. restoreIfNeeded's
	// info/restore need the config, so the agent renders it first.
	renderPgBackRestConfigFunc = func() error {
		if !pgBackRestAvailable() {
			pgBackRestDisabled()
			return nil
		}
		client := newS3Client()
		if err := client.AuthorizeS3(); err != nil {
			return fmt.Errorf("authorize for S3 endpoint: %w", err)
		}
		s3URL, s3Region := client.S3Endpoint()
		if s3URL == "" {
			return fmt.Errorf("sign-in returned no S3 address")
		}
		return writePgBackRestConfig(pgBackRestConfig(s3URL, s3Region))
	}
)

// pgBackRestRestoreCommand builds the live restore command line:
// pgbackrest --config=... --stanza=omni restore --set=<label>
// --pg1-path=<data dir>, run as postgres through runuser when root.
// The default restore type replays all archived WAL and promotes at
// the end; there is no --backup-id option.
func pgBackRestRestoreCommand(label, dataDir string, root bool) (string, []string) {
	args := []string{"--config=" + pgBackRestConfigPath(), "--stanza=" + pgBackRestStanza,
		"restore", "--set=" + label, "--pg1-path=" + dataDir}
	return asPostgresCmd("pgbackrest", args, root)
}

// livePsql runs one query against cfg.PGDatabase as postgres (via
// runuser when root) and returns its trimmed output.
func livePsql(sql string) (string, error) {
	name, args := asPostgresCmd(pgBin("psql"), []string{
		"-h", cfg.PGHost, "-U", "postgres", "-w", "-X", "-A", "-t",
		"-d", cfg.PGDatabase, "-c", sql}, os.Geteuid() == 0)
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// freshAsidePath is where the fresh data directory is moved aside
// during a physical restore.
func freshAsidePath() string { return cfg.PgDataDir + ".fresh" }

// physicalRestore restores b into the live data directory. On any
// failure it leaves the fresh data directory back in place and the
// unit started, so the caller can fall back to the newest dump.
// On success the moved-aside fresh directory is removed.
func physicalRestore(b usableBackup) error {
	// Read the installed TimescaleDB version while the unit is still
	// running: the query goes through the live server, which the stop
	// below takes down. A backup needing a newer TimescaleDB than the
	// box has fails here, before anything is moved.
	var installed string
	if b.TimescaleDB != "" {
		v, err := installedTimescaleVersionFunc()
		if err != nil {
			return fmt.Errorf("read the installed TimescaleDB version: %w", err)
		}
		if newerVersion(b.TimescaleDB, v) {
			return fmt.Errorf("%w: the backup needs TimescaleDB %s and this server has %s: update the TimescaleDB package, then start omni-backup again", errTimescaleTooNew, b.TimescaleDB, v)
		}
		installed = v
	}
	if err := pgUnitStopFunc(); err != nil {
		// The stop failed, so the unit may still be running; start it
		// anyway so every failure case leaves the unit started.
		_ = pgUnitStartFunc()
		return fmt.Errorf("stop %s: %w", cfg.PgUnit, err)
	}
	if err := renameDataDirFunc(cfg.PgDataDir, freshAsidePath()); err != nil {
		// The fresh directory never left: start the unit and fall back.
		_ = pgUnitStartFunc()
		return fmt.Errorf("move fresh data directory aside: %w", err)
	}
	// fail cleans up after a failure once the fresh directory has
	// been moved: stop the unit if it is running on the restored
	// directory, remove the partial directory, put the fresh one
	// back, and start the unit.
	fail := func(err error) error {
		if pgUnitRunningFunc() {
			_ = pgUnitStopFunc()
		}
		_ = removeDataDirFunc(cfg.PgDataDir)
		_ = renameDataDirFunc(freshAsidePath(), cfg.PgDataDir)
		_ = pgUnitStartFunc()
		return err
	}
	if err := makeDataDirFunc(cfg.PgDataDir); err != nil {
		return fail(fmt.Errorf("create data directory: %w", err))
	}
	if err := livePgBackRestRestoreFunc(b.Label); err != nil {
		return fail(fmt.Errorf("pgbackrest restore %s: %w", b.Label, err))
	}
	if b.TimescaleDB != "" && b.TimescaleDB != installed {
		remove, err := placeTimescaleFunc(b.TimescaleDB)
		if err != nil {
			return fail(fmt.Errorf("place TimescaleDB %s: %w", b.TimescaleDB, err))
		}
		defer remove()
	}
	if err := pgUnitStartFunc(); err != nil {
		return fail(fmt.Errorf("start %s: %w", cfg.PgUnit, err))
	}
	if err := waitLiveRecoveryFunc(); err != nil {
		return fail(err)
	}
	if err := liveExtensionUpdateFunc(); err != nil {
		return fail(fmt.Errorf("update timescaledb extension: %w", err))
	}
	// Success: the fresh directory that was moved aside is no longer
	// needed.
	if err := removeDataDirFunc(freshAsidePath()); err != nil {
		log.Printf("restore: remove moved-aside fresh directory %s: %v", freshAsidePath(), err)
	}
	return nil
}

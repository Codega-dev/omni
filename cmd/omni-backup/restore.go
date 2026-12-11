package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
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
	LastDumpHash  string            `json:"lastDumpHash"`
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
	LastAuditArchive string            `json:"lastAuditArchive"`
	AuditArchived    map[string]string `json:"auditArchived"`
	// PreMigration names the most recent on-demand pre-migration
	// backup: the full dump taken immediately before a schema
	// migration, and the restore point that undoes it. The
	// migration records Key+Hash alongside the schema version, so
	// every applied schema names the exact artifact covering it.
	// Nil until the first triggered backup.
	PreMigration *PreMigrationRecord `json:"preMigration,omitempty"`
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

func saveState(st *localState) error {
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

func restoreIfNeeded(client blobStore, st *localState) error {
	// Find the most recent backup across all tiers.
	var latest *b2.File
	for _, t := range gfsTiers {
		f, err := client.LatestFile(cfg.B2Prefix + "/db/" + t.name + "/")
		if err != nil {
			log.Printf("restore check/%s: %v", t.name, err)
			continue
		}
		if f != nil && (latest == nil || f.UploadTimestamp > latest.UploadTimestamp) {
			latest = f
		}
	}
	if latest == nil {
		log.Println("restore: no backup found in B2, starting fresh")
		return nil
	}
	latestTS := time.UnixMilli(latest.UploadTimestamp)
	if !st.LastRestoreAt.IsZero() && !latestTS.After(st.LastRestoreAt) {
		log.Println("restore: local state is current")
		return nil
	}
	log.Printf("restore: downloading %s", latest.FileName)
	data, err := client.Download(latest.FileName)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if err := performRestore(data); err != nil {
		return err
	}
	st.LastRestoreAt = time.Now()
	st.LastDumpHash = sha256hex(data)
	log.Println("restore: complete")
	return nil
}

func performRestore(data []byte) error {
	pg := func(extra ...string) []string {
		return append([]string{"-h", cfg.PGHost, "-U", cfg.PGUser, "-w"}, extra...)
	}
	// Terminate connections and drop/recreate the database owned by omni-app.
	for _, sql := range []string{
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='" + cfg.PGDatabase + "' AND pid<>pg_backend_pid()",
		"DROP DATABASE IF EXISTS " + cfg.PGDatabase,
		"CREATE DATABASE " + cfg.PGDatabase + ` OWNER "omni-app"`,
	} {
		cmd := exec.Command(pgBin("psql"), pg("-d", "postgres", "-c", sql)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("restore pre-step: %w: %s", err, out)
		}
	}
	// TimescaleDB-aware restore: extensions must exist before pg_restore.
	// TimescaleDB is required on an appliance; only the pre/post restore
	// hooks are tolerated.
	for _, sql := range []string{
		"CREATE EXTENSION IF NOT EXISTS ltree",
		"CREATE EXTENSION IF NOT EXISTS timescaledb",
		"SELECT timescaledb_pre_restore()",
	} {
		cmd := exec.Command(pgBin("psql"), pg("-d", cfg.PGDatabase, "-c", sql)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			if sql == "SELECT timescaledb_pre_restore()" {
				continue
			}
			return fmt.Errorf("restore extension step: %w: %s", err, out)
		}
	}
	var stderr bytes.Buffer
	cmd := exec.Command(pgBin("pg_restore"), pg("-d", cfg.PGDatabase, "--no-owner", "--no-acl")...)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_restore: %w: %s", err, stderr.String())
	}
	cmd = exec.Command(pgBin("psql"), pg("-d", cfg.PGDatabase, "-c", "SELECT timescaledb_post_restore()")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = out // ignored when timescaledb is not in use
	}
	cmd = exec.Command(pgBin("psql"), pg("-d", cfg.PGDatabase, "-c", `GRANT ALL ON SCHEMA public TO "omni-app"`)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("restore grant: %w: %s", err, out)
	}
	return nil
}

package main

import (
	"fmt"
	"log"
	"time"
)

// Pre-migration backups: full on-demand dumps taken immediately
// before a schema migration, and the restore point that undoes it.
//
// Every backup this daemon takes is already a full logical dump
// (pg_dump -Fc) — there is no incremental path to accidentally
// invoke — so the guarantee here is structural, not procedural.
// What this file adds is naming and record-keeping: the artifact
// lives under a dedicated db/pre-migration/ prefix (out of the GFS
// tiers' way) and the state records its exact key+hash, which the
// migration writes alongside the schema version. Every applied
// schema then names the restore point covering it.

// preMigrationPrefix is the B2 namespace for on-demand
// pre-migration dumps, alongside db/<tier>/ and paths/.
func preMigrationPrefix() string { return cfg.B2Prefix + "/db/pre-migration/" }

// preMigrationRetention is how long a pre-migration artifact is
// kept: long enough to cover a bad migration discovered late, short
// enough not to accumulate forever. Older artifacts prune on the
// next triggered backup.
const preMigrationRetention = 30 * 24 * time.Hour

// preMigrationBackup takes a full dump and records it as the
// covering backup for an upcoming migration. When the dump is
// byte-identical to the last recorded pre-migration backup (same
// sha256), it uploads nothing and reuses the existing key —
// identical content needs no duplicate bytes, and the returned
// record still names the exact artifact covering this migration.
// uploaded reports whether new bytes landed in B2.
func preMigrationBackup(client blobStore, st *localState, now time.Time) (*PreMigrationRecord, bool, error) {
	data, err := dumpDB()
	if err != nil {
		return nil, false, err
	}
	hash := sha256hex(data)
	if st.PreMigration != nil && st.PreMigration.Hash == hash {
		rec := &PreMigrationRecord{
			Key:  st.PreMigration.Key,
			Hash: hash,
			At:   now.UTC().Format(time.RFC3339),
		}
		st.PreMigration = rec
		log.Printf("pre-migration: database unchanged, reusing %s", rec.Key)
		return rec, false, nil
	}
	key := fmt.Sprintf("%s%s.dump", preMigrationPrefix(), now.UTC().Format("2006-01-02T1504"))
	if err := client.Upload(key, data); err != nil {
		return nil, false, fmt.Errorf("upload: %w", err)
	}
	rec := &PreMigrationRecord{
		Key:  key,
		Hash: hash,
		At:   now.UTC().Format(time.RFC3339),
	}
	st.PreMigration = rec
	log.Printf("pre-migration: uploaded %s (%d bytes)", key, len(data))
	prunePreMigration(client, now)
	return rec, true, nil
}

// prunePreMigration drops pre-migration artifacts older than the
// retention window. Runs after each triggered backup, so the prefix
// holds roughly one artifact per migration for 30 days — the audit
// trail of what covered what — and nothing older.
func prunePreMigration(client blobStore, now time.Time) {
	files, err := client.List(preMigrationPrefix())
	if err != nil {
		log.Printf("pre-migration/prune: list: %v", err)
		return
	}
	cutoff := now.Add(-preMigrationRetention)
	deleted := 0
	for _, f := range files {
		if f.UploadTimestamp == 0 {
			continue // never delete what we cannot date
		}
		if time.UnixMilli(f.UploadTimestamp).Before(cutoff) {
			if err := client.DeleteFile(f.FileID, f.FileName); err != nil {
				log.Printf("pre-migration/prune: delete %s: %v", f.FileName, err)
			} else {
				deleted++
			}
		}
	}
	if deleted > 0 {
		log.Printf("pre-migration/prune: removed %d expired backups", deleted)
	}
}

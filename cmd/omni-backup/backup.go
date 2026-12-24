package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"log"
	"os/exec"
	"time"
)

// backupPass runs the due GFS tiers once. The first tier that fails ends
// the pass (no further dump is taken) and backs the next attempt off;
// a tier that succeeds resets the wait. Audit archive and path backups
// still run afterwards — they are not part of the tier back-off.
func backupPass(client blobStore, st *localState, backoff *backupBackoff, now time.Time) {
	for _, t := range gfsTiers {
		if !shouldRun(t, st.LastBackupAt[t.name], now) {
			continue
		}
		if !backoff.allowed(now) {
			break
		}
		if err := backupTier(client, st, t, now); err != nil {
			log.Printf("backup/%s: %v", t.name, err)
			backoff.recordFailure(now)
			break
		}
		backoff.recordSuccess()
	}
}

func dumpDB() ([]byte, error) {
	return dumpDBFunc()
}

// dumpDBFunc runs pg_dump and returns the full logical dump. A
// variable (not a plain func) so tests can substitute a fake without
// a database; production always uses the pg_dump implementation.
var dumpDBFunc = func() ([]byte, error) {
	var buf, stderr bytes.Buffer
	cmd := exec.Command(pgBin("pg_dump"),
		"-h", cfg.PGHost, "-U", cfg.PGUser, "-w",
		"-Fc", "--compress=zstd:3",
		cfg.PGDatabase,
	)
	cmd.Stdout = &buf
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pg_dump: %w: %s", err, stderr.String())
	}
	return buf.Bytes(), nil
}

func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

func backupTier(client blobStore, st *localState, t tier, now time.Time) error {
	data, err := dumpDB()
	if err != nil {
		return err
	}
	hash := sha256hex(data)
	if hash == st.LastDumpHash {
		log.Printf("backup/%s: database unchanged, skipping upload", t.name)
		st.LastBackupAt[t.name] = now.UTC().Format(time.RFC3339)
		return nil
	}
	key := fmt.Sprintf("%s/db/%s/%s.dump",
		cfg.B2Prefix, t.name, now.UTC().Format("2006-01-02T1504"))
	if err := client.Upload(key, data); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	log.Printf("backup/%s: uploaded %s (%d bytes)", t.name, key, len(data))
	st.LastDumpHash = hash
	st.LastBackupAt[t.name] = now.UTC().Format(time.RFC3339)
	// The key+hash is what lets a migration cite this tier backup
	// as its covering backup without taking a new dump. Maps stay
	// nil until the first upload records them — readers treat a
	// missing key as "unknown", never as "no backup".
	if st.LastBackupKey == nil {
		st.LastBackupKey = make(map[string]string)
	}
	if st.LastBackupHash == nil {
		st.LastBackupHash = make(map[string]string)
	}
	st.LastBackupKey[t.name] = key
	st.LastBackupHash[t.name] = hash
	return pruneDBTier(client, t, cfg.B2Prefix+"/db/"+t.name+"/", now)
}

// backupBackoff is the in-memory back-off for the scheduled pass. The
// first tier that fails ends the pass; the next attempt waits 1, 2, 4,
// 8 minutes and then at most 15. A tier that succeeds resets it.
type backupBackoff struct {
	nextAllowed time.Time
	wait        time.Duration
}

var backupBackoffSteps = []time.Duration{
	1 * time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute,
}

func (b *backupBackoff) allowed(now time.Time) bool {
	return !now.Before(b.nextAllowed)
}

func (b *backupBackoff) recordFailure(now time.Time) {
	idx := 0
	for idx < len(backupBackoffSteps)-1 && b.wait >= backupBackoffSteps[idx] {
		idx++
	}
	b.wait = backupBackoffSteps[idx]
	b.nextAllowed = now.Add(b.wait)
}

func (b *backupBackoff) recordSuccess() {
	b.wait = 0
	b.nextAllowed = time.Time{}
}

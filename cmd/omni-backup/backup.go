package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"log"
	"os/exec"
	"time"
)

// backupPass runs the due GFS tiers once. One pass takes at most one dump:
// tiers due together each store that same dump under their own key. The
// first tier whose upload fails ends the pass and backs the next attempt
// off; a tier that succeeds resets the wait. Audit archive and path backups
// still run afterwards — they are not part of the tier back-off.
//
// Where a change log is kept and has stopped, the hourly tier stands in for it
// and the five-minute one pauses: a full dump every five minutes is hundreds
// of megabytes an hour, sent just when B2 or the line is in trouble.
//
// A tier with a time in LastBackupAt but no key in LastBackupKey has no
// stored copy of its own (an older build skipped its upload as identical
// to another tier's) and is due now, whatever its interval says.
func backupPass(client blobStore, st *localState, backoff *backupBackoff, now time.Time) {
	proven, stopped := backupsProven(st, now), changeLogStopped(st, now)
	var due []tier
	var paused []tier
	for _, t := range gfsTiers {
		if t.name == "5min" && (proven || stopped) || t.name == "hourly" && proven {
			paused = append(paused, t)
			continue
		}
		last, hasTime := st.LastBackupAt[t.name]
		if hasTime && st.LastBackupKey[t.name] == "" {
			due = append(due, t)
			continue
		}
		if shouldRun(t, last, now) {
			due = append(due, t)
		}
	}
	// A paused tier still prunes, keeping its newest object, but once an
	// hour: each prune is a list call, and B2 caps those per day. At one a
	// minute the two tiers alone make 2,880, and a used-up cap stops the
	// change log too (pgBackRest lists before it stores a segment).
	if len(paused) > 0 && pausedPruneDue(st, now) && !b2Limit.reached(now) {
		st.LastPausedPrune = now.UTC().Format(time.RFC3339)
		for _, t := range paused {
			pruneLogged(client, t, now)
		}
	}
	if len(due) == 0 || !backoff.allowed(now) {
		return
	}
	data, err := dumpDB()
	if err != nil {
		log.Printf("backup: dump: %v", err)
		backoff.recordFailure(now)
		return
	}
	for _, t := range due {
		if err := backupTier(client, st, t, data, now); err != nil {
			log.Printf("backup/%s: %v", t.name, err)
			backoff.recordFailure(now)
			break
		}
		backoff.recordSuccess()
	}
}

// pausedPruneDue reports whether the paused tiers are due their hourly prune.
func pausedPruneDue(st *localState, now time.Time) bool {
	return shouldRun(tier{name: "paused-prune", interval: time.Hour}, st.LastPausedPrune, now)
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

// backupTier stores the given dump under the tier's own key and records
// it in state. A due tier always stores its own copy, even when the dump
// is byte-identical to another tier's: the tiers prune independently, so
// a tier that borrows another's object loses it at that tier's age.
//
// A prune that fails is logged, not returned: the dump is stored, and
// counting it as a failed backup would back off the next dumps and keep the
// tiers after this one from storing theirs.
func backupTier(client blobStore, st *localState, t tier, data []byte, now time.Time) error {
	hash := sha256hex(data)
	key := fmt.Sprintf("%s/db/%s/%s.dump",
		cfg.B2Prefix, t.name, now.UTC().Format("2006-01-02T1504"))
	if err := client.Upload(key, data); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	log.Printf("backup/%s: uploaded %s (%d bytes)", t.name, key, len(data))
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
	pruneLogged(client, t, now)
	return nil
}

// pruneLogged prunes the tier's dumps, unless B2 takes no more calls today;
// what is left over goes with the next prune.
func pruneLogged(client blobStore, t tier, now time.Time) {
	if b2Limit.reached(now) {
		return
	}
	if err := pruneDBTier(client, t, cfg.B2Prefix+"/db/"+t.name+"/", now); err != nil && !b2Limit.note(err, now) {
		log.Printf("prune/%s: %v", t.name, err)
	}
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

package main

import (
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The change log's confirmation runs on its own: the dump tiers hold
// backupMu for as long as their uploads take, and a full base backup can
// take an hour, and a change log that is arriving must not look stopped
// meanwhile. So the time it confirms is kept here, outside localState, and
// goes into the state file without waiting for backupMu.

var (
	// stateFileMu serialises writes of the state file. It is held for the
	// write only, and is taken after backupMu when both are held.
	stateFileMu sync.Mutex
	// walConfirmedAt is the newest confirmed time (RFC3339), "" when this
	// process has confirmed none. Guarded by stateFileMu.
	walConfirmedAt string

	walPassRunning atomic.Bool
)

// newestWAL returns the later of the state's change log time and the one
// this process confirmed.
func newestWAL(st *localState) string {
	stateFileMu.Lock()
	defer stateFileMu.Unlock()
	return newestWALLocked(st)
}

func newestWALLocked(st *localState) string {
	inState := st.LastBackupAt["wal"]
	if walConfirmedAt == "" {
		return inState
	}
	a, errA := time.Parse(time.RFC3339, walConfirmedAt)
	b, errB := time.Parse(time.RFC3339, inState)
	if errA != nil || (errB == nil && b.After(a)) {
		return inState
	}
	return walConfirmedAt
}

// recordWAL keeps a confirmed time and writes it into the state file,
// leaving every other key as the file has it.
func recordWAL(at string) error {
	stateFileMu.Lock()
	defer stateFileMu.Unlock()
	walConfirmedAt = at
	st, err := loadState()
	if err != nil {
		return err
	}
	st.LastBackupAt["wal"] = at
	return writeState(st)
}

// walPassAsync confirms the change log when that is due, in the background
// and one at a time.
func walPassAsync(now time.Time) {
	if !walPassRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer walPassRunning.Store(false)
		defer func() {
			if r := recover(); r != nil {
				log.Printf("pgbackrest: change log check panic: %v", r)
			}
		}()
		walPass(now)
	}()
}

func walPass(now time.Time) {
	if !pgBackRestAvailable() || !pgBackRestSetupOK.Load() {
		return // the pgBackRest pass reports and retries the setup
	}
	st, err := loadState()
	if err != nil && !os.IsNotExist(err) {
		log.Printf("pgbackrest: change log check: %v", err)
		return
	}
	before := newestWAL(st)
	st.LastBackupAt["wal"] = before
	if before == "" {
		delete(st.LastBackupAt, "wal")
	}
	if !pgBackRestWALDue(st, now) {
		return
	}
	pgBackRestWALCheck(st, now)
	if at := st.LastBackupAt["wal"]; at != before {
		if err := recordWAL(at); err != nil {
			log.Printf("pgbackrest: record the change log time: %v", err)
		}
	}
}

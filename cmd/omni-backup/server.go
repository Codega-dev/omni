package main

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/user"
	"sync"
	"time"

	"example.com/omni/internal/b2"
)

// On-demand backup endpoint: lets a migration take a full,
// named pre-migration backup without SSHing into the box.
//
// The daemon listens on a unix socket (BACKUP_SOCK, default
// /run/omni-backup/omni-backup.sock), localhost-only by construction —
// filesystem permissions are the auth: the socket is mode 0770 so
// only the backup user/group (which the migrator belongs to) can
// trigger. No network listener, no tokens.
//
// Concurrency: every backup path — the ticker loop and this
// endpoint — holds backupMu. A trigger arriving mid-tier-backup
// waits; a tick arriving mid-trigger waits. A large database takes
// minutes per backup, so a trigger can queue for a while: the caller
// sets its own timeout, and a trigger whose caller has gone by the
// time it gets the lock takes no backup.
//
// Failure is fail-closed: if the socket is unavailable the
// migration falls back to explicit --allow-destructive, exactly
// as before this endpoint existed.

var backupMu sync.Mutex

// backupSockPath is the unix socket the on-demand endpoint
// listens on (BACKUP_SOCK in backup.ini).
func backupSockPath() string {
	return cfg.BackupSock
}

type backupTrigger struct {
	client blobStore
	st     *localState
}

type backupResponse struct {
	Key      string `json:"key"`
	Hash     string `json:"hash"`
	At       string `json:"at"`
	Uploaded bool   `json:"uploaded"`
}

func (t *backupTrigger) handleBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	backupMu.Lock()
	defer backupMu.Unlock()
	if r.Context().Err() != nil {
		return // the migration hung up while queued; nobody needs this dump
	}
	rec, uploaded, err := preMigrationBackup(t.client, t.st, time.Now())
	if err != nil {
		http.Error(w, "backup: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := saveState(t.st); err != nil {
		http.Error(w, "backup taken but state not recorded: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(backupResponse{
		Key:      rec.Key,
		Hash:     rec.Hash,
		At:       rec.At,
		Uploaded: uploaded,
	})
}

func (t *backupTrigger) handleHealth(w http.ResponseWriter, r *http.Request) {
	backupMu.Lock()
	last := t.st.LastBackupAt
	pre := t.st.PreMigration
	backupMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"lastBackupAt": last,
		"preMigration": pre,
		"sock":         backupSockPath(),
	})
}

// listenBackupSocket binds the on-demand endpoint socket. It removes a
// stale file, listens, chowns root:omni-app and chmods 0660 (best-effort
// on dev hosts, as today). The caller serves on the returned listener.
func listenBackupSocket() (net.Listener, error) {
	path := backupSockPath()
	// A stale socket from an unclean shutdown would fail the
	// bind; removing it first is safe because only this daemon
	// ever owns the path.
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// Group omni-app may read/write the socket so omni.service (running as
	// omni-app) can dial it. Best-effort on dev hosts where the group
	// does not exist.
	if grp, err := user.LookupGroup("omni-app"); err == nil {
		_ = os.Chown(path, 0, atoiGid(grp.Gid))
	} else {
		log.Printf("backup socket: group omni-app not found, leaving default ownership")
	}
	if err := os.Chmod(path, 0660); err != nil {
		log.Printf("backup socket: chmod %s: %v", path, err)
	}
	return ln, nil
}

// serveBackupSocket serves the on-demand endpoint on a bound listener. It
// never returns nil on success — it serves until the process ends — so
// callers run it in a goroutine.
func serveBackupSocket(ln net.Listener, client *b2.Client, st *localState) {
	path := backupSockPath()
	t := &backupTrigger{client: client, st: st}
	mux := http.NewServeMux()
	mux.HandleFunc("/backup", t.handleBackup)
	mux.HandleFunc("/health", t.handleHealth)
	log.Printf("backup socket: serving on %s", path)
	if err := http.Serve(ln, mux); err != nil {
		log.Printf("backup socket: serve: %v", err)
	}
}

func atoiGid(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
	}
	return n
}

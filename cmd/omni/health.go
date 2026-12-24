package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"time"
)

// backupStaleAfter is how long since the most recent omni-backup dump before
// /health/backup reports unhealthy. The finest GFS tier runs every 5 minutes
// (the daemon ticks once a minute and fires the 5min tier when it's due), so
// fifteen minutes is three missed cycles — a genuine stall, not jitter.
const backupStaleAfter = 15 * time.Minute

// defaultBackupStateFile mirrors omni-backup's STATE_FILE default. The backup
// daemon writes its progress there; the server only reads it, so the two
// processes agree on backup freshness through that one shared file.
const defaultBackupStateFile = "/var/lib/omni-backup/state.json"

// backupState is the slice of omni-backup's state.json that /health/backup
// needs: the per-GFS-tier last-success timestamps (RFC3339).
type backupState struct {
	LastBackupAt map[string]string `json:"lastBackupAt"`
}

// backupHealthHandler reports whether the omni-backup daemon is producing fresh
// dumps. It reads the daemon's state file — the authoritative record of when
// each tier last succeeded — rather than Postgres WAL state, so it tracks the
// backup mechanism actually in use. 200 when the newest dump across all tiers is
// within backupStaleAfter; 503 when stale, never run, or the state is
// unreadable. stateFile == "" falls back to the daemon's default path.
func backupHealthHandler(stateFile string) http.HandlerFunc {
	if stateFile == "" {
		stateFile = defaultBackupStateFile
	}
	return func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{}
		code := http.StatusOK

		tier, newest, ok, stale, err := evaluateBackup(stateFile, time.Now())
		switch {
		case err != nil:
			resp["healthy"] = false
			resp["error"] = err.Error()
			code = http.StatusServiceUnavailable
		case !ok:
			resp["healthy"] = false
			resp["error"] = "no backup has completed yet"
			code = http.StatusServiceUnavailable
		default:
			age := time.Since(newest)
			healthy := !stale
			resp["healthy"] = healthy
			resp["lastBackupAt"] = newest.UTC().Format(time.RFC3339)
			resp["lastBackupTier"] = tier
			resp["ageSeconds"] = int(age.Seconds())
			if !healthy {
				code = http.StatusServiceUnavailable
			}
		}
		// The deploy scripts poll this from outside and read only the
		// status. Backup timing and error text are for the box itself.
		if !isLoopbackRequest(r) {
			resp = map[string]any{"healthy": code == http.StatusOK}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// loopbackOnly serves next only to callers on this host. Metrics name
// every route, plugin, and error rate; the provisioner and the dev
// supervisor read them over loopback, and nothing outside needs them.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackRequest reports whether r arrived from this host. omni
// terminates TLS itself, so RemoteAddr is the real peer.
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// evaluateBackup is the one freshness decision: it reads the state file and
// reports whether backups are stale (newest older than backupStaleAfter, no
// successful backup known, or the file cannot be read). Both
// backupHealthHandler and the backup alert loop call it, so the route and
// the notices never disagree. A missing file is not an error: it means the
// daemon has not taken its first dump (or is not running), which is "never
// run" (ok=false), not stale-by-read-error. Callers that must distinguish
// "no agent at all" from "stale" check file existence themselves.
func evaluateBackup(stateFile string, now time.Time) (tier string, newest time.Time, ok, stale bool, err error) {
	tier, newest, ok, err = newestBackup(stateFile)
	if err != nil {
		return "", time.Time{}, false, true, err
	}
	if !ok {
		return "", time.Time{}, false, true, nil
	}
	return tier, newest, true, now.Sub(newest) > backupStaleAfter, nil
}

// newestBackup returns the most recent per-tier backup timestamp from the
// daemon's state file. ok is false when no tier carries a valid timestamp. A
// missing state file is not an error — it means the daemon hasn't taken its
// first dump (or isn't running), which surfaces as "never run", not a 500.
func newestBackup(stateFile string) (tier string, newest time.Time, ok bool, err error) {
	data, rerr := os.ReadFile(stateFile)
	if os.IsNotExist(rerr) {
		return "", time.Time{}, false, nil
	}
	if rerr != nil {
		return "", time.Time{}, false, rerr
	}
	var st backupState
	if jerr := json.Unmarshal(data, &st); jerr != nil {
		return "", time.Time{}, false, jerr
	}
	for name, ts := range st.LastBackupAt {
		t, perr := time.Parse(time.RFC3339, ts)
		if perr != nil {
			continue
		}
		if t.After(newest) {
			newest, tier, ok = t, name, true
		}
	}
	return tier, newest, ok, nil
}

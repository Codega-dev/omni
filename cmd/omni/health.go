package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// backupStaleAfter is how long since the most recent omni-backup dump before
// /health/backup reports unhealthy. The finest GFS tier runs every 5 minutes
// (the daemon ticks once a minute and fires the 5min tier when it's due), so
// fifteen minutes is three missed cycles — a genuine stall, not jitter.
const backupStaleAfter = 15 * time.Minute

// baseBackupStaleAfter is how long since the newest full or incremental
// (pgBackRest) base backup before backups report stale, whatever the
// change-log (wal) or dump tiers say. Base backups are far less frequent
// than dumps, so the window is two days.
const baseBackupStaleAfter = 48 * time.Hour

// standInStaleAfter is how old the newest hourly copy may be to still count as
// standing in for a stopped change log: two missed ones.
const standInStaleAfter = 2 * time.Hour

// defaultBackupStateFile mirrors omni-backup's STATE_FILE default. The backup
// daemon writes its progress there; the server only reads it, so the two
// processes agree on backup freshness through that one shared file.
const defaultBackupStateFile = "/var/lib/omni-backup/state.json"

// backupState is the slice of omni-backup's state.json that /health/backup
// needs: the per-GFS-tier last-success timestamps (RFC3339) plus the last
// test-restore failure, if any.
type backupState struct {
	LastBackupAt    map[string]string `json:"lastBackupAt"`
	RestoreCheckErr string            `json:"restoreCheckError,omitempty"`
}

// backupHealthHandler reports whether the omni-backup daemon is producing fresh
// dumps. It reads the daemon's state file — the authoritative record of when
// each tier last succeeded — rather than Postgres WAL state, so it tracks the
// backup mechanism actually in use. 200 when backups are fresh by
// evaluateBackup's rule; 503 when stale, never run, or the state is
// unreadable. stateFile == "" falls back to the daemon's default path.
func backupHealthHandler(stateFile string) http.HandlerFunc {
	if stateFile == "" {
		stateFile = defaultBackupStateFile
	}
	return func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{}
		code := http.StatusOK

		result, err := evaluateBackupResult(stateFile, time.Now())
		switch {
		case err != nil:
			resp["healthy"] = false
			resp["error"] = err.Error()
			code = http.StatusServiceUnavailable
		case !result.ok:
			resp["healthy"] = false
			resp["error"] = "no backup has completed yet"
			code = http.StatusServiceUnavailable
		default:
			healthy := !result.stale
			resp["healthy"] = healthy
			resp["lastBackupAt"] = result.newest.UTC().Format(time.RFC3339)
			resp["lastBackupTier"] = result.tier
			resp["ageSeconds"] = int(result.newestAge.Seconds())
			if result.restoreCheckErr != "" {
				resp["restoreCheckError"] = result.restoreCheckErr
			}
			if !healthy {
				code = http.StatusServiceUnavailable
				if result.reason != "" {
					resp["reason"] = result.reason
				}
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

// backupResult is the one freshness decision's outcome.
type backupResult struct {
	tier            string
	newest          time.Time
	newestAge       time.Duration
	judged          time.Time // the backup time the decision went by: the change log's where there is one
	standIn         bool      // the change log has stopped and a full copy is taken every hour meanwhile
	ok              bool
	stale           bool
	reason          string
	restoreCheckErr string
}

// evaluateBackup is the one freshness decision: it reads the state file and
// reports whether backups are stale. Both backupHealthHandler and the backup
// alert loop call it, so the route and the notices never disagree. A missing
// file is not an error: it means the daemon has not taken its first dump (or
// is not running), which is "never run" (ok=false), not stale-by-read-error.
// Callers that must distinguish "no agent at all" from "stale" check file
// existence themselves.
//
// When the state records a wal time (the change log is in B2 up to this
// time), freshness is wal within backupStaleAfter, whatever the dump tiers
// say: a fresh dump must not hide a change log that has stopped. When the state records a base time (the newest full
// or incremental copy), backups are also stale once base is over
// baseBackupStaleAfter old. A state with neither keeps the original rule:
// the newest time of any tier within backupStaleAfter.
func evaluateBackup(stateFile string, now time.Time) (tier string, newest time.Time, ok, stale bool, err error) {
	result, err := evaluateBackupResult(stateFile, now)
	if err != nil {
		return "", time.Time{}, false, true, err
	}
	if !result.ok {
		return "", time.Time{}, false, true, nil
	}
	return result.tier, result.newest, true, result.stale, nil
}

// evaluateBackupResult is evaluateBackup's full form: it also carries the
// reason a stale state is stale and the last test-restore failure, if any.
func evaluateBackupResult(stateFile string, now time.Time) (backupResult, error) {
	st, err := loadBackupState(stateFile)
	if err != nil {
		return backupResult{stale: true}, err
	}
	tier, newest, ok := newestFromState(st)
	if !ok {
		return backupResult{stale: true, restoreCheckErr: st.RestoreCheckErr}, nil
	}
	age := now.Sub(newest)
	res := backupResult{
		tier:            tier,
		newest:          newest,
		newestAge:       age,
		judged:          newest,
		ok:              true,
		restoreCheckErr: st.RestoreCheckErr,
	}
	if wal, hasWal := parseTierTime(st.LastBackupAt["wal"]); hasWal {
		// The change log decides alone. The full copies that stand in for
		// it come once an hour and are no sign that it is back: counting
		// them made one outage read as stopped, running, stopped, running.
		res.judged = wal
		if now.Sub(wal) > backupStaleAfter {
			res.stale = true
			res.reason = "The change log has not been archived for over 15 minutes."
			hourly, hasHourly := parseTierTime(st.LastBackupAt["hourly"])
			res.standIn = hasHourly && now.Sub(hourly) <= standInStaleAfter
		}
	} else if age > backupStaleAfter {
		res.stale = true
		res.reason = "The newest backup is over 15 minutes old."
	}
	// An old base backup is stale even when wal or dumps are fresh.
	if base, hasBase := parseTierTime(st.LastBackupAt["base"]); hasBase && now.Sub(base) > baseBackupStaleAfter {
		res.stale = true
		res.reason = "The newest full or incremental backup is over 48 hours old."
		res.judged, res.standIn = base, false
	}
	return res, nil
}

// parseTierTime parses a per-tier timestamp; ok is false when the tier is
// missing or its timestamp does not parse.
func parseTierTime(ts string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, ts)
	return t, err == nil
}

// newestFromState returns the most recent per-tier timestamp in the state.
func newestFromState(st *backupState) (tier string, newest time.Time, ok bool) {
	for name, ts := range st.LastBackupAt {
		t, perr := time.Parse(time.RFC3339, ts)
		if perr != nil {
			continue
		}
		if t.After(newest) {
			newest, tier, ok = t, name, true
		}
	}
	return tier, newest, ok
}

// loadBackupState reads and parses the state file. A missing file is not an
// error: it means the daemon has not taken its first dump (or is not
// running), which surfaces as "never run", not a 500.
func loadBackupState(stateFile string) (*backupState, error) {
	data, rerr := os.ReadFile(stateFile)
	if os.IsNotExist(rerr) {
		return &backupState{}, nil
	}
	if rerr != nil {
		return nil, rerr
	}
	var st backupState
	if jerr := json.Unmarshal(data, &st); jerr != nil {
		return nil, jerr
	}
	return &st, nil
}

// newestBackup returns the most recent per-tier backup timestamp from the
// daemon's state file. ok is false when no tier carries a valid timestamp. A
// missing state file is not an error — it means the daemon hasn't taken its
// first dump (or isn't running), which surfaces as "never run", not a 500.
func newestBackup(stateFile string) (tier string, newest time.Time, ok bool, err error) {
	st, err := loadBackupState(stateFile)
	if err != nil {
		return "", time.Time{}, false, err
	}
	tier, newest, ok = newestFromState(st)
	return tier, newest, ok, nil
}

// liveHandler serves GET /health/live: the process answers. It asks nothing of
// anything else, so whoever restarts a server that fails it never does so because
// the database is away.
func liveHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"live":true}` + "\n"))
}

// readyProbe is what readiness goes by.
type readyProbe struct {
	err     error    // why the database does not answer
	waiting []string // plugins that are switched on and approved, and not connected
}

// probeReady asks the database, which is also where the plugins' state is.
func probeReady(pool *pgxpool.Pool) func(*http.Request) readyProbe {
	return func(r *http.Request) readyProbe {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var p readyProbe
		p.err = pool.QueryRow(ctx, `SELECT COALESCE(array_agg(name ORDER BY name), '{}') FROM plugins
			WHERE enabled AND approved = 'approved' AND NOT connected`).Scan(&p.waiting)
		return p
	}
}

// readyHandler serves GET /health/ready: 200 when the server can answer requests,
// 503 when its database does not answer. A plugin that is away does not make the
// server unready, as it answers for all the others; on the machine itself the
// answer names it. Like /health/backup it says no more than yes or no outside.
func readyHandler(probe func(*http.Request) readyProbe) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := probe(r)
		code, resp := http.StatusOK, map[string]any{"ready": p.err == nil}
		if p.err != nil {
			code = http.StatusServiceUnavailable
		}
		if isLoopbackRequest(r) {
			if p.err != nil {
				resp["reason"] = p.err.Error()
			}
			if len(p.waiting) > 0 {
				resp["waiting_for"] = p.waiting
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	})
}

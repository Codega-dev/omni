package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// parsePgBackRestInfo reads `pgbackrest info --output=json` and returns
// the times of the newest full backup and the newest backup of any kind.
// The answer is a top-level array of stanzas, each with a "backup" list
// whose entries carry "type" and "timestamp" {start, stop} in epoch
// seconds. A stanza with no backups returns zero times.
func parsePgBackRestInfo(data []byte) (full, any time.Time, err error) {
	var stanzas []struct {
		Backup []struct {
			Type      string `json:"type"`
			Timestamp struct {
				Start int64 `json:"start"`
				Stop  int64 `json:"stop"`
			} `json:"timestamp"`
		} `json:"backup"`
	}
	if err := json.Unmarshal(data, &stanzas); err != nil {
		return time.Time{}, time.Time{}, err
	}
	for _, s := range stanzas {
		for _, b := range s.Backup {
			if b.Timestamp.Stop == 0 {
				continue
			}
			t := time.Unix(b.Timestamp.Stop, 0).UTC()
			if t.After(any) {
				any = t
			}
			if b.Type == "full" && t.After(full) {
				full = t
			}
		}
	}
	return full, any, nil
}

// usableBackup is one pgBackRest backup the test restore may use.
type usableBackup struct {
	Label       string
	Stop        time.Time
	TimescaleDB string // annotation, "" when absent
}

// newestUsableBackup returns the newest backup in pgBackRest's
// `info --output=json` output that has no error and belongs to a
// database entry (by database.id into the stanza's db array) whose
// major version is pgMajor. Status codes 1 (missing stanza path) and
// 2 (no valid backups), and a stanza with no backups, mean "no backup"
// and are not errors; malformed JSON and other non-zero status codes
// are errors.
func newestUsableBackup(data []byte, pgMajor string) (usableBackup, bool, error) {
	var stanzas []struct {
		Status struct {
			Code int `json:"code"`
		} `json:"status"`
		Db []struct {
			ID      int    `json:"id"`
			Version string `json:"version"`
		} `json:"db"`
		Backup []struct {
			Label     string `json:"label"`
			Timestamp struct {
				Stop int64 `json:"stop"`
			} `json:"timestamp"`
			Database struct {
				ID int `json:"id"`
			} `json:"database"`
			Annotation map[string]string `json:"annotation"`
			Error      bool              `json:"error"`
		} `json:"backup"`
	}
	if err := json.Unmarshal(data, &stanzas); err != nil {
		return usableBackup{}, false, fmt.Errorf("parse pgbackrest info: %w", err)
	}
	var best usableBackup
	found := false
	for _, s := range stanzas {
		switch s.Status.Code {
		case 0:
		case 1, 2:
			continue // no backup
		default:
			return usableBackup{}, false, fmt.Errorf("pgbackrest info: stanza status code %d", s.Status.Code)
		}
		majorByID := make(map[int]string, len(s.Db))
		for _, d := range s.Db {
			majorByID[d.ID] = d.Version
		}
		for _, b := range s.Backup {
			if b.Error || b.Timestamp.Stop == 0 {
				continue
			}
			if majorByID[b.Database.ID] != pgMajor {
				continue
			}
			stop := time.Unix(b.Timestamp.Stop, 0).UTC()
			if !found || stop.After(best.Stop) {
				best = usableBackup{Label: b.Label, Stop: stop, TimescaleDB: b.Annotation["timescaledb"]}
				found = true
			}
		}
	}
	return best, found, nil
}

// pgMajor returns the major version string ("18") of a
// server_version_num value (180001): for versions 10 and above the
// major is num/10000.
func pgMajor(serverVersionNum int) string {
	return strconv.Itoa(serverVersionNum / 10000)
}

// pgMajorFunc reads the live server's server_version_num.
var pgMajorFunc = func() (string, error) {
	out, err := runCmd(pgBin("psql"), "-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase, "-At", "-c",
		"SHOW server_version_num")
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return "", fmt.Errorf("parse server_version_num %q: %w", string(out), err)
	}
	return pgMajor(n), nil
}

// newestUsableBackupFromInfo runs `pgbackrest info` and returns the
// newest usable backup for the live server's major version.
func newestUsableBackupFromInfo() (usableBackup, bool, error) {
	major, err := pgMajorFunc()
	if err != nil {
		return usableBackup{}, false, err
	}
	out, err := pgBackRestRun("--stanza="+pgBackRestStanza, "info", "--output=json")
	if err != nil {
		return usableBackup{}, false, err
	}
	return newestUsableBackup(out, major)
}

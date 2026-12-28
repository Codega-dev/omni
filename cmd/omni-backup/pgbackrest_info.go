package main

import (
	"encoding/json"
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

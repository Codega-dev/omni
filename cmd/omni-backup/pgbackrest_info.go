package main

import (
	"encoding/json"
	"time"
)

// parsePgBackRestInfo reads `pgbackrest info --output=json` and returns
// the times of the newest full backup and the newest backup of any kind.
// A stanza with no backups returns zero times.
func parsePgBackRestInfo(data []byte) (full, any time.Time, err error) {
	var doc struct {
		StanzaInfo []struct {
			BackupInfo []struct {
				Type string `json:"type"`
				Time string `json:"time"`
			} `json:"backupInfo"`
		} `json:"stanza-info"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return time.Time{}, time.Time{}, err
	}
	for _, s := range doc.StanzaInfo {
		for _, b := range s.BackupInfo {
			t, perr := time.Parse(time.RFC3339, b.Time)
			if perr != nil {
				continue
			}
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

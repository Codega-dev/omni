package main

import (
	"log"
	"time"
)

type tier struct {
	name     string
	interval time.Duration
	maxAge   time.Duration // 0 = keep forever
}

var gfsTiers = []tier{
	{name: "5min", interval: 5 * time.Minute, maxAge: time.Hour},
	{name: "hourly", interval: time.Hour, maxAge: 24 * time.Hour},
	{name: "daily", interval: 24 * time.Hour, maxAge: 30 * 24 * time.Hour},
	{name: "monthly", interval: 30 * 24 * time.Hour, maxAge: 365 * 24 * time.Hour},
	{name: "yearly", interval: 365 * 24 * time.Hour, maxAge: 0},
}

func shouldRun(t tier, lastBackup string, now time.Time) bool {
	if lastBackup == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, lastBackup)
	if err != nil {
		return true
	}
	return now.Sub(last) >= t.interval
}

func pruneDBTier(client blobStore, t tier, prefix string, now time.Time) error {
	if t.maxAge == 0 {
		return nil
	}
	files, err := client.List(prefix)
	if err != nil {
		return err
	}
	cutoff := now.Add(-t.maxAge)
	deleted := 0
	for _, f := range files {
		if time.UnixMilli(f.UploadTimestamp).Before(cutoff) {
			if err := client.DeleteFile(f.FileID, f.FileName); err != nil {
				log.Printf("prune/%s: delete %s: %v", t.name, f.FileName, err)
			} else {
				deleted++
			}
		}
	}
	if deleted > 0 {
		log.Printf("prune/%s: removed %d expired backups", t.name, deleted)
	}
	return nil
}

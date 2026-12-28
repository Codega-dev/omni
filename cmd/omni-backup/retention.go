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
	{name: "daily", interval: 24 * time.Hour, maxAge: 7 * 24 * time.Hour},
	{name: "weekly", interval: 7 * 24 * time.Hour, maxAge: 28 * 24 * time.Hour},
	{name: "monthly", interval: 30 * 24 * time.Hour, maxAge: 365 * 24 * time.Hour},
	{name: "yearly", interval: 365 * 24 * time.Hour, maxAge: 7 * 365 * 24 * time.Hour},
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
	// Never delete the newest object of a tier, whatever its age: it is
	// the tier's only (or best) restore point until a newer dump lands.
	var newest *File
	for i := range files {
		if newest == nil || files[i].UploadTimestamp > newest.UploadTimestamp {
			newest = &files[i]
		}
	}
	deleted := 0
	for _, f := range files {
		if newest != nil && f.FileName == newest.FileName && f.UploadTimestamp == newest.UploadTimestamp {
			continue
		}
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

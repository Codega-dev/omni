package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/b2"
)

// fakeAuditB2 records uploads/downloads/deletes without a network.
type fakeAuditB2 struct {
	objects map[string][]byte
	files   []b2.File
	deleted []string
}

func (f *fakeAuditB2) Upload(key string, data []byte) error {
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	cp := append([]byte(nil), data...)
	f.objects[key] = cp
	f.files = append(f.files, b2.File{FileID: "id-" + key, FileName: key, UploadTimestamp: time.Now().UnixMilli()})
	return nil
}

func (f *fakeAuditB2) Download(key string) ([]byte, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("not found: %s", key)
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeAuditB2) List(prefix string) ([]b2.File, error) {
	var out []b2.File
	for _, file := range f.files {
		if strings.HasPrefix(file.FileName, prefix) {
			out = append(out, file)
		}
	}
	return out, nil
}

func (f *fakeAuditB2) DeleteFile(fileID, fileName string) error {
	f.deleted = append(f.deleted, fileName)
	return nil
}

func TestAuditTableMonth_Parses(t *testing.T) {
	month, ok := parseAuditTableMonth("auditevents_2026_09")
	if !ok || month.Format("2006-01") != "2026-09" {
		t.Errorf("parse = %v, %v", month, ok)
	}
	for _, bad := range []string{"auditevents", "auditevents_2026_13", "auditevents_x", "othertable_2026_09", "auditevents_2026_09_extra", "auditevents_1999_01"} {
		if _, ok := parseAuditTableMonth(bad); ok {
			t.Errorf("parse(%q) ok, want false (also the psql injection guard)", bad)
		}
	}
}

func TestAuditArchiveMonth_Parses(t *testing.T) {
	month, ok := parseAuditArchiveMonth("backups/audit/auditevents_2019_03.csv")
	if !ok || month.Format("2006-01") != "2019-03" {
		t.Errorf("parse = %v, %v", month, ok)
	}
	if _, ok := parseAuditArchiveMonth("backups/audit/auditevents_2019_03.dump"); ok {
		t.Error("non-csv archive parsed ok")
	}
}

func TestPendingAuditTables_SkipsArchivedAndJunk(t *testing.T) {
	got := pendingAuditTables(
		[]string{"auditevents_2019_01", "auditevents_2019_02", "pg_stat_stuff"},
		map[string]string{"auditevents_2019_01": "backups/audit/auditevents_2019_01.csv"},
	)
	if len(got) != 1 || got[0] != "auditevents_2019_02" {
		t.Errorf("pending = %v, want only the unarchived month", got)
	}
}

func TestExpiredAuditArchives_MonthGranularity(t *testing.T) {
	now := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	// Cutoff = 2019-09-08. A month expires when its END precedes it:
	// 2019-07 ends 2019-08-01 (expired), 2019-08 ends 2019-09-01
	// (expired), 2019-09 ends 2019-10-01 (survives).
	files := []b2.File{
		{FileID: "1", FileName: "backups/audit/auditevents_2019_07.csv"},
		{FileID: "2", FileName: "backups/audit/auditevents_2019_08.csv"},
		{FileID: "3", FileName: "backups/audit/auditevents_2019_09.csv"},
		{FileID: "4", FileName: "backups/audit/auditevents_2026_08.csv"},
		{FileID: "5", FileName: "backups/db/monthly/x.dump"}, // other prefix
		{FileID: "6", FileName: "backups/audit/notes.txt"},   // unparsable
	}
	got := expiredAuditArchives(files, "backups/audit/", 7, now)
	if len(got) != 2 || got[0].FileID != "1" || got[1].FileID != "2" {
		t.Errorf("expired = %v, want the two fully-past months", got)
	}
}

// TestArchiveAuditPartitions_VerifyThenDrop: the orchestration uploads,
// verifies by hash, drops locally, and records state. A corrupted
// verify must NOT drop.
func TestArchiveAuditPartitions_VerifyThenDrop(t *testing.T) {
	oldList, oldDump, oldDrop := listDetachedAuditPartitionsFn, dumpAuditPartitionFn, dropAuditPartitionFn
	defer func() {
		listDetachedAuditPartitionsFn, dumpAuditPartitionFn, dropAuditPartitionFn = oldList, oldDump, oldDrop
	}()
	listDetachedAuditPartitionsFn = func() ([]string, error) {
		return []string{"auditevents_2026_06", "auditevents_2026_07"}, nil
	}
	dumpAuditPartitionFn = func(table string) ([]byte, error) {
		return []byte("occurred_at,action\n2019-01-01,create\n"), nil
	}
	var dropped []string
	dropAuditPartitionFn = func(table string) error {
		dropped = append(dropped, table)
		return nil
	}

	fb := &fakeAuditB2{}
	st := &localState{AuditArchived: map[string]string{}}
	now := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	if err := archiveAuditPartitions(fb, st, now); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if len(dropped) != 2 {
		t.Errorf("dropped = %v, want both verified months", dropped)
	}
	// 2026 months sit inside the 7y archive window, so the same pass
	// must NOT prune their fresh B2 copies.
	if len(fb.deleted) != 0 {
		t.Errorf("pruned %v — fresh archives inside the window must survive", fb.deleted)
	}
	for _, table := range []string{"auditevents_2026_06", "auditevents_2026_07"} {
		if _, ok := st.AuditArchived[table]; !ok {
			t.Errorf("state missing %s — a restart would re-archive", table)
		}
	}
}

// TestArchiveAuditPartitions_CorruptVerifyKeepsTable: hash mismatch
// after upload leaves the local table in place.
func TestArchiveAuditPartitions_CorruptVerifyKeepsTable(t *testing.T) {
	oldList, oldDump, oldDrop := listDetachedAuditPartitionsFn, dumpAuditPartitionFn, dropAuditPartitionFn
	defer func() {
		listDetachedAuditPartitionsFn, dumpAuditPartitionFn, dropAuditPartitionFn = oldList, oldDump, oldDrop
	}()
	listDetachedAuditPartitionsFn = func() ([]string, error) { return []string{"auditevents_2020_05"}, nil }
	dumpAuditPartitionFn = func(string) ([]byte, error) { return []byte("data"), nil }
	dropped := false
	dropAuditPartitionFn = func(string) error { dropped = true; return nil }

	fb := &corruptingAuditB2{fakeAuditB2: &fakeAuditB2{}}
	st := &localState{AuditArchived: map[string]string{}}
	if err := archiveAuditPartitions(fb, st, time.Now()); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if dropped {
		t.Error("local table dropped after a failed verify — the DROP must be gated on verify")
	}
	if _, ok := st.AuditArchived["auditevents_2020_05"]; ok {
		t.Error("failed month recorded as archived — a restart would skip it forever")
	}
}

// corruptingAuditB2 flips bytes on download so verify fails.
type corruptingAuditB2 struct {
	*fakeAuditB2
}

func (c *corruptingAuditB2) Download(key string) ([]byte, error) {
	data, err := c.fakeAuditB2.Download(key)
	if err != nil {
		return nil, err
	}
	data[0] ^= 0xff
	return data, nil
}

func TestAuditArchiveRetention_DefaultSeven(t *testing.T) {
	prev := cfg
	t.Cleanup(func() { cfg = prev })

	cfg = Config{}
	if got := auditArchiveRetentionYears(); got != 7 {
		t.Errorf("default = %d, want 7 (one number: hot window and archive agree)", got)
	}
	// The window comes from backup.ini (AUDIT_ARCHIVE_RETENTION_YEARS),
	// parsed by loadConfigFrom: 1..30 accepted, garbage falls back.
	for _, bad := range []string{"0", "-2", "banana", "999"} {
		c, err := loadConfigFrom(map[string]string{"AUDIT_ARCHIVE_RETENTION_YEARS": bad}, "kid", "app")
		if err != nil {
			t.Fatalf("loadConfigFrom(%q): %v", bad, err)
		}
		if c.AuditArchiveRetentionYears != 7 {
			t.Errorf("retention for %q = %d, want fallback 7 (never unbounded)", bad, c.AuditArchiveRetentionYears)
		}
	}
	c, err := loadConfigFrom(map[string]string{"AUDIT_ARCHIVE_RETENTION_YEARS": "3"}, "kid", "app")
	if err != nil {
		t.Fatal(err)
	}
	if c.AuditArchiveRetentionYears != 3 {
		t.Errorf("retention override = %d, want 3", c.AuditArchiveRetentionYears)
	}
	cfg = c
	if got := auditArchiveRetentionYears(); got != 3 {
		t.Errorf("loaded retention = %d, want 3", got)
	}
}

// TestBackupBucket_IniAuthoritative: the bucket comes from the ini key or
// the checked-in default — the environment is never consulted.
func TestBackupBucket_IniAuthoritative(t *testing.T) {
	c, err := loadConfigFrom(map[string]string{"B2_BACKUP_BUCKET": "custom-bucket"}, "kid", "app")
	if err != nil {
		t.Fatal(err)
	}
	if c.B2Bucket != "custom-bucket" {
		t.Errorf("bucket = %q, want ini value", c.B2Bucket)
	}
	c, err = loadConfigFrom(map[string]string{}, "kid", "app")
	if err != nil {
		t.Fatal(err)
	}
	if c.B2Bucket != "codega-backup" {
		t.Errorf("bucket = %q, want checked-in default", c.B2Bucket)
	}
}

func TestAuditArchiveDue_Daily(t *testing.T) {
	now := time.Now()
	if !auditArchiveDue("", now) {
		t.Error("first run must be due")
	}
	if auditArchiveDue(now.UTC().Format(time.RFC3339), now) {
		t.Error("just-ran pass must not be due again")
	}
}

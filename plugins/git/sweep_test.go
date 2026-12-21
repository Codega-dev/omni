package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The sweep's fileStore methods live on fakeStore here rather than in
// files_test.go, which this task does not touch. fakeStoreAges stamps
// each row with when it was uploaded (zero = now), so a test can place
// rows either side of the 7-day life.
var (
	fakeStoreSwept    = map[*fakeStore][]string{}
	fakeStoreAges     = map[*fakeStore]map[string]time.Duration{}
	fakeStoreFailed   = map[*fakeStore]error{}
	fakeStoreInExport = map[string]bool{}
	fakeStoreSweepAt  = map[*fakeStore]time.Time{}
)

func (f *fakeStore) listExports(context.Context) ([]exportRow, error) {
	now := time.Now()
	if at := fakeStoreSweepAt[f]; !at.IsZero() {
		now = at
	}
	var rows []exportRow
	for name, id := range f.ids {
		// Rows outside .git-export are not the sweep's to list; a test
		// marks one with a filename that is not in .git-export.
		if !fakeStoreInExport[name] {
			continue
		}
		age := fakeStoreAges[f][name]
		rows = append(rows, exportRow{ID: id, UploadedAt: now.Add(-age)})
	}
	return rows, nil
}

func (f *fakeStore) deleteExport(_ context.Context, id string) error {
	if err := fakeStoreFailed[f]; err != nil {
		return err
	}
	fakeStoreSwept[f] = append(fakeStoreSwept[f], id)
	for name, rowID := range f.ids {
		if rowID == id {
			delete(f.ids, name)
		}
	}
	if fakeStoreInExport[id] {
		// Rows are seeded by id in the sweep tests; drop their age too.
		delete(fakeStoreAges[f], id)
	}
	return nil
}

// sweepStore is the fileStore the sweep tests use: a fixed set of rows in
// .git-export folders (listExports answers only those), an optional
// delete failure, and every successful delete recorded.
type sweepStore struct {
	rows    []exportRow
	failIDs map[string]error
	deleted []string
}

func (s *sweepStore) meta(context.Context, string) (fileMeta, error) {
	return fileMeta{}, nil
}

func (s *sweepStore) fetch(context.Context, string, int64) ([]byte, error) {
	return nil, nil
}

func (s *sweepStore) export(context.Context, string, string, string, []byte) (string, error) {
	return "", nil
}

func (s *sweepStore) listExports(context.Context) ([]exportRow, error) {
	return s.rows, nil
}

func (s *sweepStore) deleteExport(_ context.Context, id string) error {
	if err := s.failIDs[id]; err != nil {
		return err
	}
	s.deleted = append(s.deleted, id)
	return nil
}

func TestSweepDeletesOldExportsOnly(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	files := &fakeStore{}
	fakeStoreSweepAt[files] = now
	files.ids = map[string]string{
		"a.png": "old-8d", "b.png": "old-7d-1m",
		"c.png": "fresh-6d", "d.png": "fresh-1h",
		// The 8-day-old row in another folder: same age, different folder.
		"e.png": "elsewhere-8d",
	}
	// e.png sits in another folder: not in .git-export, so never listed.
	fakeStoreInExport = map[string]bool{"a.png": true, "b.png": true, "c.png": true, "d.png": true, "e.png": false}
	fakeStoreAges[files] = map[string]time.Duration{
		"a.png": 8 * 24 * time.Hour,
		"b.png": 7*24*time.Hour + time.Minute,
		"c.png": 6 * 24 * time.Hour,
		"d.png": time.Hour,
	}

	n, err := sweepExports(context.Background(), files, now)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 2 {
		t.Fatalf("deleted = %d, want 2; swept=%v", n, fakeStoreSwept[files])
	}
	swept := fakeStoreSwept[files]
	if len(swept) != 2 || !contains(swept, "old-8d") || !contains(swept, "old-7d-1m") {
		t.Fatalf("deleted = %v, want [old-8d old-7d-1m]", swept)
	}
	if files.ids["e.png"] != "elsewhere-8d" {
		t.Fatal("the row in another folder was deleted; want it left alone")
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestSweepSkipsFailedDelete(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	store := &sweepStore{
		rows: []exportRow{
			{ID: "old-8d", UploadedAt: now.Add(-8 * 24 * time.Hour)},
			{ID: "old-7d", UploadedAt: now.Add(-7*24*time.Hour - time.Minute)},
		},
		failIDs: map[string]error{"old-8d": errors.New("boom")},
	}
	n, err := sweepExports(context.Background(), store, now)
	if err == nil {
		t.Fatal("err = nil, want the failed delete joined")
	}
	if n != 1 {
		t.Fatalf("deleted = %d, want 1", n)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "old-7d" {
		t.Fatalf("deleted = %v, want [old-7d]", store.deleted)
	}
}

func TestExportAfterSweepUploadsAgain(t *testing.T) {
	repo, dir := testRepo(t)
	data := []byte("png bytes again")
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	files := &fakeStore{}
	srv := &server{repo: repo, files: files}
	body := []byte(`{"path":"pic.png","group_id":"g1"}`)
	out1, err := srv.export(humanCtx("g1"), body)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var e1 struct {
		FileID string `json:"file_id"`
	}
	decodeJSON(t, out1, &e1)
	// The sweep runs 8 days later: the row is expired and must be
	// deleted so a later export uploads afresh.
	fakeStoreInExport = map[string]bool{sha256Hex(data) + ".png": true}
	sweepAt := time.Now().Add(8 * 24 * time.Hour)
	fakeStoreSweepAt[files] = sweepAt
	fakeStoreAges[files] = map[string]time.Duration{sha256Hex(data) + ".png": 8 * 24 * time.Hour}
	if n, err := sweepExports(context.Background(), files, sweepAt); err != nil || n != 1 {
		t.Fatalf("sweep = (%d, %v), want (1, nil)", n, err)
	}
	if len(fakeStoreSwept[files]) != 1 || fakeStoreSwept[files][0] != e1.FileID {
		t.Fatalf("swept = %v, want [%s]", fakeStoreSwept[files], e1.FileID)
	}
	// Exporting the same file again must upload afresh and answer a new id.
	out2, err := srv.export(humanCtx("g1"), body)
	if err != nil {
		t.Fatalf("export after sweep: %v", err)
	}
	var e2 struct {
		FileID string `json:"file_id"`
	}
	decodeJSON(t, out2, &e2)
	if e2.FileID == "" || e2.FileID == e1.FileID {
		t.Fatalf("ids = %q, %q; want a new non-empty id", e1.FileID, e2.FileID)
	}
	if files.puts != 2 {
		t.Fatalf("puts = %d, want 2", files.puts)
	}
	if len(files.names) != 2 || files.names[0] != files.names[1] || files.names[0] != sha256Hex(data)+".png" {
		t.Fatalf("names = %v, want the same content-addressed name twice", files.names)
	}
}

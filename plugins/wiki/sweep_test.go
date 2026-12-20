package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeStaging is the stagingStore the sweep tests use: fixed rows, an
// optional per-row delete failure, and every successful delete recorded.
type fakeStaging struct {
	rows    []stagingRow
	failIDs map[string]error
	deleted []string
}

func (f *fakeStaging) listStaging(context.Context) ([]stagingRow, error) {
	return f.rows, nil
}

func (f *fakeStaging) deleteStaging(_ context.Context, id string) error {
	if err := f.failIDs[id]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, id)
	return nil
}

// TestStagingSweepDeletesOldUploadsOnly proves the sweep takes exactly the
// rows older than stagingLife: the 25h and 2-day uploads go, the 23h one
// stays.
func TestStagingSweepDeletesOldUploadsOnly(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	fs := &fakeStaging{rows: []stagingRow{
		{ID: "old-25h", UploadedAt: now.Add(-25 * time.Hour)},
		{ID: "old-2d", UploadedAt: now.Add(-48 * time.Hour)},
		{ID: "young-23h", UploadedAt: now.Add(-23 * time.Hour)},
	}}
	n, err := sweepStaging(context.Background(), fs, now)
	if err != nil {
		t.Fatalf("sweepStaging: %v", err)
	}
	if n != 2 {
		t.Errorf("deleted %d rows, want 2", n)
	}
	if len(fs.deleted) != 2 || fs.deleted[0] != "old-25h" || fs.deleted[1] != "old-2d" {
		t.Errorf("deleted %v, want [old-25h old-2d]", fs.deleted)
	}
}

// TestStagingSweepSkipsFailedDelete proves a failed delete is skipped and
// the sweep goes on: the second old row is still deleted, the count covers
// only the successful one, and the failure is joined into the error.
func TestStagingSweepSkipsFailedDelete(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	boom := errors.New("boom")
	fs := &fakeStaging{
		rows: []stagingRow{
			{ID: "a", UploadedAt: now.Add(-48 * time.Hour)},
			{ID: "b", UploadedAt: now.Add(-30 * time.Hour)},
		},
		failIDs: map[string]error{"a": boom},
	}
	n, err := sweepStaging(context.Background(), fs, now)
	if n != 1 {
		t.Errorf("deleted %d rows, want 1", n)
	}
	if len(fs.deleted) != 1 || fs.deleted[0] != "b" {
		t.Errorf("deleted %v, want [b]", fs.deleted)
	}
	if err == nil || !errors.Is(err, boom) {
		t.Errorf("sweepStaging error = %v, want one wrapping %v", err, boom)
	}
}

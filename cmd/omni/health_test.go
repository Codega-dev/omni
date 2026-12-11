package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewestBackup_MissingFileIsNeverRun(t *testing.T) {
	_, _, ok, err := newestBackup(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("missing file should not error, got %v", err)
	}
	if ok {
		t.Errorf("missing file should report ok=false (never run)")
	}
}

func TestNewestBackup_PicksNewestTier(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	// hourly is the most recent of the three valid timestamps.
	os.WriteFile(p, []byte(`{"lastBackupAt":{
		"5min":"2026-06-20T14:00:00Z",
		"hourly":"2026-06-20T14:03:00Z",
		"daily":"2026-06-20T13:00:00Z"
	}}`), 0o644)

	tier, newest, ok, err := newestBackup(p)
	if err != nil || !ok {
		t.Fatalf("expected a result, got ok=%v err=%v", ok, err)
	}
	if tier != "hourly" {
		t.Errorf("tier = %q, want hourly", tier)
	}
	if got := newest.UTC().Format("15:04"); got != "14:03" {
		t.Errorf("newest = %s, want 14:03", got)
	}
}

func TestNewestBackup_EmptyAndMalformed(t *testing.T) {
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.json")
	os.WriteFile(empty, []byte(`{"lastBackupAt":{}}`), 0o644)
	if _, _, ok, err := newestBackup(empty); ok || err != nil {
		t.Errorf("empty state: want ok=false err=nil, got ok=%v err=%v", ok, err)
	}

	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{not json`), 0o644)
	if _, _, _, err := newestBackup(bad); err == nil {
		t.Errorf("malformed state should error")
	}

	// A tier with an unparseable timestamp is skipped, not fatal.
	skip := filepath.Join(dir, "skip.json")
	os.WriteFile(skip, []byte(`{"lastBackupAt":{"5min":"not-a-time"}}`), 0o644)
	if _, _, ok, err := newestBackup(skip); ok || err != nil {
		t.Errorf("unparseable ts: want ok=false err=nil, got ok=%v err=%v", ok, err)
	}
}

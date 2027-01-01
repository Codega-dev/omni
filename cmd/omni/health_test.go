package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestEvaluateBackup(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	rfc := func(tm time.Time) string { return tm.UTC().Format(time.RFC3339) }
	cases := []struct {
		name  string
		state map[string]string
		stale bool
	}{
		{
			name: "old state with only dump tiers, fresh",
			state: map[string]string{
				"5min":  rfc(now.Add(-2 * time.Minute)),
				"daily": rfc(now.Add(-20 * time.Hour)),
			},
			stale: false,
		},
		{
			name: "old state with only dump tiers, stale",
			state: map[string]string{
				"5min":  rfc(now.Add(-16 * time.Minute)),
				"daily": rfc(now.Add(-20 * time.Hour)),
			},
			stale: true,
		},
		{
			name: "wal fresh",
			state: map[string]string{
				"wal":   rfc(now.Add(-2 * time.Minute)),
				"5min":  rfc(now.Add(-20 * time.Minute)),
				"daily": rfc(now.Add(-20 * time.Hour)),
			},
			stale: false,
		},
		{
			name: "wal 16 minutes old with daily dump one minute old",
			state: map[string]string{
				"wal":   rfc(now.Add(-16 * time.Minute)),
				"daily": rfc(now.Add(-time.Minute)),
			},
			stale: true,
		},
		{
			// The copies that stand in for a stopped change log do not hide it.
			name: "wal old with fresh 5min dump",
			state: map[string]string{
				"wal":  rfc(now.Add(-time.Hour)),
				"5min": rfc(now.Add(-2 * time.Minute)),
			},
			stale: true,
		},
		{
			name: "base 47 hours old",
			state: map[string]string{
				"wal":  rfc(now.Add(-2 * time.Minute)),
				"base": rfc(now.Add(-47 * time.Hour)),
			},
			stale: false,
		},
		{
			name: "base 49 hours old",
			state: map[string]string{
				"wal":  rfc(now.Add(-2 * time.Minute)),
				"base": rfc(now.Add(-49 * time.Hour)),
			},
			stale: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"lastBackupAt": tc.state})
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, ok, stale, err := evaluateBackup(p, now)
			if err != nil || !ok {
				t.Fatalf("evaluateBackup: ok=%v err=%v", ok, err)
			}
			if stale != tc.stale {
				t.Errorf("stale = %v, want %v", stale, tc.stale)
			}
		})
	}
}

func TestEvaluateBackupResultReason(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	rfc := func(tm time.Time) string { return tm.UTC().Format(time.RFC3339) }
	cases := []struct {
		name       string
		state      map[string]string
		wantStale  bool
		wantReason string
	}{
		{
			name:      "fresh wal, no reason",
			state:     map[string]string{"wal": rfc(now.Add(-time.Minute))},
			wantStale: false,
		},
		{
			name: "stopped wal, reason names the change log",
			state: map[string]string{
				"wal":   rfc(now.Add(-16 * time.Minute)),
				"daily": rfc(now.Add(-time.Minute)),
			},
			wantStale: true, wantReason: "The change log has not been archived for over 15 minutes.",
		},
		{
			name: "old base, reason names the base backup",
			state: map[string]string{
				"wal":  rfc(now.Add(-time.Minute)),
				"base": rfc(now.Add(-49 * time.Hour)),
			},
			wantStale: true, wantReason: "The newest full or incremental backup is over 48 hours old.",
		},
		{
			name:      "no wal or base, old newest tier",
			state:     map[string]string{"5min": rfc(now.Add(-16 * time.Minute))},
			wantStale: true, wantReason: "The newest backup is over 15 minutes old.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"lastBackupAt": tc.state})
			p := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
			result, err := evaluateBackupResult(p, now)
			if err != nil {
				t.Fatal(err)
			}
			if result.stale != tc.wantStale {
				t.Errorf("stale = %v, want %v", result.stale, tc.wantStale)
			}
			if result.reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", result.reason, tc.wantReason)
			}
		})
	}
}

func TestBackupHealthHandlerReasonAndFields(t *testing.T) {
	now := time.Now().UTC()
	rfc := func(tm time.Time) string { return tm.UTC().Format(time.RFC3339) }
	call := func(state map[string]string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"lastBackupAt": state})
		p := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/health/backup", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		rec := httptest.NewRecorder()
		backupHealthHandler(p).ServeHTTP(rec, req)
		return rec
	}
	// Fresh: 200, no reason.
	fresh := call(map[string]string{
		"wal":  rfc(now.Add(-time.Minute)),
		"5min": rfc(now.Add(-2 * time.Minute)),
	})
	if fresh.Code != http.StatusOK {
		t.Fatalf("fresh: status %d, want 200: %s", fresh.Code, fresh.Body.String())
	}
	var freshBody map[string]any
	if err := json.Unmarshal(fresh.Body.Bytes(), &freshBody); err != nil {
		t.Fatal(err)
	}
	if _, ok := freshBody["reason"]; ok {
		t.Errorf("fresh response carries reason: %s", fresh.Body.String())
	}
	for _, field := range []string{"healthy", "lastBackupAt", "lastBackupTier", "ageSeconds"} {
		if _, ok := freshBody[field]; !ok {
			t.Errorf("fresh response missing field %q: %s", field, fresh.Body.String())
		}
	}
	if freshBody["healthy"] != true {
		t.Errorf("fresh healthy = %v, want true", freshBody["healthy"])
	}
	// Stale (stopped change log, fresh daily dump): 503 with reason.
	stale := call(map[string]string{
		"wal":   rfc(now.Add(-16 * time.Minute)),
		"daily": rfc(now.Add(-time.Minute)),
	})
	if stale.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale: status %d, want 503: %s", stale.Code, stale.Body.String())
	}
	var staleBody map[string]any
	if err := json.Unmarshal(stale.Body.Bytes(), &staleBody); err != nil {
		t.Fatal(err)
	}
	if staleBody["reason"] != "The change log has not been archived for over 15 minutes." {
		t.Errorf("stale reason = %v", staleBody["reason"])
	}
	if staleBody["healthy"] != false {
		t.Errorf("stale healthy = %v, want false", staleBody["healthy"])
	}
	for _, field := range []string{"lastBackupAt", "lastBackupTier", "ageSeconds"} {
		if _, ok := staleBody[field]; !ok {
			t.Errorf("stale response missing field %q: %s", field, stale.Body.String())
		}
	}
}

func TestBackupHealthHandlerRestoreCheckError(t *testing.T) {
	now := time.Now().UTC()
	body := `{"lastBackupAt":{"wal":"` + now.Add(-time.Minute).UTC().Format(time.RFC3339) + `"},"restoreCheckError":"test restore failed: missing segment"}`
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/health/backup", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	backupHealthHandler(p).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"restoreCheckError":"test restore failed: missing segment"`) {
		t.Errorf("response missing restoreCheckError: %s", rec.Body.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["healthy"] != true {
		t.Errorf("healthy = %v, want true despite restoreCheckError", parsed["healthy"])
	}
}

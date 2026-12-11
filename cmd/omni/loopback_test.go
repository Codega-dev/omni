package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoopbackOnly(t *testing.T) {
	h := loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("metrics")) }))
	for remote, want := range map[string]int{
		"127.0.0.1:5000":   http.StatusOK,
		"[::1]:5000":       http.StatusOK,
		"203.0.113.9:5000": http.StatusNotFound,
	} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s: status %d, want %d", remote, rec.Code, want)
		}
	}
}

// The deploy scripts read only the status from outside; backup timing and
// error text stay on the box.
func TestBackupHealthDetailIsLocal(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	stamp := time.Now().UTC().Format(time.RFC3339)
	if err := os.WriteFile(state, []byte(`{"lastBackupAt":{"hourly":"`+stamp+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := backupHealthHandler(state)
	call := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/health/backup", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	outside := call("203.0.113.9:5000")
	if strings.Contains(outside.Body.String(), "lastBackup") || !strings.Contains(outside.Body.String(), `"healthy"`) {
		t.Errorf("outside caller got %s, want only the healthy flag", outside.Body.String())
	}
	local := call("127.0.0.1:5000")
	if local.Code != http.StatusOK || outside.Code != http.StatusOK {
		t.Errorf("a fresh backup is healthy to every caller: local %d, outside %d", local.Code, outside.Code)
	}
	if !strings.Contains(local.Body.String(), "lastBackupAt") {
		t.Errorf("the box itself keeps the detail: %s", local.Body.String())
	}
}

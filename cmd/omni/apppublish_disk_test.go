package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishUsesCompleteStagedDirectory(t *testing.T) {
	p, _, live, appsDir := publishRig(t, true)
	store := p.store.(*publishStore)
	if err := os.MkdirAll(filepath.Join(appsDir, "v-1", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appsDir, "v-1", "index.html"), []byte("<html>index</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appsDir, "v-1", "assets", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if store.downloads != 0 {
		t.Errorf("downloads = %d, want no download from a complete directory", store.downloads)
	}
	if live.Dir() != filepath.Join(appsDir, "v-1") {
		t.Errorf("live dir = %q", live.Dir())
	}

	// A wrong-size file forces a re-download.
	if err := os.WriteFile(filepath.Join(appsDir, "v-1", "index.html"), []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	w = publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second status = %d: %s", w.Code, w.Body.String())
	}
	if store.downloads == 0 {
		t.Error("wrong-size staged file did not trigger a download")
	}
}

func TestPublishRefusesDeletedVersionFiles(t *testing.T) {
	p, db, live, _ := publishRig(t, true)
	db.filesByVersion["v-2"] = nil
	w := publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("first publish status = %d: %s", w.Code, w.Body.String())
	}
	db.files = nil
	w = publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "build the app and upload it again") {
		t.Errorf("deleted files: status = %d body = %s, want 400 with the rebuild sentence", w.Code, w.Body.String())
	}
	if live.Dir() == "" {
		t.Error("live version stopped being served after the refused publish")
	}
}

func TestPublishAndCleanupDoNotOverlap(t *testing.T) {
	p, _, _, _ := publishRig(t, true)
	ran := make(chan struct{})
	p.cleanupHook = func() { close(ran) }
	// A failed publish (no write grant) must start no cleanup.
	denied, _, _, _ := publishRig(t, false)
	deniedRan := make(chan struct{})
	denied.cleanupHook = func() { close(deniedRan) }
	if w := publishRequest(t, appPublishHandler(denied), "u-1", `{"version_id":"v-1"}`); w.Code != http.StatusForbidden {
		t.Fatalf("denied publish status = %d, want 403", w.Code)
	}
	select {
	case <-deniedRan:
		t.Error("a failed publish started a cleanup")
	case <-time.After(50 * time.Millisecond):
	}

	// Publish and cleanup take the same lock: while the lock is held,
	// neither may proceed; releasing it lets both finish serially.
	p.mu.Lock()
	cleanupDone := make(chan struct{})
	go func() { p.cleanup(context.Background()); close(cleanupDone) }()
	pubDone := make(chan *httptest.ResponseRecorder)
	go func() { pubDone <- publishRequest(t, appPublishHandler(p), "u-1", `{"version_id":"v-1"}`) }()
	select {
	case <-cleanupDone:
		t.Fatal("cleanup ran while the publish lock was held")
	case <-pubDone:
		t.Fatal("publish ran while the lock was held")
	case <-time.After(50 * time.Millisecond):
	}
	p.mu.Unlock()
	select {
	case <-cleanupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not finish after the lock was released")
	}
	if w := <-pubDone; w.Code != http.StatusOK {
		t.Fatalf("publish status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("successful publish started no cleanup")
	}
}

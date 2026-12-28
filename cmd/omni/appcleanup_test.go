package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/storage"
)

// cleanupStore is a fake storage.Storage whose DeletePermanently records
// the keys deleted and refuses the keys in refuse.
type cleanupStore struct {
	storage.Storage
	server    *httptest.Server
	keys      map[string]string
	deleted   []string
	refuse    map[string]bool
	downloads []string
}

func (s *cleanupStore) PresignedDownload(_ context.Context, key string, _ time.Duration) (storage.PresignedURL, error) {
	if _, ok := s.keys[key]; !ok {
		return storage.PresignedURL{}, errors.New("unknown key " + key)
	}
	s.downloads = append(s.downloads, key)
	return storage.PresignedURL{URL: s.server.URL + "/bytes?key=" + url.QueryEscape(key), Method: "GET"}, nil
}

func (s *cleanupStore) DeletePermanently(_ context.Context, key string) error {
	if s.refuse[key] {
		return errors.New("storage refuses " + key)
	}
	s.deleted = append(s.deleted, key)
	delete(s.keys, key)
	return nil
}

func TestKeepVersionFilesRule(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	h := time.Hour
	v := func(id string, created, published time.Time) appVersionInfo {
		return appVersionInfo{ID: id, GroupID: "g", CreatedAt: created, PublishedAt: published}
	}
	// A version published a week ago, replaced an hour ago by one replaced
	// now: all three are kept (the live one, the previous one, and the
	// one that stopped being live an hour ago).
	three := []appVersionInfo{
		v("a", now.Add(-8*24*h), now.Add(-7*24*h)),
		v("b", now.Add(-2*h), now.Add(-h)),
		v("c", now.Add(-10*time.Minute), now),
	}
	// The same 25 hours later: only the live and previous ones.
	oldThree := []appVersionInfo{
		v("a", now.Add(-8*24*h), now.Add(-7*24*h)),
		v("b", now.Add(-26*h), now.Add(-25*h-1*time.Hour)),
		v("c", now.Add(-25*h), now.Add(-25*h)),
	}
	cases := []struct {
		name    string
		vers    []appVersionInfo
		live    string
		wantIDs []string
	}{
		{"one live", []appVersionInfo{v("a", now.Add(-h), now)}, "a", []string{"a"}},
		{"two", []appVersionInfo{v("a", now.Add(-2*h), now.Add(-h)), v("b", now.Add(-10*time.Minute), now)}, "b", []string{"a", "b"}},
		{"week-old replaced an hour ago, replaced now", three, "c", []string{"a", "b", "c"}},
		{"same 25 hours later", oldThree, "c", []string{"b", "c"}},
		{"rollback: rolled-back-from is the previous one", []appVersionInfo{
			v("a", now.Add(-3*h), now.Add(-3*h)), v("b", now.Add(-2*h), now.Add(-2*h)),
			v("c", now.Add(-h), now.Add(-h)),
		}, "a", []string{"a", "b", "c"}},
		{"five publishes in one day", []appVersionInfo{
			v("a", now.Add(-5*h), now.Add(-5*h)), v("b", now.Add(-4*h), now.Add(-4*h)),
			v("c", now.Add(-3*h), now.Add(-3*h)), v("d", now.Add(-2*h), now.Add(-2*h)),
			v("e", now.Add(-h), now.Add(-h)),
		}, "e", []string{"a", "b", "c", "d", "e"}},
		{"unpublished 23 hours old", []appVersionInfo{v("a", now.Add(-23*h), time.Time{})}, "", []string{"a"}},
		{"unpublished 25 hours old", []appVersionInfo{v("a", now.Add(-25*h), time.Time{})}, "", []string{}},
		{"no live pointer", []appVersionInfo{
			v("a", now.Add(-3*h), now.Add(-3*h)), v("b", now.Add(-2*h), now.Add(-2*h)),
			v("c", now.Add(-h), now.Add(-h)),
		}, "", []string{"b", "c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keepVersionFiles(tc.vers, tc.live, now)
			var ids []string
			for id := range got {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			want := append([]string(nil), tc.wantIDs...)
			sort.Strings(want)
			if strings.Join(ids, ",") != strings.Join(want, ",") {
				t.Errorf("keepVersionFiles = %v, want %v", ids, want)
			}
		})
	}
}

func newCleanupRig(t *testing.T, versions []appVersionInfo, live map[string]string, fileRows map[string][]appFileRow) (*appPublisher, *publishDB, *cleanupStore, string) {
	t.Helper()
	contents := map[string]string{}
	for _, rows := range fileRows {
		for _, r := range rows {
			contents[r.StorageKey] = "bytes"
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := contents[r.URL.Query().Get("key")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	store := &cleanupStore{keys: contents, server: srv}
	db := &publishDB{versions: versions, liveByGroup: live, fileRows: fileRows}
	liveApps := &liveApps{}
	appsDir := t.TempDir()
	p := &appPublisher{db: db, store: store, appsDir: appsDir, live: liveApps, log: slog.Default()}
	return p, db, store, appsDir
}

func TestAppCleanupTwoGroups(t *testing.T) {
	now := time.Now()
	v := func(id, gid, label string, pub time.Time) appVersionInfo {
		return appVersionInfo{ID: id, GroupID: gid, Label: label, CreatedAt: pub.Add(-time.Hour), PublishedAt: pub}
	}
	versions := []appVersionInfo{
		v("g1-live", "g1", "live", now),
		v("g1-prev", "g1", "prev", now.Add(-30*time.Hour)),
		v("g1-old", "g1", "old", now.Add(-49*time.Hour)),
		v("g2-live", "g2", "live2", now),
		v("g2-prev", "g2", "prev2", now.Add(-30*time.Hour)),
		v("g2-old", "g2", "old2", now.Add(-49*time.Hour)),
	}
	fileRows := map[string][]appFileRow{
		"g1-old":  {{ID: "f1", StorageKey: "apps/g1-old/index.html"}},
		"g2-old":  {{ID: "f2", StorageKey: "apps/g2-old/index.html"}},
		"g1-live": {{ID: "f3", StorageKey: "apps/g1-live/index.html"}},
	}
	p, db, store, appsDir := newCleanupRig(t, versions, map[string]string{"g1": "g1-live", "g2": "g2-live"}, fileRows)
	for _, id := range []string{"g1-old", "g2-old", "g1-live"} {
		if err := os.MkdirAll(filepath.Join(appsDir, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.cleanup(context.Background())
	for _, k := range []string{"apps/g1-old/index.html", "apps/g2-old/index.html"} {
		if _, ok := store.keys[k]; ok {
			t.Errorf("object %s still present", k)
		}
	}
	if _, ok := store.keys["apps/g1-live/index.html"]; !ok {
		t.Error("live version's object was deleted")
	}
	for _, id := range []string{"g1-old", "g2-old"} {
		if _, err := os.Stat(filepath.Join(appsDir, id)); !os.IsNotExist(err) {
			t.Errorf("directory %s still present (err %v)", id, err)
		}
		if len(db.fileRows[id]) != 0 {
			t.Errorf("file rows of %s still present: %v", id, db.fileRows[id])
		}
	}
	if len(db.fileRows["g1-live"]) != 1 {
		t.Errorf("live version's file rows were deleted: %v", db.fileRows["g1-live"])
	}
	if len(db.versions) != 6 {
		t.Errorf("version rows changed: %d", len(db.versions))
	}
	audits := 0
	for i, sql := range db.stmts {
		if strings.Contains(sql, "INTO auditevents") && len(db.args[i]) > 3 && db.args[i][3] == "app.cleanup" {
			audits++
		}
	}
	if audits != 2 {
		t.Errorf("cleanup audit rows = %d, want 2 (one per cleaned version)", audits)
	}
}

func TestAppCleanupStorageRefusesOne(t *testing.T) {
	now := time.Now()
	v := func(id string, pub time.Time) appVersionInfo {
		return appVersionInfo{ID: id, GroupID: "g1", CreatedAt: now.Add(-48 * time.Hour), PublishedAt: pub}
	}
	versions := []appVersionInfo{v("live", now), v("prev", now.Add(-30*time.Hour)), v("old1", now.Add(-49*time.Hour)), v("old2", now.Add(-49*time.Hour))}
	fileRows := map[string][]appFileRow{
		"old1": {{ID: "f1", StorageKey: "apps/old1/index.html"}},
		"old2": {{ID: "f2", StorageKey: "apps/old2/index.html"}},
	}
	p, db, store, appsDir := newCleanupRig(t, versions, map[string]string{"g1": "live"}, fileRows)
	store.refuse = map[string]bool{"apps/old1/index.html": true}
	for _, id := range []string{"old1", "old2"} {
		if err := os.MkdirAll(filepath.Join(appsDir, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.cleanup(context.Background())
	if len(db.fileRows["old1"]) != 1 {
		t.Errorf("refused version's row was deleted: %v", db.fileRows["old1"])
	}
	if len(db.fileRows["old2"]) != 0 {
		t.Errorf("other version was not cleaned: %v", db.fileRows["old2"])
	}
	if _, err := os.Stat(filepath.Join(appsDir, "old1")); !os.IsNotExist(err) {
		t.Errorf("refused version's directory still present (err %v)", err)
	}
	store.refuse = nil
	p.cleanup(context.Background())
	if len(db.fileRows["old1"]) != 0 {
		t.Errorf("second run did not finish the refused version: %v", db.fileRows["old1"])
	}
}

func TestAppCleanupLookupFailureDeletesNothing(t *testing.T) {
	now := time.Now()
	v := appVersionInfo{ID: "old", GroupID: "g1", CreatedAt: now.Add(-48 * time.Hour), PublishedAt: now.Add(-49 * time.Hour)}
	fileRows := map[string][]appFileRow{"old": {{ID: "f1", StorageKey: "apps/old/index.html"}}}
	p, db, store, _ := newCleanupRig(t, []appVersionInfo{v}, map[string]string{"g1": "live"}, fileRows)
	db.failVersions = true
	p.cleanup(context.Background())
	if len(store.deleted) != 0 || len(db.fileRows["old"]) != 1 {
		t.Errorf("version lookup failure deleted something: deleted=%v rows=%v", store.deleted, db.fileRows["old"])
	}
	db.failVersions = false
	db.failLive = true
	p.cleanup(context.Background())
	if len(store.deleted) != 0 || len(db.fileRows["old"]) != 1 {
		t.Errorf("live pointer failure deleted something: deleted=%v rows=%v", store.deleted, db.fileRows["old"])
	}
}

func TestAppCleanupDiskPreservesNonIDsFreshAndServed(t *testing.T) {
	appsDir := t.TempDir()
	live := &liveApps{}
	served := filepath.Join(appsDir, "served")
	if err := os.MkdirAll(served, 0o755); err != nil {
		t.Fatal(err)
	}
	live.Set(served)
	nonID := filepath.Join(appsDir, "README.txt")
	if err := os.WriteFile(nonID, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(appsDir, ".publish-fresh")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPub := filepath.Join(appsDir, ".publish-old")
	if err := os.MkdirAll(oldPub, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	_ = os.Chtimes(oldPub, old, old)
	aside := filepath.Join(appsDir, "v-1.aside-123")
	if err := os.MkdirAll(aside, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(aside, old, old)
	nonKept := map[string]bool{"served": true, "v-1": true}
	cleanupAppDisk(appsDir, nonKept, live, time.Now())
	for _, name := range []string{"README.txt", ".publish-fresh", "served"} {
		if _, err := os.Stat(filepath.Join(appsDir, name)); err != nil {
			t.Errorf("%s was removed, want it left alone", name)
		}
	}
	for _, name := range []string{".publish-old", "v-1.aside-123"} {
		if _, err := os.Stat(filepath.Join(appsDir, name)); !os.IsNotExist(err) {
			t.Errorf("%s still present, want it removed", name)
		}
	}
}

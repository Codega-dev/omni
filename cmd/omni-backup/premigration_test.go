package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeStore is a blobStore double: uploads land in memory, List
// synthesizes File entries, failures injectable per operation.
type fakeStore struct {
	objects   map[string][]byte
	uploadErr error
	listErr   error
	listFiles []File
	deleted   []string
	uploaded  []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: map[string][]byte{}}
}

func (f *fakeStore) Upload(key string, data []byte) error {
	if f.uploadErr != nil {
		return f.uploadErr
	}
	f.objects[key] = append([]byte(nil), data...)
	f.uploaded = append(f.uploaded, key)
	return nil
}

func (f *fakeStore) Download(key string) ([]byte, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("not found: %s", key)
	}
	return data, nil
}

func (f *fakeStore) List(prefix string) ([]File, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []File
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, File{FileName: k, UploadTimestamp: time.Now().UnixMilli()})
		}
	}
	for _, f := range f.listFiles {
		if strings.HasPrefix(f.FileName, prefix) {
			out = append(out, f)
		}
	}
	return out, nil
}

func (f *fakeStore) DeleteFile(fileID, fileName string) error {
	f.deleted = append(f.deleted, fileName)
	delete(f.objects, fileName)
	return nil
}

func (f *fakeStore) LatestFile(prefix string) (*File, error) {
	files, err := f.List(prefix)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	return &files[0], nil
}

func withFakeDump(t *testing.T, data []byte, err error) {
	t.Helper()
	old := dumpDBFunc
	dumpDBFunc = func() ([]byte, error) { return data, err }
	t.Cleanup(func() { dumpDBFunc = old })
}

func testState() *localState {
	return &localState{
		LastBackupAt:  map[string]string{},
		PathMtimes:    map[string]string{},
		AuditArchived: map[string]string{},
	}
}

func TestPreMigrationBackup_UploadsNewDump(t *testing.T) {
	withFakeDump(t, []byte("dump-bytes"), nil)
	store := newFakeStore()
	st := testState()

	rec, uploaded, err := preMigrationBackup(store, st, time.Now())
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if !uploaded {
		t.Error("first backup must upload")
	}
	if !strings.HasPrefix(rec.Key, "backups/db/pre-migration/") && !strings.Contains(rec.Key, "pre-migration") {
		t.Errorf("key %q is outside the pre-migration prefix", rec.Key)
	}
	if rec.Hash == "" || rec.At == "" {
		t.Errorf("record incomplete: %+v", rec)
	}
	if st.PreMigration == nil || st.PreMigration.Key != rec.Key {
		t.Errorf("state not updated: %+v", st.PreMigration)
	}
	if len(store.uploaded) != 1 {
		t.Errorf("uploads = %d, want 1", len(store.uploaded))
	}
}

func TestPreMigrationBackup_ReusesIdenticalDump(t *testing.T) {
	withFakeDump(t, []byte("same-bytes"), nil)
	store := newFakeStore()
	st := testState()
	first, _, err := preMigrationBackup(store, st, time.Now())
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, uploaded, err := preMigrationBackup(store, st, time.Now())
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if uploaded {
		t.Error("identical dump must not re-upload")
	}
	if second.Key != first.Key {
		t.Errorf("reuse key = %q, want %q", second.Key, first.Key)
	}
	if second.Hash != first.Hash {
		t.Errorf("reuse hash changed: %q vs %q", second.Hash, first.Hash)
	}
	if len(store.uploaded) != 1 {
		t.Errorf("uploads = %d, want exactly 1 across both calls", len(store.uploaded))
	}
}

func TestPreMigrationBackup_DumpFailure(t *testing.T) {
	withFakeDump(t, nil, fmt.Errorf("pg_dump: connection refused"))
	store := newFakeStore()
	st := testState()
	if _, _, err := preMigrationBackup(store, st, time.Now()); err == nil {
		t.Fatal("dump failure must error")
	}
	if st.PreMigration != nil {
		t.Error("failed backup must not touch state")
	}
}

func TestPreMigrationBackup_UploadFailure(t *testing.T) {
	withFakeDump(t, []byte("bytes"), nil)
	store := newFakeStore()
	store.uploadErr = fmt.Errorf("b2: 503")
	st := testState()
	if _, _, err := preMigrationBackup(store, st, time.Now()); err == nil {
		t.Fatal("upload failure must error")
	}
	if st.PreMigration != nil {
		t.Error("failed upload must not record state")
	}
}

func TestPrunePreMigration_KeepsRecentDropsOld(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	store := newFakeStore()
	now := time.Now()
	old := File{FileName: "backups/db/pre-migration/2020-01-01T0000.dump", UploadTimestamp: now.Add(-400 * 24 * time.Hour).UnixMilli()}
	keep := File{FileName: "backups/db/pre-migration/recent.dump", UploadTimestamp: now.Add(-time.Hour).UnixMilli()}
	undated := File{FileName: "backups/db/pre-migration/undated.dump", UploadTimestamp: 0}
	store.listFiles = []File{old, keep, undated}

	prunePreMigration(store, now)

	for _, d := range store.deleted {
		if d == keep.FileName {
			t.Errorf("recent backup pruned: %s", d)
		}
		if d == undated.FileName {
			t.Errorf("undated backup pruned (never delete what we cannot date): %s", d)
		}
	}
	found := false
	for _, d := range store.deleted {
		if d == old.FileName {
			found = true
		}
	}
	if !found {
		t.Errorf("expired backup survived: %v", store.deleted)
	}
}

func TestSaveState_RoundTripsPreMigration(t *testing.T) {
	dir := t.TempDir()
	cfg.StateFile = filepath.Join(dir, "state.json")
	t.Cleanup(func() { cfg.StateFile = "/var/lib/omni-backup/state.json" })

	st := testState()
	st.PreMigration = &PreMigrationRecord{Key: "k", Hash: "h", At: "2026-09-23T00:00:00Z"}
	if err := saveState(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(cfg.StateFile)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var back localState
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if back.PreMigration == nil || *back.PreMigration != *st.PreMigration {
		t.Errorf("round trip = %+v, want %+v", back.PreMigration, st.PreMigration)
	}
	info, err := os.Stat(cfg.StateFile)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Permission bits are emulated on Windows (every writable file
	// stats 0666), so the mode assertion only runs where modes
	// are real. 0644 lets omni-app read state.json through the
	// 0750 root:omni-app parent dir for /health/backup.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0644 {
		t.Errorf("state mode = %o, want 644 (omni-app readable)", info.Mode().Perm())
	}
}

// TestBackupTier_RecordsKeyAndHash: a tier upload records its key
// and hash in state — the exact record the migration fast path
// cites. Without them a fresh tier backup is unusable as cover.
func TestBackupTier_RecordsKeyAndHash(t *testing.T) {
	withFakeDump(t, []byte("tier-bytes"), nil)
	store := newFakeStore()
	st := testState()

	now := time.Now()
	if err := backupTier(store, st, tier{name: "hourly", interval: time.Hour}, []byte("tier-bytes"), now); err != nil {
		t.Fatalf("tier: %v", err)
	}
	key := st.LastBackupKey["hourly"]
	if key == "" || !strings.Contains(key, "/db/hourly/") {
		t.Errorf("tier key = %q, want the uploaded db/hourly object", key)
	}
	if st.LastBackupHash["hourly"] == "" {
		t.Error("tier hash not recorded")
	}
	if _, ok := store.objects[key]; !ok {
		t.Errorf("recorded key %q is not the uploaded object", key)
	}
}

// TestBackupEndpoint_TriggerAndHealth exercises the unix-socket
// HTTP surface against a fake store: POST /backup returns the
// covering record, GET on the trigger path rejects, /health
// reports state.
func TestBackupEndpoint_TriggerAndHealth(t *testing.T) {
	withFakeDump(t, []byte("endpoint-bytes"), nil)
	store := newFakeStore()
	st := testState()

	// The trigger records state through the package-global path;
	// point it at scratch so the test never touches the real one.
	dir := t.TempDir()
	cfg.StateFile = filepath.Join(dir, "state.json")
	t.Cleanup(func() { cfg.StateFile = "/var/lib/omni-backup/state.json" })

	// Short socket path directly under os.TempDir: Windows
	// AF_UNIX paths cap near ~108 chars and nested temp dirs
	// exceed it.
	sock := filepath.Join(os.TempDir(),
		fmt.Sprintf("ob-e2e-%d-%d.sock", os.Getpid(), time.Now().UnixNano()%1000000))
	t.Cleanup(func() { _ = os.Remove(sock) })
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	trigger := &backupTrigger{client: store, st: st}
	mux := http.NewServeMux()
	mux.HandleFunc("/backup", trigger.handleBackup)
	mux.HandleFunc("/health", trigger.handleHealth)
	go func() { _ = http.Serve(ln, mux) }()
	t.Cleanup(func() { _ = ln.Close() })

	dial := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dial.DialContext(ctx, "unix", sock)
			},
		},
		Timeout: 5 * time.Second,
	}

	resp, err := client.Post("http://backup/backup", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /backup: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got struct {
		Key      string `json:"key"`
		Hash     string `json:"hash"`
		At       string `json:"at"`
		Uploaded bool   `json:"uploaded"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Key == "" || got.Hash == "" || !got.Uploaded {
		t.Errorf("response = %+v, want key+hash+uploaded", got)
	}
	if st.PreMigration == nil || st.PreMigration.Key != got.Key {
		t.Error("trigger did not record state")
	}

	// Second trigger reuses: no new upload.
	resp2, err := client.Post("http://backup/backup", "application/json", nil)
	if err != nil {
		t.Fatalf("second POST: %v", err)
	}
	defer resp2.Body.Close()
	var got2 struct {
		Uploaded bool `json:"uploaded"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&got2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got2.Uploaded {
		t.Error("second trigger re-uploaded identical bytes")
	}

	// Method guard.
	getResp, err := client.Get("http://backup/backup")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", getResp.StatusCode)
	}

	// Health reflects state.
	health, err := client.Get("http://backup/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	defer health.Body.Close()
	var h struct {
		PreMigration *PreMigrationRecord `json:"preMigration"`
	}
	if err := json.NewDecoder(health.Body).Decode(&h); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if h.PreMigration == nil || h.PreMigration.Key != got.Key {
		t.Errorf("health preMigration = %+v, want key %q", h.PreMigration, got.Key)
	}
}

// A trigger whose migration hung up while it was queued takes no backup.
func TestBackupTriggerSkipsACallerThatLeft(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/backup", nil).WithContext(ctx)
	st := &localState{}
	// A nil store: a dump would reach it and panic, or fail with a 500.
	w := httptest.NewRecorder()
	(&backupTrigger{st: st}).handleBackup(w, r)
	if st.PreMigration != nil || w.Body.Len() != 0 {
		t.Errorf("took a backup for a caller that left: %+v %q", st.PreMigration, w.Body.String())
	}
}

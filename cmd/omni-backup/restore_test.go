package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type restoreStore struct {
	blobStore
	latest  *File
	listErr error
}

func (s restoreStore) LatestFile(string) (*File, error) { return s.latest, s.listErr }
func (s restoreStore) Download(string) ([]byte, error)  { return []byte("dump"), nil }

// The agent checks for a restore at every start, so a restart of a live box
// must never replace its database.
func TestRestoreOnlyIntoAnEmptyDatabase(t *testing.T) {
	// The dump path is the subject: a machine that has pgBackRest must not
	// ask its own database.
	oldExists := pgBackRestExists
	pgBackRestExists = func() bool { return false }
	t.Cleanup(func() { pgBackRestExists = oldExists })
	oldUse, oldRestore := databaseInUseFunc, performRestoreFunc
	t.Cleanup(func() { databaseInUseFunc, performRestoreFunc = oldUse, oldRestore })
	backup := &File{FileName: "db/5min/x.dump", UploadTimestamp: 1 << 40}
	for _, c := range []struct {
		name     string
		inUse    bool
		useErr   error
		store    restoreStore
		restored bool
		wantErr  bool
	}{
		{name: "live database, newer backup", inUse: true, store: restoreStore{latest: backup}},
		{name: "empty database, backup", store: restoreStore{latest: backup}, restored: true},
		{name: "empty database, no backup", store: restoreStore{}},
		{name: "cannot tell", useErr: errors.New("down"), store: restoreStore{latest: backup}, wantErr: true},
		{name: "bucket cannot be listed", store: restoreStore{listErr: errors.New("503")}, wantErr: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			restored := false
			databaseInUseFunc = func() (bool, error) { return c.inUse, c.useErr }
			performRestoreFunc = func([]byte) error { restored = true; return nil }
			err := restoreIfNeeded(c.store, &localState{})
			if restored != c.restored || (err != nil) != c.wantErr {
				t.Errorf("restored=%v err=%v, want restored=%v error=%v", restored, err, c.restored, c.wantErr)
			}
		})
	}
}

// A backed-up file that still exists may be newer than its backup.
func TestRestorePathsKeepsExistingFiles(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	dir := t.TempDir()
	here, gone := filepath.Join(dir, "here"), filepath.Join(dir, "gone")
	cfg.PathsDir = filepath.Join(dir, "paths.d")
	if err := os.MkdirAll(cfg.PathsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for p, v := range map[string]string{here: "new", filepath.Join(cfg.PathsDir, "x.conf"): here + "\n" + gone + "\n"} {
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := restorePaths(restoreStore{}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{here: "new", gone: "dump"} {
		if got, _ := os.ReadFile(p); string(got) != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

package main

import (
	"errors"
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

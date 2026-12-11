package engine

import (
	"context"
	"testing"
	"time"

	"example.com/omni/internal/storage"
)

const gcDSL = `
file Uploads {
  id           uuid       pk
  filename     text
  mime_type    text
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(local)
}
`

// gcStubStorage records deletes so we can assert orphan cleanup.
type gcStubStorage struct {
	storage.Storage
	deletes []string
}

func (g *gcStubStorage) Delete(_ context.Context, key string) error {
	g.deletes = append(g.deletes, key)
	return nil
}

// TestFileGC_DropsStaleUnconfirmedRows verifies a row with
// confirmed_at = NULL older than the TTL is deleted along with its
// storage object; a recent unconfirmed row survives; a confirmed row
// of any age survives.
func TestFileGC_DropsStaleUnconfirmedRows(t *testing.T) {
	s := parseSchema(t, gcDSL)
	now := time.Now().UTC()
	stale := now.Add(-48 * time.Hour)
	recent := now.Add(-1 * time.Hour)
	rows := []map[string]any{
		{"id": "u-old", "storage_key": "_/u-old", "confirmed_at": nil, "uploaded_at": stale},
		{"id": "u-new", "storage_key": "_/u-new", "confirmed_at": nil, "uploaded_at": recent},
		{"id": "u-done", "storage_key": "_/u-done", "confirmed_at": now, "uploaded_at": stale},
	}
	src := &stubSource{rows: map[string][]map[string]any{"Uploads": rows}}
	store := &gcStubStorage{}
	gc := &FileGC{
		Schema:    s,
		DS:        src,
		Storages:  FileStorages{"Uploads": {"local": store}},
		UploadTTL: 24 * time.Hour,
	}
	removed, err := gc.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if len(store.deletes) != 1 || store.deletes[0] != "_/u-old" {
		t.Errorf("storage deletes = %v, want [_/u-old]", store.deletes)
	}
}

// TestFileGC_NoFileBlocks confirms sweep is a no-op on a schema with
// no file blocks.
func TestFileGC_NoFileBlocks(t *testing.T) {
	s := parseSchema(t, `
table Things {
  id uuid pk
}
`)
	gc := &FileGC{Schema: s, DS: &stubSource{}, Storages: FileStorages{}}
	removed, err := gc.Sweep(context.Background())
	if err != nil {
		t.Errorf("err: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0", removed)
	}
}

package engine

import (
	"context"
	"fmt"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/storage"
)

// ensure storage is used via pickStorage
var _ = (*storage.LocalStorage)(nil)

// FileGC sweeps orphaned file rows: rows with confirmed_at IS NULL
// older than UploadTTL get their storage objects deleted (best-effort)
// and their rows dropped. Run once per process via a goroutine ticker;
// the existing cron / ratelimit machinery is welcome to host it.
//
// **invariant:** FileGC never deletes a confirmed row. confirmed_at
// being non-NULL is the marker that the upload succeeded — only NULL
// rows older than the TTL are candidates.
type FileGC struct {
	Schema    ir.Schema
	DS        DataSource
	Storages  FileStorages
	UploadTTL time.Duration
}

// Sweep walks every file block in the schema, lists the unconfirmed
// rows older than UploadTTL, deletes their storage objects, and drops
// the rows. Returns the count of rows removed and any error.
func (g *FileGC) Sweep(ctx context.Context) (int, error) {
	if g.UploadTTL <= 0 {
		g.UploadTTL = 24 * time.Hour
	}
	cutoff := time.Now().Add(-g.UploadTTL).UTC()
	removed := 0
	for _, name := range g.Schema.TableNames() {
		t := g.Schema.Tables[name]
		if t.File == nil {
			continue
		}
		inner := g.Storages[t.Name]
		n, err := g.sweepOne(ctx, t, inner, cutoff)
		removed += n
		if err != nil {
			return removed, fmt.Errorf("file GC %s: %w", t.Name, err)
		}
	}
	return removed, nil
}

// sweepOne handles one file table. Builds an explicit Predicate so we
// don't depend on whichever filter operator surface graphql exposes;
// the SQL builder treats Predicate as the canonical filter source.
func (g *FileGC) sweepOne(ctx context.Context, t ir.TableDef, inner map[string]storage.Storage, cutoff time.Time) (int, error) {
	rows, err := g.DS.List(ctx, t, AllColumns(t), ListOptions{
		Predicate: &Predicate{
			Op: OpAnd,
			Sub: []Predicate{
				{Op: OpIsNull, Column: "confirmed_at", Value: true},
				{Op: OpLt, Column: "uploaded_at", Value: cutoff},
			},
		},
	})
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, row := range rows {
		id := fmt.Sprint(row["id"])
		storageKey, _ := row["storage_key"].(string)
		if inner != nil && storageKey != "" {
			// Dispatch to the right backend using the row's kind column (multi-storage
			// blocks) or the only adapter (single-storage blocks).
			kind, _ := row["kind"].(string)
			store, _ := pickStorage(inner, t.File.Storages, kind)
			if store != nil {
				// Best-effort: if the object doesn't exist, that's fine —
				// we still want to drop the row.
				_ = store.Delete(ctx, storageKey)
			}
		}
		if err := g.DS.Delete(ctx, t, id); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// Run drives Sweep on a ticker until ctx is cancelled. Intended to be
// launched as a goroutine at server start.
func (g *FileGC) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = g.Sweep(ctx)
		}
	}
}

package source

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"sync"
	"time"
)

// Indexer is the side of the search plugin a sync needs: what is currently
// indexed for a source, how to index one document, and how to drop one.
//
// Splitting it out this way keeps the diff-and-prune logic testable without a
// database, an embedder, or a vector store.
type Indexer interface {
	// IndexedState returns docID → the source Version recorded when that
	// document was last indexed. A document indexed through the push handler
	// has an empty version, which forces a re-read on the next sweep.
	IndexedState(ctx context.Context, sourceID string) (map[string]string, error)

	// IndexDoc indexes (or re-indexes) one document.
	IndexDoc(ctx context.Context, doc Doc) error

	// DeleteDoc removes one document from the index.
	DeleteDoc(ctx context.Context, sourceID, docID string) error
}

// Doc is one document handed to the Indexer.
type Doc struct {
	SourceID   string
	DocID      string
	SourceType string
	Version    string
	Context    string // context description prepended to every chunk
	Content    []byte
	Principals []string // document principals; nil = inherits the source's visibility
	ModTime    time.Time
}

// Result reports what one sync did.
type Result struct {
	Listed    int      `json:"listed"`
	Indexed   int      `json:"indexed"`
	Unchanged int      `json:"unchanged"`
	Pruned    int      `json:"pruned"`
	Failed    int      `json:"failed"`
	Errors    []string `json:"errors,omitempty"`
}

// maxReportedErrors bounds the error list returned to a caller; the rest are
// counted in Failed and logged.
const maxReportedErrors = 10

// syncWorkers is how many documents one sweep processes concurrently:
// configured (the SEARCH_SYNC_WORKERS ini key, via Manager.Workers) when
// positive, else a default capped well below NumCPU because each in-flight
// document is itself a batched ONNX inference that ORT parallelises
// internally — worker-level concurrency exists to overlap slow reads (a
// /mnt/c folder source pays 9P latency per file) with embedding, not to
// oversubscribe every core with competing inferences.
func syncWorkers(configured int) int {
	if configured > 0 {
		return configured
	}
	return min(8, max(1, runtime.NumCPU()))
}

// Sync brings the index in line with what the driver currently lists.
//
// Three things fall out of the driver owning the listing, and none of them are
// expressible in a push protocol: an item whose Version is unchanged is never
// read, an item that vanished is pruned, and the whole pass is restartable
// because it derives everything from the current listing rather than from a
// journal of what somebody sent.
//
// Changed documents are read and indexed by a bounded worker pool
// (syncWorkers); the Driver and Indexer must therefore tolerate concurrent
// Read/IndexDoc/DeleteDoc calls — the real implementations do (pooled
// Postgres, an embedder whose invariant declares concurrent
// Embed safe). Unchanged-detection and the final prune stay serial.
func Sync(ctx context.Context, spec Spec, driver Driver, idx Indexer) (Result, error) {
	return syncWith(ctx, spec, driver, idx, 0)
}

// syncWith is Sync with an explicit worker count (0 = the default).
func syncWith(ctx context.Context, spec Spec, driver Driver, idx Indexer, workers int) (Result, error) {
	var res Result

	items, err := driver.List(ctx)
	if err != nil {
		return res, err
	}
	res.Listed = len(items)

	known, err := idx.IndexedState(ctx, spec.ID)
	if err != nil {
		return res, fmt.Errorf("source %q: read index state: %w", spec.ID, err)
	}

	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.ID] = true
	}

	// The scheduling loop is the sole writer of res.Unchanged; workers mutate
	// the other counters only through record. known is read-only from here on.
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	record := func(f func(*Result)) {
		mu.Lock()
		defer mu.Unlock()
		f(&res)
	}
	sem := make(chan struct{}, syncWorkers(workers))

	for _, item := range items {
		if ctx.Err() != nil {
			break
		}

		// An unchanged item costs one map lookup — no read, no parse, no embed.
		if prev, ok := known[item.ID]; ok && item.Version != "" && prev == item.Version {
			res.Unchanged++
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(item Item) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}

			_, indexedBefore := known[item.ID]
			outcome, err := syncItem(ctx, spec, driver, idx, item, indexedBefore)
			if err != nil {
				record(func(r *Result) { r.recordError(spec.ID, item.ID, err) })
				return
			}
			switch outcome {
			case outcomeIndexed:
				record(func(r *Result) { r.Indexed++ })
			case outcomePruned:
				record(func(r *Result) { r.Pruned++ })
			}
		}(item)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// Prune: anything the index holds for this source that the driver no
	// longer lists is gone at the origin.
	for docID := range known {
		if seen[docID] {
			continue
		}
		if err := idx.DeleteDoc(ctx, spec.ID, docID); err != nil {
			res.recordError(spec.ID, docID, err)
			continue
		}
		res.Pruned++
	}

	return res, nil
}

// itemOutcome is what syncItem did to one document.
type itemOutcome int

const (
	outcomeNothing itemOutcome = iota // no content, and nothing was indexed to drop
	outcomeIndexed
	outcomePruned
)

// syncItem reads one item and indexes it, or drops its stale copy when it now
// has no content. It is the per-item body of a sweep and of an event-driven
// single-item sync, so both treat a document identically. indexed says whether
// the index already holds the document.
func syncItem(ctx context.Context, spec Spec, driver Driver, idx Indexer, item Item, indexed bool) (itemOutcome, error) {
	content, err := driver.Read(ctx, item.ID)
	if err != nil {
		return outcomeNothing, err
	}
	if len(content) == 0 {
		// A file truncated to nothing still has chunks in the index from
		// when it had content. Listing it is not enough to keep those
		// honest, so drop it and let a later refill re-index it.
		if indexed {
			if err := idx.DeleteDoc(ctx, spec.ID, item.ID); err != nil {
				return outcomeNothing, err
			}
			return outcomePruned, nil
		}
		return outcomeNothing, nil
	}
	if err := idx.IndexDoc(ctx, Doc{
		SourceID:   spec.ID,
		DocID:      item.ID,
		SourceType: item.Type,
		Version:    item.Version,
		Context:    spec.ID + " " + item.ID,
		Content:    content,
		Principals: item.Principals,
		ModTime:    item.ModTime,
	}); err != nil {
		return outcomeNothing, err
	}
	return outcomeIndexed, nil
}

func (r *Result) recordError(sourceID, docID string, err error) {
	r.Failed++
	log.Printf("search: source %s: %s: %v", sourceID, docID, err)
	if len(r.Errors) < maxReportedErrors {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", docID, err))
	}
}

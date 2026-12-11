package source

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
)

// fakeDriver is an in-memory Driver whose listing the test controls. Sync
// reads concurrently, so the mutable record of reads is mutex-guarded.
type fakeDriver struct {
	items map[string]string // id → content
	vers  map[string]string // id → version ("" = no token)
	fail  map[string]bool   // ids whose Read fails

	mu    sync.Mutex
	reads []string // ids actually read
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{
		items: map[string]string{},
		vers:  map[string]string{},
		fail:  map[string]bool{},
	}
}

func (f *fakeDriver) put(id, content, version string) {
	f.items[id] = content
	f.vers[id] = version
}

func (f *fakeDriver) List(context.Context) ([]Item, error) {
	var out []Item
	for id := range f.items {
		out = append(out, Item{ID: id, Version: f.vers[id], Type: "markdown"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeDriver) Read(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	f.reads = append(f.reads, id)
	f.mu.Unlock()
	if f.fail[id] {
		return nil, errors.New("boom")
	}
	c, ok := f.items[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return []byte(c), nil
}

func (f *fakeDriver) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reads)
}

// fakeIndexer records what a sync did to the index; IndexDoc/DeleteDoc arrive
// concurrently, mirroring the contract the real indexer satisfies.
type fakeIndexer struct {
	mu      sync.Mutex
	state   map[string]string // docID → version
	indexed []string
	deleted []string
}

func newFakeIndexer() *fakeIndexer {
	return &fakeIndexer{state: map[string]string{}}
}

func (f *fakeIndexer) IndexedState(context.Context, string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.state {
		out[k] = v
	}
	return out, nil
}

func (f *fakeIndexer) IndexDoc(_ context.Context, doc Doc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.indexed = append(f.indexed, doc.DocID)
	f.state[doc.DocID] = doc.Version
	return nil
}

func (f *fakeIndexer) DeleteDoc(_ context.Context, _, docID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, docID)
	delete(f.state, docID)
	return nil
}

func spec() Spec {
	return Spec{ID: "s", Driver: DriverFolder, Location: map[string]string{"path": "."}}.WithDefaults()
}

func TestSyncIndexesEverythingOnFirstPass(t *testing.T) {
	d := newFakeDriver()
	d.put("a.md", "alpha", "v1")
	d.put("b.md", "beta", "v1")
	idx := newFakeIndexer()

	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != 2 || res.Indexed != 2 || res.Unchanged != 0 || res.Pruned != 0 {
		t.Fatalf("got %+v, want 2 listed / 2 indexed", res)
	}
}

// The version token exists so an unchanged file is never read. If this
// regresses, every sweep re-downloads the whole corpus and the "incremental"
// claim is empty.
func TestSyncSkipsUnchangedWithoutReading(t *testing.T) {
	d := newFakeDriver()
	d.put("a.md", "alpha", "v1")
	d.put("b.md", "beta", "v1")
	idx := newFakeIndexer()

	if _, err := Sync(context.Background(), spec(), d, idx); err != nil {
		t.Fatal(err)
	}
	d.reads = nil

	d.put("b.md", "beta rewritten", "v2")
	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Unchanged != 1 || res.Indexed != 1 {
		t.Fatalf("got %+v, want 1 unchanged / 1 indexed", res)
	}
	if len(d.reads) != 1 || d.reads[0] != "b.md" {
		t.Fatalf("read %v, want only b.md", d.reads)
	}
}

// An empty version token means the driver can't prove the content is stable,
// so the syncer must re-read rather than assume.
func TestSyncAlwaysReadsWhenDriverOffersNoVersion(t *testing.T) {
	d := newFakeDriver()
	d.put("a.md", "alpha", "")
	idx := newFakeIndexer()

	if _, err := Sync(context.Background(), spec(), d, idx); err != nil {
		t.Fatal(err)
	}
	d.reads = nil
	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Unchanged != 0 || len(d.reads) != 1 {
		t.Fatalf("got %+v, reads %v — want a re-read", res, d.reads)
	}
}

// The whole point of the pull model: a document the driver stops listing gets
// removed. A push producer cannot express this.
func TestSyncPrunesVanishedDocuments(t *testing.T) {
	d := newFakeDriver()
	d.put("a.md", "alpha", "v1")
	d.put("gone.md", "bye", "v1")
	idx := newFakeIndexer()

	if _, err := Sync(context.Background(), spec(), d, idx); err != nil {
		t.Fatal(err)
	}

	delete(d.items, "gone.md")
	delete(d.vers, "gone.md")
	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pruned != 1 {
		t.Fatalf("got %+v, want 1 pruned", res)
	}
	if len(idx.deleted) != 1 || idx.deleted[0] != "gone.md" {
		t.Fatalf("deleted %v, want [gone.md]", idx.deleted)
	}
	if _, still := idx.state["gone.md"]; still {
		t.Fatal("gone.md survived the prune")
	}
}

// One unreadable file must not abort the sweep or take the rest of the corpus
// down with it — in particular it must not look like a deletion.
func TestSyncIsolatesReadFailures(t *testing.T) {
	d := newFakeDriver()
	d.put("ok.md", "fine", "v1")
	d.put("bad.md", "x", "v1")
	d.fail["bad.md"] = true
	idx := newFakeIndexer()

	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Indexed != 1 || res.Failed != 1 {
		t.Fatalf("got %+v, want 1 indexed / 1 failed", res)
	}
	if len(idx.deleted) != 0 {
		t.Fatalf("a failed read deleted %v", idx.deleted)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("errors %v, want one reported", res.Errors)
	}
}

// The worker pool must not change what a sweep does — only when. A corpus
// bigger than the pool syncs completely, with every counter adding up, and a
// second pass reads nothing.
func TestSyncParallelPassIsComplete(t *testing.T) {
	d := newFakeDriver()
	for i := 0; i < 60; i++ {
		d.put(fmt.Sprintf("f%02d.md", i), fmt.Sprintf("content %d", i), "v1")
	}
	d.fail["f07.md"] = true
	idx := newFakeIndexer()

	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != 60 || res.Indexed != 59 || res.Failed != 1 || res.Unchanged != 0 {
		t.Fatalf("got %+v, want 60 listed / 59 indexed / 1 failed", res)
	}
	d.mu.Lock()
	d.reads = nil
	d.mu.Unlock()
	res, err = Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	// The failed read has no recorded state, so only it is re-read.
	if res.Unchanged != 59 || d.readCount() != 1 {
		t.Fatalf("second pass %+v with %d reads, want 59 unchanged / 1 read", res, d.readCount())
	}
}

func TestSyncWorkersConfigured(t *testing.T) {
	t.Setenv("SEARCH_SYNC_WORKERS", "5") // the environment is never consulted
	if got := syncWorkers(3); got != 3 {
		t.Fatalf("syncWorkers=%d, want the configured 3", got)
	}
	for _, unset := range []int{0, -1} {
		if got := syncWorkers(unset); got < 1 || got > 8 {
			t.Fatalf("syncWorkers(%d)=%d, want the default in [1,8]", unset, got)
		}
	}
}

// A document pushed through search.index has no version token. It must not be
// mistaken for a source document and pruned on the next sweep... but a source
// that genuinely no longer lists it must still be able to remove it. The rule
// is listing-based, so a push into a source's repo is adopted by that source.
func TestSyncAdoptsPushedDocumentWithEmptyVersion(t *testing.T) {
	d := newFakeDriver()
	d.put("a.md", "alpha", "v1")
	idx := newFakeIndexer()
	idx.state["a.md"] = "" // pushed earlier, no token

	res, err := Sync(context.Background(), spec(), d, idx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Indexed != 1 || res.Pruned != 0 {
		t.Fatalf("got %+v, want it re-indexed rather than pruned", res)
	}
	if idx.state["a.md"] != "v1" {
		t.Fatalf("version %q, want v1 recorded", idx.state["a.md"])
	}
}

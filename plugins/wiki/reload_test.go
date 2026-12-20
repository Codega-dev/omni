package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
)

// fakeSource is a ContentSource backed by in-memory path→content that counts
// Read calls (so tests can assert reload only downloads changed files) and
// records writes with their draft, simulating a fork when writing off the
// default worktree.
type fakeSource struct {
	mu     sync.Mutex
	files  map[string]fakeFile // path → content + version
	reads  int
	writes []fakeWrite
	drafts map[string]backend.Draft
	// denyWrite makes Write report ErrNotSupported, simulating the
	// read-only server backend.
	denyWrite bool
	// head is the commit Head reports ("head0" when empty); commits counts
	// Commit calls that landed.
	head    string
	commits int
	// blobs remembers every content ever stored, by blob id, for ReadVersion.
	blobs map[string]string
}

type fakeFile struct {
	content string
	version string
}

type fakeWrite struct {
	worktree string
	path     string
	message  string
}

func (f *fakeSource) List(context.Context) ([]backend.FileMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []backend.FileMeta
	for p, file := range f.files {
		out = append(out, backend.FileMeta{Path: p, Version: file.version})
	}
	return out, nil
}

func (f *fakeSource) Read(_ context.Context, path string) ([]byte, error) {
	f.mu.Lock()
	f.reads++
	file, ok := f.files[path]
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("fake: no file at %q", path)
	}
	return []byte(file.content), nil
}

func (f *fakeSource) Write(_ context.Context, worktree, path string, content []byte, message string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyWrite {
		return "", backend.ErrNotSupported
	}
	if f.files == nil {
		f.files = map[string]fakeFile{}
	}
	sum := sha256.Sum256(content)
	f.files[path] = fakeFile{content: string(content), version: fmt.Sprintf("%x", sum)}
	f.writes = append(f.writes, fakeWrite{worktree: worktree, path: path, message: message})
	// Simulate the git fork: a write off the default worktree opens a draft.
	if worktree == "" {
		return "wt-fork", nil
	}
	return worktree, nil
}

func (f *fakeSource) Head(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head == "" {
		return "head0", nil
	}
	return f.head, nil
}

func (f *fakeSource) ReadVersion(_ context.Context, version string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.blobs[version]; ok {
		return []byte(c), nil
	}
	for _, file := range f.files {
		if backend.BlobVersion([]byte(file.content)) == version {
			return []byte(file.content), nil
		}
	}
	return nil, fmt.Errorf("fake: no blob %q", version)
}

// remember stores content's blob for later ReadVersion calls. Callers hold mu.
func (f *fakeSource) remember(content string) {
	if f.blobs == nil {
		f.blobs = map[string]string{}
	}
	f.blobs[backend.BlobVersion([]byte(content))] = content
}

// Commit applies the ops to the one shared file set (this fake has no
// worktrees): stale bases and a moved head answer as statuses, nothing is
// written then, and each write is recorded like Write does.
func (f *fakeSource) Commit(_ context.Context, req backend.CommitRequest) (backend.CommitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyWrite {
		return backend.CommitResult{}, backend.ErrNotSupported
	}
	id := req.Worktree
	if id == "" {
		id = "wt-fork"
	}
	head := f.head
	if head == "" {
		head = "head0"
	}
	if req.ExpectHead != "" && req.ExpectHead != head {
		return backend.CommitResult{Status: backend.StatusMoved, Worktree: id, Head: head}, nil
	}
	current := func(path string) string {
		if file, ok := f.files[path]; ok {
			return backend.BlobVersion([]byte(file.content))
		}
		return ""
	}
	var stale []backend.StaleFile
	for _, op := range req.Ops {
		if op.Base != nil && *op.Base != current(op.Path) {
			stale = append(stale, backend.StaleFile{Path: op.Path, Base: *op.Base, Current: current(op.Path)})
		}
	}
	if len(stale) > 0 {
		return backend.CommitResult{Status: backend.StatusStale, Worktree: id, Head: head, Stale: stale}, nil
	}
	if f.files == nil {
		f.files = map[string]fakeFile{}
	}
	versions := map[string]string{}
	for _, op := range req.Ops {
		switch op.Op {
		case backend.OpWrite:
			f.remember(string(op.Content))
			sum := sha256.Sum256(op.Content)
			f.files[op.Path] = fakeFile{content: string(op.Content), version: fmt.Sprintf("%x", sum)}
			f.writes = append(f.writes, fakeWrite{worktree: req.Worktree, path: op.Path, message: req.Message})
			versions[op.Path] = backend.BlobVersion(op.Content)
		case backend.OpRemove:
			delete(f.files, op.Path)
			versions[op.Path] = ""
		}
	}
	f.commits++
	return backend.CommitResult{
		Status: backend.StatusCommitted, Worktree: id, Commit: fmt.Sprintf("c%d", f.commits),
		Created: req.Worktree == "", Pushed: true, Versions: versions,
	}, nil
}

func (f *fakeSource) Delete(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, path)
	return nil
}

func (f *fakeSource) ListDrafts(context.Context) ([]backend.Draft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []backend.Draft
	for _, d := range f.drafts {
		out = append(out, d)
	}
	return out, nil
}

func (f *fakeSource) CreateDraft(_ context.Context, name string) (backend.Draft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.drafts == nil {
		f.drafts = map[string]backend.Draft{}
	}
	d := backend.Draft{ID: "wt-" + name, Name: name}
	f.drafts[d.ID] = d
	return d, nil
}

func (f *fakeSource) PublishDraft(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.drafts[id]; !ok {
		return fmt.Errorf("fake: no draft %q", id)
	}
	delete(f.drafts, id)
	return nil
}

func (f *fakeSource) DiscardDraft(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.drafts, id)
	return nil
}

func (f *fakeSource) History(_ context.Context, _, path string, _ int) ([]backend.HistoryEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[path]; !ok {
		return []backend.HistoryEntry{}, nil
	}
	return []backend.HistoryEntry{
		{Sha: "abc1234", Date: "2026-09-16T00:00:00Z", Message: "Revise " + path, Diff: "+++ revised\n"},
		{Sha: "def5678", Date: "2026-09-15T00:00:00Z", Message: "Add " + path, Diff: "+++ added\n"},
	}, nil
}

// newFakeSource builds a fake whose files carry synthesized titled bodies at
// the given versions, matching the old path-derived content.
func newFakeSource(files map[string]string) *fakeSource {
	fs := &fakeSource{files: map[string]fakeFile{}}
	for p, v := range files {
		fs.files[p] = fakeFile{
			content: fmt.Sprintf("---\ntitle: %s\n---\n# body\n", p),
			version: v,
		}
	}
	return fs
}

// fakeSearchBackend fakes the omni /plugin/search.* endpoints. Every index
// and delete attempt is pushed to attempts as "index:<doc_id>" /
// "delete:<doc_id>"; while failing is set those return a 502. repo.register
// always succeeds and is not recorded.
type fakeSearchBackend struct {
	attempts chan string
	mu       sync.Mutex
	failing  bool
}

func (b *fakeSearchBackend) setFailing(v bool) {
	b.mu.Lock()
	b.failing = v
	b.mu.Unlock()
}

func (b *fakeSearchBackend) handler(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.URL.Path, "/plugin/search.")
	if op == "repo.register" {
		fmt.Fprint(w, "{}")
		return
	}
	var req struct {
		DocID string `json:"doc_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	b.attempts <- op + ":" + req.DocID
	b.mu.Lock()
	failing := b.failing
	b.mu.Unlock()
	if failing {
		http.Error(w, `{"code":"HANDLER_ERROR","message":"embed backend down"}`,
			http.StatusBadGateway)
		return
	}
	fmt.Fprint(w, "{}")
}

func waitAttempt(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a search write")
		return ""
	}
}

// waitHashState blocks until s.hashes has (or no longer has) slug — the
// failure bookkeeping runs on syncSearch's goroutine after reload returns.
func waitHashState(t *testing.T, s *server, slug string, present bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		_, ok := s.hashes[slug]
		s.mu.RUnlock()
		if ok == present {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("hash for %s: present=%v never reached", slug, present)
}

// TestReload_Incremental proves reload downloads only new or changed files:
// an unchanged version is reused from the previous load, a bumped version
// re-reads exactly that file, and a removed file drops without any read.
func TestReload_Incremental(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1", "b.md": "1"})
	s := &server{src: fs}
	reload := func(step string) {
		if err := s.reload(); err != nil {
			t.Fatalf("%s reload: %v", step, err)
		}
	}

	reload("initial")
	if fs.reads != 2 {
		t.Fatalf("initial load read %d files, want 2", fs.reads)
	}
	if len(s.pages) != 2 {
		t.Fatalf("after initial load pages=%d, want 2", len(s.pages))
	}

	fs.reads = 0
	reload("unchanged")
	if fs.reads != 0 {
		t.Errorf("unchanged reload downloaded %d files, want 0 (all reused)", fs.reads)
	}

	fs.reads = 0
	fs.files["a.md"] = fakeFile{content: "---\ntitle: a.md\n---\n# changed\n", version: "2"} // a edited (new file id)
	reload("one-change")
	if fs.reads != 1 {
		t.Errorf("one-change reload downloaded %d files, want 1", fs.reads)
	}

	fs.reads = 0
	fs.files["c.md"] = fakeFile{content: "---\ntitle: c.md\n---\n# body\n", version: "1"} // c added
	reload("add")
	if fs.reads != 1 {
		t.Errorf("add reload downloaded %d files, want 1", fs.reads)
	}
	if len(s.pages) != 3 {
		t.Errorf("after add pages=%d, want 3", len(s.pages))
	}

	fs.reads = 0
	delete(fs.files, "b.md") // b removed
	reload("remove")
	if fs.reads != 0 {
		t.Errorf("remove reload downloaded %d files, want 0", fs.reads)
	}
	if len(s.pages) != 2 {
		t.Errorf("after remove pages=%d, want 2", len(s.pages))
	}
}

// TestSyncSearch_RetriesFailedWrites proves a failed search index or delete
// leaves the page eligible for retry on the next reload. Previously the
// content hash was recorded as synced before the write's outcome was known,
// so with the search backend down a page was never indexed again until its
// file changed or the plugin restarted.
func TestSyncSearch_RetriesFailedWrites(t *testing.T) {
	sb := &fakeSearchBackend{attempts: make(chan string, 16)}
	ts := httptest.NewServer(http.HandlerFunc(sb.handler))
	defer ts.Close()

	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs, searchClient: newSearchClient(ts.URL+"/query", "key", "wiki")}

	sb.setFailing(true)
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	first := waitAttempt(t, sb.attempts)
	slug, ok := strings.CutPrefix(first, "index:")
	if !ok {
		t.Fatalf("first attempt = %q, want an index", first)
	}
	waitHashState(t, s, slug, false) // failure un-records the hash

	// Backend recovers; an otherwise no-op reload must retry the failed page.
	sb.setFailing(false)
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if got := waitAttempt(t, sb.attempts); got != "index:"+slug {
		t.Fatalf("retry attempt = %q, want %q", got, "index:"+slug)
	}
	waitHashState(t, s, slug, true) // success leaves the reload's hash in place

	// Page removed while the backend is down: the failed delete retries too.
	sb.setFailing(true)
	delete(fs.files, "a.md")
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if got := waitAttempt(t, sb.attempts); got != "delete:"+slug {
		t.Fatalf("delete attempt = %q, want %q", got, "delete:"+slug)
	}
	waitHashState(t, s, slug, true) // restored: the doc is still in the index

	sb.setFailing(false)
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if got := waitAttempt(t, sb.attempts); got != "delete:"+slug {
		t.Fatalf("delete retry = %q, want %q", got, "delete:"+slug)
	}
	waitHashState(t, s, slug, false)
}

// TestReload_BlankVersionAlwaysReads confirms a backend that reports no
// version (e.g. git) re-reads every file each reload, never wrongly reusing a
// stale page.
func TestReload_BlankVersionAlwaysReads(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": ""})
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	fs.reads = 0
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if fs.reads != 1 {
		t.Errorf("blank-version reload downloaded %d files, want 1 (no reuse)", fs.reads)
	}
}


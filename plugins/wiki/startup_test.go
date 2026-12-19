package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
)

// flakySource is a ContentSource whose List fails failsLeft times before
// delegating to inner, simulating a backend (e.g. git) that is not yet
// registered when the wiki plugin starts.
type flakySource struct {
	mu        sync.Mutex
	failsLeft int
	calls     int
	inner     *fakeSource
}

func (f *flakySource) List(ctx context.Context) ([]backend.FileMeta, error) {
	f.mu.Lock()
	f.calls++
	if f.failsLeft > 0 {
		f.failsLeft--
		f.mu.Unlock()
		return nil, errors.New("flaky: no plugin registered for git.ls")
	}
	f.mu.Unlock()
	return f.inner.List(ctx)
}

func (f *flakySource) Head(ctx context.Context) (string, error) { return f.inner.Head(ctx) }

func (f *flakySource) ReadVersion(ctx context.Context, v string) ([]byte, error) {
	return f.inner.ReadVersion(ctx, v)
}

func (f *flakySource) Commit(ctx context.Context, req backend.CommitRequest) (backend.CommitResult, error) {
	return f.inner.Commit(ctx, req)
}

func (f *flakySource) Read(ctx context.Context, path string) ([]byte, error) {
	return f.inner.Read(ctx, path)
}

func (f *flakySource) Write(ctx context.Context, worktree, path string, content []byte, message string) (string, error) {
	return f.inner.Write(ctx, worktree, path, content, message)
}

func (f *flakySource) Delete(ctx context.Context, path string) error {
	return f.inner.Delete(ctx, path)
}

func (f *flakySource) ListDrafts(ctx context.Context) ([]backend.Draft, error) {
	return f.inner.ListDrafts(ctx)
}

func (f *flakySource) CreateDraft(ctx context.Context, name string) (backend.Draft, error) {
	return f.inner.CreateDraft(ctx, name)
}

func (f *flakySource) PublishDraft(ctx context.Context, draftID string) error {
	return f.inner.PublishDraft(ctx, draftID)
}

func (f *flakySource) DiscardDraft(ctx context.Context, draftID string) error {
	return f.inner.DiscardDraft(ctx, draftID)
}

func (f *flakySource) History(ctx context.Context, worktree, path string, limit int) ([]backend.HistoryEntry, error) {
	return f.inner.History(ctx, worktree, path, limit)
}

func (f *flakySource) listCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestStartup_WaitsThenLoads proves the plan-303 startup contract: while no
// reload has ever succeeded, tree and page report the load failure instead
// of an empty result; the retry loop then loads the pages and stops.
func TestStartup_WaitsThenLoads(t *testing.T) {
	// Shrink the production backoff (2s doubling to 1min) so the test
	// runs in milliseconds; restored afterwards.
	oldBase, oldMax := initialRetryBase, initialRetryMax
	initialRetryBase, initialRetryMax = 5*time.Millisecond, 20*time.Millisecond
	defer func() { initialRetryBase, initialRetryMax = oldBase, oldMax }()

	inner := newFakeSource(map[string]string{"a.md": "1"})
	src := &flakySource{failsLeft: 2, inner: inner}
	s := &server{src: src}

	// First attempt fails, as at startup when git is not registered yet.
	if err := s.reload(); err == nil {
		t.Fatal("initial reload: got nil error, want the backend failure")
	}

	// Before any success: tree reports the waiting error, naming the
	// load failure — never an empty tree that looks like a wiki with no
	// pages.
	raw, err := s.tree(context.Background(), nil)
	if err == nil {
		t.Fatalf("tree before first success: got %s, want waiting error", raw)
	}
	if !strings.Contains(err.Error(), "waiting for initial load") {
		t.Fatalf("tree error = %q, want it to name the waiting state", err)
	}
	if !strings.Contains(err.Error(), "git.ls") {
		t.Fatalf("tree error = %q, want it to name the load failure", err)
	}

	// Page too: the waiting error, not "page not found".
	_, err = s.page(context.Background(), []byte(`{"slug":"a"}`))
	if err == nil {
		t.Fatal("page before first success: got nil error, want waiting error")
	}
	if !strings.Contains(err.Error(), "waiting for initial load") {
		t.Fatalf("page error = %q, want it to name the waiting state", err)
	}

	// The retry loop runs until the first success (one more failure, then
	// the backend answers) and then returns.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.retryInitialLoad(ctx)
	if !s.isLoaded() {
		t.Fatal("after retry loop: server still not loaded")
	}

	// After the success the pages serve.
	raw, err = s.tree(context.Background(), nil)
	if err != nil {
		t.Fatalf("tree after load: %v", err)
	}
	var tree struct {
		Nodes []struct {
			Slug string `json:"slug"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	if len(tree.Nodes) != 1 || tree.Nodes[0].Slug != "a" {
		t.Fatalf("tree after load = %s, want the one page", raw)
	}
	raw, err = s.page(context.Background(), []byte(`{"slug":"a"}`))
	if err != nil {
		t.Fatalf("page after load: %v", err)
	}
	var pg struct {
		Title string `json:"title"`
		Path  string `json:"path"`
	}
	if err := json.Unmarshal(raw, &pg); err != nil {
		t.Fatal(err)
	}
	if pg.Path != "a.md" {
		t.Fatalf("page after load path = %q, want a.md", pg.Path)
	}

	// The loop stopped after the first success: no further List calls
	// happen once loaded (no polling).
	calls := src.listCalls()
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := src.listCalls(); got != calls {
		t.Fatalf("List calls grew from %d to %d after load: retry loop is still polling", calls, got)
	}
}

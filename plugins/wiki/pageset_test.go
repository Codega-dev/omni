package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// countReads counts the files read through the git plugin from now on.
func (g *gitRig) countReads() *atomic.Int64 {
	n := new(atomic.Int64)
	g.onFail(func(h string, done bool) bool {
		if h == "git.read" && !done {
			n.Add(1)
		}
		return false
	})
	return n
}

// pull brings what was pushed into the git plugin's checkout and has the wiki
// reload, as the plugin's timed pull does.
func (g *gitRig) pull(t *testing.T) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(g.origin), "plugin", "main")
	g.run(t, dir, "fetch", "-q", "origin")
	g.run(t, dir, "merge", "-q", "--ff-only", "origin/main")
	if err := g.s.reload(); err != nil {
		t.Fatal(err)
	}
}

// TestDraftTree_ReadsOnlyWhatDiffers: a draft's tree is exactly what reading
// every file of the draft gives, and costs a read per file that is not the same
// as a published one: with renames, deletes, a changed folder page and a trunk
// that has moved on since the draft began.
func TestDraftTree_ReadsOnlyWhatDiffers(t *testing.T) {
	files := map[string]string{
		"_index.md": page("Harbour", ""), "home.md": page("Home", ""),
		"boats/_index.md": page("Boats", ""), "boats/skiff.md": page("Skiff", "x"),
		"boats/tug.md": page("Tug", "y"), "tides.md": page("Tides", ""), "ropes.md": page("Ropes", "z"),
	}
	for i := range 40 {
		files[fmt.Sprintf("log/day-%02d.md", i)] = page(fmt.Sprintf("Day %d", i), "calm")
	}
	g := newGitRig(t, files)
	g.draft(t, map[string]string{
		"boats/_index.md": "---\ntitle: Vessels\nweight: 3\n---\n",
		"moorings.md":     page("Moorings", "new"),
		"home.md":         page("Home port", ""),
	})
	// Ropes moves folder with its bytes unchanged, the tug goes.
	g.remove(t, map[string]string{"store/ropes.md": files["ropes.md"]}, "ropes.md", "boats/tug.md")
	// Trunk moves on: a page of its own, one deleted, one changed.
	g.push(t, "Meanwhile", map[string]string{"secret.md": page("Only on trunk", ""), "tides.md": "", "log/day-00.md": page("Day 0", "storm")})
	g.pull(t)
	if g.s.pages["secret"] == nil || g.s.pages["tides"] != nil {
		t.Fatal("the published pages did not move on")
	}

	src, err := g.s.gitAt("sop")
	if err != nil {
		t.Fatal(err)
	}
	list, err := src.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want, err := loadPages(t.Context(), src, list, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reads := g.countReads()
	got, _, err := g.s.buildWorktreePages(t.Context(), "sop")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the draft's pages differ from reading them all:\n got %v\nwant %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	// The three saved pages, and the two trunk no longer has as the draft does.
	if n := reads.Load(); n != 5 {
		t.Errorf("%d files read, want 5", n)
	}
	var tree treeResponse
	raw, err := g.s.tree(t.Context(), []byte(`{"draft":"sop"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	titles := map[string]string{}
	var walk func(ns []*wikitree.PageNode)
	walk = func(ns []*wikitree.PageNode) {
		for _, n := range ns {
			titles[n.Title] = n.Slug
			walk(n.Children)
		}
	}
	walk(tree.Nodes)
	for title, slug := range map[string]string{"Vessels": "boats/_index", "Ropes": "store/ropes", "Tides": "tides", "Home port": "home", "Moorings": "moorings",
		"Only on trunk": "", "Tug": "", "Boats": ""} {
		if titles[title] != slug {
			t.Errorf("%s is at %q, want %q", title, titles[title], slug)
		}
	}
}

// fewReads is a Reader that notes how many reads run at once.
type fewReads struct {
	mu        sync.Mutex
	now, most int
	gate      chan struct{}
}

func (r *fewReads) List(context.Context) ([]backend.FileMeta, error) { return nil, nil }

func (r *fewReads) Read(_ context.Context, path string) ([]byte, error) {
	r.mu.Lock()
	r.now++
	r.most = max(r.most, r.now)
	full := r.now == pageReads
	r.mu.Unlock()
	if full {
		select {
		case <-r.gate:
		default:
			close(r.gate)
		}
	}
	<-r.gate
	r.mu.Lock()
	r.now--
	r.mu.Unlock()
	if path == "bad.md" {
		return nil, errors.New("gone")
	}
	return []byte("text"), nil
}

func TestLoadPages_BoundedAndWhole(t *testing.T) {
	files := []backend.FileMeta{{Path: "bad.md", Version: "bad"}}
	for i := range 5 * pageReads {
		files = append(files, backend.FileMeta{Path: fmt.Sprintf("p%d.md", i), Version: fmt.Sprint(i)})
	}
	r := &fewReads{gate: make(chan struct{})}
	pages, err := loadPages(t.Context(), r, files, nil, nil)
	if err != nil || len(pages) != 5*pageReads || r.most != pageReads {
		t.Errorf("%d pages, at most %d at once, %v", len(pages), r.most, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pages, err = loadPages(ctx, r, files, nil, nil); !errors.Is(err, context.Canceled) || pages != nil {
		t.Errorf("cancelled: %d pages, %v", len(pages), err)
	}
}

// BenchmarkDraftTree is wiki.tree of a draft with three changed pages in a
// repository of 5,000, over the git plugin's own code.
func BenchmarkDraftTree(b *testing.B) {
	files := map[string]string{}
	for i := range 5000 {
		files[fmt.Sprintf("pier-%02d/berth-%04d.md", i%50, i)] = page(fmt.Sprintf("Berth %d", i), "Depth and length of the berth.")
	}
	files["home.md"] = page("Home", "")
	g := newGitRig(b, files)
	g.draft(b, map[string]string{"home.md": page("Home port", ""), "pier-01/berth-0001.md": page("Berth one", ""), "new.md": page("New", "")})
	for b.Loop() {
		if _, err := g.s.tree(b.Context(), []byte(`{"draft":"sop"}`)); err != nil {
			b.Fatal(err)
		}
	}
}

package validate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
)

// fakeSource serves invented trees by worktree name.
type fakeSource struct {
	mu        sync.Mutex
	trees     map[string]map[string]string // worktree -> path -> content
	blobs     map[string]string
	blobReads int
	listings  int
}

func newFake() *fakeSource {
	return &fakeSource{trees: map[string]map[string]string{}, blobs: map[string]string{}}
}

func (f *fakeSource) set(wt string, files map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[wt] = files
	for _, c := range files {
		f.blobs[backend.BlobVersion([]byte(c))] = c
	}
}

func (f *fakeSource) listing(wt string) Listing {
	var l Listing
	paths := make([]string, 0, len(f.trees[wt]))
	for p := range f.trees[wt] {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var sb strings.Builder
	for _, p := range paths {
		v := backend.BlobVersion([]byte(f.trees[wt][p]))
		l.Files = append(l.Files, File{p, v})
		sb.WriteString(p + v)
	}
	l.Head = backend.BlobVersion([]byte(wt + sb.String()))
	return l
}

func (f *fakeSource) Head(_ context.Context, wt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listing(wt).Head, nil
}
func (f *fakeSource) Listing(_ context.Context, wt string) (Listing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listings++
	return f.listing(wt), nil
}
func (f *fakeSource) Blob(_ context.Context, v string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobReads++
	c, ok := f.blobs[v]
	if !ok {
		return nil, fmt.Errorf("no blob %s", v)
	}
	return []byte(c), nil
}

func page(title, body string) string { return "---\ntitle: " + title + "\n---\n" + body }

func snap(t *testing.T, files map[string]string) *Snapshot {
	t.Helper()
	src := newFake()
	src.set("", files)
	s, err := NewEngine(src).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func plain(s *Snapshot) *View { return NewView(s, nil, nil) }

// codes lists "code:target" of findings.
func codes(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Code+":"+f.Anchor.Target)
	}
	return out
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestLinkResolutionForms(t *testing.T) {
	s := snap(t, map[string]string{
		"_index.md":                page("Home", ""),
		"guides/_index.md":         page("Guides", ""),
		"guides/install.md":        page("Install", ""),
		"guides/setup/_index.md":   page("Setup", ""),
		"guides/setup/advanced.md": page("Advanced", ""),
		"reference/api.md":         page("API", ""),
		"reference/data.csv":       "a,b",
		"guides/start.md": page("Start", strings.Join([]string{
			"[rel](install.md)",                // relative, with extension
			"[slug](install)",                  // slug form
			"[up](../reference/api.md)",        // parent-relative
			"[abs](/reference/api)",            // root-relative slug
			"[folder](setup/)",                 // folder page via trailing slash
			"[folder2](setup)",                 // folder page
			"[deep](setup/advanced.md)",        // sub-folder
			"[root](/)",                        // home page
			"[data](../reference/data.csv)",    // existing non-markdown file
			"[web](https://example.test/x)",    // external
			"[app](#/yard/cranes/)",            // address of the application
			"[mail](mailto:a@example.test)",    // other scheme
			"[proto](//example.test/x)",        // protocol relative
			"[enc](install%2Emd)",              // percent-encoded
			"[q](install.md?x=1)",              // query ignored
			"`[code](nowhere.md)`",             // code span
			"```\n[block](nowhere.md)\n```",    // code block
			"[gone](missing.md)",               // broken
			"[esc](../../../outside.md)",       // escapes the repo
			"[ref][r]\n\n[r]: also-missing.md", // reference link counts by destination
		}, "\n\n")),
	})
	got := codes(plain(s).Findings("guides/start.md"))
	eq(t, got, []string{"broken_link:missing.md", "broken_link:../../../outside.md", "broken_link:also-missing.md"})
}

// Markdown needs a backslash before some characters of an address; the file's name
// has none.
func TestEscapedAddress(t *testing.T) {
	s := snap(t, map[string]string{
		"scan-(all).md": page("Scan", "# All of it\n"),
		"pic_(1).png":   "x",
		"a.md":          page("A", `[x](/scan-\(all\)) [y](scan-\(all\).md#all\-of-it) ![p](pic\_\(1\).png) [z](no-\(one\).md)`),
	})
	eq(t, codes(plain(s).Findings("a.md")), []string{"broken_link:no-\\(one\\).md"})
}

func TestMultiSegmentRelativeFixIsLeadingSlash(t *testing.T) {
	s := snap(t, map[string]string{
		"reference/api.md": page("API", ""),
		"guides/start.md":  page("Start", "[a](reference/api.md#top)\n"),
	})
	fs := plain(s).Findings("guides/start.md")
	if len(fs) != 1 || fs[0].Code != CodeBrokenLink {
		t.Fatalf("findings %+v", fs)
	}
	if len(fs[0].Fixes) != 1 || fs[0].Fixes[0].Replace != "/reference/api.md#top" {
		t.Fatalf("fixes %+v", fs[0].Fixes)
	}
}

func TestCaseOnlyFix(t *testing.T) {
	s := snap(t, map[string]string{
		"guides/Install.md": page("Install", "# Setup\n"),
		"guides/start.md":   page("Start", "[a](install.md#setup) [b](/Guides/install) [c](Install.md)\n"),
	})
	fs := plain(s).Findings("guides/start.md")
	if len(fs) != 2 {
		t.Fatalf("findings %+v", fs)
	}
	if fs[0].Fixes[0].Replace != "Install.md#setup" {
		t.Errorf("relative fix %+v", fs[0].Fixes)
	}
	if fs[1].Fixes[0].Replace != "/guides/Install" {
		t.Errorf("absolute fix %+v", fs[1].Fixes)
	}
}

func TestAmbiguousCaseHasNoFix(t *testing.T) {
	s := snap(t, map[string]string{
		"a/Doc.md":   page("1", ""),
		"a/DOC.md":   page("2", ""),
		"a/start.md": page("S", "[x](doc.md)"),
	})
	fs := plain(s).Findings("a/start.md")
	if len(fs) != 1 || len(fs[0].Fixes) != 0 {
		t.Fatalf("%+v", fs)
	}
}

func TestEmptyLinksAreWarnings(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "[nothing]() and [blank]( ) and [ok](a.md)\n")})
	fs := plain(s).Findings("a.md")
	if len(fs) != 2 {
		t.Fatalf("%+v", fs)
	}
	for i, f := range fs {
		if f.Severity != SeverityWarning || f.Code != CodeEmptyLink || f.Anchor.Kind != AnchorLink || f.Anchor.Target != "" {
			t.Errorf("finding %d: %+v", i, f)
		}
	}
	// Occurrences among identical (empty) targets count in order.
	if fs[0].Anchor.Occurrence != 0 || fs[1].Anchor.Occurrence != 1 {
		t.Errorf("occurrences %d %d", fs[0].Anchor.Occurrence, fs[1].Anchor.Occurrence)
	}
}

func TestAnchors(t *testing.T) {
	s := snap(t, map[string]string{
		"b.md": page("B", "# Getting started\n\n## What's new?\n\n## Repeat\n\n## Repeat\n\n## Custom {#my-id}\n\n```\n# Not a heading\n```\n"),
		"a.md": page("A", strings.Join([]string{
			"## Local",
			"[ok](#local)",
			"[bad](#locl)",                       // one edit away: fix
			"[gone](#nothing-like-it-at-all)",    // no fix
			"[x](b.md#getting-started)",          // ok
			"[x](b.md#whats-new)",                // ok: punctuation dropped
			"[x](b.md#repeat-1)",                 // ok: duplicate gets -1
			"[x](b.md#my-id)",                    // {#my-id} is text, as the page shows it
			"[x](b.md#gettingstarted)",           // hyphen tier fix
			"[x](b.md#not-a-heading)",            // code is not a heading
			"[x](b.md#)",                         // empty anchor: nothing to check
			"[asset](data.csv#whatever)",         // anchors of non-pages are not checked
			"[dec](b.md#getting%2Dstarted)",      // percent-decoded
		}, "\n\n")),
		"data.csv": "x",
	})
	fs := plain(s).Findings("a.md")
	var got []string
	for _, f := range fs {
		fix := ""
		if len(f.Fixes) > 0 {
			fix = "->" + f.Fixes[0].Replace
		}
		got = append(got, f.Code+":"+f.Anchor.Target+fix)
	}
	eq(t, got, []string{
		"broken_anchor:#locl->#local",
		"broken_anchor:#nothing-like-it-at-all",
		"broken_anchor:b.md#my-id",
		"broken_anchor:b.md#gettingstarted->b.md#getting-started",
		"broken_anchor:b.md#not-a-heading",
	})
}

func TestHeadingIDsComeFromOneFunction(t *testing.T) {
	p := Parse([]byte("# Hello World\n\n# Hello World\n"))
	if _, ok := p.Headings["hello-world"]; !ok {
		t.Errorf("ids %v", p.Headings)
	}
	if _, ok := p.Headings["hello-world-1"]; !ok {
		t.Errorf("ids %v", p.Headings)
	}
}

func TestOccurrencesAndTables(t *testing.T) {
	src := page("T", "[a](x.md) [b](y.md) [c](x.md)\n\n| h1 | h2 |\n| --- | --- |\n| [d](x.md) | [e](y.md) |\n| [f](x.md) | text |\n\n![img](x.md) [g](x.md)\n")
	p := Parse([]byte(src))
	var got []string
	for _, l := range p.Links {
		got = append(got, fmt.Sprintf("%s=%s#%d@%d", l.Text, l.Target, l.Occurrence, l.Line))
	}
	// Images are not links and do not take an occurrence; table cells count
	// in row order.
	eq(t, got, []string{"a=x.md#0@4", "b=y.md#0@4", "c=x.md#1@4", "d=x.md#2@8", "e=y.md#1@8", "f=x.md#3@9", "g=x.md#4@11"})
}

func TestFindingJSONShape(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "[x](nope.md) [e]()\n")})
	fs := plain(s).Findings("a.md")
	b, _ := json.Marshal(fs[0])
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"severity", "message", "anchor"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %s", k, b)
		}
	}
	a := m["anchor"].(map[string]any)
	if a["kind"] != "link" || a["target"] != "nope.md" {
		t.Errorf("anchor %v", a)
	}
	if _, ok := a["occurrence"]; ok {
		t.Errorf("occurrence 0 is omitted like glimmer's: %v", a)
	}
	if _, ok := m["fixes"]; ok {
		t.Errorf("no fixes means no key: %s", b)
	}
	// The exact top-level keys: glimmer's three plus ours.
	keys := map[string]bool{}
	for k := range m {
		keys[k] = true
	}
	for _, k := range []string{"severity", "message", "anchor", "code", "line", "column", "new"} {
		delete(keys, k)
	}
	if len(keys) != 0 {
		t.Errorf("unexpected keys %v", keys)
	}
	// With a fix and an occurrence.
	s2 := snap(t, map[string]string{"g/I.md": page("I", ""), "g/s.md": page("S", "[a](i.md) [b](i.md)\n")})
	f2 := plain(s2).Findings("g/s.md")
	b, _ = json.Marshal(f2[1])
	want := `"anchor":{"kind":"link","target":"i.md","occurrence":1},"fixes":[{"label":"Change to I.md","replace":"I.md"}]`
	if !strings.Contains(string(b), want) {
		t.Errorf("got %s, want it to contain %s", b, want)
	}
}

func TestOverlayReplacesSavedText(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md": page("A", "[x](b.md)\n"),
		"b.md": page("B", "# Heading\n"),
	})
	v := NewView(s, map[string]string{"a.md": page("A", "[x](b.md#heading) [y](c.md)\n")}, nil)
	eq(t, codes(v.Findings("a.md")), []string{"broken_link:c.md"})
	// An overlay also creates a page that the tree lacks.
	v = NewView(s, map[string]string{"c.md": page("C", ""), "a.md": page("A", "[y](c.md)\n")}, nil)
	eq(t, codes(v.Findings("a.md")), nil)
	// And an edited heading breaks the anchors that point at it.
	v = NewView(s, map[string]string{"b.md": page("B", "# Renamed\n")}, nil)
	if v.page("b.md").Headings["renamed"] == "" {
		t.Fatal("overlay not parsed")
	}
}

func TestNewVersusPreExisting(t *testing.T) {
	files := map[string]string{
		"a.md": page("A", "[old](gone.md)\n"),
		"b.md": page("B", ""),
	}
	s := snap(t, files)
	before := plain(s)
	// Edit a.md: keep the old broken link, add a second one and an empty one.
	after := NewView(s, map[string]string{"a.md": page("A", "[old](gone.md)\n\nnew line [n](gone2.md) [e]()\n")}, nil)
	res := Validate(before, after, []string{"a.md"})
	if len(res.Files) != 1 {
		t.Fatalf("files %+v", res.Files)
	}
	var got []string
	for _, f := range res.Files[0].Findings {
		got = append(got, fmt.Sprintf("%s:%s:new=%v", f.Code, f.Anchor.Target, f.New))
	}
	eq(t, got, []string{"broken_link:gone.md:new=false", "broken_link:gone2.md:new=true", "empty_link::new=false"})
	if res.Counts != (Counts{Errors: 2, Warnings: 1, NewErrors: 1}) {
		t.Errorf("counts %+v", res.Counts)
	}
}

func TestMovedLineIsNotNew(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "[old](gone.md)\n")})
	after := NewView(s, map[string]string{"a.md": page("A", "intro\n\nmore\n\n[old](gone.md)\n")}, nil)
	res := Validate(plain(s), after, []string{"a.md"})
	if res.Counts.NewErrors != 0 || res.Counts.Errors != 1 {
		t.Fatalf("%+v", res.Counts)
	}
}

func TestNewDuplicateTakesTheLatestOccurrence(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "[x](gone.md)\n")})
	after := NewView(s, map[string]string{"a.md": page("A", "[x](gone.md)\n\n[x](gone.md)\n")}, nil)
	res := Validate(plain(s), after, []string{"a.md"})
	fs := res.Files[0].Findings
	if len(fs) != 2 || fs[0].New || !fs[1].New {
		t.Fatalf("%+v", fs)
	}
}

func TestDeleteCausesInboundErrors(t *testing.T) {
	s := snap(t, map[string]string{
		"guides/install.md": page("Install", ""),
		"guides/start.md":   page("Start", "[i](install.md) [again](install.md#top)\n"),
		"home.md":           page("Home", "[i](/guides/install)\n"),
		"other.md":          page("Other", "[h](home.md)\n"),
		"pre.md":            page("Pre", "[bad](nowhere.md) [i](guides/../guides/install.md)\n"),
	})
	after := NewView(s, nil, []string{"guides/install.md"})
	res := Validate(plain(s), after, []string{"guides/install.md"})
	var paths []string
	for _, f := range res.Files {
		paths = append(paths, f.Path)
	}
	eq(t, paths, []string{"guides/start.md", "home.md", "pre.md"})
	// start.md has two links to the page, home.md one; pre.md's own broken
	// link is not new but its link to the deleted page is.
	n := map[string]int{}
	for _, f := range res.Files {
		for _, x := range f.Findings {
			if x.New {
				n[f.Path]++
			}
		}
	}
	if n["guides/start.md"] != 2 || n["home.md"] != 1 || n["pre.md"] != 1 || res.Counts.NewErrors != 4 {
		t.Fatalf("new per file %v, counts %+v", n, res.Counts)
	}
	// A page linking to it from another deleted page is not an error.
	after = NewView(s, nil, []string{"guides/install.md", "guides/start.md", "home.md", "pre.md", "other.md"})
	res = Validate(plain(s), after, []string{"guides/install.md", "guides/start.md", "home.md", "pre.md", "other.md"})
	if len(res.Files) != 0 {
		t.Fatalf("%+v", res.Files)
	}
}

func TestCreateFixesLinksAndMoveBreaksThem(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md": page("A", "[to](new.md)\n"),
	})
	after := NewView(s, map[string]string{"new.md": page("New", "")}, nil)
	res := Validate(plain(s), after, []string{"new.md"})
	// a.md links into the created page, so it is checked, and is clean now.
	if len(res.Files) != 2 || res.Counts.Errors != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestEditedHeadingBreaksAnchorsElsewhere(t *testing.T) {
	s := snap(t, map[string]string{
		"b.md": page("B", "# Alpha\n\n# Beta\n"),
		"a.md": page("A", "[x](b.md#alpha) [y](b.md#beta)\n"),
	})
	after := NewView(s, map[string]string{"b.md": page("B", "# Alpha\n\n# Gamma\n")}, nil)
	res := Validate(plain(s), after, []string{"b.md"})
	var a *FileResult
	for i := range res.Files {
		if res.Files[i].Path == "a.md" {
			a = &res.Files[i]
		}
	}
	if a == nil || len(a.Findings) != 1 || a.Findings[0].Code != CodeBrokenAnchor || !a.Findings[0].New || a.Findings[0].Anchor.Target != "b.md#beta" {
		t.Fatalf("%+v", res)
	}
}

func TestRenameIsDeletePlusCreate(t *testing.T) {
	s := snap(t, map[string]string{
		"old.md": page("Old", ""),
		"a.md":   page("A", "[x](old.md)\n"),
	})
	after := NewView(s, map[string]string{"new.md": page("Old", "")}, []string{"old.md"})
	res := Validate(plain(s), after, []string{"old.md", "new.md"})
	if res.Counts.NewErrors != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestScopeDraftComparesAgainstTrunk(t *testing.T) {
	src := newFake()
	src.set("", map[string]string{
		"a.md": page("A", "[x](b.md)\n"),
		"b.md": page("B", ""),
		"c.md": page("C", "[bad](none.md)\n"),
	})
	src.set("d1", map[string]string{
		"a.md": page("A", "[x](b.md)\n"),
		"c.md": page("C", "[bad](none.md)\n"), // b.md deleted in the draft
	})
	e := NewEngine(src)
	ctx := context.Background()
	trunk, _ := e.Snapshot(ctx, "")
	draft, _ := e.Snapshot(ctx, "d1")
	res := Validate(plain(trunk), plain(draft), diff(trunk, draft))
	if len(res.Files) != 1 || res.Files[0].Path != "a.md" || res.Counts.NewErrors != 1 {
		t.Fatalf("%+v", res)
	}
}

// TestDraftViewKeepsTrunksLaterChanges proves the publish view is trunk plus
// only the draft's own changes: a page trunk added after the draft was cut is
// kept (so it is not read as the draft deleting it), the draft's delete
// breaks trunk's newer link into it, and an overlay lands on top.
func TestDraftViewKeepsTrunksLaterChanges(t *testing.T) {
	src := newFake()
	src.set("", map[string]string{
		"a.md":   page("A", "[x](b.md)\n"),
		"b.md":   page("B", ""),
		"new.md": page("New", "[b](b.md)\n"), // published after the draft was cut
	})
	src.set("d1", map[string]string{
		"a.md": page("A", "[x](b.md) [y](c.md)\n"),
		"c.md": page("C", ""), // b.md deleted and c.md added by the draft
	})
	e := NewEngine(src)
	ctx := context.Background()
	trunk, _ := e.Snapshot(ctx, "")
	draft, _ := e.Snapshot(ctx, "d1")
	changed := []string{"a.md", "b.md", "c.md"}

	after := DraftView(trunk, draft, changed, nil, nil)
	if !after.Exists("new.md") || after.Exists("b.md") || !after.Exists("c.md") {
		t.Fatalf("pages = %v", after.Pages())
	}
	res := Validate(plain(trunk), after, changed)
	got := map[string]int{}
	for _, f := range res.Files {
		for _, fd := range f.Findings {
			if fd.New {
				got[f.Path]++
			}
		}
	}
	if got["a.md"] != 1 || got["new.md"] != 1 || res.Counts.NewErrors != 2 {
		t.Fatalf("new errors = %v (%+v)", got, res)
	}

	// The same draft with both links removed by an overlay has no new errors.
	fixed := DraftView(trunk, draft, changed, map[string]string{
		"a.md": page("A", "[y](c.md)\n"), "new.md": page("New", "plain\n"),
	}, nil)
	if res := Validate(plain(trunk), fixed, append(changed, "new.md")); res.Counts.NewErrors != 0 {
		t.Fatalf("fixed: %+v", res)
	}
}

func diff(a, b *Snapshot) []string {
	var out []string
	for p, v := range a.Files() {
		if b.Files()[p] != v {
			out = append(out, p)
		}
	}
	for p := range b.Files() {
		if _, ok := a.Files()[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func TestInbound(t *testing.T) {
	s := snap(t, map[string]string{
		"guides/_index.md":  page("Guides", ""),
		"guides/install.md": page("Install", ""),
		"guides/start.md":   page("Start", "See [the **install** guide](install.md) and [again](install.md#x).\n\n[home](/guides/)\n"),
		"b.md":              page("B", "[i](guides/install.md) [i2](/guides/install)\n"),
		"c.md":              page("C", "`[code](guides/install.md)` [none](zzz.md)\n"),
	})
	v := plain(s)
	got := InboundTo(v, []string{"guides/install.md"})
	if skipped := InboundTo(v, []string{"guides/install.md", "b.md", "guides/start.md"}); len(skipped) != 0 {
		t.Errorf("links from pages deleted together are not inbound: %+v", skipped)
	}
	var lines []string
	for _, l := range got {
		lines = append(lines, fmt.Sprintf("%s>%s %s #%d L%d %q", l.From, l.To, l.Target, l.Occurrence, l.Line, l.Text))
	}
	eq(t, lines, []string{
		`b.md>guides/install.md guides/install.md #0 L4 "i"`,
		`b.md>guides/install.md /guides/install #0 L4 "i2"`,
		`guides/start.md>guides/install.md install.md #0 L4 "the install guide"`,
		`guides/start.md>guides/install.md install.md#x #0 L4 "again"`,
	})
}

func TestEngineIndexesIncrementally(t *testing.T) {
	src := newFake()
	files := map[string]string{}
	for i := 0; i < 20; i++ {
		files[fmt.Sprintf("p%d.md", i)] = page("P", fmt.Sprintf("[n](p%d.md) [x](gone.md)\n", (i+1)%20))
	}
	src.set("", files)
	e := NewEngine(src)
	ctx := context.Background()
	if _, err := e.Snapshot(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if src.blobReads != 20 || src.listings != 1 {
		t.Fatalf("cold: %d reads, %d listings", src.blobReads, src.listings)
	}
	// The same commit again: a Head call only.
	if _, err := e.Snapshot(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if src.blobReads != 20 || src.listings != 1 {
		t.Fatalf("warm: %d reads, %d listings", src.blobReads, src.listings)
	}
	// A draft that changes one page reads one blob.
	d := map[string]string{}
	for k, v := range files {
		d[k] = v
	}
	d["p3.md"] = page("P", "changed\n")
	src.set("d", d)
	if _, err := e.Snapshot(ctx, "d"); err != nil {
		t.Fatal(err)
	}
	if src.blobReads != 21 {
		t.Fatalf("draft read %d blobs, want 1 new", src.blobReads-20)
	}
	// A primed blob is never fetched.
	d["p4.md"] = page("P", "primed\n")
	src.set("d2", d)
	e.Prime("p4.md", backend.BlobVersion([]byte(d["p4.md"])), []byte(d["p4.md"]))
	before := src.blobReads
	if _, err := e.Snapshot(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
	if src.blobReads != before {
		t.Fatalf("primed blob was fetched")
	}
}

func TestViewInboundSeesNewlyResolvableLinks(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md": page("A", "[x](later.md)\n"),
		"b.md": page("B", "[x](later.md)\n"),
	})
	v := NewView(s, map[string]string{
		"later.md": page("L", "[back](a.md)\n"),
		"b.md":     page("B", "no link now\n"),
	}, nil)
	got := v.Inbound("later.md")
	if len(got) != 1 || got[0].From != "a.md" {
		t.Fatalf("%+v", got)
	}
	if in := v.Inbound("a.md"); len(in) != 1 || in[0].From != "later.md" {
		t.Fatalf("%+v", in)
	}
}

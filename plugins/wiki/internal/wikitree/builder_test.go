package wikitree

import (
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

func page(slug string, title string, weight float64) *Page {
	return &Page{
		Slug: slug,
		Path: slug + ".md",
		Meta: frontmatter.Meta{Title: title, Weight: weight},
		Body: []byte("body of " + slug),
	}
}

func TestBuildTree_FlatPages(t *testing.T) {
	pages := map[string]*Page{
		"a": page("a", "Alpha", 0),
		"b": page("b", "Beta", 0),
	}
	nodes := BuildTree(pages)
	if len(nodes) != 2 {
		t.Fatalf("want 2 nodes, got %d", len(nodes))
	}
	if nodes[0].Title != "Alpha" || nodes[1].Title != "Beta" {
		t.Errorf("alpha order: got %q, %q", nodes[0].Title, nodes[1].Title)
	}
}

func TestBuildTree_WeightedFirst(t *testing.T) {
	pages := map[string]*Page{
		"z-page": page("z-page", "Z Page", 0), // unweighted
		"a-page": page("a-page", "A Page", 5), // weighted
		"b-page": page("b-page", "B Page", 1), // weighted, lower
	}
	nodes := BuildTree(pages)
	if len(nodes) != 3 {
		t.Fatalf("want 3 nodes, got %d", len(nodes))
	}
	// Weighted nodes first (ascending), then unweighted alpha
	if nodes[0].Title != "B Page" {
		t.Errorf("pos 0: want B Page, got %q", nodes[0].Title)
	}
	if nodes[1].Title != "A Page" {
		t.Errorf("pos 1: want A Page, got %q", nodes[1].Title)
	}
	if nodes[2].Title != "Z Page" {
		t.Errorf("pos 2: want Z Page, got %q", nodes[2].Title)
	}
}

func TestBuildTree_EqualWeightsKeepTheirOrder(t *testing.T) {
	pages := map[string]*Page{
		"q": page("q", "Zebra", 5), "w": page("w", "apple", 5), "e": page("e", "Mango", 5), "r": page("r", "Mango", 5),
		"t": page("t", "Pear", 0), "y": page("y", "fig", 0), "u": page("u", "Fig", 0), "i": page("i", "Olive", 0),
	}
	for range 50 { // a map gives its pages in another order each time
		var got []string
		for _, n := range BuildTree(pages) {
			got = append(got, n.Slug)
		}
		if s := strings.Join(got, " "); s != "w e r q u y i t" {
			t.Fatalf("order = %s", s)
		}
	}
}

func TestBuildTree_IndexMdBecomesDir(t *testing.T) {
	pages := map[string]*Page{
		"setup/index": {
			Slug: "setup/index",
			Path: "setup/index.md",
			Meta: frontmatter.Meta{Title: "Setup Guide", Weight: 2},
			Body: []byte("setup intro"),
		},
		"setup/install": page("setup/install", "Install", 0),
	}
	nodes := BuildTree(pages)
	if len(nodes) != 1 {
		t.Fatalf("want 1 dir node at root, got %d: %v", len(nodes), nodes)
	}
	dir := nodes[0]
	if dir.Title != "Setup Guide" {
		t.Errorf("dir title: got %q", dir.Title)
	}
	if dir.Slug != "setup/index" {
		t.Errorf("dir slug: got %q", dir.Slug)
	}
	if dir.Weight != 2 {
		t.Errorf("dir weight: got %v", dir.Weight)
	}
	if len(dir.Children) != 1 || dir.Children[0].Title != "Install" {
		t.Errorf("dir children: got %v", dir.Children)
	}
}

func TestBuildTree_UnderscoreIndexMdBecomesDir(t *testing.T) {
	pages := map[string]*Page{
		"docs/_index": {
			Slug: "docs/_index",
			Path: "docs/_index.md",
			Meta: frontmatter.Meta{Title: "Docs", Weight: 0},
			Body: []byte(""),
		},
		"docs/guide": page("docs/guide", "Guide", 0),
	}
	nodes := BuildTree(pages)
	if len(nodes) != 1 {
		t.Fatalf("want 1 dir node, got %d", len(nodes))
	}
	if nodes[0].Title != "Docs" {
		t.Errorf("_index.md dir title: got %q", nodes[0].Title)
	}
}

func TestBuildTree_SlugDerivation(t *testing.T) {
	pages := map[string]*Page{
		"getting-started": page("getting-started", "", 0),
	}
	nodes := BuildTree(pages)
	if nodes[0].Slug != "getting-started" {
		t.Errorf("slug: got %q", nodes[0].Slug)
	}
	// Title falls back to titleized slug
	if nodes[0].Title != "Getting Started" {
		t.Errorf("titleized: got %q", nodes[0].Title)
	}
}

func TestBuildTree_H1FallbackTitle(t *testing.T) {
	pages := map[string]*Page{
		"about": {
			Slug: "about",
			Path: "about.md",
			Meta: frontmatter.Meta{},
			Body: []byte("# About Us\n\nText here."),
		},
	}
	nodes := BuildTree(pages)
	if nodes[0].Title != "About Us" {
		t.Errorf("H1 fallback: got %q", nodes[0].Title)
	}
}

func metaPage(slug string, m frontmatter.Meta) *Page {
	return &Page{Slug: slug, Path: slug + ".md", Meta: m, Body: []byte("b")}
}

func slugsOf(nodes []*PageNode) []string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.Slug)
		out = append(out, slugsOf(n.Children)...)
	}
	return out
}

func TestBuildTree_HiddenLeftOutButKeptForEditors(t *testing.T) {
	pages := map[string]*Page{
		"a":         metaPage("a", frontmatter.Meta{Title: "A"}),
		"secret":    metaPage("secret", frontmatter.Meta{Title: "Secret", Hidden: true}),
		"g/_index":  metaPage("g/_index", frontmatter.Meta{Title: "G"}),
		"g/inner":   metaPage("g/inner", frontmatter.Meta{Title: "Inner"}),
		"g/private": metaPage("g/private", frontmatter.Meta{Title: "Private", Hidden: true}),
	}
	got := slugsOf(BuildTree(pages))
	if strings.Join(got, " ") != "a g/_index g/inner" {
		t.Errorf("served tree = %v", got)
	}
	var hidden []string
	var walk func([]*PageNode)
	walk = func(ns []*PageNode) {
		for _, n := range ns {
			if n.Hidden {
				hidden = append(hidden, n.Slug)
			}
			walk(n.Children)
		}
	}
	editor := BuildTreeFor(pages, true)
	walk(editor)
	if len(slugsOf(editor)) != 5 || strings.Join(hidden, " ") != "g/private secret" && strings.Join(hidden, " ") != "secret g/private" {
		t.Errorf("editor tree = %v, hidden = %v", slugsOf(editor), hidden)
	}
}

func TestBuildTree_HiddenFolderPageHidesTheFolder(t *testing.T) {
	pages := map[string]*Page{
		"h/_index": metaPage("h/_index", frontmatter.Meta{Title: "H", Hidden: true}),
		"h/x":      metaPage("h/x", frontmatter.Meta{Title: "X"}),
		"only/y":   metaPage("only/y", frontmatter.Meta{Title: "Y", Hidden: true}),
	}
	if got := BuildTree(pages); len(got) != 0 {
		t.Errorf("served tree = %v, want empty (hidden folder, and a folder with nothing visible)", slugsOf(got))
	}
	ed := BuildTreeFor(pages, true)
	if len(ed) != 2 {
		t.Fatalf("editor tree = %v", slugsOf(ed))
	}
	if !ed[0].Hidden || ed[0].Slug != "h/_index" {
		t.Errorf("hidden folder not marked: %+v", ed[0])
	}
}

func TestBuildTree_CollapsedOnFolders(t *testing.T) {
	pages := map[string]*Page{
		"open/_index":   metaPage("open/_index", frontmatter.Meta{Title: "Open", Expanded: true}),
		"open/a":        metaPage("open/a", frontmatter.Meta{Title: "A"}),
		"closed/_index": metaPage("closed/_index", frontmatter.Meta{Title: "Closed"}),
		"closed/b":      metaPage("closed/b", frontmatter.Meta{Title: "B"}),
		"noindex/c":     metaPage("noindex/c", frontmatter.Meta{Title: "C"}),
		"leaf":          metaPage("leaf", frontmatter.Meta{Title: "Leaf"}),
	}
	by := map[string]*PageNode{}
	for _, n := range BuildTree(pages) {
		by[n.Title] = n
	}
	if by["Open"].Collapsed {
		t.Error("bookCollapseSection: false folder must start open")
	}
	if !by["Closed"].Collapsed || !by["Noindex"].Collapsed {
		t.Error("folders default to collapsed, with or without a folder page")
	}
	if by["Leaf"].Collapsed || by["Closed"].Children[0].Collapsed {
		t.Error("pages are never collapsed")
	}
}

package wikitree

import (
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

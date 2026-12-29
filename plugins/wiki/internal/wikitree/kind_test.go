package wikitree

import (
	"testing"
)

func parsed(t *testing.T, files map[string]string) map[string]*Page {
	t.Helper()
	pages := map[string]*Page{}
	for file, text := range files {
		p, err := ParsePage(file, []byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if File(p.Slug) != file {
			t.Errorf("the file of %q is %q, want %q", p.Slug, File(p.Slug), file)
		}
		pages[p.Slug] = p
	}
	return pages
}

func TestIsPage(t *testing.T) {
	for file, want := range map[string]bool{
		"tides.md": true, "tour.ss": true, "a/_index.ss": true, "crew.manifest": false, "pier.png": false, "ss": false, "a.ss/pier.png": false,
	} {
		if IsPage(file) != want {
			t.Errorf("IsPage(%q) = %v", file, !want)
		}
	}
}

// TestBuildTree_Decks proves a deck is in the menu as a page is, by its settings, and
// as the page of a folder that has no other.
func TestBuildTree_Decks(t *testing.T) {
	pages := parsed(t, map[string]string{
		"tour.ss":           "---\ntitle: Harbour tour\nweight: 2\n---\n# Welcome\n",
		"tides.md":          "---\ntitle: Tides\nweight: 1\n---\n",
		"plans.ss":          "---\ntitle: Plans\nhidden: true\n---\n# Soon\n",
		"talks/_index.ss":   "---\ntitle: All talks\nweight: 3\n---\n# Talks\n",
		"talks/fog.ss":      "---\nlang: en\n---\n---\nspeaker: |\n  # say hello\n---\n# In the **fog**\n",
		"talks/ropes.ss":    "---\nlang: en\n---\n---\n# a remark\nalign: center\n---\nText only.\n",
		"both/_index.md":    "---\ntitle: Both\nweight: 4\n---\n",
		"both/_index.ss":    "---\ntitle: Displaced\n---\n# x\n",
		"plain/index.md":    "---\ntitle: Plain\nweight: 5\n---\n",
		"plain/_index.ss":   "---\ntitle: Displaced\n---\n# x\n",
		"_index.ss":         "---\ntitle: Home deck\n---\n# x\n",
		"unnamed/_index.ss": "---\nlang: en\n---\n# x\n",
	})
	nodes := BuildTree(pages)
	var got []string
	for _, n := range nodes {
		got = append(got, n.Title+"|"+n.Slug+"|"+n.Page+"|"+n.ShadowedPage)
	}
	want := []string{
		"Tides|tides||",
		"Harbour tour|tour.ss||",
		"All talks|talks/_index.ss|talks/_index.ss|",
		"Both|both/_index|both/_index.md|both/_index.ss",
		"Plain|plain/index|plain/index.md|plain/_index.ss",
		"Unnamed|unnamed/_index.ss|unnamed/_index.ss|",
	}
	if len(got) != len(want) {
		t.Fatalf("nodes %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("node %d is %q, want %q", i, got[i], want[i])
		}
	}
	talks := nodes[2].Children
	if len(talks) != 2 || talks[0].Title != "In the fog" || talks[1].Title != "Ropes" {
		t.Errorf("talks: %+v %+v", talks[0], talks[1])
	}
	if root := RootPage(pages, false); root == nil || root.Page != "_index.ss" || root.Title != "Home deck" {
		t.Errorf("root %+v", root)
	}
}

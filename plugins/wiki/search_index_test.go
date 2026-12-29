package main

import (
	"testing"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

// A new description over the same text is indexed again, with the title before it.
func TestIndex_Description(t *testing.T) {
	a, _ := wikitree.ParsePage("a.md", []byte("---\ntitle: Bread\ndescription: What we bake\n---\nRye."))
	b, _ := wikitree.ParsePage("a.md", []byte("---\ntitle: Bread\ndescription: What we eat\n---\nRye."))
	if about(a) != "Bread\nWhat we bake" {
		t.Errorf("the index is told %q", about(a))
	}
	if computeHashes(map[string]*wikitree.Page{"a": a})["a"] == computeHashes(map[string]*wikitree.Page{"a": b})["a"] {
		t.Error("a changed description is not a change")
	}
}

package main

import (
	"testing"

	"example.com/omni-plugin-search/internal/db"
)

// A new description over the same content is a changed document, or the vectors would
// keep the old one for good.
func TestChangedContextIsIndexedAgain(t *testing.T) {
	s := toolTestServer(t, nil)
	mustInsertRepo(t, s, db.Repo{RepoID: "r"})
	index := func(about string) string {
		status, _, err := s.indexDocument(t.Context(), indexRequest{RepoID: "r", DocID: "d", SourceType: "markdown", Context: about, Content: "# Bread\n\nRye."})
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	for i, c := range []struct{ about, want string }{{"How we bake", "indexed"}, {"How we bake", "unchanged"}, {"Baking at night", "indexed"}, {"", "indexed"}, {"", "unchanged"}} {
		if got := index(c.about); got != c.want {
			t.Errorf("%d: %q is %s, want %s", i, c.about, got, c.want)
		}
	}
	if contentHash("a", "b") == contentHash("", "ba") || contentHash("a", "b") == contentHash("b", "a") {
		t.Error("two documents have one hash")
	}
}

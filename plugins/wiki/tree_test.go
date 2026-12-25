package main

import (
	"encoding/json"
	"testing"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

func TestTree_FolderPagesAndRoot(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"_index.md":      page("Welcome", ""),
		"z.md":           page("Zed", ""),
		"both/_index.md": page("Both", ""),
		"both/index.md":  page("Other", ""),
		"only/index.md":  page("Only", ""),
		"only/x.md":      page("X", ""),
		"bare/y.md":      page("Y", ""),
		"index.md":       page("Root index", ""),
	})
	r.newDraft("d", "ana@example.com", nil)

	// Map order decides nothing, so read several times.
	for i := range 20 {
		draft := []string{"", "d"}[i%2]
		var resp treeResponse
		if err := json.Unmarshal(callHandler(t, s.tree, map[string]any{"draft": draft}), &resp); err != nil {
			t.Fatal(err)
		}
		root := resp.Root
		if root == nil || root.Page != "_index.md" || root.Slug != "_index" || root.Title != "Welcome" || root.ShadowedPage != "index.md" {
			t.Fatalf("root = %+v", root)
		}
		got := map[string]*wikitree.PageNode{}
		for _, n := range resp.Nodes {
			got[n.Title] = n
		}
		// The root's page is no node: the old sidebar is unchanged.
		if len(resp.Nodes) != 4 || got["Welcome"] != nil {
			t.Fatalf("nodes = %v", got)
		}
		if b := got["Both"]; b == nil || b.Slug != "both/_index" || b.Page != "both/_index.md" || b.ShadowedPage != "both/index.md" {
			t.Fatalf("both = %+v", b)
		}
		if o := got["Only"]; o == nil || o.Page != "only/index.md" || o.ShadowedPage != "" || o.Children[0].Page != "" {
			t.Fatalf("only = %+v", o)
		}
		if b := got["Bare"]; b == nil || b.Page != "" || got["Zed"].Page != "" {
			t.Fatalf("bare = %+v", b)
		}
	}
}

func TestTree_HiddenRoot(t *testing.T) {
	s, _ := wtServer(t, map[string]string{"_index.md": "---\ntitle: H\nhidden: true\n---\n", "a.md": page("A", "")})
	var served, editor treeResponse
	if err := json.Unmarshal(callHandler(t, s.tree, map[string]any{}), &served); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(callHandler(t, s.tree, map[string]any{"include_hidden": true}), &editor); err != nil {
		t.Fatal(err)
	}
	if served.Root != nil || len(served.Nodes) != 1 || editor.Root == nil || !editor.Root.Hidden {
		t.Errorf("served = %+v, editor root = %+v", served, editor.Root)
	}
}

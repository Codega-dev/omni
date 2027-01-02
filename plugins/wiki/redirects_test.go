package main

import (
	"encoding/json"
	"testing"

	"example.com/omni/plugin"
)

// TestPage_Redirects: wiki.page finds the page of an address that no page has (any
// more), in the published pages and in a draft.
func TestPage_Redirects(t *testing.T) {
	s, r := guideServer(t, map[string]string{
		"_redirects":           "/setup /guides/start\n/runbook/* #/runbooks/:splat\n",
		"guides/start.md":      page("Start", "x"),
		"guides/Tide Table.md": page("Tides", "x"),
	})
	r.newDraft("d", "ana@example.com", map[string]*string{"_redirects": str("/begin /guides/start\n")})
	for _, c := range []struct{ draft, link, path, moved string }{
		{"", "/setup/", "guides/start.md", ""},
		{"", "/guides/tide-table/", "guides/Tide Table.md", ""},
		{"", "/runbook/night", "", "#/runbooks/night"},
		{"d", "/begin", "guides/start.md", ""},
		{"d", "/guides/tide-table", "guides/Tide Table.md", ""},
	} {
		var out struct{ Path, Moved string }
		if err := json.Unmarshal(callHandler(t, s.page, map[string]any{"link": c.link, "draft": c.draft}), &out); err != nil {
			t.Fatal(err)
		}
		if out.Path != c.path || out.Moved != c.moved {
			t.Errorf("%s in %q: %+v", c.link, c.draft, out)
		}
	}
	for draft, link := range map[string]string{"": "/begin", "d": "/setup"} {
		if err := callHandlerErr(t, s.page, map[string]any{"link": link, "draft": draft}); codeOf(err) != plugin.CodeNotFound {
			t.Errorf("%s in %q: %v", link, draft, err)
		}
	}
	// The file is read again when it changes.
	r.land("", map[string]*string{"_redirects": str("/begin /guides/start\n")})
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if err := callHandlerErr(t, s.page, map[string]any{"link": "/setup"}); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("/setup after its line went: %v", err)
	}
}

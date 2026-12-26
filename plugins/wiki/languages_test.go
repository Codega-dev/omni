package main

import (
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// TestPage_Link proves wiki.page opens a link by the rule the link check has, in
// the published pages and in a draft, and that the page tool finds a folder's
// page and one named without its language.
func TestPage_Link(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"en/tides.md": page("Tides", ""), "en/guides/_index.md": page("Guides", ""),
		"de/quay-de.md": page("Kai", ""), "de/start.md": page("Start", ""),
	})
	s.scope = sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de"}}
	fresh := page("Neu", "")
	r.newDraft("d", "cam@example.com", map[string]*string{"de/neu-de.md": &fresh})
	for _, c := range []struct{ draft, from, link, want string }{
		{"", "de/start.md", "/quay", "de/quay-de.md"},
		{"", "de/start.md", "/tides/#high", "en/tides.md"},
		{"", "", "/guides/", "en/guides/_index.md"},
		{"", "de/start.md", "/neu", ""},
		{"", "de/start.md", "https://example.com/tides", ""},
		{"d", "de/start.md", "/neu", "de/neu-de.md"},
		{"d", "de/start.md", "/tides", "en/tides.md"},
	} {
		var out pageResponse
		err := call(as(cam), s.page, map[string]any{"draft": c.draft, "from": c.from, "link": c.link}, &out)
		if c.want == "" {
			if codeOf(err) != plugin.CodeNotFound {
				t.Errorf("%+v: %+v, %v, want NOT_FOUND", c, out, err)
			}
			continue
		}
		if err != nil || out.Path != c.want {
			t.Errorf("%+v leads to %q, %v", c, out.Path, err)
		}
	}
	if err := call(as(cam), s.page, map[string]any{"link": "/tides", "slug": "en/tides"}, nil); err == nil {
		t.Error("a link and a slug were both taken")
	}
	if err := call(as(cam), s.page, map[string]any{"link": "x", "from": "../a.md"}, nil); err == nil {
		t.Error("a page outside the wiki was taken")
	}
	for slug, want := range map[string]string{"tides": "/en/tides", "de/quay": "/de/quay-de", "guides": "/en/guides/_index"} {
		raw := callHandler(t, s.getPageTool, map[string]any{"slug": slug})
		if !strings.Contains(string(raw), want) {
			t.Errorf("the tool answers %s for %s", raw, slug)
		}
	}
}

// TestPDFGuide_Languages proves where a guide's pages are looked for, paths with a
// slash in front too: beside it in its language folder, and for a guide outside
// those folders in the language asked for, else the default one.
func TestPDFGuide_Languages(t *testing.T) {
	list := "# At sea\n$/intro.md\n/tides.md\nferry.md\n"
	s, _ := wtServer(t, map[string]string{
		"en/intro.md": page("Intro", "Hello."), "en/tides.md": page("Tides", "Text."), "en/ferry.md": page("Ferry", "Text."), "en/book.md": page("Book", list),
		"de/intro-de.md": page("Vorwort", "Text."), "de/tides-de.md": page("Gezeiten", "Text."), "de/ferry.md": page("Faehre", "Text."),
		"guides/book.md": page("Book", list),
	})
	s.scope = sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de"}}
	for _, c := range []struct{ guide, lang, want string }{
		{"en/book.md", "", "Tides Ferry"},
		{"guides/book.md", "", "Tides Ferry"},
		{"guides/book.md", "de", "Gezeiten Faehre"},
	} {
		var out struct {
			Entries []pdfOutlineEntry `json:"entries"`
		}
		if err := call(as(cam), s.pdfOutline, map[string]any{"guide": c.guide, "lang": c.lang}, &out); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		var got []string
		for _, e := range out.Entries {
			if !strings.HasPrefix(e.Path, "#") {
				got = append(got, e.Title)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%+v holds %q", c, got)
		}
	}
}

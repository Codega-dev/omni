package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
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
		{"en/book.md", "", "Intro Tides Ferry"},
		{"guides/book.md", "", "Intro Tides Ferry"},
		{"guides/book.md", "de", "Vorwort Gezeiten Faehre"},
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

// titles are the nodes' titles, a folder's with its own in brackets.
func titles(nodes []*wikitree.PageNode) string {
	var out []string
	for _, n := range nodes {
		s := n.Title
		if len(n.Children) > 0 {
			s += "(" + titles(n.Children) + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// TestTree_Languages proves the menu is one language's: without the language folders,
// with the pages that are in none, and with the default language's front page where
// there is no other. A draft has one too.
func TestTree_Languages(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"en/_index.md": page("Harbour", ""), "en/tides.md": page("Tides", ""), "en/guides/_index.md": page("Guides", ""), "en/guides/ropes.md": page("Ropes", ""),
		"de/_index.md": page("Hafen", ""), "de/tides-de.md": page("Gezeiten", ""), "de/secret.md": "---\ntitle: Geheim\nhidden: true\n---\n",
		"fr/tides.md": page("Marées", ""),
		"imprint.md":  page("Imprint", ""), "about.md": page("About", ""), "about-de.md": page("Impressum", ""),
	})
	s.scope = sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de", "fr"}}
	fresh := page("Neu", "")
	r.newDraft("d", "cam@example.com", map[string]*string{"de/neu.md": &fresh})
	for _, c := range []struct {
		req              map[string]any
		lang, root, want string
	}{
		{map[string]any{}, "en", "en/_index.md", "About Guides(Ropes) Imprint Tides"},
		{map[string]any{"lang": "DE"}, "de", "de/_index.md", "Gezeiten Impressum Imprint"},
		{map[string]any{"lang": "de", "include_hidden": true}, "de", "de/_index.md", "Geheim Gezeiten Impressum Imprint"},
		{map[string]any{"lang": "fr"}, "fr", "en/_index.md", "Imprint Marées"},
		{map[string]any{"lang": "xx"}, "en", "en/_index.md", "About Guides(Ropes) Imprint Tides"},
		{map[string]any{"lang": "de", "draft": "d"}, "de", "de/_index.md", "Geheim Gezeiten Impressum Imprint Neu"},
		{map[string]any{"lang": "de", "files": true}, "de", "", "About Fr(Marées) De(Gezeiten) En(Guides(Ropes) Tides) Impressum Imprint"},
	} {
		var out treeResponse
		if err := call(as(cam), s.tree, c.req, &out); err != nil {
			t.Fatalf("%v: %v", c.req, err)
		}
		root := ""
		if out.Root != nil {
			root = out.Root.Page
		}
		got := titles(out.Nodes)
		if c.req["files"] == true {
			got = strings.NewReplacer("Hafen(", "De(", "Harbour(", "En(").Replace(got)
		}
		if out.Lang != c.lang || root != c.root || got != c.want {
			t.Errorf("%v: %q, front page %q: %s\nwant %q, %q: %s", c.req, out.Lang, root, got, c.lang, c.root, c.want)
		}
		want := []wikiLanguage{{"en", "English", "en"}, {"de", "Deutsch", "de"}, {"fr", "Français", "fr"}}
		if !slices.Equal(out.Languages, want) {
			t.Errorf("languages %+v", out.Languages)
		}
	}
	// Slugs, paths and folders stay the wiki's own.
	raw := string(callHandler(t, s.tree, map[string]any{}))
	for _, want := range []string{`"slug":"en/guides/ropes"`, `"folder":"en/guides"`, `"page":"en/guides/_index.md"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("the tree lacks %s: %s", want, raw)
		}
	}
}

func TestWikiLanguageNames(t *testing.T) {
	for _, c := range []struct{ codes, want string }{
		{"en_US de pt_BR", "English|Deutsch|Português"},
		{"en_US en_GB pt pt_BR", "English (United States)|English (United Kingdom)|Português|Português (Brasil)"},
		{"zh-CN zh-TW klingon", "简体中文|繁體中文|klingon"},
	} {
		var got []string
		for _, w := range wikiLanguages(validate.Languages{Dir: "docs", Codes: strings.Fields(c.codes)}) {
			got = append(got, w.Name)
			if w.Folder != "docs/"+w.Code {
				t.Errorf("%s is in %s", w.Code, w.Folder)
			}
		}
		if strings.Join(got, "|") != c.want {
			t.Errorf("%s: %q, want %q", c.codes, strings.Join(got, "|"), c.want)
		}
	}
}

// TestLanguagesOfAPage proves where a page is in other languages, and that one
// changed before the default language's is said to be older, at one question to git
// for each version of a file.
func TestLanguagesOfAPage(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"en/tides.md": page("Tides", ""), "de/tides-de.md": page("Gezeiten", ""), "fr/tides.md": page("Marées", ""),
		"de/only.md": page("Nur hier", ""), "imprint.md": page("Imprint", ""),
	})
	s.scope = sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de", "fr"}}
	day := func(n int) time.Time { return time.Date(2026, 3, n, 9, 0, 0, 0, time.UTC) }
	r.ages = map[string]time.Time{"en/tides.md": day(5), "de/tides-de.md": day(4), "fr/tides.md": day(5)}
	r.newDraft("d", "cam@example.com", map[string]*string{"fr/tides.md": nil})
	const all = `{"path":"%s","lang":"%s","languages":[{"code":"en","path":"en/tides.md"},{"code":"de","path":"de/tides-de.md","older":true},{"code":"fr","path":"fr/tides.md"}]}`
	for _, c := range []struct{ draft, path, want string }{
		{"", "en/tides.md", fmt.Sprintf(all, "en/tides.md", "en")},
		{"", "de/tides-de.md", fmt.Sprintf(all, "de/tides-de.md", "de")},
		{"", "de/only.md", `{"path":"de/only.md","lang":"de","languages":[{"code":"de","path":"de/only.md"}]}`},
		{"", "imprint.md", `{"path":"imprint.md","lang":"","languages":[]}`},
		{"d", "en/tides.md", `{"path":"en/tides.md","lang":"en","languages":[{"code":"en","path":"en/tides.md"},{"code":"de","path":"de/tides-de.md","older":true}]}`},
	} {
		if got := string(callHandler(t, s.languages, map[string]any{"path": c.path, "draft": c.draft})); got != c.want {
			t.Errorf("%s in %q:\n%s\nwant\n%s", c.path, c.draft, got, c.want)
		}
	}
	if r.agesAsked != 3 {
		t.Errorf("git was asked %d times about three files", r.agesAsked)
	}
	if err := call(as(cam), s.languages, map[string]any{"path": "fr/tides.md", "draft": "d"}, nil); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("a page that is not there: %v", err)
	}
}

// TestLanguagesOfAPage_Git proves the times are the repository's, in a wiki that is a
// folder of it.
func TestLanguagesOfAPage_Git(t *testing.T) {
	g := newGitRigIn(t, "port", map[string]string{"port/en/tides.md": page("Tides", ""), "port/de/tides.md": page("Gezeiten", "")})
	at, err := g.s.src.(backend.Versions).Changed(t.Context(), "", "de/tides.md")
	if err != nil || time.Since(at) > time.Hour || time.Since(at) < -time.Hour {
		t.Errorf("changed at %v, %v", at, err)
	}
	if at, err := g.s.src.(backend.Versions).Changed(t.Context(), "", "de/none.md"); err != nil || !at.IsZero() {
		t.Errorf("a file that is not there changed at %v, %v", at, err)
	}
}

func TestPickLanguage(t *testing.T) {
	l := validate.Languages{Codes: []string{"en_US", "de", "zh-Hans", "zh-Hant"}}
	for want, code := range map[string]string{
		"": "en_US", "de": "de", "DE": "de", "en-us": "en_US", "en": "en_US", "de-AT": "de",
		"zh-hant": "zh-Hant", "fr": "en_US", "fr-CA, fr ,de-CH,en": "de", "zh": "zh-Hans",
	} {
		if got := pickLanguage(l, want); got != code {
			t.Errorf("%q: %q, not %q", want, got, code)
		}
	}
}

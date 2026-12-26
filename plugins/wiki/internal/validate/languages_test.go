package validate

import (
	"context"
	"slices"
	"testing"
)

// harbourLanguages is a wiki with English, German and Brazilian pages.
var harbourLanguages = map[string]string{
	"en/_index.md":           "home",
	"en/tides.md":            "",
	"en/ferry.md":            "",
	"en/guides/_index.md":    "",
	"en/start.md":            "",
	"de/_index.md":           "",
	"de/tides.md":            "",
	"de/quay-de.md":          "",
	"de/guides/_index-de.md": "",
	"de/nur.md":              "",
	"pt_BR/quay-pt-BR.md":    "",
	"shared.md":              "",
	"notes/mooring.md":       "",
	"notes/mooring-de.md":    "",
	"notes/log-de.md":        "",
	"notes/log.md":           "",
}

// TestLinks_Languages proves where a link leads in a wiki with languages, for the
// link rule and for callers that open links alike.
func TestLinks_Languages(t *testing.T) {
	langs := Languages{Codes: []string{"en", "de", "pt_BR"}}
	files := map[string]string{}
	for p := range harbourLanguages {
		files[p] = page("Harbour", "")
	}
	src := newFake()
	src.set("", files)
	snap, err := NewEngine(src, WithLanguages(langs)).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ from, link, want string }{
		// The page's own language first, whatever its place in the folder.
		{"en/start.md", "/tides", "en/tides.md"},
		{"de/tides.md", "/tides/", "de/tides.md"},
		{"de/tides.md", "/tides.md#high", "de/tides.md"},
		{"de/tides.md", "/", "de/_index.md"},
		// The ending is left out in the language's folder.
		{"de/tides.md", "/quay", "de/quay-de.md"},
		{"de/tides.md", "/quay.md", "de/quay-de.md"},
		{"de/tides.md", "quay", "de/quay-de.md"},
		{"de/tides.md", "/guides/", "de/guides/_index-de.md"},
		{"pt_BR/quay-pt-BR.md", "/quay", "pt_BR/quay-pt-BR.md"},
		// Beside a page of the default language, the page's own comes first.
		{"notes/log-de.md", "mooring", "notes/mooring-de.md"},
		{"notes/log-de.md", "/notes/mooring", "notes/mooring-de.md"},
		{"notes/log-de.md", "/notes/mooring.md", "notes/mooring.md"},
		{"notes/log.md", "mooring", "notes/mooring.md"},
		// A page that is not translated is read in the default language.
		{"de/tides.md", "/ferry", "en/ferry.md"},
		{"notes/log.md", "/ferry", "en/ferry.md"},
		// As written: another language on purpose, and what is in none.
		{"en/start.md", "/de/quay", "de/quay-de.md"},
		{"en/start.md", "/shared", "shared.md"},
		// A page only another language has is none of the reader's.
		{"en/start.md", "/nur", ""},
		{"en/start.md", "/quay", ""},
		// A relative link stays in its folder.
		{"de/tides.md", "ferry", ""},
	} {
		if got := resolve(plain(snap), c.from, c.link).File; got != c.want {
			t.Errorf("%s in %s leads to %q, want %q", c.link, c.from, got, c.want)
		}
		got, _ := ResolveLink(langs, func(p string) bool { _, ok := files[p]; return ok }, c.from, c.link)
		if got != c.want {
			t.Errorf("ResolveLink: %s in %s leads to %q, want %q", c.link, c.from, got, c.want)
		}
	}
	// Without languages a "/" is the root and an ending is part of the name.
	one, err := NewEngine(src).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"/tides", "/quay", "quay"} {
		if got := resolve(plain(one), "de/tides.md", link).File; got != "" {
			t.Errorf("one language: %s leads to %q", link, got)
		}
	}
}

// TestLanguages_Dir proves language folders below another folder work the same.
func TestLanguages_Dir(t *testing.T) {
	l := Languages{Dir: "content", Codes: []string{"en", "de"}}
	files := map[string]bool{"content/en/tides.md": true, "content/de/quay-de.md": true, "content/en/ferry.md": true}
	has := func(p string) bool { return files[p] }
	for link, want := range map[string]string{
		"/quay": "content/de/quay-de.md", "/ferry": "content/en/ferry.md", "/content/en/tides": "content/en/tides.md", "/en/tides": "",
	} {
		if got, named := ResolveLink(l, has, "content/de/quay-de.md", link); got != want || !named {
			t.Errorf("%s leads to %q, want %q", link, got, want)
		}
	}
	for _, link := range []string{"https://example.com/x", "#top", "mailto:a@example.com"} {
		if got, named := ResolveLink(l, has, "content/en/tides.md", link); got != "" || named {
			t.Errorf("%s names %q", link, got)
		}
	}
}

// TestLanguages_SamePage proves which files are one page in several languages.
func TestLanguages_SamePage(t *testing.T) {
	l := Languages{Codes: []string{"en", "de", "pt_BR"}}
	files := map[string]bool{}
	for _, f := range []string{
		"en/_index.md", "de/_index.md",
		"en/tides.md", "de/tides-de.md", "pt_BR/tides-pt-BR.md",
		"en/guides/_index.md", "de/guides.md",
		"en/ropes-en.md", "en/quay-de.md",
		"about.md", "about-de.md", "imprint.md", "de.md",
	} {
		files[f] = true
	}
	has := func(p string) bool { return files[p] }
	for _, c := range []struct{ file, of, en, de, pt string }{
		{"en/_index.md", "en", "en/_index.md", "de/_index.md", ""},
		{"de/tides-de.md", "de", "en/tides.md", "de/tides-de.md", "pt_BR/tides-pt-BR.md"},
		{"pt_BR/tides-pt-BR.md", "pt_BR", "en/tides.md", "de/tides-de.md", "pt_BR/tides-pt-BR.md"},
		{"de/guides.md", "de", "en/guides/_index.md", "de/guides.md", ""},
		{"en/ropes-en.md", "en", "en/ropes-en.md", "", ""},
		{"en/quay-de.md", "en", "en/quay-de.md", "", ""}, // only its own language is an ending
		{"about.md", "en", "about.md", "about-de.md", ""},
		{"about-de.md", "de", "about.md", "about-de.md", ""},
		{"imprint.md", "", "imprint.md", "", ""}, // in no one language: a page for all
	} {
		got := []string{l.Of(has, c.file), l.In(has, "en", c.file), l.In(has, "de", c.file), l.In(has, "pt_BR", c.file)}
		if want := []string{c.of, c.en, c.de, c.pt}; !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", c.file, got, want)
		}
	}
	one := Languages{}
	if one.Of(has, "en/tides.md") != "" || one.In(has, "en", "en/tides.md") != "" {
		t.Error("a wiki with one language has languages")
	}
}

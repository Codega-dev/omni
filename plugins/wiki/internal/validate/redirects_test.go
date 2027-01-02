package validate

import (
	"context"
	"strings"
	"testing"
)

func TestParseRedirects_LeavesOutWhatIsNone(t *testing.T) {
	r, problems := ParseRedirects([]byte("\ufeff# moved in spring\n\n/a /b 301\n/a /c\nlonely\nb /c\n/x*/y /c\n/x/*/y/* /c\n/p https://example.com\n/q //example.com\n"))
	want := []string{
		"_redirects, line 5: an address and where it leads belong on one line",
		"_redirects, line 6: an address starts with /",
		"_redirects, line 7: a * stands at the end only, after a /",
		"_redirects, line 8: a * stands at the end only",
		"_redirects, line 9: an address starts with /",
		"_redirects, line 10: an address starts with /",
	}
	if strings.Join(problems, "\n") != strings.Join(want, "\n") {
		t.Errorf("problems:\n%s", strings.Join(problems, "\n"))
	}
	if got := r.to("a"); got != "/b" {
		t.Errorf("/a leads to %q, want the first line's /b", got)
	}
	// Two addresses that differ in little are two when both are there as written.
	r, _ = ParseRedirects([]byte("/x--y /one\n/x-y /two\n"))
	for from, want := range map[string]string{"/x--y": "/one", "/x-y/": "/two", "/X_Y": "/one"} {
		if got := r.to(from); got != want {
			t.Errorf("%s leads to %q, want %q", from, got, want)
		}
	}
}

// TestSite_Resolve proves the order of the three ways an address finds its page, and
// that the check of links agrees.
func TestSite_Resolve(t *testing.T) {
	moved := `
/old/setup            /guides/first-steps
/old/space%20here     /guides/First%20Steps.md
/guides/kept          /start
/gone                 /nowhere
/chain                /old/setup
/archive/*            /guides/:splat
/runbook/*            #/runbooks/:splat
/pair                 /guides/kept#part
`
	files := map[string]string{
		"_index.md": "", "start.md": "", "guides/_index.md": "", "guides/First Steps.md": "", "guides/kept.md": "",
		"guides/R&D_plan.md": "", "Ship Yard/_index.md": "", "Ship Yard/crane.md": "",
		"twins/a b.md": "", "twins/a, b.md": "", "UPPER.md": "", RedirectsFile: moved,
	}
	src := newFake()
	src.set("", files)
	snap, err := NewEngine(src).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var pages []string
	for p := range files {
		if strings.HasSuffix(p, ".md") {
			pages = append(pages, p)
		}
	}
	r, problems := ParseRedirects([]byte(moved))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	site := NewSite(Languages{}, pages, r)
	for _, c := range []struct{ link, file, away string }{
		{"/guides/first-steps/", "guides/First Steps.md", ""}, // as a site generator writes it
		{"/guides/first-steps.md", "guides/First Steps.md", ""},
		{"/guides/First%20Steps", "guides/First Steps.md", ""},
		{"/guides/rd-plan#costs", "guides/R&D_plan.md", ""},
		{"/ship-yard", "Ship Yard/_index.md", ""},
		{"/ship-yard/_index", "Ship Yard/_index.md", ""},
		{"/ship-yard/crane/", "Ship Yard/crane.md", ""},
		{"/twins/a-b", "", ""}, // two pages have it
		{"/old/setup/", "guides/First Steps.md", ""},
		{"/Old/Setup.md?x=1#part", "guides/First Steps.md", ""},
		{"/old/space here", "guides/First Steps.md", ""},
		{"/guides/kept", "guides/kept.md", ""}, // a page goes before a redirect
		{"/pair", "guides/kept.md", ""},
		{"/gone", "", ""},
		{"/chain", "", ""}, // one redirect, not two
		{"/archive/kept/", "guides/kept.md", ""},
		{"/archive", "guides/_index.md", ""},
		{"/archivex/kept", "", ""},
		{"/runbook/night shift/", "", "#/runbooks/night%20shift"},
		{"https://example.com/old/setup", "", ""},
		{"#top", "", ""},
	} {
		if file, away := site.Resolve("", c.link); file != c.file || away != c.away {
			t.Errorf("%s leads to %q %q, want %q %q", c.link, file, away, c.file, c.away)
		}
		if strings.Contains(c.link, "://") || strings.HasPrefix(c.link, "#") {
			continue
		}
		got := resolve(NewView(snap, nil, nil), "start.md", c.link)
		if got.File != c.file || got.Away != c.away {
			t.Errorf("the check: %s leads to %q %q, want %q %q", c.link, got.File, got.Away, c.file, c.away)
		}
	}

	// Letter case alone: the check names the right form, and an address still opens.
	if file, _ := site.Resolve("", "/upper"); file != "UPPER.md" {
		t.Errorf("/upper leads to %q", file)
	}
	if got := resolve(NewView(snap, nil, nil), "start.md", "/upper"); got.File != "" || len(got.Fixes) != 1 {
		t.Errorf("the check: /upper %+v", got)
	}

	// So does a path from the root without its "/".
	if file, _ := site.Resolve("Ship Yard/crane.md", "guides/kept"); file != "guides/kept.md" {
		t.Errorf("guides/kept in a folder leads to %q", file)
	}

	// A draft's own pages count, and those it deletes do not.
	v := NewView(snap, map[string]string{"guides/New Page.md": "x"}, []string{"twins/a b.md", "guides/First Steps.md"})
	for link, want := range map[string]string{"/guides/new-page": "guides/New Page.md", "/twins/a-b": "twins/a, b.md", "/guides/first-steps": ""} {
		if got := resolve(v, "start.md", link).File; got != want {
			t.Errorf("in the draft %s leads to %q, want %q", link, got, want)
		}
	}
}

// TestSite_Languages: an address without its language, and a file name that ends in it.
func TestSite_Languages(t *testing.T) {
	r, _ := ParseRedirects([]byte("/crew/tides /low-tide\n/de/crew/tides /de/low-tide\n"))
	s := NewSite(Languages{Dir: "docs", Codes: []string{"en", "de"}},
		[]string{"docs/en/Low Tide.md", "docs/de/Low Tide-de.md", "docs/en/Only Here.md"}, r)
	for _, c := range [][3]string{
		{"", "/low-tide", "docs/en/Low Tide.md"},
		{"docs/de/Low Tide-de.md", "/low-tide", "docs/de/Low Tide-de.md"},
		{"docs/de/Low Tide-de.md", "/only-here", "docs/en/Only Here.md"},
		{"", "/docs/de/low-tide", "docs/de/Low Tide-de.md"},
		{"", "/crew/tides", "docs/en/Low Tide.md"},
		{"docs/de/Low Tide-de.md", "/crew/tides", "docs/de/Low Tide-de.md"},
	} {
		if got, _ := s.Resolve(c[0], c[1]); got != c[2] {
			t.Errorf("%s from %q leads to %q, want %q", c[1], c[0], got, c[2])
		}
	}
}

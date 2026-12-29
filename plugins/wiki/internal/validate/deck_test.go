package validate

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const tour = `---
title: Harbour tour
nonsense: [1, 2]
---
---
title: Welcome
background: images/fog.png
---
# Welcome ✔

See [the tides](/tides) and [a page](gone.md).
![Pier](images/pier.png)
|| ### Pier [map](maps/pier)
` + "`[code](nowhere.md)`" + `
:::node x=40% y=10% width=30%
The [light](/lights/) and ![Lamp](images/lamp.png)
[again](gone.md)
:::
Boats [leave]() here.
---
background: "#0a2540"
---
[Second](tour.ss#slide-1), [here](#nothing), [site](https://pier.example)
:::nod x=1%
`

func findingsOf(s *Snapshot, p string) []string {
	var out []string
	for _, f := range plain(s).Findings(p) {
		target := f.Anchor.Target
		out = append(out, fmt.Sprintf("%d:%d %s %s %s#%d", f.Line, f.Column, f.Severity, f.Code, target, f.Anchor.Occurrence))
	}
	return out
}

// TestDeckFindings proves the links and pictures of every part of a slide are checked
// where they are written, with the deck's own mistakes, and nothing that is about
// markdown pages: no front-matter schema, no heading anchors, no printable characters.
func TestDeckFindings(t *testing.T) {
	src := newFake()
	src.set("", map[string]string{
		"tour.ss": tour, "tides.md": page("Tides", "x"), "maps/pier.md": page("Map", "x"), "images/pier.png": "x",
		"broken.ss": "# No settings\n[x](gone.md)\n",
	})
	e := NewEngine(src, WithSchema(Schema{Fields: []SchemaField{{Key: "weight", Required: true}}}))
	s, err := e.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"7:13 error broken_image images/fog.png#0",
		"11:29 error broken_link gone.md#0",
		"16:5 error broken_link /lights/#0",
		"16:27 error broken_image images/lamp.png#0",
		"17:1 error broken_link gone.md#1",
		"19:7 warning empty_link #0",
		"24:1 warning deck_markup #0",
	}
	if got := findingsOf(s, "tour.ss"); !slices.Equal(got, want) {
		t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := findingsOf(s, "broken.ss"); !slices.Equal(got, []string{"1:1 error not_a_deck #0"}) {
		t.Errorf("not a deck: %q", got)
	}
	if in := plain(s).InboundAll("images/pier.png"); len(in) != 1 || in[0].From != "tour.ss" {
		t.Errorf("who shows the pier: %v", in)
	}
}

// TestDeckLinks proves a link leads to a deck after every markdown form of its address.
func TestDeckLinks(t *testing.T) {
	files := map[string]string{
		"talks/tour.ss": tour, "talks/_index.ss": tour,
		"talks/both.ss": tour, "talks/both.md": page("Both", ""),
		"docks/_index.ss": tour, "docks/index.md": page("Docks", ""),
		"_index.ss": tour,
	}
	has := func(p string) bool { _, ok := files[p]; return ok }
	for link, want := range map[string]string{
		"/talks/tour": "talks/tour.ss", "/talks/tour/": "talks/tour.ss", "/talks/tour.ss": "talks/tour.ss",
		"tour#slide-2": "talks/tour.ss", "/talks/": "talks/_index.ss", "/talks": "talks/_index.ss",
		"/talks/both": "talks/both.md", "/talks/both.ss": "talks/both.ss", "/docks/": "docks/index.md",
		"/": "_index.ss", "/talks/none": "",
	} {
		if got, _ := ResolveLink(Languages{}, has, "talks/a.md", link); got != want {
			t.Errorf("%s leads to %q, want %q", link, got, want)
		}
	}
}

// TestDeckIsParsedByPath proves the same bytes are a deck under one name and markdown
// under another, and that Prime spares the read of a deck.
func TestDeckIsParsedByPath(t *testing.T) {
	src := newFake()
	text := "---\ntitle: T\n---\n---\nbackground: gone.png\n---\n# x\n"
	src.set("", map[string]string{"a.md": text, "a.ss": text})
	e := NewEngine(src)
	s, err := e.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if md, deck := findingsOf(s, "a.md"), findingsOf(s, "a.ss"); len(md) != 0 || len(deck) != 1 {
		t.Errorf("markdown %q, deck %q", md, deck)
	}
	primed := newFake()
	primed.set("", map[string]string{"a.ss": text})
	e = NewEngine(primed)
	e.Prime("a.ss", s.Files()["a.ss"], []byte(text))
	if _, err := e.Snapshot(t.Context(), ""); err != nil || primed.blobReads != 0 {
		t.Errorf("reads %d, %v", primed.blobReads, err)
	}
}

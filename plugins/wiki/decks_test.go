package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// tourDeck is a deck with a picture, links, notes and a background.
const tourDeck = `---
title: Harbour tour
description: What a visitor sees from the pier.
owner: Harbour office
version: 1.2
---
---
title: Welcome
background: images/pier.png
speaker: |
  Welcome everybody.
---
# Harbour tour

See [the tides](/tides) first.
---
## Stops
|| ### Pier
![The pier](images/pier.png)
|| ### Market
Read [the prices](https://market.example/prices).
---
:::node x=40% y=10% width=30% step=1
The light turns [twice](/tides.md) a minute.
:::
`

// TestDeck_IsAPage proves a deck is in the menu and read, by slug, path and link, on the
// published branch and in a draft.
func TestDeck_IsAPage(t *testing.T) {
	s, r := wtServer(t, map[string]string{
		"tides.md": page("Tides", "High and low."), "images/pier.png": "x",
		"talks/tour.ss": tourDeck, "talks/_index.ss": "---\ntitle: Talks\n---\n# Talks\n",
		"talks/both.md": page("Both", "Text."), "talks/both.ss": "---\ntitle: Both slides\n---\n# Both\n",
	})
	fresh := "---\ntitle: Night tour\n---\n# At night\n"
	r.newDraft("d", "ana@example.com", map[string]*string{"talks/night.ss": &fresh})

	var tree struct{ Nodes []*wikitree.PageNode }
	if err := json.Unmarshal(callHandler(t, s.tree, map[string]any{}), &tree); err != nil {
		t.Fatal(err)
	}
	folder := tree.Nodes[0]
	if folder.Title != "Talks" || folder.Page != "talks/_index.ss" || len(folder.Children) != 3 || folder.Children[2].Slug != "talks/tour.ss" {
		t.Errorf("menu folder %+v", folder)
	}

	for _, req := range []map[string]any{
		{"slug": "talks/tour.ss"}, {"path": "talks/tour.ss"}, {"link": "/talks/tour.ss"}, {"path": "talks/tour.ss", "draft": "d"},
		{"path": "talks/tour.ss", "version": ver(tourDeck)},
	} {
		var out pageResponse
		if err := json.Unmarshal(callHandler(t, s.page, req), &out); err != nil {
			t.Fatal(err)
		}
		if out.Path != "talks/tour.ss" || out.Title != "Harbour tour" || out.Source != tourDeck || out.Version != ver(tourDeck) ||
			out.Owner != "Harbour office" || out.DocVersion != "1.2" || out.FrontMatter+out.Body != tourDeck || !strings.HasPrefix(out.Body, "---\ntitle: Welcome") {
			t.Errorf("%v: %+v", req, out)
		}
	}
	var night pageResponse
	if err := json.Unmarshal(callHandler(t, s.page, map[string]any{"slug": "talks/night.ss", "draft": "d"}), &night); err != nil || night.Title != "Night tour" {
		t.Errorf("the draft's deck: %+v, %v", night, err)
	}
	if err := callHandlerErr(t, s.page, map[string]any{"slug": "talks/night.ss"}); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("a deck only a draft has: %v", err)
	}
}

// TestDeck_InGuides proves a guide's menu has its decks, and its PDF and a folder's leave
// them out: they are slides of their own.
func TestDeck_InGuides(t *testing.T) {
	r := newPDFRig(t)
	for p, content := range map[string]string{
		"content/en/tour.ss":           "---\ntitle: Tour\n---\n# Tour\n",
		"content/en/talks/_index.ss":   "---\ntitle: All talks\n---\n# Talks\n",
		"content/en/talks/fog.md":      page("Fog", "Slow down."),
		"content/en/visit.md":          page("Visit", "# Visits\ntour.ss\nharbour.md\n"),
		"content/books/visit.manifest": "$ en/visit.md\n# Visits\n$ talks/_index.ss\ntour.ss\nharbour.md\n",
	} {
		r.main.files[p] = fakeFile{content: content, version: ver(content)}
	}
	if err := r.s.reload(); err != nil {
		t.Fatal(err)
	}
	var tree struct{ Nodes []*wikitree.PageNode }
	if err := json.Unmarshal(callHandler(t, r.s.tree, map[string]any{}), &tree); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(tree.Nodes)
	if !strings.Contains(string(raw), `"slug":"content/en/tour.ss","title":"Tour"`) {
		t.Errorf("the guide's menu has no deck: %s", raw)
	}
	for _, c := range []struct {
		req  map[string]any
		want []string
	}{
		{map[string]any{"guide": "content/en/visit.md"}, []string{"Visits", "Harbour"}},
		{map[string]any{"guide": "content/books/visit.manifest"}, []string{"Visit", "Visits", "Harbour"}},
		{map[string]any{"folder": "content/en/talks"}, []string{"Fog"}},
	} {
		r.drawn = nil
		r.print(t, "crew", c.req)
		var got []string
		for _, p := range r.drawn[0].Pages {
			got = append(got, p.Title)
			if wikitree.IsDeck(p.Place) {
				t.Errorf("%v prints the deck %s as text", c.req, p.Place)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%v prints %q, want %q", c.req, got, c.want)
		}
	}
}

// TestDeck_Saved proves a deck is made and changed like a page: by its whole source, or
// by its body with the deck's settings kept byte for byte, though a body starts with the
// settings of the first slide.
func TestDeck_Saved(t *testing.T) {
	base := strings.ReplaceAll(tourDeck, "images/pier.png", "/images/pier.png")
	s, r := wtServer(t, map[string]string{
		"tides.md": page("Tides", ""), "static/images/pier.png": "x", "talks/tour.ss": base,
	})
	_, body, _ := strings.Cut(base, "version: 1.2\n---\n")
	body = strings.Replace(body, "Welcome everybody.", "Good morning.", 1)
	out := saveMany(t, s, map[string]any{"message": "Greet", "files": []any{
		map[string]any{"slug": "talks/tour.ss", "body": body, "base_version": ver(base)},
		map[string]any{"path": "talks/new.ss", "source": "---\ntitle: New\n---\n# One\n", "base_version": ""},
	}})
	if out.Status != "saved" || len(out.Versions) != 2 {
		t.Fatalf("save: %+v", out)
	}
	if got := r.drafts[out.Draft]["talks/tour.ss"]; got != strings.Replace(base, "Welcome everybody.", "Good morning.", 1) {
		t.Errorf("saved\n%s", got)
	}

	for source, code := range map[string]string{
		"# No settings\n":                     "not_a_deck",
		"---\ntitle: T\n---\n[gone](/gone)\n": "broken_link",
		"---\ntitle: T\n---\n---\nbackground: images/gone.png\n---\n# x\n": "broken_image",
	} {
		raw := callHandler(t, s.saveMany, map[string]any{"message": "m", "files": []any{
			map[string]any{"path": "talks/bad.ss", "source": source, "base_version": ""}}})
		if !strings.Contains(string(raw), `"status":"invalid"`) || !strings.Contains(string(raw), `"code":"`+code+`"`) {
			t.Errorf("%q: %s", source, raw)
		}
	}
	// A deck needs no title, and front matter that would be wrong in a page is a deck's own.
	raw := callHandler(t, s.validate, map[string]any{"files": []any{
		map[string]any{"path": "talks/plain.ss", "source": "---\nlang: en\nOrder: x\n---\n# One\n"}}})
	if !strings.Contains(string(raw), `"counts":{"errors":0,"warnings":0`) {
		t.Errorf("a plain deck has findings: %s", raw)
	}
}

// TestDeck_IsNotSigned proves a picture a draft changes asks nobody to sign the deck that
// shows it.
func TestDeck_IsNotSigned(t *testing.T) {
	s, r := wtServer(t, map[string]string{"tides.md": page("Tides", ""), "talks/tour.ss": tourDeck, "talks/images/pier.png": "one"})
	s.signs.store = newFakeSigns()
	r.newDraft("pics", "cam@example.com", map[string]*string{"talks/images/pier.png": str("two")})
	d, err := s.loadSigns(t.Context(), "pics")
	if err != nil || len(d.pages) != 0 {
		t.Errorf("pages to sign %+v, %v", d.pages, err)
	}
}

// TestDeck_PDF proves a deck's PDF is its slides with their pictures, drawn once and
// found again.
func TestDeck_PDF(t *testing.T) {
	r := newPDFRig(t)
	pier := string(png1x1(t))
	for p, content := range map[string]string{"content/en/talks/tour.ss": tourDeck, "content/en/talks/images/pier.png": pier} {
		r.main.files[p] = fakeFile{content: content, version: ver(content)}
	}
	if err := r.s.reload(); err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"path": "content/en/talks/tour.ss"}
	var data []byte
	r.s.drawPDF = func(_ context.Context, d pdf.Document) ([]byte, error) {
		r.drawn = append(r.drawn, d)
		var err error
		data, err = pdf.Build(d)
		return data, err
	}
	reply := r.print(t, "crew", req)
	if reply.Name != "Harbour tour.pdf" || reply.Pages != 3 || reply.Bytes != len(data) || !strings.Contains(string(data), "/MediaBox [0 0 960 540]") {
		t.Errorf("reply %+v", reply)
	}
	if d := r.drawn[0]; d.Deck != tourDeck || d.Title != "Harbour tour" || len(d.Images) != 1 || string(d.Images["images/pier.png"]) != pier {
		t.Errorf("drawn: title %q, %d pictures", d.Title, len(d.Images))
	}
	if again := r.print(t, "crew", req); again.FileID != reply.FileID || again.Pages != 3 || len(r.drawn) != 1 {
		t.Errorf("printed again: %+v, %d drawings", again, len(r.drawn))
	}
}

// TestDeck_Indexed proves search is given the whole deck, to be split by its slides, and
// again when only its settings change, for they are in what a slide is found by.
func TestDeck_Indexed(t *testing.T) {
	type doc struct {
		DocID      string `json:"doc_id"`
		SourceType string `json:"source_type"`
		Content    string `json:"content"`
	}
	sent := make(chan doc, 8)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "search.index") {
			var d doc
			_ = json.NewDecoder(r.Body).Decode(&d)
			sent <- d
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	r := newWtRepo(map[string]string{"talks/tour.ss": tourDeck})
	s := &server{src: r.at(""), searchClient: newSearchClient(omniClient(t, ts.URL, "key"), "wiki")}
	renamed := strings.Replace(tourDeck, "What a visitor sees", "All there is", 1)
	for _, text := range []string{tourDeck, renamed} {
		r.land("", map[string]*string{"talks/tour.ss": &text})
		if err := s.reload(); err != nil {
			t.Fatal(err)
		}
		if got := <-sent; got != (doc{"talks/tour.ss", "slides", text}) {
			t.Errorf("sent %+v", got)
		}
	}
}

//go:build e2e

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// menuNode is a node of wiki.tree, as far as a menu shows it.
type menuNode struct {
	Slug, Title, Guide string
	Unlisted           bool
	Children           []menuNode
}

type menuAnswer struct {
	Lang      string
	Languages []struct{ Code, Name, Folder string }
	Nodes     []menuNode
	Root      *menuNode
}

func menuText(nodes []menuNode) string {
	var out []string
	for _, n := range nodes {
		s := n.Title
		if len(n.Children) > 0 {
			s += "(" + menuText(n.Children) + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// testLanguages gives the wiki a second language, then a guide file.
func (w *world) testLanguages(t *testing.T) {
	for _, f := range [][2]string{
		{"en/_index.md", mdPage("title: Crew", "See the [ropes](/ropes/).")}, {"de/_index.md", mdPage("title: Mannschaft", "Siehe [Taue](/ropes/) und [Farbe](/paint/).")},
		{"en/ropes.md", mdPage("title: Ropes", "Coil them.")}, {"de/ropes-de.md", mdPage("title: Taue", "Aufrollen.")},
		{"en/paint.md", mdPage("title: Paint", "Blue.")},
		{"en/book.md", mdPage("title: Crew book", "For all.")}, {"de/book.md", mdPage("title: Handbuch", "Für alle.")},
	} {
		w.pushPast(f[0], f[1])
	}
	if err := w.speak("en,de"); err != nil {
		t.Fatal(err)
	}
	w.answers(t, w.rita)

	tree := func(p *person, body obj) (out menuAnswer) {
		t.Helper()
		p.must(t, "wiki.tree", body, &out)
		return out
	}
	w.eventually("the German menu", 30*time.Second, func() error {
		m := tree(w.rita, obj{"lang": "de"})
		if got := menuText(m.Nodes); m.Lang != "de" || len(m.Languages) != 2 || m.Languages[1].Name != "Deutsch" || m.Root == nil || m.Root.Title != "Mannschaft" ||
			!strings.Contains(got, "Handbuch") || !strings.Contains(got, "Taue") || strings.Contains(got, "Paint") || strings.Contains(got, "Ropes") {
			return fmt.Errorf("%+v", m)
		}
		return nil
	})
	if m := tree(w.rita, nil); m.Lang != "en" || !strings.Contains(menuText(m.Nodes), "Paint") {
		t.Errorf("the menu without a language: %+v", m)
	}

	var in struct {
		Lang      string
		Languages []struct{ Code, Path string }
	}
	w.rita.must(t, "wiki.languages", obj{"path": "en/ropes.md"}, &in)
	if in.Lang != "en" || len(in.Languages) != 2 || in.Languages[1].Path != "de/ropes-de.md" {
		t.Errorf("the languages of a page: %+v", in)
	}
	for href, want := range map[string]string{"/ropes/": "de/ropes-de.md", "/paint/": "en/paint.md"} {
		var pg struct{ Path string }
		if w.rita.must(t, "wiki.page", obj{"link": href, "from": "de/_index.md"}, &pg); pg.Path != want {
			t.Errorf("the link %s leads to %q", href, pg.Path)
		}
	}
	refused(t, w.olga, "wiki.languages", obj{"path": "en/ropes.md"}, "403")

	// A guide is the menu as soon as there is one, without a restart.
	w.pushPast("books/book.manifest", "# On board\n/ropes.md\n## Colours\npaint.md\n")
	w.eventually("the guide", 30*time.Second, func() error {
		if got := menuText(tree(w.rita, nil).Nodes); got != "Crew book(On board(Ropes Colours(Paint)))" {
			return fmt.Errorf("the menu is %s", got)
		}
		return nil
	})
	if got := menuText(tree(w.rita, obj{"lang": "de"}).Nodes); got != "Handbuch(On board(Taue))" {
		t.Errorf("the German guide is %s", got)
	}
	draft := w.newDraft(t, w.eli, "Books")
	all := tree(w.eli, obj{"draft": draft, "include_hidden": true}).Nodes
	if i := slices.IndexFunc(all, func(n menuNode) bool { return n.Unlisted }); i != len(all)-1 || i < 1 {
		t.Errorf("an editor's menu: %s", menuText(all))
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)

	var pdf struct {
		Name, URL string
		Pages     int
	}
	w.rita.must(t, "wiki.pdf", obj{"guide": "books/book.manifest", "lang": "de"}, &pdf)
	if code, raw := fetchLink(t, pdf.URL); code != http.StatusOK || !bytes.HasPrefix(raw, []byte("%PDF-")) || pdf.Name != "Handbuch.pdf" || pdf.Pages < 2 {
		t.Errorf("the printed guide: %d, %d bytes, %+v", code, len(raw), pdf)
	}
	refused(t, w.rita, "wiki.pdf", obj{"guide": "books/none.manifest"}, "502 NOT_FOUND")
}

// testTranslating has a model translate, after testLanguages: the page that German lacks
// and the one whose English changed, into the editor's own draft.
func (w *world) testTranslating(t *testing.T) {
	stands := func(draft string, model bool) string {
		t.Helper()
		var out struct {
			Pages []struct {
				Translations map[string]struct{ Path, State string }
			}
			Model bool
		}
		w.eli.must(t, "wiki.translations", obj{"draft": draft}, &out)
		if out.Model != model {
			t.Errorf("a model for the editor: %v, want %v", out.Model, model)
		}
		var open []string
		for _, p := range out.Pages {
			if tr := p.Translations["de"]; tr.State != "current" {
				open = append(open, tr.Path+" "+tr.State)
			}
		}
		return strings.Join(open, ", ")
	}
	if got := stands("", false); !strings.Contains(got, "de/paint.md missing") {
		t.Fatalf("before: %s", got)
	}
	refused(t, w.rita, "wiki.translate", obj{}, "403")
	if err := w.addChat(w.eli); err != nil {
		t.Fatal(err)
	}
	type job struct {
		ID, Draft, State, Message string
		Saved                     []string
		Failed, Review            []struct{ Path, Message string }
	}
	var started job
	w.eli.must(t, "wiki.translate", obj{"pages": []string{"en/paint.md"}}, &started)
	w.eventually("the translation", time.Minute, func() error {
		var out struct{ Jobs []job }
		w.eli.must(t, "wiki.translate.status", obj{"job": started.ID}, &out)
		if j := out.Jobs[0]; j.State != "done" || !slices.Equal(j.Saved, []string{"de/paint.md"}) {
			return fmt.Errorf("%+v", j)
		}
		return nil
	})
	var page struct{ Source string }
	w.eli.must(t, "wiki.page", obj{"draft": started.Draft, "path": "de/paint.md"}, &page)
	if !strings.Contains(page.Source, "title: Farbe") || !strings.Contains(page.Source, "Blau.") {
		t.Errorf("the translation is\n%s", page.Source)
	}
	if got := stands(started.Draft, true); strings.Contains(got, "paint") {
		t.Errorf("after: %s", got)
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": started.Draft}, nil)
}

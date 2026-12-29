package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// crewBook is a wiki in two languages whose menu two guides make, both outside the
// language folders.
func crewBook() map[string]string {
	hidden := "---\ntitle: Storm plan\nhidden: true\n---\nSoon.\n"
	return map[string]string{
		"en/_index.md": page("Harbour", "Welcome."), "de/_index.md": page("Hafen", "Willkommen."),
		"books/crew.manifest": "// the crew's own\n# On board\n$ deck/board.md\ndeck/ropes.md\ndeck/tides.md\n### Night\n/deck/watch.md\ndeck/storm.md\n" +
			"# Empty\ndeck/gone.md\nsafety.manifest\n",
		"books/safety.manifest": "# Fire\n\tdeck/pump.md\n",
		"en/crew.md":            page("Crew book", "For everybody on board."),
		"en/deck/board.md":      page("Welcome aboard", "Hello."), "de/deck/board-de.md": page("An Bord", "Hallo."),
		"en/deck/ropes.md": page("Ropes", "Coil them."),
		"en/deck/tides.md": page("Tides", "Twice a day."), "de/deck/tides-de.md": page("Gezeiten", "Zweimal am Tag."),
		"en/deck/watch.md": page("Night watch", "Stay awake."),
		"en/deck/storm.md": hidden,
		"en/deck/pump.md":  page("The pump", "Red."), "de/deck/pump.md": page("Die Pumpe", "Rot."),
		"en/notes/paint.md": page("Paint", "Blue."), "de/notes/farbe.md": page("Farbe", "Blau."),
	}
}

// wholeTree is a worktree of the fake repository with the listing the git backend has.
type wholeTree struct {
	*wtView
	noBlobs
	wt string
}

func (w wholeTree) Capabilities() []backend.Capability {
	return append(w.wtView.Capabilities(), backend.CapBlobs)
}

func (w wholeTree) Listing(ctx context.Context) (backend.Listing, error) {
	l, err := wtVal{w.r}.Listing(ctx, w.wt)
	out := backend.Listing{Head: l.Head}
	for _, f := range l.Files {
		if m := (backend.FileMeta{Path: f.Path, Version: f.Version}); strings.HasSuffix(f.Path, ".md") {
			out.Pages = append(out.Pages, m)
		} else {
			out.Assets = append(out.Assets, m)
		}
	}
	return out, err
}

// guideServer is a wiki of files with languages, the default first.
func guideServer(t *testing.T, files map[string]string, languages ...string) (*server, *wtRepo) {
	t.Helper()
	s, r := wtServer(t, files)
	s.src = wholeTree{wtView: r.at("")}
	s.gitAt = func(wt string) (backend.Store, error) { return wholeTree{wtView: r.at(wt), wt: wt}, nil }
	if len(languages) > 0 {
		s.scope = sign.Scope{DefaultLanguage: languages[0], Languages: languages}
	}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, r
}

// TestTree_Guides proves that guide files make the menu: their sections and pages in
// their order, in one language, with what no guide has kept for editors.
func TestTree_Guides(t *testing.T) {
	s, r := guideServer(t, crewBook(), "en", "de")
	for _, c := range []struct {
		req  map[string]any
		want string
	}{
		{map[string]any{}, "Crew book(Welcome aboard(Ropes Tides Night(Night watch)) Fire(The pump)) Safety(Fire(The pump))"},
		{map[string]any{"lang": "de"}, "Crew book(An Bord(Gezeiten) Fire(Die Pumpe)) Safety(Fire(Die Pumpe))"},
		{map[string]any{"include_hidden": true}, "Crew book(Welcome aboard(Ropes Tides Night(Night watch Storm plan)) Fire(The pump)) Safety(Fire(The pump)) Not in a guide(Notes(Paint))"},
		{map[string]any{"lang": "de", "include_hidden": true}, "Crew book(An Bord(Gezeiten) Fire(Die Pumpe)) Safety(Fire(Die Pumpe)) Not in a guide(Notes(Farbe))"},
	} {
		var out treeResponse
		if err := call(as(cam), s.tree, c.req, &out); err != nil {
			t.Fatal(err)
		}
		if got := titles(out.Nodes); got != c.want {
			t.Errorf("%v:\n got %s\nwant %s", c.req, got, c.want)
		}
	}
	var out treeResponse
	if err := call(as(cam), s.tree, map[string]any{"include_hidden": true}, &out); err != nil {
		t.Fatal(err)
	}
	book, rest := out.Nodes[0], out.Nodes[2]
	if out.Root == nil || out.Root.Page != "en/_index.md" || book.Guide != "books/crew.manifest" || book.Page != "en/crew.md" || book.Children[0].Page != "en/deck/board.md" || book.Children[0].Folder != "" {
		t.Errorf("root %+v, guide %+v, its first section %+v", out.Root, book, book.Children[0])
	}
	if !rest.Unlisted || !rest.Hidden || rest.Children[0].Folder != "en/notes" {
		t.Errorf("the pages no guide has: %+v", rest)
	}
	var plain treeResponse
	if err := call(as(cam), s.tree, map[string]any{"files": true}, &plain); err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(plain.Nodes, func(n *wikitree.PageNode) bool { return n.Folder == "en" }); i < 0 {
		t.Errorf("the folders as they are: %s", titles(plain.Nodes))
	}

	// A draft has its own guides.
	list := "# On board\ndeck/tides.md\ndeck/ropes.md\n"
	r.newDraft("d", "cam@example.com", map[string]*string{"books/crew.manifest": &list, "books/safety.manifest": nil})
	if err := call(as(cam), s.tree, map[string]any{"draft": "d"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := titles(out.Nodes[:1]); got != "Crew book(On board(Tides Ropes))" {
		t.Errorf("the draft's menu: %s", got)
	}
}

// A guide in a language folder is of that language; without languages the paths are
// from the wiki's root and the guide's page may be beside it.
func TestTree_GuidePlaces(t *testing.T) {
	s, _ := guideServer(t, map[string]string{
		"books/crew.manifest": "ropes.md\n", "books/crew.md": page("Crew book", ""), "books/a-quay.manifest": "/ropes.md\n", "ropes.md": page("Ropes", ""),
	})
	var out treeResponse
	if err := call(as(cam), s.tree, map[string]any{}, &out); err != nil {
		t.Fatal(err)
	}
	if got := titles(out.Nodes); got != "A Quay(Ropes) Crew book(Ropes)" && got != "Crew book(Ropes) A Quay(Ropes)" {
		t.Errorf("one language: %s", got)
	}
	s, _ = guideServer(t, map[string]string{"de/bord.manifest": "taue.md\n", "en/board.manifest": "ropes.md\n", "de/taue.md": page("Taue", ""), "en/ropes.md": page("Ropes", "")}, "en", "de")
	if err := call(as(cam), s.tree, map[string]any{"lang": "de"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := titles(out.Nodes); got != "Bord(Taue)" {
		t.Errorf("a guide of one language: %s", got)
	}
}

// TestPDFGuideFile proves a guide file prints in a language: its front page, then its
// chapters.
func TestPDFGuideFile(t *testing.T) {
	r := newPDFRig(t)
	for p, content := range crewBook() {
		p = "content/" + p
		r.main.files[p] = fakeFile{content: content}
	}
	printed := func(d pdf.Document) string {
		var out []string
		for _, p := range d.Pages {
			out = append(out, strings.Repeat("#", p.Level)+p.Title)
		}
		return d.Title + ": " + strings.Join(out, " ")
	}
	r.print(t, "crew", map[string]any{"guide": "content/books/crew.manifest"})
	r.print(t, "crew", map[string]any{"guide": "content/books/crew.manifest", "lang": "de"})
	for i, want := range []string{
		"Crew book: #Crew book #Welcome aboard ##Ropes ##Tides ##Night ###Night watch ###Storm plan #Fire ##The pump",
		"Crew book: #An Bord ##Gezeiten #Fire ##Die Pumpe",
	} {
		if got := printed(r.drawn[i]); got != want {
			t.Errorf("printed\n%s\nnot\n%s", got, want)
		}
	}
	// A section's page that has only a title still names the section, in its language.
	r.main.files["content/de/deck/board-de.md"] = fakeFile{content: page("An Bord", "")}
	r.print(t, "crew", map[string]any{"guide": "content/books/crew.manifest", "lang": "de"})
	if got, want := printed(r.drawn[2]), "Crew book: #An Bord ##Gezeiten #Fire ##Die Pumpe"; got != want {
		t.Errorf("printed\n%s\nnot\n%s", got, want)
	}
	if r.drawn[1].Language != "de" {
		t.Errorf("the German guide is in %q", r.drawn[1].Language)
	}
	var outline pdfOutlineReply
	if err := call(asPassenger(), r.s.pdfOutline, map[string]any{"guide": "content/books/safety.manifest", "lang": "de"}, &outline); err != nil {
		t.Fatal(err)
	}
	if outline.Title != "Safety" || len(outline.Entries) != 2 {
		t.Errorf("outline %+v", outline)
	}
	for _, guide := range []string{"content/books/gone.manifest", "../crew.manifest"} {
		if err := call(asPassenger("crew"), r.s.pdf, map[string]any{"group_id": "crew", "guide": guide}, nil); codeOf(err) != plugin.CodeNotFound {
			t.Errorf("%s: %v", guide, err)
		}
	}
}

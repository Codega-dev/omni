package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

func TestWikiToolsRegistered(t *testing.T) {
	specs := wikiToolSpecs()
	writes := map[string]bool{"wiki.save_page": true, "wiki.apply_addition": true, "wiki.apply_additions": true}
	for _, sp := range specs {
		if sp.ReadOnly == writes[sp.Name] {
			t.Errorf("tool %s says read-only: %v", sp.Name, sp.ReadOnly)
		}
		if !json.Valid(sp.InputSchema) {
			t.Errorf("the schema of %s is no JSON", sp.Name)
		}
		if strings.TrimSpace(sp.Description) == "" {
			t.Errorf("tool %s has an empty description", sp.Name)
		}
	}
	creds := plugin.Credentials{Endpoint: "http://localhost:8080/query", APIKey: "test-key"}
	p, err := plugin.New(creds)
	if err != nil {
		t.Fatal(err)
	}
	registerWikiTools(p, &server{})
	if got := p.ToolCount(); got != len(wikiToolSpecs()) {
		t.Errorf("registered tool count = %d, want %d", got, len(wikiToolSpecs()))
	}
}

func TestWikiFindPagesTitleBeforeSlug(t *testing.T) {
	files := map[string]string{
		"setup/install.md":       "---\ntitle: Install\n---\nbody\n",
		"guides/installation.md": "---\ntitle: Guide\n---\nbody\n",
		"hidden-install.md":      "---\ntitle: HiddenInstall\nhidden: true\n---\nbody\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}

	out, err := s.findPagesTool(context.Background(), []byte(`{"query":"install","k":10}`))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	ti := strings.Index(text, "Install")
	si := strings.Index(text, "Guide")
	if ti < 0 || si < 0 || ti > si {
		t.Fatalf("title match not before slug-only match:\n%s", text)
	}
	if strings.Contains(text, "HiddenInstall") {
		t.Fatalf("hidden page not left out:\n%s", text)
	}

	out2, err := s.findPagesTool(context.Background(), []byte(`{"query":"install","k":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Split(strings.TrimRight(string(out2), "\n"), "\n")); got != 1 {
		t.Fatalf("k cap: got %d lines, want 1:\n%s", got, out2)
	}
}

func TestWikiFindPagesNoMatch(t *testing.T) {
	files := map[string]string{
		"home.md": "---\ntitle: Home\n---\nbody\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	out, err := s.findPagesTool(context.Background(), []byte(`{"query":"zzz"}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `No wiki page title or path matches "zzz".` {
		t.Fatalf("got %q", out)
	}
}

func TestWikiGetPageNormalisesLink(t *testing.T) {
	files := map[string]string{
		"setup/install.md": "---\ntitle: Install\n---\nHello body.\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	out, err := s.getPageTool(context.Background(), []byte(`{"slug": "/setup/install/"}`))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.HasPrefix(text, "# Install") {
		t.Fatalf("prefix: %q", text)
	}
	if !strings.Contains(text, "Page link: [Install](/setup/install)") {
		t.Fatalf("link line missing: %q", text)
	}
	if !strings.Contains(text, "Hello body.") {
		t.Fatalf("body missing: %q", text)
	}
}

func TestWikiGetPageFolderLink(t *testing.T) {
	files := map[string]string{
		"setup/_index.md": "---\ntitle: Setup\n---\nFolder body.\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	out, err := s.getPageTool(context.Background(), []byte(`{"slug": "setup"}`))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.HasPrefix(text, "# Setup") {
		t.Fatalf("prefix: %q", text)
	}
	if !strings.Contains(text, "Folder body.") {
		t.Fatalf("body missing: %q", text)
	}
}

func TestWikiGetPageMissing(t *testing.T) {
	files := map[string]string{
		"home.md": "---\ntitle: Home\n---\nbody\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	_, err := s.getPageTool(context.Background(), []byte(`{"slug": "nope"}`))
	if err == nil || err.Error() != "wiki: page not found: nope" {
		t.Fatalf("err = %v", err)
	}
}

// TestWikiTools_Decks proves a deck is found and read by its slug, by a hit's link and by
// a link without the extension.
func TestWikiTools_Decks(t *testing.T) {
	fs := newFakeSource(nil)
	fs.files["talks/tour.ss"] = fakeFile{content: "---\ntitle: Harbour tour\n---\n# Good morning\n", version: "v"}
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	out, err := s.findPagesTool(context.Background(), []byte(`{"query":"tour"}`))
	if want := "1. [Harbour tour](/talks/tour.ss) — `talks/tour.ss`"; err != nil || string(out) != want {
		t.Errorf("found %q, %v", out, err)
	}
	for _, slug := range []string{"/talks/tour.ss", "/talks/tour.ss#slide-1", "talks/tour"} {
		out, err := s.getPageTool(context.Background(), []byte(`{"slug":"`+slug+`"}`))
		if err != nil || !strings.HasPrefix(string(out), "# Harbour tour") || !strings.Contains(string(out), "# Good morning") {
			t.Errorf("%s: %q, %v", slug, out, err)
		}
	}
}

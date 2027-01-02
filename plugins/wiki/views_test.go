package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni/plugin"
	"example.com/omni/plugin/plugintest"
)

// TestShippedViews_NeedNoFiles proves the plugin serves its views from the program
// alone, as its package installs it, and that all of them are valid.
func TestShippedViews_NeedNoFiles(t *testing.T) {
	plugintest.Views(t, viewsDescribe)
}

// TestShippedDraftsView_BindsTheDetailsFields proves the served drafts view
// binds every field of wiki.draft.details it shows, and that each bound
// target is a widget the view builds, so a renamed column or widget cannot
// leave a blank label unnoticed.
func TestShippedDraftsView_BindsTheDetailsFields(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("pages", "drafts.glimmer.go"))
	if err != nil {
		t.Fatal(err)
	}
	if reasons := plugin.ValidateGoSource("drafts.glimmer.go", raw); len(reasons) > 0 {
		t.Fatalf("drafts.glimmer.go: %s", strings.Join(reasons, "; "))
	}
	src := string(raw)
	for column, target := range map[string]string{
		"name": "wiki-drafts-name", "creator_name": "wiki-drafts-creator", "assignee_name": "wiki-drafts-assignee",
		"created": "wiki-drafts-created", "updated": "wiki-drafts-updated", "pages": "wiki-drafts-pages",
		"errors": "wiki-drafts-errors", "error": "wiki-drafts-check-error", "comments_text": "wiki-drafts-comments",
	} {
		if !strings.Contains(src, `{"Target": "`+target+`", "Column": "`+column+`"}`) {
			t.Errorf("the view does not bind %s to %s", column, target)
		}
		if !strings.Contains(src, `inputs.NewLabel("`+target+`"`) {
			t.Errorf("the view builds no label %s", target)
		}
	}
}

// TestShippedSignaturesView_ServedAndBound proves wiki.views.describe serves
// the shipped signatures view, and that every column it binds is a string
// wiki.signatures.state answers, shown in a widget the view builds.
func TestShippedSignaturesView_ServedAndBound(t *testing.T) {
	raw, err := viewsDescribe(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Views []struct {
			Kind   string `json:"kind"`
			Source string `json:"source"`
		} `json:"views"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	var src string
	for _, v := range out.Views {
		if v.Kind == "signatures" {
			src = v.Source
		}
	}
	if src == "" {
		t.Fatalf("describe serves no signatures view: %s", raw)
	}
	if reasons := plugin.ValidateGoSource("signatures.glimmer.go", []byte(src)); len(reasons) > 0 {
		t.Fatal(strings.Join(reasons, "; "))
	}

	answer, err := json.Marshal(signState{})
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(answer, &row); err != nil {
		t.Fatal(err)
	}
	for column, widget := range map[string]string{
		"status_text":  `NewLabel("wiki-signatures-status"`,
		"signers_text": `NewLabel("wiki-signatures-signers"`,
		"signed_text":  `NewLabel("wiki-signatures-signed"`,
		"waiting_text": `NewLabel("wiki-signatures-waiting"`,
		"last_title":   `NewTextInput("wiki-signatures-title"`,
	} {
		if _, ok := row[column].(string); !ok {
			t.Errorf("wiki.signatures.state answers no string %s", column)
		}
		target := strings.Split(widget, `"`)[1]
		if !strings.Contains(src, `{"Target": "`+target+`", "Column": "`+column+`"}`) || !strings.Contains(src, "inputs."+widget) {
			t.Errorf("the view does not build and bind %s to %s", target, column)
		}
	}
}

// TestShippedSearch_RoomForRepositoriesOnRequest proves that the slot for the choice of a
// repository is before the ways to search, and is hidden until the host's row says that it
// fills it: what is hidden takes no room, not even the gap beside it.
func TestShippedSearch_RoomForRepositoriesOnRequest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("pages", "search.glimmer.go"))
	if err != nil {
		t.Fatal(err)
	}
	if reasons := plugin.ValidateGoSource("search.glimmer.go", raw); len(reasons) > 0 {
		t.Fatalf("search.glimmer.go: %s", strings.Join(reasons, "; "))
	}
	src := string(raw)
	for _, want := range []string{
		`wiki_search_repos.SetVisible(false)`,
		`{"Target": "wiki-search-repos", "Name": "repositories"}`,
		`{"Target": "wiki-search-repos", "Column": "repositories", "Property": "Visible"}`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	slot, ways := strings.Index(src, `wiki_search_how.AddChild(wiki_search_repos)`), strings.Index(src, `wiki_search_how.AddChild(wiki_search_smart)`)
	if slot < 0 || ways < slot {
		t.Error("the slot is not before the ways to search")
	}
}

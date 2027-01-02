package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// tool calls a model tool as ctx's caller and decodes its answer.
func tool[T any](t *testing.T, s *server, ctx context.Context, name string, req any) T {
	t.Helper()
	out, err := callTool[T](t, s, ctx, name, req)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func callTool[T any](t *testing.T, s *server, ctx context.Context, name string, req any) (out T, err error) {
	t.Helper()
	fns := map[string]plugin.HandleFunc{}
	registerWikiTools(toolCollector(fns), s)
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = fns[name](ctx, raw)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s answered %s: %v", name, raw, err)
	}
	return out, nil
}

// refusedTool asserts that a tool refuses with an error that has want in it.
func refusedTool(t *testing.T, s *server, ctx context.Context, name string, req any, want string) {
	t.Helper()
	if out, err := callTool[json.RawMessage](t, s, ctx, name, req); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s %v: %s, %v; want an error with %q", name, req, out, err, want)
	}
}

type savedPage struct {
	Status, Draft, Path, Link string
	ValidationErrors          []toolFinding `json:"validation_errors"`
	ValidationUnavailable     bool          `json:"validation_unavailable"`
	Warnings                  []toolFinding `json:"warnings"`
}

// An agent makes a page that links to one it has not made yet: the draft is kept, says
// what is wrong with it, and is clean once the other page is there.
func TestSavePage_KeepsADraftWithErrors(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi.")})
	ctx := asAna()
	a := tool[savedPage](t, s, ctx, "wiki.save_page", map[string]any{"path": "guides/a.md", "content": page("A", "[B](/guides/b/)"), "message": "Guides", "draft_name": "guides"})
	if a.Status != "saved" || a.Draft == "" || a.Path != "guides/a.md" || a.Link != "/guides/a" {
		t.Fatalf("answer = %+v", a)
	}
	if len(a.ValidationErrors) != 1 || a.ValidationErrors[0].Path != "guides/a.md" || a.ValidationErrors[0].Rule != "broken_link" {
		t.Errorf("errors = %+v, want the broken link", a.ValidationErrors)
	}
	if r.drafts[a.Draft]["guides/a.md"] == "" || r.trunk["guides/a.md"] != "" {
		t.Error("the page is not in the draft alone")
	}
	// A second page does not hide what is wrong with the first.
	c := tool[savedPage](t, s, ctx, "wiki.save_page", map[string]any{"path": "guides/c.md", "content": page("C", "x"), "message": "C", "draft": a.Draft})
	if c.Draft != a.Draft || len(c.ValidationErrors) != 1 {
		t.Errorf("a second page: %+v", c)
	}
	if out := publish(t, s, a.Draft); out.Status != statusInvalid {
		t.Errorf("a draft with errors was published: %+v", out)
	}
	b := tool[savedPage](t, s, ctx, "wiki.save_page", map[string]any{"path": "guides/b.md", "content": page("B", "x"), "message": "B", "draft": a.Draft})
	if len(b.ValidationErrors) != 0 {
		t.Errorf("errors after the fix: %+v", b.ValidationErrors)
	}
	// Every other save refuses what this one keeps.
	if out := saveMany(t, s, map[string]any{"message": "x", "files": []any{map[string]any{"path": "home.md", "source": page("Home", "[X](/x/)")}}}); out.Status != statusInvalid {
		t.Errorf("wiki.save_many kept errors: %+v", out)
	}
}

func TestSavePage_FrontMatter(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": "---\ntitle: Home\nowner: Ana\n---\nHi.\n"})
	kept := tool[savedPage](t, s, asAna(), "wiki.save_page", map[string]any{"path": "home.md", "content": "Hello.\n", "message": "Greet"})
	if got := r.drafts[kept.Draft]["home.md"]; got != "---\ntitle: Home\nowner: Ana\n---\nHello.\n" {
		t.Errorf("content without front matter made %q", got)
	}
	own := tool[savedPage](t, s, asAna(), "wiki.save_page", map[string]any{"path": "/home.md", "content": page("Start", "Hello."), "message": "Greet"})
	if got := r.drafts[own.Draft]["home.md"]; got != page("Start", "Hello.") {
		t.Errorf("content with front matter made %q", got)
	}
	bare := tool[savedPage](t, s, asAna(), "wiki.save_page", map[string]any{"path": "new.md", "content": "No title.", "message": "New"})
	if len(bare.ValidationErrors) == 0 {
		t.Error("a new page without a title has no error")
	}
}

func TestSavePage_Refusals(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi.")})
	for want, req := range map[string]map[string]any{
		"X/_index.md for a folder's own page": {"path": "guides/setup", "content": "x", "message": "m"},
		"pages end in .md":                    {"path": "guides/data.csv", "content": "x", "message": "m"},
		"message is required":                 {"path": "a.md", "content": page("A", ""), "message": " "},
		"body is empty":                       {"path": "a.md", "content": " ", "message": "m"},
		"wiki: ":                              {"path": "../a.md", "content": page("A", ""), "message": "m"},
		"signed":                              {"path": "a.md", "content": "---\ntitle: A\nsigned:\n  - name: Ana\n    date: 2025-01-01\n---\nx", "message": "m"},
	} {
		refusedTool(t, s, asAna(), "wiki.save_page", req, want)
	}
	if r.commitCalls != 0 {
		t.Errorf("%d commits, want none", r.commitCalls)
	}
}

type listedDrafts struct {
	Drafts    []toolDraft `json:"drafts"`
	Truncated bool        `json:"truncated"`
}

func TestListAndGetDraft(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "one")})
	r.newDraft("plan", "ana@example.com", map[string]*string{"plan.md": str(page("Plan", "[X](/x/)"))})
	r.newDraft("tidy", "cam@example.com", map[string]*string{"home.md": str(page("Home", "one two"))})
	callHandler(t, asCaller(s.reviewWrite), map[string]any{"draft": "tidy", "path": "home.md", "review": suggests(jInsert("s1", "x", ""))})
	callHandler(t, s.draftComment, map[string]any{"draft": "tidy", "comment": "Please look."})

	all := tool[listedDrafts](t, s, asAna(), "wiki.list_drafts", map[string]any{})
	if len(all.Drafts) != 2 || all.Truncated {
		t.Fatalf("drafts = %+v", all)
	}
	plan, tidy := all.Drafts[0], all.Drafts[1]
	if plan.Draft != "plan" || plan.Errors == nil || *plan.Errors != 1 || strings.Join(plan.Pages, " ") != "plan.md" || *plan.Suggestions != 0 {
		t.Errorf("plan = %+v", plan)
	}
	if tidy.Errors == nil || *tidy.Errors != 0 || *tidy.Suggestions != 1 {
		t.Errorf("tidy = %+v", tidy)
	}
	if mine := tool[listedDrafts](t, s, asAna(), "wiki.list_drafts", map[string]any{"mine": true}); len(mine.Drafts) != 1 || mine.Drafts[0].Draft != "plan" {
		t.Errorf("mine = %+v", mine)
	}

	type oneDraft struct {
		Draft            string
		Changes          []changeOut
		ValidationErrors []toolFinding `json:"validation_errors"`
		Suggestions      []pendingPage
		Comments         []namedComment
	}
	got := tool[oneDraft](t, s, asAna(), "wiki.get_draft", map[string]any{"draft": "tidy"})
	if got.Draft != "tidy" || len(got.Changes) != 1 || len(got.ValidationErrors) != 0 || len(got.Suggestions) != 1 || got.Suggestions[0].Path != "home.md" || len(got.Comments) != 1 || got.Comments[0].Text != "Please look." {
		t.Errorf("tidy = %+v", got)
	}
	if got := tool[oneDraft](t, s, asAna(), "wiki.get_draft", map[string]any{"draft": "plan"}); len(got.ValidationErrors) != 1 || got.ValidationErrors[0].Path != "plan.md" {
		t.Errorf("plan = %+v", got)
	}
	refusedTool(t, s, asAna(), "wiki.get_draft", map[string]any{"draft": "gone"}, "unknown draft")
	refusedTool(t, s, asAna(), "wiki.get_draft", map[string]any{}, "wiki_list_drafts")
}

func TestGrep(t *testing.T) {
	files := map[string]string{
		"_index.md":      page("Home", "Nothing."),
		"guides/a.md":    page("A", "First line.\nThe option max_loans is 3.\nOther MAX_LOANS here."),
		"guides/tale.md": "---\ntitle: Tale\nhidden: true\nowner: Rob Example\n---\n\nRobust max_loans2.\n" + strings.Repeat("é", 400) + " needle " + strings.Repeat("é", 400) + "\n",
	}
	s, _ := wtServer(t, files)
	type hits struct {
		Hits      []grepHit
		Truncated bool
	}
	lines := func(req map[string]any) string {
		var out []string
		for _, h := range tool[hits](t, s, asAna(), "wiki.grep", req).Hits {
			out = append(out, fmt.Sprintf("%s:%d", h.Path, h.Line))
			if file := strings.Split(files[h.Path], "\n")[h.Line-1]; len(file) < grepLine && file != h.Text {
				t.Errorf("%s:%d is %q, the hit says %q", h.Path, h.Line, file, h.Text)
			}
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct {
		req  map[string]any
		want string
	}{
		{map[string]any{"query": "max_loans"}, "guides/a.md:5 guides/a.md:6"},
		{map[string]any{"query": "*max_loans*"}, "guides/a.md:5 guides/a.md:6 guides/tale.md:7"},
		{map[string]any{"query": "rob"}, "guides/tale.md:4"}, // front matter too, and no "Robust"
		{map[string]any{"query": "max.loans"}, ""},           // no regular expression
		{map[string]any{"query": "title", "folder": "/guides/"}, "guides/a.md:2 guides/tale.md:2"},
	} {
		if got := lines(tc.req); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.req, got, tc.want)
		}
	}
	if got := tool[hits](t, s, asAna(), "wiki.grep", map[string]any{"query": "title", "k": 2}); len(got.Hits) != 2 || !got.Truncated {
		t.Errorf("k 2: %+v", got)
	}
	if got := tool[hits](t, s, asAna(), "wiki.grep", map[string]any{"query": "needle"}).Hits; len(got) != 1 || !strings.Contains(got[0].Text, "needle") || len([]rune(got[0].Text)) > grepLine+2 {
		t.Errorf("a long line: %+v", got)
	}
	refusedTool(t, s, asAna(), "wiki.grep", map[string]any{"query": " * "}, "query is required")
}

func TestGetPageSource(t *testing.T) {
	text := page("Setup", "[Home](/)")
	s, r := wtServer(t, map[string]string{"_index.md": page("Home", ""), "setup/_index.md": text})
	r.newDraft("d", "ana@example.com", map[string]*string{"setup/_index.md": str(page("Setup", "New."))})
	type source struct {
		Path, Link, Draft, Source string
		FrontMatter               bool `json:"front_matter"`
	}
	for _, named := range []string{"/setup/", "setup", "setup/_index.md", "/setup/_index"} {
		if got := tool[source](t, s, asAna(), "wiki.get_page", map[string]any{"slug": named, "source": true}); got.Path != "setup/_index.md" || got.Source != text || !got.FrontMatter {
			t.Errorf("%s: %+v", named, got)
		}
	}
	if got := tool[source](t, s, asAna(), "wiki.get_page", map[string]any{"path": "setup/_index.md", "draft": "d"}); got.Draft != "d" || got.Source != page("Setup", "New.") {
		t.Errorf("in a draft: %+v", got)
	}
	refusedTool(t, s, asAna(), "wiki.get_page", map[string]any{"slug": "gone", "source": true}, `no page "gone"`)
}

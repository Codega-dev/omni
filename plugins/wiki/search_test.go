package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

type searchReply struct {
	Hits  []foundPage
	Total int
	Cut   bool
}

// shown is the hits as "title: section «the marked words» ...", for a test to compare.
func shown(r searchReply) string {
	mark := func(text string, marks [][2]int) string {
		for _, m := range slices.Backward(marks) {
			text = text[:m[0]] + "«" + text[m[0]:m[1]] + "»" + text[m[1]:]
		}
		return text
	}
	var out []string
	for _, h := range r.Hits {
		s := mark(h.Title, h.Marks)
		for _, sec := range h.Sections {
			s += fmt.Sprintf(" [%s#%s: %s]", strings.Join(append(sec.Trail, sec.Title), ">"), sec.Anchor, mark(sec.Excerpt, sec.Marks))
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func TestSearch_WordAndTitle(t *testing.T) {
	files := crewBook()
	files["en/deck/ropes.md"] = page("Ropes", "Coil them. See [the tides](/deck/tides).\n\n# Knots\n\nA **bowline**, not a bowliner.\n\n## Again\n\n- a Bowline")
	s, _ := guideServer(t, files, "en", "de")
	for _, c := range []struct{ name, mode, query, more, want string }{
		{"whole words", "word", "bowline", ``, "Ropes [Knots#knots: A «bowline», not a bowliner.] [Knots>Again#again: a «Bowline»]"},
		{"in words", "word", "*bowliner", ``, "Ropes [Knots#knots: A bowline, not a «bowliner».]"},
		{"an address shows as it is written", "word", "/deck/tides", ``, "Ropes [#: Coil them. See [the tides](«/deck/tides»).]"},
		{"a title before a text", "word", "tides", ``, "«Tides»\nRopes [#: Coil them. See the «tides».]"},
		{"the reader's language", "word", "blau", `,"lang":"de"`, "Farbe [#: «Blau».]"},
		{"not another language", "word", "blau", ``, ""},
		{"what nobody translated", "title", "rope", `,"lang":"de"`, "«Rope»s"},
		{"but not what somebody did", "title", "tides", `,"lang":"de"`, "Gezeiten"},
		{"a title, then a path", "title", "deck", ``, "Welcome aboard\nThe pump\nRopes\nStorm plan\nTides\nNight watch"},
		{"one guide", "title", "deck", `,"guides":["books/safety.manifest"]`, "The pump"},
		{"no guide", "title", "p", `,"unlisted":true`, "«P»aint"},
		{"a guide and no guide", "title", "p", `,"unlisted":true,"guides":["books/safety.manifest"]`, "The «p»um«p»\n«P»aint"},
		{"a guide there is not", "title", "p", `,"guides":["books/none.manifest"]`, ""},
		{"without one", "title", "rope", `,"exclude":["en/deck/ropes.md"]`, ""},
	} {
		raw, err := s.searchQuery(as(cam), []byte(`{"mode":"`+c.mode+`","query":"`+c.query+`"`+c.more+`}`))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got searchReply
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if shown(got) != c.want || got.Total != len(got.Hits) || got.Cut || got.Hits == nil {
			t.Errorf("%s: %d of %d\n%s\nwant\n%s", c.name, len(got.Hits), got.Total, shown(got), c.want)
		}
	}
	for body, want := range map[string]string{
		`{"mode":"word","query":" * "}`:                               "nothing to look for",
		`{"mode":"word","query":""}`:                                  "query is required",
		`{"mode":"near","query":"a"}`:                                 "unknown mode",
		`{"mode":"smart","query":"a"}`:                                "WIKI_SEARCH_REPO_ID",
		`{"mode":"word","query":"` + strings.Repeat("a", 1001) + `"}`: "1000-byte limit",
	} {
		if _, err := s.searchQuery(as(cam), []byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %v, want %q", body, err, want)
		}
	}
}

// Many places are cut to whole pages, and the answer says how many pages there are.
func TestSearch_Cut(t *testing.T) {
	body := strings.Repeat("# Rye\n\nrye\n\n", 200)
	var pages []*wikitree.Page
	for i := range 5 {
		p, err := wikitree.ParsePage(fmt.Sprintf("p%d.md", i), []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p)
	}
	out, total, err := byWord(pages, "rye")
	if err != nil || len(out) != 2 || total != 5 {
		t.Errorf("%d pages of %d, %v; want 2 of 5", len(out), total, err)
	}
	if out[0].Sections[1].Anchor != "rye-1" {
		t.Errorf("the second heading of a name opens at %q", out[0].Sections[1].Anchor)
	}
}

// By meaning the search runs as the caller, over this wiki alone and the pages in scope,
// and a hit opens at its heading, also when the page has changed since it was indexed.
func TestSearch_Smart(t *testing.T) {
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{"results": []any{
		map[string]any{"doc_id": "bread", "section_title": "Rye", "start_line": 1, "excerpt": "We **bake** it [daily](/x)."},
		map[string]any{"doc_id": "bread", "section_title": "Gone", "start_line": 2, "excerpt": "| a | b |\n|---|---|\n| bake | c |"},
		map[string]any{"doc_id": "deleted", "section_title": "Rye", "excerpt": "x"},
	}})
	bread, _ := wikitree.ParsePage("bread.md", []byte("---\ntitle: Bread\ndescription: What we bake\n---\n\n# Oven\nHot.\n# Rye\nWe bake it daily."))
	oven, _ := wikitree.ParsePage("oven.md", []byte("---\ntitle: Oven\n---\nHot."))
	s.pages, s.loaded = map[string]*wikitree.Page{"bread": bread, "oven": oven}, true

	ask := func(body string) searchReply {
		t.Helper()
		raw, err := s.searchQuery(callerCtx(context.Background()), []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		var got searchReply
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := ask(`{"mode":"smart","query":"When do we bake?"}`)
	if want := "Bread [Rye#rye: We «bake» it daily.]\nBread [Oven#oven: a · b «bake» · c]"; shown(got) != want {
		t.Errorf("hits\n%s\nwant\n%s", shown(got), want)
	}
	req := f.only(t)
	if req.authorization != "Bearer caller-tok" || !reflect.DeepEqual(req.body["allowed_repos"], []any{"wiki-repo"}) {
		t.Errorf("asked as %q in %v", req.authorization, req.body["allowed_repos"])
	}
	if _, ok := req.body["docs"]; ok {
		t.Error("a search of everything lists the pages")
	}
	ask(`{"mode":"smart","query":"bake","exclude":["oven.md"]}`)
	if got := f.reqs[1].body["docs"]; !reflect.DeepEqual(got, []any{"bread"}) {
		t.Errorf("without a page the search is in %v", got)
	}
	ask(`{"mode":"smart","query":"bake","guides":["none.manifest"]}`)
	if got := f.reqs[2].body["docs"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("in no page the search is in %#v, which must be an empty list", got)
	}

	var coded *plugin.CodedError
	if _, err := s.searchQuery(context.Background(), []byte(`{"mode":"smart","query":"bake"}`)); !errors.As(err, &coded) || coded.Code != plugin.CodeNotAllowed || f.count() != 3 {
		t.Errorf("without a caller: %v after %d requests", err, f.count())
	}
}

func TestSearch_Answer(t *testing.T) {
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{
		"confidence": "partial", "text": "Daily.", "sources": []int{3, 1},
		"parts": []any{
			map[string]any{"question": "When?", "answered": true, "text": "Daily.", "sources": []int{1, 2, 3}},
			map[string]any{"question": "Who?", "answered": false},
		},
		"passages": []any{
			map[string]any{"doc_id": "bread", "section_title": "Rye", "excerpt": "Daily.", "parts": []int{0, 1}},
			map[string]any{"doc_id": "deleted", "excerpt": "x", "parts": []int{1}},
			map[string]any{"doc_id": "bread", "section_title": "Oven", "excerpt": "Hot.", "parts": []int{2}},
		},
	})
	bread, _ := wikitree.ParsePage("bread.md", []byte("# Oven\nHot.\n# Rye\nDaily."))
	s.pages, s.loaded = map[string]*wikitree.Page{"bread": bread}, true
	raw, err := s.searchAnswer(callerCtx(context.Background()), []byte(`{"question":"When and who?","split":true,"style":"Rhyme."}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Confidence, Text string
		Parts            []answerPart
		Sources          []answerSource
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Confidence != "partial" || got.Text != "Daily." || len(got.Sources) != 2 || !got.Sources[0].Cited || !got.Sources[1].Cited || got.Sources[1].Sections[0].Anchor != "oven" {
		t.Errorf("answer: %s", raw)
	}
	// The page that is gone is no source, and the numbers follow.
	if want := []answerPart{{"When?", true, "Daily.", []int{1, 2}}, {Question: "Who?"}}; !reflect.DeepEqual(got.Parts, want) {
		t.Errorf("parts: %+v, want %+v", got.Parts, want)
	}
	if req := f.only(t); req.path != "/plugin/search.answer" || req.body["style"] != "Rhyme." || req.body["split"] != true {
		t.Errorf("asked %+v", req)
	}
}

// Without a search plugin a client is told so, not refused.
func TestSearch_Options(t *testing.T) {
	raw, err := (&server{}).searchOptions(callerCtx(context.Background()), nil)
	if err != nil || string(raw) != `{"smart":false,"answers":false}` {
		t.Errorf("without a search plugin: %s, %v", raw, err)
	}
	s, _ := searchServer(t, nil, "wiki-repo", map[string]any{"available": true, "default_style": "Short.", "max_style_bytes": 9})
	raw, err = s.searchOptions(callerCtx(context.Background()), nil)
	if err != nil || string(raw) != `{"smart":true,"answers":true,"default_style":"Short.","max_style_bytes":9}` {
		t.Errorf("with one: %s, %v", raw, err)
	}
}

func TestSearch_Feedback(t *testing.T) {
	var kept []feedbackRow
	bread, _ := wikitree.ParsePage("bread.md", []byte("# Bread"))
	s := &server{pages: map[string]*wikitree.Page{"bread": bread}, keepFeedback: func(_ context.Context, r feedbackRow) error {
		kept = append(kept, r)
		return nil
	}}
	if err := call(as(cam), s.searchFeedback, map[string]any{"query": " rye ", "path": "bread.md", "comment": "Old.", "email": "eve@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(as(cam), s.searchFeedback, map[string]any{"query": strings.Repeat("ü", 1500), "kind": "unanswered"}, nil); err != nil {
		t.Fatal(err)
	}
	want := feedbackRow{Kind: "reported", Query: "rye", PagePath: "bread.md", PageTitle: "Bread", Comment: "Old.", UserID: camID, Email: "cam@example.com"}
	if len(kept) != 2 || kept[0] != want || kept[1].Kind != "unanswered" || kept[1].Query != strings.Repeat("ü", 1000) {
		t.Errorf("kept %+v", kept)
	}
	for body, want := range map[string]string{`{"query":""}`: "query is required", `{"query":"a","kind":"praise"}`: "unknown kind"} {
		if _, err := s.searchFeedback(as(cam), []byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

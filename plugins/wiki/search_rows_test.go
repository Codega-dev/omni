package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// rowsFrom decodes what a handler answers to body.
func rowsFrom[T any](t *testing.T, handler func(context.Context, []byte) ([]byte, error), ctx context.Context, body string) (out T) {
	t.Helper()
	raw, err := handler(ctx, []byte(body))
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return out
}

func keysOf(rows []plugin.Row) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Key)
	}
	return strings.Join(out, " ")
}

func TestSearchWays(t *testing.T) {
	bread, _ := wikitree.ParsePage("bread.md", []byte("# Rye\nDaily."))
	with, _ := searchServer(t, nil, "wiki-repo", map[string]any{"available": true})
	without := &server{pages: map[string]*wikitree.Page{"bread": bread}, loaded: true}
	ctx := callerCtx(context.Background())
	for _, c := range []struct {
		name, body, keys string
		s                *server
		none             bool
	}{
		{"nothing asked", `{"rows":"ways","query":" ","word":true}`, "", with, true},
		{"all", `{"rows":"ways","query":"rye","smart":true,"word":true,"title":true}`, "smart word title", with, false},
		{"some", `{"rows":"ways","query":"rye","title":true}`, "title", with, false},
		{"without a search plugin", `{"rows":"ways","query":"rye","smart":true,"word":true}`, "word", without, false},
		{"none on", `{"rows":"ways","query":"rye"}`, "", with, true},
		{"a model", `{"rows":"writer","query":"rye","smart":true}`, "answer", with, false},
		{"no model", `{"rows":"writer","query":"rye","smart":true}`, "", without, false},
	} {
		got := rowsFrom[searchWays](t, c.s.searchQuery, ctx, c.body)
		if keysOf(got.Rows.Rows) != c.keys || got.None != c.none || got.Rows.Rows == nil {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	if _, err := with.searchQuery(ctx, []byte(`{"rows":"more"}`)); err == nil {
		t.Error("unknown rows are answered")
	}
}

func TestSearchHitRows(t *testing.T) {
	files := crewBook()
	files["en/deck/ropes.md"] = page("Ropes", "Coil them.\n\n# Knots\n\nA **bowline**.\n\n## Again\n\n- a Bowline")
	s, _ := guideServer(t, files, "en", "de")
	got := rowsFrom[searchFound](t, s.searchQuery, as(cam), `{"rows":"hits","mode":"word","query":"bowline"}`)
	if got.Title != "By word: 1 page" || got.Total != 1 {
		t.Fatalf("%+v", got)
	}
	r := got.Rows.Rows[0]
	places, _ := json.Marshal(r.Record["places"])
	var rows []plugin.Row
	_ = json.Unmarshal(places, &rows)
	if r.Record["href"] != "/en/deck/ropes.md" || r.Record["where"] != "en/deck/ropes" || len(rows) != 2 || rows[1].Label != "Knots › Again" ||
		rows[1].Record["href"] != "/en/deck/ropes.md#again" || fmt.Sprint(rows[1].Record["text"]) != "map[marks:[[2 9]] text:a Bowline]" {
		t.Errorf("%+v", r)
	}

	// A window of all that was found, in the guides that were picked.
	two := rowsFrom[searchFound](t, s.searchQuery, as(cam), `{"rows":"hits","mode":"title","query":"deck","limit":2}`)
	if len(two.Rows.Rows) != 2 || two.Total != 6 || two.Title != "By title: 6 pages" {
		t.Errorf("a window: %+v", two)
	}
	in := rowsFrom[searchFound](t, s.searchQuery, as(cam), `{"rows":"hits","mode":"title","query":"p","in":[":unlisted","books/safety.manifest"]}`)
	if keysOf(in.Rows.Rows) == "" || in.Total != 2 {
		t.Errorf("a guide and no guide: %+v", in)
	}
	none := rowsFrom[searchFound](t, s.searchQuery, as(cam), `{"rows":"hits","mode":"word","query":"zebra"}`)
	if none.Title != "By word: nothing" || none.Rows.Rows == nil {
		t.Errorf("nothing: %+v", none)
	}
	if _, err := s.searchQuery(as(cam), []byte(`{"rows":"hits","mode":"smart","query":"a"}`)); err == nil || !strings.HasPrefix(err.Error(), "By meaning: ") {
		t.Errorf("without a search plugin: %v", err)
	}
}

// By meaning a page comes once for each place, and a click opens it there.
func TestSearchHitRows_Closest(t *testing.T) {
	seen := map[string]int{}
	h := foundPage{Path: "a b.md", Slug: "a-b", Title: "A", Sections: []foundSection{{Title: "Rye", Anchor: "rye", Excerpt: "x"}}}
	first, second := hitRow(h, seen, true), hitRow(h, seen, true)
	if first.Key == second.Key || first.Record["href"] != "/a%20b.md#rye" {
		t.Errorf("%+v, %+v", first, second)
	}
	if by := hitRow(h, map[string]int{}, false); by.Record["href"] != "/a%20b.md" {
		t.Errorf("by word a page opens at its start: %v", by.Record)
	}
}

func TestSearchChoices(t *testing.T) {
	s, _ := guideServer(t, crewBook(), "en", "de")
	got := rowsFrom[searchChoices](t, s.searchOptions, as(cam), `{"rows":true}`)
	if !got.Guided || got.Smart || got.Answers || got.Report || len(got.Rows.Rows) < 2 || got.Rows.Rows[len(got.Rows.Rows)-1].Key != unlistedScope {
		t.Errorf("%+v", got)
	}
	s.graph, _ = canPerformServer(t)
	for role, may := range map[string]bool{"wiki_reader": true, "wiki_viewer": false} {
		if got := rowsFrom[searchChoices](t, s.searchOptions, plugin.WithCallerToken(as(cam), role), `{"rows":true}`); got.Report != may {
			t.Errorf("%s is offered to report: %v", role, got.Report)
		}
		if got := s.offered(plugin.WithCallerToken(as(cam), role)).List; got != may {
			t.Errorf("%s is offered a list of questions: %v", role, got)
		}
	}
}

func TestAnswerRows(t *testing.T) {
	src := func(title string, cited bool) answerSource {
		return answerSource{foundPage: foundPage{Path: title + ".md", Title: title, Sections: []foundSection{{Title: "Rye", Anchor: "rye"}}}, Cited: cited}
	}
	all := []answerSource{src("a", false), src("b", true), src("c", false)}
	for _, c := range []struct{ confidence, text, title, note, sources string }{
		{"high", "Daily.", "Answer", "Written by a model from these places. Open them to be sure:", "b › Rye"},
		{"partial", "Daily.", "Answer", "This may not be all of it. Written by a model from these places. Open them to be sure:", "b › Rye"},
		{"none", "", "The pages do not say", "These come closest:", "a › Rye,c › Rye"},
	} {
		in := all
		if c.confidence == "none" {
			in = []answerSource{all[0], all[2], all[1]}
		}
		got := answerRows(c.confidence, c.text, in)
		var labels []string
		for _, r := range got.Rows.Rows {
			labels = append(labels, r.Label)
		}
		if got.Title != c.title || got.Note != c.note || strings.Join(labels, ",") != c.sources || !got.Sourced {
			t.Errorf("%s: %+v", c.confidence, got)
		}
	}
	if none := answerRows("none", "", nil); none.Note != "" || none.Sourced || none.Rows.Rows == nil {
		t.Errorf("nothing near: %+v", none)
	}
}

// A question that the pages do not answer is noted once the page asked, and not when a
// program did, which says so itself. Who may not report anything leaves no note either.
func TestSearchAnswer_NotesTheUnanswered(t *testing.T) {
	s, _ := searchServer(t, nil, "wiki-repo", map[string]any{"confidence": "none"})
	s.loaded = true
	s.graph, _ = canPerformServer(t)
	var kept []string
	s.keepFeedback = func(_ context.Context, r feedbackRow) error { kept = append(kept, r.Kind+" "+r.Query); return nil }
	for _, c := range [][2]string{{"wiki_reader", `{"question":"Why?"}`}, {"wiki_reader", `{"question":"Who?","rows":true}`}, {"wiki_viewer", `{"question":"When?","rows":true}`}} {
		if _, err := s.searchAnswer(plugin.WithCallerToken(context.Background(), c[0]), []byte(c[1])); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"unanswered Who?"}; !reflect.DeepEqual(kept, want) {
		t.Errorf("kept %q", kept)
	}
}

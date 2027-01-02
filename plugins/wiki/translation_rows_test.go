package main

import (
	"fmt"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// outlined has the rows with those below them, a line for each: "+" for an open one, and
// the chips that differ from "Up to date".
func outlined(rows []plugin.Row, codes ...string) string {
	var b strings.Builder
	var add func([]plugin.Row, string)
	add = func(rows []plugin.Row, in string) {
		for _, r := range rows {
			b.WriteString(in + r.Label)
			if r.Open {
				b.WriteString(" +")
			}
			for _, c := range codes {
				if cell := r.Record[c].(map[string]any); cell["color"] != "Success" {
					fmt.Fprintf(&b, " | %s", cell["tip"])
					for _, k := range []string{"act", "all", "some", "path", "paths", "why"} {
						if v := fmt.Sprint(cell[k]); v != "" && v != "<nil>" {
							b.WriteString(", " + k + " " + v)
						}
					}
				}
			}
			b.WriteString("\n")
			add(r.Kids, in+"  ")
		}
	}
	add(rows, "")
	return b.String()
}

func TestTranslationRows(t *testing.T) {
	page := func(file, state, why string) translatedPage {
		return translatedPage{Path: "en/" + file, Translations: map[string]translationOut{"de": {Path: "de/" + file, State: state, Error: why}}}
	}
	out := translationsOut{Model: true, Languages: []translatedLanguage{
		{wikiLanguage: wikiLanguage{Code: "en", Name: "English", Folder: "en"}, Pages: 5},
		{wikiLanguage: wikiLanguage{Code: "de", Name: "Deutsch", Folder: "de"}, Pages: 5, Missing: 1, Stale: 1, Failed: 1}},
		Pages: []translatedPage{page("_index.md", translationCurrent, ""), page("deck/ropes.md", translationMissing, ""), page("deck/_index.md", translationStale, ""),
			page("hold/bilge.md", translationFailed, "too long"), page("quay/a.md", translationCurrent, "")}}
	exists := func(file string) bool { return file != "de/deck/ropes.md" }
	got := translationRows(out, translationWindow{Rows: rowsFiles}, exists, true)
	want := `Folder page
deck + | Deutsch: Not translated, all Make 1 translation and bring 1 up to date, some Only make what is missing
  Folder page | Deutsch: Out of date, act Bring up to date, path de/deck/_index.md, paths [de/deck/_index.md]
  ropes.md | Deutsch: Not translated, act Translate
hold + | Deutsch: The last translation failed, all Bring 1 translation up to date
  bilge.md | Deutsch: The last translation failed, act Translate again, path de/hold/bilge.md, paths [de/hold/bilge.md], why too long
quay
  a.md
`
	if s := outlined(got.Rows.Rows, "de"); s != want {
		t.Errorf("rows\n%s, want\n%s", s, want)
	}
	if got.All != "Make 1 translation and bring 2 up to date" || got.Some == "" || !strings.Contains(got.Where, "your draft “Translations”") || got.Again == 0 || len(got.Columns) != 2 {
		t.Errorf("answer %+v", got)
	}

	found := translationRows(out, translationWindow{Rows: rowsFiles, Find: " Bilge "}, exists, false)
	if s := outlined(found.Rows.Rows); s != "hold +\n  bilge.md\n" || found.Rows.Rows[0].Key == "en/hold" || found.Again != 0 {
		t.Errorf("found %q, %+v", s, found)
	}

	langs := translationRows(out, translationWindow{Rows: rowsLanguages}, exists, false).Rows.Rows
	if len(langs) != 1 || langs[0].Record["counts"] != "de · 1 not translated, 1 out of date, 1 failed of 5 pages" || langs[0].Record["guidance"] != "Write guidance" {
		t.Errorf("languages %+v", langs)
	}

	out.Model = false
	if none := translationRows(out, translationWindow{Rows: rowsFiles}, exists, false); none.All != "" || none.Rows.Rows[1].Record["de"].(map[string]any)["all"] != "" {
		t.Error("somebody who cannot translate is offered to")
	}
}

func TestJobRows(t *testing.T) {
	jobs := func(outs ...jobOut) (list []*translateJob) {
		for _, o := range outs {
			list = append(list, &translateJob{out: o})
		}
		return list
	}
	got := jobRows(jobs(
		jobOut{ID: "1", By: "somebody", State: jobDone},
		jobOut{ID: "2", By: "me", State: jobDone, Total: 6, Done: 6, Message: "1 page translated, 5 pages failed",
			Failed: []pageProblem{{"a", "x"}, {"b", "x"}, {"c", "x"}, {"d", "x"}, {"e", "x"}}},
		jobOut{ID: "3", By: "somebody", State: jobRunning, Total: 4, Done: 1, Now: []string{"de/a.md"}},
		jobOut{ID: "4", By: "somebody", State: jobQueued, Total: 1},
	), "me")
	var text []string
	for _, r := range got.Rows.Rows {
		text = append(text, fmt.Sprint(r.Key, " ", r.Label, " ", r.Record["done"], " ", r.Record["running"], " ", r.Record["act"], " ", r.Record["note"]))
	}
	want := `2 Translated 1 false Close 1 page translated, 5 pages failed
a: x
b: x
c: x
and 2 more
3 Translating: 1 of 4 pages 0.25 true Cancel de/a.md
4 Waiting to translate 1 page 0 true Cancel `
	if s := strings.Join(text, "\n"); s != want || got.Again == 0 || !got.Listed {
		t.Errorf("jobs\n%s, want\n%s", s, want)
	}
	over := jobs(jobOut{ID: "2", By: "me", State: jobDone})
	over[0].cancel = func() {}
	over[0].end("somebody")
	if got := jobRows(over, "me"); !got.Listed {
		t.Error("an end that somebody else put away is gone for who started the job")
	}
	over[0].end("me")
	if got := jobRows(over, "me"); got.Listed || got.Again != 0 {
		t.Errorf("an end that was read: %+v", got)
	}
}

// The page's lists on a real repository, and in a wiki with one language.
func TestTranslations_ForThePage(t *testing.T) {
	g, _ := newPort(t, map[string]string{"en/tides.md": tidesEN, "de/tides.md": tidesDE})
	var out translationPart
	ask := map[string]any{"rows": rowsFiles, "limit": 64}
	if err := call(signedIn(ana), g.s.translationsHandler, ask, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Listed || out.Total != 1 || out.All == "" || out.Columns[2].Title != "Français" {
		t.Errorf("answer %+v", out)
	}
	g.s.scope.Languages = nil
	if err := call(signedIn(ana), g.s.translationsHandler, ask, &out); err != nil || !out.Empty || out.Title == "" {
		t.Errorf("one language: %+v, %v", out, err)
	}
}

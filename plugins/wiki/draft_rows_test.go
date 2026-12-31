package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

func number(n int) *int { return &n }

func TestDraftRow_Told(t *testing.T) {
	d := draftRow{Creator: "ada@example.test", CreatorName: "Ada", Created: "2026-12-21T02:00:00Z", AssigneeName: "Grace", Errors: number(0),
		Signatures: &rowSigns{Needed: true, Waiting: true, People: 1, AnyOf: 1}, Review: &rowReview{Suggestions: 2, Unreadable: 1},
		Schedule: &scheduleOut{PublishAt: "2026-12-22T12:00:00Z"}}
	w := plugin.Window{Zone: "Europe/Paris"}
	if got, want := d.told(w), "Made by Ada, 2026-12-21 03:00 · Assigned to Grace · No errors · 2 signatures missing · Suggestions to settle · 1 unreadable review · To be published 2026-12-22 13:00"; got != want {
		t.Errorf("%q\nwant\n%q", got, want)
	}
	for want, d := range map[string]draftRow{
		"Made by somebody · Not checked":           {},
		"Made by somebody · Signed":                {Errors: number(3), Signatures: &rowSigns{Needed: true}},
		"Made by somebody · Signatures missing":    {Errors: number(3), Signatures: &rowSigns{Needed: true, Waiting: true}},
		"Made by somebody · Not published at soon": {Errors: number(1), Schedule: &scheduleOut{PublishAt: "soon", State: scheduleFailed}},
	} {
		if got := d.told(w); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

func outline(rows []plugin.Row, indent string) (out string) {
	for _, r := range rows {
		out += indent + r.Label + "\n" + outline(r.Kids, indent+"  ")
	}
	return out
}

func TestOpenRows(t *testing.T) {
	d := draftDetailsOut{draftRow: draftRow{ID: "spring", Updated: "2026-12-21T02:00:00Z", Error: "one page could not be read"},
		Changes: []changeOut{{Path: "a.md", Status: "M"}},
		Diagnostics: []validate.FileResult{{Path: "a.md", Findings: []validate.Finding{
			{Severity: "error", Message: "a broken link", New: true}, {Severity: "error", Message: "an old one"}, {Severity: "warning", Message: "long", New: true}}}},
		ReviewPages: []reviewPage{{Path: "a.md", rowReview: rowReview{CommentsOpen: 2, Suggestions: 1}}, {Path: "b.md", rowReview: rowReview{Unreadable: 1}}}}
	signs := []signPageOut{{Path: "b.md", Signed: []signerOut{{Email: "ada@example.test", Name: "Ada"}}, Missing: []string{"Grace"}, CanSign: true}, {Path: "a.md"}}
	got := openRows(d, signs, strings.ToUpper, plugin.Window{Zone: "Europe/Paris"})
	if want := "Last changed 2026-12-21 03:00. one page could not be read"; got.Note != want {
		t.Errorf("note: %q, want %q", got.Note, want)
	}
	if want := `1 error
  A.MD: a broken link
2 open comments on its pages
  A.MD: 2 open comments
Suggestions
  A.MD: suggestions to settle
  B.MD: its comments and suggestions could not be read
Signatures
  B.MD: signed by Ada, waiting for Grace, needs your signature
  A.MD: nobody has signed yet
`; outline(got.Rows.Rows, "") != want {
		t.Errorf("%s\nwant\n%s", outline(got.Rows.Rows, ""), want)
	}
	if kid := got.Rows.Rows[2].Kids[0]; kid.Record["at"] != "suggestion" || kid.Record["path"] != "a.md" || kid.Record["draft"] != "spring" {
		t.Errorf("the row of a suggestion passes on %v", kid.Record)
	}
	if none := openRows(draftDetailsOut{}, nil, strings.ToUpper, plugin.Window{}); none.Listed || none.Rows.Rows == nil {
		t.Errorf("nothing to do: %+v", none)
	}
	// The newest commit of a draft that changes nothing can be a published one.
	fresh := draftDetailsOut{draftRow: draftRow{ID: "fresh", Updated: "2020-01-01T00:00:00Z"}}
	if got := openRows(fresh, nil, strings.ToUpper, plugin.Window{}); got.Note != "" {
		t.Errorf("a draft without changes: %q", got.Note)
	}
}

// The page that a draft's changes are opened from is the row selected, and no row has a box.
func TestChangeRows_SelectsTheFront(t *testing.T) {
	changes := []changeOut{{Path: "a.md", Status: "M"}, {Path: "b.md", Status: "A"}, {Path: "c.md", Status: "D"}}
	front, gone := "/b.md", "z.md"
	for want, c := range map[string]struct {
		front *string
		w     plugin.Window
	}{
		"b.md":              {&front, plugin.Window{}},
		"b.md of the rest":  {&front, plugin.Window{Offset: 1}},
		"a.md, the first":   {&gone, plugin.Window{}},
		"none in the list":  {nil, plugin.Window{}},
		"none of this part": {&front, plugin.Window{Offset: 2}},
	} {
		got := "none"
		for _, r := range changeRows("spring", changes, strings.ToUpper, c.w, c.front, true).Rows.Rows {
			if r.Selected {
				got = r.Key
			}
			if r.Checked != nil {
				t.Errorf("%s: %s has a box", want, r.Key)
			}
		}
		if !strings.HasPrefix(want, got) {
			t.Errorf("selected %s, want %s", got, want)
		}
	}
}

func TestDraftCards(t *testing.T) {
	s, _ := twoDrafts(t)
	ask := func(handler func() ([]byte, error), out any) {
		t.Helper()
		raw, err := handler()
		if err == nil {
			err = json.Unmarshal(raw, out)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := asUser("ana@example.com")
	var cards draftCards
	ask(func() ([]byte, error) { return s.draftsList(ctx, []byte(`{"rows": true, "wanted": "ben-notes"}`)) }, &cards)
	if len(cards.Rows.Rows) != 2 || cards.Total != 2 || !cards.Listed || cards.None {
		t.Fatalf("%+v", cards)
	}
	first, second := cards.Rows.Rows[0], cards.Rows.Rows[1]
	if first.Key != "ben-notes" || first.Record["open"] != true || first.Record["after"] != false || second.Record["open"] != false || second.Record["after"] != true {
		t.Errorf("the wanted one is not first and open: %+v", cards.Rows.Rows)
	}
	s.graph, _ = canPerformServer(t)
	for role, want := range map[string]string{"wiki_reader": "none", "wiki_drafter": "own", "wiki_publisher": "all"} {
		var got draftCards
		ask(func() ([]byte, error) {
			return s.draftsList(plugin.WithCallerToken(ctx, role), []byte(`{"rows": true}`))
		}, &got)
		can := map[string]bool{}
		for _, r := range got.Rows.Rows {
			can[r.Key] = r.Record["can_discard"] == true
		}
		if can["ana-intro"] != (want != "none") || can["ben-notes"] != (want == "all") || len(can) != 2 {
			t.Errorf("%s may discard %v, want %s", role, can, want)
		}
	}
	var changes, todo draftPart
	ask(func() ([]byte, error) {
		return s.draftDetails(ctx, []byte(`{"draft": "ben-notes", "rows": "changes", "limit": 1}`))
	}, &changes)
	if len(changes.Rows.Rows) != 1 || changes.Total != 2 || changes.Rows.Rows[0].Label == changes.Rows.Rows[0].Key || changes.Rows.Rows[0].Record["draft"] != "ben-notes" {
		t.Errorf("changes: %+v", changes)
	}
	ask(func() ([]byte, error) { return s.draftDetails(ctx, []byte(`{"draft": "ben-notes", "rows": "open"}`)) }, &todo)
	if !strings.HasPrefix(todo.Note, "Last changed ") {
		t.Errorf("to do: %+v", todo)
	}
	if _, err := s.draftDetails(ctx, []byte(`{"draft": "ben-notes", "rows": "all"}`)); err == nil {
		t.Error("unknown rows are answered")
	}

	// What the page shows of a row, and passes on, is in some answer.
	src, err := os.ReadFile("pages/draft_list.glimmer.go")
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{"label": true, "error": true, "at": true}
	for _, v := range []any{cards, changes, todo, first.Record, changes.Rows.Rows[0].Record} {
		raw, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		for k := range m {
			known[k] = true
		}
	}
	for _, m := range regexp.MustCompile(`"Column": "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		if !known[m[1]] {
			t.Errorf("the page wants %q, which no answer has", m[1])
		}
	}
}

// A deck of slides is a page: it goes by its title and can be opened; other files cannot.
func TestDraftChanges_NameADeckByItsTitle(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi.")})
	r.newDraft("d1", "ana@example.com", map[string]*string{
		"tour.ss": str("---\ntitle: Tour of the yard\n---\n\n# One\n"), "tides.md": str(page("Tides", "x")), "levels.csv": str("a\n"),
	})
	var got struct {
		Rows []struct {
			Label  string `json:"label"`
			Record struct {
				Path string `json:"path"`
				Page bool   `json:"page"`
			} `json:"record"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(callHandler(t, s.draftDetails, obj{"rows": "changes", "draft": "d1"}), &got); err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, r := range got.Rows {
		rows[r.Record.Path] = fmt.Sprintf("%s %v", r.Label, r.Record.Page)
	}
	if want := map[string]string{"tour.ss": "Tour of the yard true", "tides.md": "Tides true", "levels.csv": "levels.csv false"}; !maps.Equal(rows, want) {
		t.Errorf("rows %v, want %v", rows, want)
	}
}

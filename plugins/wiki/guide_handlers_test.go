package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// editedGuides is crewBook with the engine that main makes.
func editedGuides(t *testing.T, more map[string]string) (*server, *wtRepo) {
	t.Helper()
	files := crewBook()
	for p, text := range more {
		files[p] = text
	}
	s, r := guideServer(t, files, "en", "de")
	s.val = validate.NewEngine(wtVal{r}, validate.WithSchema(validateSchema()), validate.WithLanguages(languagesOf(s.scope)), validate.WithFiles(guideKind))
	return s, r
}

func answer[T any](t *testing.T, h plugin.HandleFunc, req map[string]any) (out T) {
	t.Helper()
	if err := json.Unmarshal(callHandler(t, h, req), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type guidesOut struct {
	Folder string
	Guides []struct {
		Path, Title, Page string
		Problems          int
	}
}

func TestGuides_List(t *testing.T) {
	s, _ := editedGuides(t, nil)
	got := answer[guidesOut](t, s.guideList, map[string]any{})
	// Missing: gone.md everywhere; ropes, watch and storm in German.
	want := "{books [{books/crew.manifest Crew book en/crew.md 4} {books/safety.manifest Safety  0}]}"
	if fmt.Sprint(got) != want {
		t.Errorf("guides %v\nwant   %s", got, want)
	}
}

func TestGuide_Lines(t *testing.T) {
	s, _ := editedGuides(t, nil)
	out := answer[guideReply](t, s.guide, map[string]any{"path": "books/crew.manifest", "lang": "de"})
	if out.Source == nil || *out.Source != crewBook()["books/crew.manifest"] || out.Version != ver(*out.Source) || out.Title != "Crew book" || out.Page != "de/crew.md" || out.PageExists {
		t.Errorf("the guide: %+v", out)
	}
	var lines []string
	for _, l := range out.Lines {
		lines = append(lines, fmt.Sprint(l.Line, " ", l.Kind, " ", l.Title, " ", l.File, " ", l.Missing))
	}
	want := []string{
		"3 page An Bord de/deck/board-de.md []",
		"4 page Ropes en/deck/ropes.md [de]",
		"5 page Gezeiten de/deck/tides-de.md []",
		"7 page Night watch en/deck/watch.md [de]",
		"8 page Storm plan en/deck/storm.md [de]",
		"10 page Gone  []",
		"11 guide Safety books/safety.manifest []",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("lines\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if len(out.Problems) != 1 || out.Problems[0].Line != 10 || out.Problems[0].Code != "guide_not_found" {
		t.Errorf("problems %+v", out.Problems)
	}

	// A text that is not saved, for a guide that is not there yet.
	out = answer[guideReply](t, s.guide, map[string]any{"path": "books/new.manifest", "source": "#Deck\ndeck/ropes.md\n"})
	if out.Source != nil || out.Page != "en/new.md" || out.Title != "New" || len(out.Lines) != 2 || out.Problems[0].Code != "guide_not_markdown" {
		t.Errorf("a new guide: %+v", out)
	}
	for _, p := range []string{"books/gone.manifest", "../x.manifest", "en/crew.md"} {
		if err := call(as(cam), s.guide, map[string]any{"path": p}, nil); err == nil {
			t.Errorf("%s: no error", p)
		}
	}
}

func TestMetaSchema_AGuideFileIsUse(t *testing.T) {
	s, _ := editedGuides(t, nil)
	if got := s.groupsInUse(); !slices.Equal(got, []string{groupManifests}) {
		t.Errorf("the groups in use are %v", got)
	}
}

// TestGuide_Save proves guides are written, made and deleted like pages, in one commit
// with them, and that no change leaves a guide with a line that leads nowhere.
func TestGuide_Save(t *testing.T) {
	s, r := editedGuides(t, nil)
	text := crewBook()["books/crew.manifest"]
	out := answer[manyOut](t, s.saveMany, map[string]any{"message": "Pump", "draft_name": "work", "files": []any{
		map[string]any{"path": "books/crew.manifest", "source": text + "deck/pump.md\n", "base_version": ver(text)},
		map[string]any{"path": "books/night.manifest", "source": "", "base_version": ""},
	}})
	if out.Status != "saved" || r.tree(out.Draft)["books/crew.manifest"] != text+"deck/pump.md\n" {
		t.Fatalf("save: %+v", out)
	}
	if _, ok := r.tree(out.Draft)["books/night.manifest"]; !ok {
		t.Error("the empty guide was not made")
	}
	type refused struct {
		Status    string
		NewErrors []pathFinding `json:"new_errors"`
	}
	try := func(req map[string]any) string {
		t.Helper()
		req["draft"], req["message"] = out.Draft, "x"
		got := answer[refused](t, s.saveMany, req)
		var errs []string
		for _, e := range got.NewErrors {
			errs = append(errs, fmt.Sprint(e.Path, ":", e.Line, " ", e.Code, " ", e.Anchor.Target))
		}
		return got.Status + " " + strings.Join(errs, ", ")
	}
	remove := func(paths ...string) (out []any) {
		for _, p := range paths {
			out = append(out, map[string]any{"path": p})
		}
		return out
	}
	// The page stays in German, so it is only a translation that goes.
	if got := try(map[string]any{"deletes": remove("en/deck/pump.md")}); got != "saved " {
		t.Errorf("deleting one language: %s", got)
	}
	if got, want := try(map[string]any{"deletes": remove("de/deck/pump.md")}), "invalid books/crew.manifest:12 guide_not_found deck/pump.md, books/safety.manifest:2 guide_not_found deck/pump.md"; got != want {
		t.Errorf("deleting the last: %s\nwant %s", got, want)
	}
	if got, want := try(map[string]any{"files": []any{map[string]any{"path": "books/safety.manifest", "source": "# Fire\n#\ndeck/no.md\n"}}}),
		"invalid books/safety.manifest:2 guide_section_without_name , books/safety.manifest:3 guide_not_found deck/no.md"; got != want {
		t.Errorf("a bad guide: %s\nwant %s", got, want)
	}
	if got, want := try(map[string]any{"deletes": remove("books/safety.manifest")}), "invalid books/crew.manifest:11 guide_not_found safety.manifest"; got != want {
		t.Errorf("deleting a guide that is in another: %s\nwant %s", got, want)
	}
	if got := try(map[string]any{"files": []any{map[string]any{"path": "books/crew.manifest", "source": "# Fire\n"}}, "deletes": remove("books/safety.manifest", "de/deck/pump.md")}); got != "saved " {
		t.Errorf("taking them out together: %s", got)
	}
	for _, bad := range []map[string]any{{"path": "books/crew.manifest", "body": "x"}, {"path": "books/none.manifest", "source": "x"}, {"path": "../x.manifest", "source": "x"}, {"path": "plan.txt", "source": "x"}} {
		if err := call(as(cam), s.saveMany, map[string]any{"draft": out.Draft, "message": "x", "files": []any{bad}}, nil); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}

// TestGate_GuideChangeLog: with the setting, a change to a page of a guide asks for one
// to the guide's own page in that language.
func TestGate_GuideChangeLog(t *testing.T) {
	str := func(s string) *string { return &s }
	type refusal struct {
		Status     string
		ChangeLogs []owedLog `json:"change_logs"`
	}
	draft := func(r *wtRepo, id string, changes map[string]*string) { r.newDraft(id, "cam@example.com", changes) }
	ropes := str(page("Ropes", "Coil them well."))
	ask := map[string]any{"statuses": true}

	s, r := editedGuides(t, nil)
	draft(r, "off", map[string]*string{"en/deck/ropes.md": ropes})
	if out := publish(t, s, "off"); out.Status != "published" {
		t.Errorf("without the setting: %+v", out)
	}

	s, r = editedGuides(t, nil)
	s.guideChangeLog = true
	draft(r, "d", map[string]*string{"en/deck/ropes.md": ropes, "en/deck/pump.md": str(page("The pump", "Blue.")), "de/deck/pump.md": str(page("Die Pumpe", "Blau.")), "en/notes/paint.md": str(page("Paint", "Red."))})
	ask["draft"] = "d"
	got := answer[refusal](t, s.draftPublish, ask)
	want := []owedLog{{Guide: "books/crew.manifest", Title: "Crew book", Page: "en/crew.md", Pages: []string{"en/deck/ropes.md", "en/deck/pump.md"}}}
	if got.Status != "change_log" || fmt.Sprint(got.ChangeLogs) != fmt.Sprint(want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if d := answer[draftDetailsOut](t, s.draftDetails, map[string]any{"draft": "d"}); fmt.Sprint(d.ChangeLogs) != fmt.Sprint(want) {
		t.Errorf("the draft's details: %+v", d.ChangeLogs)
	}
	if err := call(as(cam), s.draftPublish, map[string]any{"draft": "d"}, nil); err == nil || !strings.Contains(err.Error(), "en/crew.md") {
		t.Errorf("a client without statuses is told %v", err)
	}
	ask["skip_change_logs"] = true
	if got = answer[refusal](t, s.draftPublish, ask); got.Status != "published" {
		t.Errorf("publishing without: %+v", got)
	}
	delete(ask, "skip_change_logs")

	// With the guide's page in the draft there is nothing to ask, and a minor
	// correction is not asked about.
	draft(r, "logged", map[string]*string{"en/deck/ropes.md": str(page("Ropes", "Knot.")), "en/crew.md": str(page("Crew book", "2: ropes."))})
	if out := publish(t, s, "logged"); out.Status != "published" {
		t.Errorf("with the log: %+v", out)
	}
	draft(r, "minor", map[string]*string{"en/deck/ropes.md": str(page("Ropes", "Knots."))})
	ask["draft"], ask["minor_correction"] = "minor", true
	if got = answer[refusal](t, s.draftPublish, ask); got.Status != "published" {
		t.Errorf("a minor correction: %+v", got)
	}
	// A page taken out of the guide and deleted was in it.
	draft(r, "gone", map[string]*string{"en/deck/ropes.md": nil, "books/crew.manifest": str("# On board\n$ deck/board.md\ndeck/tides.md\n")})
	ask["draft"], ask["minor_correction"] = "gone", false
	if got = answer[refusal](t, s.draftPublish, ask); got.Status != "change_log" || len(got.ChangeLogs) != 1 || !slices.Contains(got.ChangeLogs[0].Pages, "en/deck/ropes.md") {
		t.Errorf("a page that is gone: %+v", got)
	}
}

// A schedule asks for the change log when it is made, and what was said then holds when
// the time comes.
func TestSchedule_GuideChangeLog(t *testing.T) {
	str := func(s string) *string { return &s }
	s, r := editedGuides(t, nil)
	now := time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC)
	s.guideChangeLog, s.schedules, s.graph, s.now = true, &fakeSchedules{}, &fakeGrants{no: map[string]bool{}}, func() time.Time { return now }
	r.newDraft("d", "cam@example.com", map[string]*string{"en/deck/ropes.md": str(page("Ropes", "Coil them well."))})
	var check publishCheck
	if err := call(as(cam), s.draftPublishCheck, map[string]any{"draft": "d"}, &check); err != nil || len(check.ChangeLogs) != 1 || check.ChangeLogs[0].Page != "en/crew.md" {
		t.Fatalf("before publishing: %+v, %v", check.ChangeLogs, err)
	}
	var out struct {
		Status     string
		ChangeLogs []owedLog `json:"change_logs"`
	}
	ask := map[string]any{"draft": "d", "publish_at": now.Add(time.Hour)}
	if err := call(as(cam), s.draftSchedule, ask, &out); err != nil || out.Status != statusChangeLog || len(out.ChangeLogs) != 1 {
		t.Fatalf("scheduled: %+v, %v", out, err)
	}
	ask["skip_change_logs"] = true
	if err := call(as(cam), s.draftSchedule, ask, &out); err != nil || out.Status != statusScheduled {
		t.Fatalf("scheduled without: %+v, %v", out, err)
	}
	now = now.Add(2 * time.Hour)
	if err := s.tendSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.schedules.All(t.Context()); err != nil || len(rows) != 0 {
		t.Errorf("after its time: %+v, %v", rows, err)
	}
}

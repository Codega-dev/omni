package coverage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// script is a model that gives its answers in order, the last one again and again.
type script struct {
	answers []string
	prompts []string
	err     error
}

func (s *script) Ask(_ context.Context, prompt string) (string, error) {
	s.prompts = append(s.prompts, prompt)
	if s.err != nil && len(s.prompts) >= len(s.answers) {
		return "", s.err
	}
	return s.answers[min(len(s.prompts), len(s.answers))-1], nil
}

// shelf finds what is listed under the start of a search text.
type shelf struct {
	found map[string][]Passage
	words map[string][]Passage
	asked []string
	err   error
}

func (s *shelf) Search(_ context.Context, text string, k int) ([]Passage, error) {
	s.asked = append(s.asked, text)
	for start, p := range s.found {
		if strings.HasPrefix(text, start) {
			return p[:min(k, len(p))], s.err
		}
	}
	return nil, s.err
}

func (s *shelf) Words(fact string) []Passage { return s.words[fact] }

var (
	loans = Passage{Path: "lending.md", Link: "/lending", Section: "Lending", Text: "# Lending\n\nBooks go out for **three weeks**, see [the rules](/rules/).\nFilms go out for one week."}
	hours = Passage{Path: "hours.md", Link: "/hours", Section: "Hours", Text: "The library opens at 9 on weekdays."}
)

func claim(status Status, name, quote string, source int) map[string]any {
	return map[string]any{"claim": name, "status": status, "quote": quote, "source": source}
}

func judgement(verdict string, claims ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"claims": claims, "verdict": verdict, "rationale": "Because."})
	return string(raw)
}

func TestVerdict(t *testing.T) {
	const three, one = "Books go out for three weeks, see the rules.", "Films go out for one week."
	for name, tc := range map[string]struct {
		said    string
		claims  []map[string]any
		want    Verdict
		missing []string
		skipped int
		note    string
	}{
		"all are quoted":           {"covered", []map[string]any{claim(Supported, "Three weeks", three, 1), claim(Supported, "One week", one, 1)}, Covered, nil, 0, ""},
		"cited from another":       {"covered", []map[string]any{claim(Supported, "Opens at 9", hours.Text, 1)}, Covered, nil, 0, ""},
		"a quote made up":          {"covered", []map[string]any{claim(Supported, "Three weeks", three, 1), claim(Supported, "Maps too", "Maps go out as well.", 1)}, Partial, []string{"Maps too"}, 0, "stand in no passage"},
		"no quote at all":          {"covered", []map[string]any{claim(Supported, "Maps too", "", 1)}, Missing, []string{"Maps too"}, 0, "stand in no passage"},
		"one is missing":           {"covered", []map[string]any{claim(Supported, "Three weeks", three, 1), claim(Absent, "Maps too", "", 0)}, Partial, []string{"Maps too"}, 0, `said "covered"`},
		"nothing on it":            {"missing", []map[string]any{claim(Absent, "Maps too", "", 0)}, Missing, []string{"Maps too"}, 0, ""},
		"one is contradicted":      {"partial", []map[string]any{claim(Supported, "Three weeks", three, 1), claim(Contradicted, "Films go out for two weeks", one, 1)}, Contradicts, nil, 0, `said "partial"`},
		"a contradiction made up":  {"contradicts", []map[string]any{claim(Contradicted, "Two weeks", "Films go out for a day.", 1)}, Missing, []string{"Two weeks"}, 0, "stand in no passage"},
		"skipped ones do not stop": {"partial", []map[string]any{claim(Supported, "Three weeks", three, 1), claim(Future, "Maps soon", "", 0), claim(Nitpick, "Books go out", "", 0)}, Covered, nil, 2, `said "partial"`},
		"only one customer's":      {"missing", []map[string]any{claim(Specific, "Northgate has no access", "", 0), claim(Fluff, "We care", "", 0)}, Covered, nil, 2, ""},
		"a nitpick of nothing":     {"covered", []map[string]any{claim(Nitpick, "Books go out", "", 0)}, Missing, []string{"Books go out"}, 0, ""},
		"an unknown status":        {"covered", []map[string]any{claim("sure", "Books go out", "", 0)}, Missing, []string{"Books go out"}, 0, ""},
		"no claims":                {"covered", nil, Partial, nil, 0, "nothing was checked"},
		"an unknown verdict":       {"yes!", []map[string]any{claim(Supported, "Three weeks", three, 1)}, Covered, nil, 0, `said "yes!"`},
	} {
		t.Run(name, func(t *testing.T) {
			m := &script{answers: []string{judgement(tc.said, tc.claims...)}}
			r, err := Check(t.Context(), m, &shelf{found: map[string][]Passage{"": {loans, hours}}}, "How long?", "Three weeks.", 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if r.Verdict != tc.want || len(r.MissingFacts)+len(tc.missing) > 0 && !reflect.DeepEqual(r.MissingFacts, tc.missing) || len(r.SkippedFacts) != tc.skipped {
				t.Errorf("result = %+v", r)
			}
			if !strings.HasPrefix(r.Rationale, "Because.") || !strings.Contains(r.Rationale, tc.note) {
				t.Errorf("rationale = %q, want %q in it", r.Rationale, tc.note)
			}
			for _, q := range append(r.Evidence, r.Contradictions...) {
				if q.Path == "" || q.Link == "" || q.Quote == "" {
					t.Errorf("a quote of nowhere: %+v", q)
				}
			}
			raw, _ := json.Marshal(r)
			if strings.Contains(string(raw), ":null") {
				t.Errorf("a list is null: %s", raw)
			}
		})
	}
}

func TestSecondSearch(t *testing.T) {
	missing := func(names ...string) string {
		var out []map[string]any
		for _, n := range names {
			out = append(out, claim(Absent, n, "", 0))
		}
		return judgement("missing", out...)
	}
	f := func() *shelf {
		return &shelf{
			found: map[string][]Passage{"How long?": {loans}, "Opens at 9": {hours}},
			words: map[string][]Passage{"Films a week": {{Path: "lending.md", Section: "Lending", Text: "Films go out for one week.", Keyword: true}}},
		}
	}
	check := func(t *testing.T, s *shelf, answers ...string) (Result, *script) {
		t.Helper()
		m := &script{answers: answers}
		r, err := Check(t.Context(), m, s, "How long?", "x", 0, true)
		if err != nil {
			t.Fatal(err)
		}
		return r, m
	}

	r, m := check(t, f(), missing("Opens at 9", "Films a week", "Maps too"), `{"facts":[
		{"id":1,"status":"stated","source":2,"quote":"opens at 9 on weekdays"},
		{"id":2,"status":"contradicted","source":1,"quote":"Films go out for one week."},
		{"id":3,"status":"partly","missing":"maps"},{"id":3,"status":"stated","quote":"opens at 9 on weekdays"},{"id":9,"status":"stated"}]}`)
	if r.Verdict != Contradicts || !reflect.DeepEqual(r.MissingFacts, []string{"Maps too"}) || len(r.Evidence) != 1 || r.Evidence[0].Path != "hours.md" || r.Contradictions[0].Path != "lending.md" {
		t.Errorf("result = %+v", r)
	}
	if want := (Recheck{Facts: 3, Stated: 1, Contradicted: 1}); *r.Recheck != want {
		t.Errorf("recheck = %+v, want %+v", *r.Recheck, want)
	}
	if r.Claims[2].Recheck != "partly" || r.Claims[2].Lacks != "maps" {
		t.Errorf("claim = %+v", r.Claims[2])
	}
	// The words' section is in a passage that is there already.
	if len(r.Passages) != 2 || !strings.Contains(m.prompts[1], "2. Films a week\n   Passages found for it: 1\n3. Maps too\n   Passages found for it: none") {
		t.Errorf("%d passages; the second question was\n%s", len(r.Passages), m.prompts[1])
	}

	for name, quote := range map[string]string{"made up": "opens at 10 on weekdays", "a heading": "# Lending", "too short": "opens at 9"} {
		if r, _ := check(t, f(), missing("Opens at 9"), fmt.Sprintf(`{"facts":[{"id":1,"status":"stated","quote":%q}]}`, quote)); r.Verdict != Missing || r.Claims[0].Recheck != "unverified" {
			t.Errorf("a quote that is %s: %+v", name, r)
		}
	}
	if r, _ := check(t, f(), missing("Opens at 9"), `{"facts":[{"id":1,"status":"stated","quote":"opens at 9 on weekdays"}]}`); r.Verdict != Covered || !strings.Contains(r.Rationale, "second search") {
		t.Errorf("all found: %+v", r)
	}
	if r, m := check(t, f(), missing("Maps too")); r.Verdict != Missing || len(m.prompts) != 1 {
		t.Errorf("nothing found: %+v after %d questions", r, len(m.prompts))
	}
	many := strings.Split(strings.Repeat("Opens at 9;", maxFacts+2), ";")[:maxFacts+2]
	if r, _ := check(t, f(), missing(many...), `{"facts":[]}`); r.Recheck.Facts != maxFacts || r.Recheck.Left != 2 {
		t.Errorf("many: %+v", r.Recheck)
	}
	if r, _ := check(t, f(), missing("Opens at 9"), "no JSON"); r.Verdict != Missing || r.Recheck.Error == "" {
		t.Errorf("a second question that failed: %+v", r)
	}
}

func TestCheckFailures(t *testing.T) {
	down := errors.New("down")
	if _, err := Check(t.Context(), &script{answers: []string{""}, err: down}, &shelf{}, "q", "a", 0, true); !errors.Is(err, down) {
		t.Errorf("a model that is down: %v", err)
	}
	if _, err := Check(t.Context(), &script{answers: []string{"{}"}}, &shelf{found: map[string][]Passage{"": nil}, err: down}, "q", "a", 0, true); !errors.Is(err, down) {
		t.Errorf("a search that is down: %v", err)
	}
	m := &script{answers: []string{"Well,", "```json\n" + judgement("missing", claim(Absent, "x", "", 0)) + "\n```"}}
	if r, err := Check(t.Context(), m, &shelf{}, "q", "a", 0, true); err != nil || r.Verdict != Missing || len(m.prompts) != 2 {
		t.Errorf("an answer that is JSON the second time: %+v, %v", r, err)
	}
	if _, err := Check(t.Context(), &script{answers: []string{"Well,"}}, &shelf{}, "q", "a", 0, true); err == nil {
		t.Error("no JSON was taken")
	}
	if Valid("q", " ") == nil || Valid(strings.Repeat("é", MaxQuestion+1), "a") == nil || Valid("q", strings.Repeat("é", MaxAnswer+1)) == nil || Valid("q", strings.Repeat("é", MaxAnswer)) != nil {
		t.Error("the limits do not hold")
	}
}

func TestSearchText(t *testing.T) {
	if got := searchText(" How long? ", "- three weeks\n\n* for books"); got != "How long? three weeks for books" {
		t.Errorf("got %q", got)
	}
	if got := searchText("q", strings.Repeat("wörd ", 500)); len([]rune(got)) > queryAnswer+2 || !strings.HasSuffix(got, "wörd") {
		t.Errorf("a long answer is cut to %q", got[len(got)-20:])
	}
}

func TestTerms(t *testing.T) {
	for fact, want := range map[string]string{
		"Backups are kept for 30 days on AWS":      "30 AWS backups",
		"The library offers on-site training":      "on-site training library",
		"Offline copies of the catalogue are made": "offline copies|catalogue offline copies",
		"We provide the service":                   "",
	} {
		var got []string
		for _, term := range termsOf(fact) {
			got = append(got, term.text)
		}
		if strings.Join(got, " ") != strings.ReplaceAll(want, "|", " ") {
			t.Errorf("%q: %q, want %q", fact, got, want)
		}
	}
	for _, q := range termsOf("Training is on-site")[0].queries {
		if q != "on-site" && q != "onsite" {
			t.Errorf("on-site is looked for as %q", q)
		}
	}
}

func TestInWords(t *testing.T) {
	filler := strings.Repeat("Nothing of note is said in this line.\n", 100)
	pages := []Page{
		{"a.md", "/a", "Training", "Intro.\n\n## Formats\n\n" + filler + "Live online or onsite trainings can be booked.\n" + filler},
		{"b.md", "/b", "Hosting", "```\n# no heading: training\n```\nThe site has a training room."},
		{"c.md", "/c", "Other", "Nothing here."},
	}
	got := InWords("On-site training can be booked", pages)
	if len(got) == 0 || got[0].Path != "a.md" || got[0].Section != "Training: Formats" || !got[0].Keyword || !strings.Contains(got[0].Text, "onsite trainings") || len(got[0].Text) > sectionSize+4 {
		t.Fatalf("found %+v", got)
	}
	if len(got) > wordSections {
		t.Errorf("%d sections", len(got))
	}
	if got := InWords("Zebras gallop", pages); got != nil {
		t.Errorf("found %+v for nothing", got)
	}
}

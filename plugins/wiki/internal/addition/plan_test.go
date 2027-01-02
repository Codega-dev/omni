package addition

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// script is a model that gives its answers in order, the last one again and again.
type script struct {
	answers []any
	prompts []string
}

func (s *script) Ask(_ context.Context, prompt string) (string, error) {
	s.prompts = append(s.prompts, prompt)
	a := s.answers[min(len(s.prompts), len(s.answers))-1]
	switch a := a.(type) {
	case error:
		return "", a
	case string:
		return a, nil
	}
	raw, err := json.Marshal(a)
	return string(raw), err
}

var lending = Page{Path: "lending.md", Title: "Lending", Link: "/lending", Body: "# Lending\n\nBooks go out for three weeks at a time.\n\nAsk at the **front desk**.\n\n1. Choose.\n2. Borrow.\n"}

var hours = Page{Path: "hours.md", Title: "Hours", Link: "/hours", Body: "# Hours\n\nThe library is open from 9 until 17 on weekdays.\n"}

func place(t *testing.T, r Request, answers ...any) (Plan, *script, error) {
	t.Helper()
	m := &script{answers: answers}
	if r.Text == "" {
		r.Text = "Renewals are free."
	}
	if r.Pages == nil {
		r.Pages = []Page{lending, hours}
	}
	p, err := Place(t.Context(), m, r)
	return p, m, err
}

func TestPlace(t *testing.T) {
	good := reply{Path: "lending.md", AnchorText: "Ask at the front desk.", Insertion: " Renewals are free. ", Rationale: " It is about loans. ",
		OtherAnchors: []string{"2. Borrow.", "Not on the page.", "Ask at the front desk.", "# Lending", "1. Choose."}}

	t.Run("an insert", func(t *testing.T) {
		p, m, err := place(t, Request{}, good)
		if err != nil || len(m.prompts) != 1 {
			t.Fatalf("%v after %d prompts", err, len(m.prompts))
		}
		if p.Page.Path != "lending.md" || p.Operation != Insert || p.Anchor != "Ask at the **front desk**." || p.New != "Renewals are free." || p.Rationale != "It is about loans." {
			t.Errorf("plan = %+v", p)
		}
		if want := []string{"2. Borrow.", "# Lending"}; !reflect.DeepEqual(p.Other, want) {
			t.Errorf("other places = %q, want %q", p.Other, want)
		}
	})
	t.Run("in a code fence", func(t *testing.T) {
		raw, _ := json.Marshal(good)
		if _, _, err := place(t, Request{}, "```json\n"+string(raw)+"\n```"); err != nil {
			t.Error(err)
		}
	})
	t.Run("a replace offers no other place", func(t *testing.T) {
		p, _, err := place(t, Request{}, reply{Path: "lending.md", Operation: Replace, AnchorText: "2. Borrow.", Replacement: "2. Borrow or renew.", OtherAnchors: []string{"1. Choose."}})
		if err != nil || p.Operation != Replace || p.New != "2. Borrow or renew." || p.Other != nil {
			t.Errorf("%+v, %v", p, err)
		}
	})
	for name, tc := range map[string]struct {
		bad  any
		note string
	}{
		"an anchor made up":       {reply{Path: "lending.md", AnchorText: "Ask anybody.", Insertion: "x"}, "does not appear"},
		"a page not offered":      {reply{Path: "other.md", AnchorText: "x", Insertion: "x"}, "candidate list"},
		"nothing to insert":       {reply{Path: "lending.md", AnchorText: "1. Choose."}, "nothing to insert"},
		"part of a line replaced": {reply{Path: "lending.md", Operation: Replace, AnchorText: "Ask at the", Replacement: "x"}, "whole line"},
		"an unknown operation":    {reply{Path: "lending.md", Operation: "delete", AnchorText: "1. Choose."}, "not allowed"},
		"no JSON":                 {"I would put it on the page about lending.", "JSON"},
	} {
		t.Run(name+" is asked again", func(t *testing.T) {
			p, m, err := place(t, Request{}, tc.bad, good)
			if err != nil || p.Page == nil || len(m.prompts) != 2 || strings.Contains(m.prompts[0], "was rejected") || !strings.Contains(m.prompts[1], tc.note) {
				t.Errorf("%+v, %v, prompts %d", p, err, len(m.prompts))
			}
			if _, m, err := place(t, Request{}, tc.bad); err == nil || !strings.Contains(err.Error(), tc.note) || len(m.prompts) != tries {
				t.Errorf("twice: %v after %d prompts", err, len(m.prompts))
			}
		})
	}
	t.Run("the model's own failure ends it", func(t *testing.T) {
		down := errors.New("no model")
		if _, m, err := place(t, Request{}, down); !errors.Is(err, down) || len(m.prompts) != 1 {
			t.Errorf("%v after %d prompts", err, len(m.prompts))
		}
	})
}

func TestPlaceDeclines(t *testing.T) {
	no := reply{NoGoodHome: true, NoGoodHomeReason: "It is about something else."}
	good := reply{Path: "lending.md", AnchorText: "1. Choose.", Insertion: "New."}
	if p, m, err := place(t, Request{}, no, good); err != nil || !p.NoGoodHome || p.Message != no.NoGoodHomeReason || len(m.prompts) != 1 {
		t.Errorf("a decline: %+v, %v", p, err)
	}
	chosen := Request{Pages: []Page{lending}, Chosen: true}
	p, m, err := place(t, chosen, no, good)
	if err != nil || p.NoGoodHome || len(m.prompts) != 2 || !strings.Contains(m.prompts[1], "a person chose this page") || !strings.Contains(m.prompts[0], "A person chose this page") {
		t.Errorf("a chosen page: %+v, %v", p, err)
	}
	if p, m, err := place(t, chosen, no); err != nil || !p.NoGoodHome || len(m.prompts) != tries {
		t.Errorf("a chosen page declined twice: %+v, %v", p, err)
	}
}

func TestPlaceDuplicates(t *testing.T) {
	quote := func(a reply) reply { a.Path, a.AnchorText = "lending.md", "1. Choose."; return a }
	for name, tc := range map[string]struct {
		text string
		a    reply
		want []Hit
		new  string
	}{
		"the model finds it said": {"Loans last 21 days.", quote(reply{AlreadyPresent: true, AlreadyPresentQuote: "Books go out for three weeks at a time."}),
			[]Hit{{"lending.md", "Lending", "/lending", "Books go out for three weeks at a time.", 1, Same}}, ""},
		"said, in a replace of nothing": {"x", quote(reply{Operation: Replace, Replacement: "1. Choose.", AlreadyPresent: true, AlreadyPresentQuote: "not verbatim"}),
			[]Hit{{"lending.md", "Lending", "/lending", "not verbatim", 1, Same}}, ""},
		"a conflict on another page": {"The library closes at 18.", quote(reply{Insertion: "It closes at 18.", Conflicts: true, ConflictQuote: "The library is open from 9 until 17 on weekdays."}),
			[]Hit{{"hours.md", "Hours", "/hours", "The library is open from 9 until 17 on weekdays.", 0, Conflict}}, "It closes at 18."},
		"a conflict nobody wrote": {"x", quote(reply{Insertion: "x", Conflicts: true, ConflictQuote: "The library never closes."}), nil, "x"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _, err := place(t, Request{Text: tc.text}, tc.a)
			if err != nil || p.New != tc.new || !reflect.DeepEqual(p.Duplicates, tc.want) {
				t.Errorf("%q %+v, %v; want %+v", p.New, p.Duplicates, err, tc.want)
			}
		})
	}
	// A page the model does not see is checked too.
	p, _, err := place(t, Request{Text: "The library is open from 9 until 17 on weekdays.", Pages: []Page{lending}, Also: []Page{hours}, Chosen: true}, reply{NoGoodHome: true})
	if err != nil || len(p.Duplicates) != 1 || p.Duplicates[0].Path != "hours.md" {
		t.Errorf("%+v, %v", p, err)
	}
}

func TestPlacePrompt(t *testing.T) {
	bare := placePrompt(Request{Text: "A fact.", Pages: []Page{lending}}, "")
	for _, word := range []string{"Source message", "Other claims", "Answers already given", "A person chose", "was rejected"} {
		if strings.Contains(bare, word) {
			t.Errorf("a bare request says %q", word)
		}
	}
	long := strings.Repeat("é", MaxSource+50)
	full := placePrompt(Request{
		Text: "A fact.", Pages: []Page{{Path: "p.md", Body: "x" + strings.Repeat("é", maxPage)}}, Source: long,
		Siblings: append([]string{"A fact.", " ", "Sibling"}, strings.Split(strings.Repeat("more,", 30), ",")...),
		Answered: []Answer{{"Which desk?", "The front one"}},
	}, "")
	if strings.Contains(full, long) || !strings.Contains(full, long[:2*MaxSource]+"\n…[truncated]") {
		t.Error("the source is not cut at MaxSource characters")
	}
	if n := strings.Count(full, "\n- more\n") + strings.Count(full, "- more\n- more"); !strings.Contains(full, "- Sibling\n") || strings.Count(full, "- more\n") != maxSiblings-1 {
		t.Errorf("siblings are not bounded (%d)", n)
	}
	if !strings.Contains(full, "- Which desk? → The front one") || strings.Contains(full, "\uFFFD") || strings.Contains(full, "\xc3\n") {
		t.Error("an answer is missing, or a page was cut inside a character")
	}
}

func TestExtract(t *testing.T) {
	type claim map[string]string
	extract := func(answer any) ([]Claim, error) {
		return Extract(t.Context(), &script{answers: []any{answer}}, "Hi all, loans are now free. Bye")
	}
	got, err := extract(map[string]any{"claims": []claim{
		{"text": " Loans are free. ", "kind": "Policy", "sourceQuote": "loans are now free"}, {"text": " ", "kind": "x"}, {"text": "Greeting", "kind": "noise"}}})
	want := []Claim{{ID("loans are free"), "Loans are free.", "policy", "loans are now free"}, {ID("Greeting"), "Greeting", Noise, ""}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := extract(map[string]any{"claims": []claim{{"text": "a", "kind": "rumour"}}}); err == nil || !strings.Contains(err.Error(), "rumour") {
		t.Errorf("an unknown kind: %v", err)
	}
	if _, err := extract("no"); err == nil {
		t.Error("no JSON was taken")
	}
	many := make([]claim, 30)
	for i := range many {
		many[i] = claim{"text": strings.Repeat("a", i+1), "kind": "fact"}
	}
	if got, err := extract(map[string]any{"claims": many}); err != nil || len(got) != maxClaims {
		t.Errorf("%d claims, %v", len(got), err)
	}
}

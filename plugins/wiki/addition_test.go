package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/addition"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
	"github.com/ricochet2200/glimmer/editors"
)

// scripted is a model that gives its answers in order, the last one again and again.
func scripted(answers ...string) *scriptedModel { return &scriptedModel{answers: answers} }

type scriptedModel struct {
	answers []string
	prompts []string
	err     error
}

func (m *scriptedModel) Ask(_ context.Context, prompt string) (string, error) {
	m.prompts = append(m.prompts, prompt)
	return m.answers[min(len(m.prompts), len(m.answers))-1], m.err
}

var library = map[string]string{
	"_index.md":    page("Library", "Welcome."),
	"lending.md":   page("Lending", "Books go out for 3 weeks.\n\n- one renewal\n\n| Item | Weeks |\n| --- | --- |\n| Film | 1 |"),
	"hours.md":     page("Hours", "Open from 9 until 17. Ask for Quillfeather."),
	"old/hours.md": page("Old hours", "Open from 10 until 16 on weekdays only."),
}

// libraryServer is a wiki whose search finds slugs, as the caller.
func libraryServer(t *testing.T, m ask.Model, slugs ...string) (*server, *wtRepo, *wikiSearchFake) {
	t.Helper()
	s, r := wtServer(t, library)
	var results []map[string]any
	for i, slug := range slugs {
		results = append(results, map[string]any{"path": slug, "rank": i + 1, "score": 0.9, "excerpt": "x"})
	}
	with, fake := searchServer(t, nil, "wiki", map[string]any{"results": results})
	s.searchClient, s.callerBearer, s.model = with.searchClient, with.callerBearer, m
	return s, r, fake
}

func editorCtx() context.Context { return callerCtx(asAna()) }

func TestPlanAddition(t *testing.T) {
	m := scripted(`{"path":"lending.md","anchorText":"Books go out for 3 weeks.","insertion":"Renewals are free.","rationale":"About loans.","otherAnchors":["- one renewal"]}`)
	s, r, fake := libraryServer(t, m, "lending", "gone", "lending", "old/hours")
	p := tool[plan](t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": " Renewals are free, says Quillfeather. "})
	if p.Path != "lending.md" || p.Link != "/lending" || p.Title != "Lending" || p.Operation != addition.Insert || p.AnchorText != "Books go out for 3 weeks." || p.Insertion != "Renewals are free." || p.Rationale != "About loans." {
		t.Errorf("plan = %+v", p)
	}
	if len(p.Placements) != 2 || p.Placements[0].AnchorText != p.AnchorText || p.Placements[1].AnchorText != "- one renewal" {
		t.Errorf("placements = %+v", p.Placements)
	}
	// The search missed the page with the name; the name found it.
	if len(p.Alternatives) != 2 || p.Alternatives[0].Path != "old/hours.md" || p.Alternatives[1].Path != "hours.md" {
		t.Errorf("alternatives = %+v", p.Alternatives)
	}
	if p.AlreadyInWiki || p.Questions != nil {
		t.Errorf("a new fact is said to be in the wiki: %+v", p)
	}
	if req := fake.only(t); req.authorization != "Bearer caller-tok" {
		t.Errorf("the search ran as %q", req.authorization)
	}
	if r.commitCalls != 0 || len(r.drafts) != 0 {
		t.Error("a plan wrote something")
	}
	if strings.Contains(m.prompts[0], "title: Lending\n---") {
		t.Error("the model was shown front matter")
	}
}

func TestPlanAddition_AlreadyThere(t *testing.T) {
	m := scripted(`{"path":"lending.md","anchorText":"Books go out for 3 weeks.","alreadyPresent":true,"alreadyPresentQuote":"Books go out for 3 weeks."}`)
	s, _, _ := libraryServer(t, m, "lending")
	req := map[string]any{"text": "Loans last 21 days."}
	p := tool[plan](t, s, editorCtx(), "wiki.plan_addition", req)
	if !p.AlreadyInWiki || p.ExistingText != "Books go out for 3 weeks." || p.Placements != nil || len(p.Duplicates) != 1 || p.Duplicates[0].Relation != addition.Same {
		t.Errorf("plan = %+v", p)
	}
	if len(p.Questions) != 1 || p.Questions[0].Recommended != answerSkip || !strings.Contains(p.Questions[0].Question, "Lending already says") {
		t.Fatalf("questions = %+v", p.Questions)
	}
	req["answered_questions"] = []any{map[string]any{"question": p.Questions[0].Question, "answer": answerAdd}}
	if p := tool[plan](t, s, editorCtx(), "wiki.plan_addition", req); len(p.Questions) != 0 {
		t.Errorf("an answered question is asked again: %+v", p.Questions)
	}
}

func TestPlanAddition_ChosenAndExcluded(t *testing.T) {
	m := scripted(`{"path":"hours.md","anchorText":"Open from 9 until 17. Ask for Quillfeather.","insertion":"Closed in May."}`)
	s, _, _ := libraryServer(t, m, "lending", "hours", "old/hours")
	p := tool[plan](t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "Closed in May.", "path": "/hours/", "exclude_prefixes": []string{"old/"}})
	if p.Path != "hours.md" || len(p.Alternatives) != 1 || p.Alternatives[0].Path != "lending.md" {
		t.Errorf("plan = %+v", p)
	}
	if strings.Contains(m.prompts[0], "Books go out") {
		t.Error("the model was offered another page than the chosen one")
	}
	refusedTool(t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "x", "path": "old/hours.md", "exclude_prefixes": []string{"/old/"}}, "excluded prefix")
	refusedTool(t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "x", "path": "gone.md"}, "no page")
}

func TestPlanAddition_Refusals(t *testing.T) {
	s, _, _ := libraryServer(t, scripted(`{}`))
	if p := tool[plan](t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "A plain sentence."}); !p.NoGoodHome || p.Message == "" {
		t.Errorf("nothing found: %+v", p)
	}
	refusedTool(t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": " "}, "text is required")
	refusedTool(t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": strings.Repeat("é", maxAdditionText+1)}, "too long")
	refusedTool(t, s, asAna(), "wiki.plan_addition", map[string]any{"text": "x"}, "sign in")

	s, _, _ = libraryServer(t, &scriptedModel{answers: []string{""}, err: plugin.Refusef(plugin.CodeNotAllowed, "needs chat_user")}, "lending")
	if _, err := callTool[plan](t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "x"}); !isCode(err, plugin.CodeNotAllowed) {
		t.Errorf("a person without the model: %v", err)
	}
	s.model = nil
	refusedTool(t, s, editorCtx(), "wiki.plan_addition", map[string]any{"text": "x"}, "no way to reach a model")
}

func TestExtractAdditions(t *testing.T) {
	s, _, _ := libraryServer(t, scripted(`{"claims":[{"text":"Loans are free.","kind":"policy","sourceQuote":"loans are now free"}]}`))
	got := tool[struct{ Claims []addition.Claim }](t, s, editorCtx(), "wiki.extract_additions", map[string]any{"text": "Hi, loans are now free!"})
	if len(got.Claims) != 1 || got.Claims[0].Text != "Loans are free." || got.Claims[0].Quote != "loans are now free" || got.Claims[0].ID == "" {
		t.Errorf("claims = %+v", got)
	}
	refusedTool(t, s, editorCtx(), "wiki.extract_additions", map[string]any{"text": strings.Repeat("x", addition.MaxSource+1)}, "too long")
}

type oneApplied struct {
	Draft     string
	DraftName string `json:"draft_name"`
	Path      string
	Link      string
	Status    string
}

// accepted opens a draft's page with its review and accepts every suggestion.
func accepted(t *testing.T, s *server, r *wtRepo, draft, path string) (string, editors.Review) {
	t.Helper()
	var rev revOut
	if err := json.Unmarshal(callHandler(t, s.reviewRead, map[string]any{"draft": draft, "path": path}), &rev); err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(strings.TrimPrefix(r.drafts[draft][path], "---\n"), "---\n")
	ed := editors.NewEditorFromSource("t", body, editors.MarkdownFlavor{})
	if held := ed.LoadReview(rev.Review); len(held.Suggestions)+len(held.Comments) > 0 {
		t.Errorf("without a place in the page: %+v", held)
	}
	for _, g := range rev.Review.Suggestions {
		ed.AcceptSuggestion(g.ID)
	}
	return ed.Source(), rev.Review
}

func TestApplyAddition(t *testing.T) {
	s, r, _ := libraryServer(t, nil)
	got := tool[oneApplied](t, s, asAna(), "wiki.apply_addition", map[string]any{
		"path": "lending.md", "anchor_text": "Books go out for 3 weeks.", "insertion": "Renewals are free.", "text": "Renewals are free.", "rationale": "About loans.",
		"duplicates":         []any{map[string]any{"path": "hours.md", "title": "Hours", "existing": "Renewals cost 1.", "relation": "conflict"}},
		"source_quote":       "free renewals from now on",
		"answered_questions": []any{map[string]any{"question": "Sure?", "answer": "Yes"}},
	})
	if got.Status != additionSuggested || got.Path != "lending.md" || got.Link != "/lending" || got.DraftName != "Add: Renewals are free." {
		t.Errorf("answer = %+v", got)
	}
	if r.drafts[got.Draft]["lending.md"] != library["lending.md"] || r.trunk["lending.md"] != library["lending.md"] {
		t.Error("the page itself was changed")
	}
	text, rev := accepted(t, s, r, got.Draft, "lending.md")
	if !strings.Contains(text, "3 weeks.\n\nRenewals are free.\n\n") {
		t.Errorf("accepted, the page is\n%s", text)
	}
	if len(rev.Comments) != 1 || rev.Suggestions[0].By != "u-ana" || rev.Comments[0].Author != "u-ana" || !rev.Comments[0].Open {
		t.Fatalf("review = %+v", rev)
	}
	for _, want := range []string{"About loans.", "the page “Hours” (hours.md) says “Renewals cost 1.”", "Source: “free renewals from now on”", "- Sure? → Yes"} {
		if !strings.Contains(rev.Comments[0].Text, want) {
			t.Errorf("the comment lacks %q:\n%s", want, rev.Comments[0].Text)
		}
	}
	if out := publish(t, s, got.Draft); out.Status != statusUnresolved {
		t.Errorf("a draft with a pending suggestion: %+v", out)
	}
}

func TestApplyAddition_InATable(t *testing.T) {
	s, r, _ := libraryServer(t, nil)
	got := tool[oneApplied](t, s, asAna(), "wiki.apply_addition", map[string]any{"path": "lending.md", "anchor_text": "| Film | 1 |", "insertion": "| Map | 2 |"})
	if got.Status != additionEdited || !strings.Contains(r.drafts[got.Draft]["lending.md"], "| Film | 1 |\n| Map | 2 |\n") || !strings.HasPrefix(r.drafts[got.Draft]["lending.md"], "---\ntitle: Lending\n") {
		t.Errorf("%+v:\n%s", got, r.drafts[got.Draft]["lending.md"])
	}
	if _, rev := accepted(t, s, r, got.Draft, "lending.md"); len(rev.Suggestions) != 0 || len(rev.Comments) != 1 || !strings.Contains(rev.Comments[0].Text, "in the page already") {
		t.Errorf("review = %+v", rev)
	}
	if r.trunk["lending.md"] != library["lending.md"] {
		t.Error("the published page was changed")
	}
}

func TestApplyAddition_Refusals(t *testing.T) {
	s, r, _ := libraryServer(t, nil)
	for want, req := range map[string]map[string]any{
		"does not appear":   {"path": "lending.md", "anchor_text": "Made up.", "insertion": "x"},
		"no page":           {"path": "gone.md", "anchor_text": "x", "insertion": "x"},
		"no text to add":    {"path": "lending.md", "anchor_text": "Books go out for 3 weeks."},
		"unknown operation": {"path": "lending.md", "operation": "delete", "anchor_text": "Books go out for 3 weeks.", "insertion": "x"},
		"identical":         {"path": "lending.md", "operation": "replace", "anchor_text": "Books go out for 3 weeks.", "replacement": "Books go out for 3 weeks."},
		"whole line":        {"path": "lending.md", "operation": "replace", "anchor_text": "Books go", "replacement": "x"},
	} {
		refusedTool(t, s, asAna(), "wiki.apply_addition", req, want)
	}
	refusedTool(t, s, context.Background(), "wiki.apply_addition", map[string]any{"path": "lending.md", "anchor_text": "Books go out for 3 weeks.", "insertion": "x"}, "sign in")
	if len(r.drafts) != 0 {
		t.Errorf("refusals left drafts: %v", r.drafts)
	}
	// Suggestions that cannot be stored leave no draft either.
	r.metaWriteErr = errors.New("down")
	refusedTool(t, s, asAna(), "wiki.apply_addition", map[string]any{"path": "lending.md", "anchor_text": "Books go out for 3 weeks.", "insertion": "x"}, "down")
	if len(r.drafts) != 0 {
		t.Errorf("a failure left a draft: %v", r.drafts)
	}
}

func TestApplyAdditions(t *testing.T) {
	s, r, _ := libraryServer(t, nil)
	line := "Books go out for 3 weeks."
	got := tool[applied](t, s, asAna(), "wiki.apply_additions", map[string]any{"draft_name": "Meeting", "additions": []any{
		map[string]any{"path": "lending.md", "anchor_text": line, "operation": "replace", "replacement": "Books go out for 4 weeks."},
		map[string]any{"path": "hours.md", "anchor_text": "Open from 9 until 17. Ask for Quillfeather.", "insertion": "Closed in May."},
		map[string]any{"path": "/lending/", "anchor_text": line, "operation": "replace", "replacement": "Books go out for 5 weeks."},
		map[string]any{"path": "lending.md", "anchor_text": line, "operation": "replace", "replacement": "Books and maps go out for 3 weeks."},
		map[string]any{"path": "lending.md", "anchor_text": "Gone.", "insertion": "x"},
		map[string]any{"path": "lending.md", "anchor_text": "| Film | 1 |", "insertion": "| Map | 2 |"},
	}})
	if got.DraftName != "Meeting" || len(got.Pages) != 2 || got.Pages[0].Status != additionEdited || got.Pages[1].Status != additionSuggested {
		t.Errorf("answer = %+v", got)
	}
	if len(got.Merged) != 1 || len(got.Merged[0].Additions) != 2 || got.Merged[0].Additions[1] != 3 {
		t.Errorf("merged = %+v", got.Merged)
	}
	if len(got.Rejected) != 2 || got.Rejected[0].Index != 2 || got.Rejected[0].With == nil || *got.Rejected[0].With != 0 || got.Rejected[1].Index != 4 || got.Rejected[1].With != nil {
		t.Errorf("rejected = %+v", got.Rejected)
	}
	text, rev := accepted(t, s, r, got.Draft, "lending.md")
	if !strings.Contains(text, "Books and maps go out for 4 weeks.") || !strings.Contains(text, "Map") {
		t.Errorf("accepted, the page is\n%s", text)
	}
	if len(rev.Comments) != 2 || !strings.Contains(rev.Comments[0].Text+rev.Comments[1].Text, "Change 2 of 2") {
		t.Errorf("comments = %+v", rev.Comments)
	}
	refusedTool(t, s, asAna(), "wiki.apply_additions", map[string]any{}, "nothing to add")
	refusedTool(t, s, asAna(), "wiki.apply_additions", map[string]any{"additions": make([]map[string]any, maxAdditions+1)}, "at most 20")
}

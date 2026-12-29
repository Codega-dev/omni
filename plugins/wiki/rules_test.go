package main

import (
	"strings"
	"testing"
)

func TestCheckText(t *testing.T) {
	type verdict struct {
		Compliant  bool
		Summary    string
		Violations []violation
		Rules      string
	}
	rules := "Never say that a book is free.\n" + strings.Repeat("Name the branch when you give its hours. ", 8)
	files := map[string]string{"writing/rules.md": page("Rules", rules), "moved.md": page("Rules", "This page has moved.")}
	const broken = `{"rule":"No free books","excerpt":"free books","why":"They are lent.","suggestion":"books to borrow"}`
	check := func(t *testing.T, m *scriptedModel) (*server, verdict) {
		t.Helper()
		s, _ := wtServer(t, files)
		s.rulesPage, s.model = "writing/rules.md", m
		return s, tool[verdict](t, s, editorCtx(), checkTextTool, map[string]any{"text": " We have free books. "})
	}

	m := scripted("Sure:", `{"compliant":false,"summary":"One.","violations":[`+broken+`]}`)
	s, v := check(t, m)
	if v.Compliant || v.Summary != "One." || len(v.Violations) != 1 || v.Violations[0].Suggestion != "books to borrow" || v.Rules != "/writing/rules" {
		t.Errorf("verdict = %+v", v)
	}
	if p := m.prompts[0]; !strings.Contains(p, "Never say that a book is free.") || !strings.Contains(p, "\nWe have free books.\n") || strings.Contains(p, "title: Rules") {
		t.Errorf("the model was asked\n%s", p)
	}
	if _, v := check(t, scripted(`{"compliant":true,"summary":"Fine."}`)); !v.Compliant || v.Violations == nil {
		t.Errorf("a text that keeps to the rules: %+v", v)
	}
	// A model that says both is not believed when it says yes.
	if _, v := check(t, scripted(`{"compliant":true,"violations":[`+broken+`]}`)); v.Compliant || len(v.Violations) != 1 {
		t.Errorf("yes, with a violation: %+v", v)
	}

	// Without the rules, or without a verdict, nothing passes.
	req := map[string]any{"text": "We have free books."}
	s.model = scripted(`{"summary":"Hm."}`)
	refusedTool(t, s, editorCtx(), checkTextTool, req, "not checked")
	s.model = scripted(`{"compliant":true}`)
	refusedTool(t, s, asAna(), checkTextTool, req, "sign in")
	refusedTool(t, s, editorCtx(), checkTextTool, map[string]any{"text": strings.Repeat("é", maxCheckText+1)}, "too long")
	refusedTool(t, s, editorCtx(), checkTextTool, map[string]any{"text": " "}, "text is required")
	for page, want := range map[string]string{"": "WIKI_RULES_PAGE", "gone.md": "does not exist", "moved.md": "not checked"} {
		s.rulesPage = page
		refusedTool(t, s, editorCtx(), checkTextTool, req, want)
	}
}

func TestRulesPageSetting(t *testing.T) {
	if cfg, reason := loadWikiConfigFrom(map[string]string{"WIKI_RULES_PAGE": "/writing/rules.md"}); reason != "" || cfg.RulesPage != "writing/rules.md" {
		t.Errorf("%q, %s", cfg.RulesPage, reason)
	}
	if _, reason := loadWikiConfigFrom(map[string]string{"WIKI_RULES_PAGE": "writing/rules"}); !strings.Contains(reason, "WIKI_RULES_PAGE") {
		t.Errorf("a path that is no page: %q", reason)
	}
}

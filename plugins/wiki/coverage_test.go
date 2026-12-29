package main

import (
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/coverage"
)

func TestCheckCoverage(t *testing.T) {
	m := scripted(
		`{"claims":[{"claim":"Books go out for 3 weeks","status":"missing","missingFact":"Books go out for 3 weeks."}],"verdict":"missing","rationale":"None."}`,
		`{"facts":[{"id":1,"status":"stated","quote":"Books go out for 3 weeks."}]}`)
	s, r, fake := libraryServer(t, m, "hours", "old/hours")
	got := tool[coverage.Result](t, s, editorCtx(), "wiki.check_coverage", map[string]any{"question": "How long do books go out?", "answer": "3 weeks.", "exclude_prefixes": []string{"old/"}})
	// The search did not bring up the page; the words of the fact did.
	if got.Verdict != coverage.Covered || len(got.Evidence) != 1 || got.Evidence[0].Path != "lending.md" || got.Evidence[0].Link != "/lending" {
		t.Errorf("result = %+v", got)
	}
	if strings.Contains(strings.Join(m.prompts, ""), "Old hours") {
		t.Error("the model was shown an excluded page")
	}
	for _, req := range fake.reqs {
		if req.authorization != "Bearer caller-tok" {
			t.Errorf("a search ran as %q", req.authorization)
		}
	}
	if r.commitCalls != 0 {
		t.Error("a check wrote something")
	}
	refusedTool(t, s, editorCtx(), "wiki.check_coverage", map[string]any{"question": "x"}, "required")
	refusedTool(t, s, asAna(), "wiki.check_coverage", map[string]any{"question": "x", "answer": "y"}, "sign in")
}

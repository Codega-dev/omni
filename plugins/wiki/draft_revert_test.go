package main

import (
	"strings"
	"testing"
)

func (g *gitRig) revert(t *testing.T, paths ...string) revertOutcome {
	t.Helper()
	var out revertOutcome
	if err := call(as(cam), g.s.draftRevert, map[string]any{"draft": "sop", "paths": paths}, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestE2E_Revert proves a changed, a deleted and an added file go back to what was
// published when the draft began, are then no changes of the draft, and keep their
// comments; and that nothing else of the draft is touched.
func TestE2E_Revert(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, plainFiles())
	files := plainFiles()
	g.draft(t, map[string]string{
		"home.md": page("Home", "Kept."),
		"plan.md": with(files["plan.md"], "One.", "One, drafted."), "new.md": page("New", ""), "old.md": page("Old", "Changed."),
	})
	g.mustWriteReview(t, "old.md", "c1")
	var del manyOut
	if err := call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "Delete", "deletes": []any{map[string]any{"path": "old.md"}}}, &del); err != nil || del.Status != statusSaved {
		t.Fatalf("delete: %+v, %v", del, err)
	}
	// What is published meanwhile is not what the draft goes back to.
	g.push(t, "Publish", map[string]string{"plan.md": with(files["plan.md"], "Two.", "Two, published.")})
	g.pull(t)

	out := g.revert(t, "plan.md", "old.md", "new.md")
	if out.Status != statusReverted || out.Head != g.run(t, g.origin, "rev-parse", sopBranch) {
		t.Fatalf("revert = %+v", out)
	}
	for _, p := range []string{"plan.md", "old.md", "new.md"} {
		if got := g.show(sopBranch, p); got != files[p] {
			t.Errorf("%s is %q", p, got)
		}
	}
	ch, err := g.s.changes(as(cam), "sop")
	if err != nil || len(ch.Files) != 1 || ch.Files[0].Path != "home.md" {
		t.Errorf("the draft still changes %+v, %v", ch.Files, err)
	}
	if r := g.review(t, "old.md"); len(r.Comments) != 1 || r.Comments[0].ID != "c1" {
		t.Errorf("the restored page has %+v", r)
	}
	var again revertOutcome
	if err := call(as(cam), g.s.draftRevert, map[string]any{"draft": "sop", "paths": []string{"plan.md"}}, &again); err == nil || !strings.Contains(err.Error(), "does not change plan.md") {
		t.Errorf("again = %+v, %v", again, err)
	}
	if err := call(as(cam), g.s.draftRevert, map[string]any{"draft": "sop", "paths": []string{"home.md"}, "head": "0123"}, &again); err != nil || again.Status != statusMoved {
		t.Errorf("at another head = %+v, %v", again, err)
	}
}

// mustWriteReview puts one comment on a page of the draft.
func (g *gitRig) mustWriteReview(t *testing.T, path, id string) {
	t.Helper()
	var st reviewState
	if err := call(as(cam), g.s.reviewWrite, map[string]any{"draft": "sop", "path": path, "review": comments(jComment(id, "Hm"))}, &st); err != nil {
		t.Fatal(err)
	}
}

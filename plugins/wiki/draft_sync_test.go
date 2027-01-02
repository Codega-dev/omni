package main

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/merge"
	"example.com/omni-plugin-wiki/internal/review"
	"github.com/ricochet2200/glimmer/editors"
)

// sync calls wiki.draft.sync as Cam.
func (g *gitRig) sync(t *testing.T, extra map[string]any) syncOutcome {
	t.Helper()
	out, err := g.trySync(extra)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *gitRig) trySync(extra map[string]any) (syncOutcome, error) {
	req := map[string]any{"draft": "sop"}
	for k, v := range extra {
		req[k] = v
	}
	var out syncOutcome
	err := call(as(cam), g.s.draftSync, req, &out)
	return out, err
}

// review is a page's stored review in the draft.
func (g *gitRig) review(t *testing.T, path string) editors.Review {
	t.Helper()
	var st reviewState
	if err := call(as(cam), g.s.reviewRead, map[string]any{"draft": "sop", "path": path}, &st); err != nil {
		t.Fatal(err)
	}
	r, err := review.Parse(st.Review)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func plainFiles() map[string]string {
	return map[string]string{
		"home.md":     page("Home", ""),
		"plan.md":     "---\ntitle: Plan\nowner: x@example.com\n---\n\nOne.\n\nTwo.\n\nThree.\n",
		"old.md":      page("Old", "Text."),
		"notes/a.csv": "a,b\n",
	}
}

func with(s string, pairs ...string) string { return strings.NewReplacer(pairs...).Replace(s) }

// TestE2E_SyncClean proves a sync brings what was published into the draft as a
// merge, changes nothing published, and has nothing to do the second time.
func TestE2E_SyncClean(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, plainFiles())
	plan := plainFiles()["plan.md"]
	g.draft(t, map[string]string{"plan.md": with(plan, "One.", "One, drafted.")})
	g.push(t, "Publish", map[string]string{"plan.md": with(plan, "Three.", "Three, published."), "new.md": page("New", "")})
	g.pull(t)
	main := g.main(t)
	out := g.sync(t, nil)
	if out.Status != statusSynced || len(out.Suggestions) > 0 || out.Head != g.run(t, g.origin, "rev-parse", sopBranch) || out.Trunk != main {
		t.Fatalf("sync = %+v", out)
	}
	if got, want := g.show(sopBranch, "plan.md"), with(plan, "One.", "One, drafted.", "Three.", "Three, published."); got != want {
		t.Errorf("the draft has %q", got)
	}
	if g.show(sopBranch, "new.md") == "" || g.main(t) != main {
		t.Error("the new page did not arrive, or main moved")
	}
	if out = g.sync(t, nil); out.Status != statusUpToDate {
		t.Errorf("again = %+v", out)
	}
	g.mustPublish(t, nil)
}

// TestE2E_SyncClash follows a clash all the way: the publish that conflicts, the
// sync that turns it into a suggestion, the publish and the sync that wait for
// it, and the publish once it is settled.
func TestE2E_SyncClash(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, plainFiles())
	plan := plainFiles()["plan.md"]
	drafted := with(plan, "Two.", "Two, drafted.")
	g.draft(t, map[string]string{"plan.md": drafted})
	g.push(t, "Publish", map[string]string{"plan.md": with(plan, "Two.", "Two, published.", "owner: x", "owner: y")})
	if out, err := g.publish(nil); err != nil || out.Status != statusConflict || len(out.Files) != 1 {
		t.Fatalf("publish = %+v, %v", out, err)
	}
	out := g.sync(t, nil)
	if out.Status != statusSynced || len(out.Suggestions) != 1 || out.Suggestions[0].Path != "plan.md" || out.Suggestions[0].Published == 0 {
		t.Fatalf("sync = %+v", out)
	}
	if got, want := g.show(sopBranch, "plan.md"), with(drafted, "owner: x", "owner: y"); got != want {
		t.Errorf("the draft has %q, want its own text and the published owner", got)
	}
	r := g.review(t, "plan.md")
	said := ""
	for _, s := range r.Suggestions {
		if s.By != publishedBy {
			t.Errorf("suggestion by %q", s.By)
		}
		said += s.Text
	}
	if !strings.Contains(said, "published") {
		t.Errorf("suggested %+v", r.Suggestions)
	}
	if out, err := g.publish(nil); err != nil || out.Status != statusUnresolved {
		t.Fatalf("publish with it undecided = %+v, %v", out, err)
	}
	g.push(t, "Again", map[string]string{"home.md": page("Home", "More.")})
	g.pull(t)
	if out = g.sync(t, nil); out.Status != statusUnresolved || len(out.Suggestions) != 1 {
		t.Fatalf("sync with it undecided = %+v", out)
	}
	gone := map[string]int64{}
	for _, s := range r.Suggestions {
		gone[s.ID] = 1
	}
	raw, _ := json.Marshal(editors.Review{Removed: gone})
	if err := call(as(cam), g.s.reviewWrite, map[string]any{"draft": "sop", "path": "plan.md", "review": json.RawMessage(raw)}, nil); err != nil {
		t.Fatal(err)
	}
	if out = g.sync(t, nil); out.Status != statusSynced {
		t.Fatalf("sync once settled = %+v", out)
	}
	g.mustPublish(t, nil)
	if got := g.show("main", "plan.md"); !strings.Contains(got, "Two, drafted.") || !strings.Contains(got, "owner: y") {
		t.Errorf("published %q", got)
	}
}

// TestE2E_SyncChoices proves nothing is written until every choice is made, that
// choices about other text are not used, and that each is carried out.
func TestE2E_SyncChoices(t *testing.T) {
	t.Parallel()
	for _, side := range []merge.Side{merge.Draft, merge.Published} {
		t.Run(string(side), func(t *testing.T) {
			t.Parallel()
			g := newGitRig(t, plainFiles())
			plan := plainFiles()["plan.md"]
			g.draft(t, map[string]string{"plan.md": with(plan, "title: Plan", "title: Drafted")})
			g.remove(t, nil, "old.md")
			g.push(t, "Publish", map[string]string{"plan.md": with(plan, "title: Plan", "title: Published"), "old.md": page("Old", "Text, published.")})
			g.pull(t)
			before := g.run(t, g.origin, "rev-parse", sopBranch)
			out := g.sync(t, nil)
			if out.Status != statusConflict || len(out.Choices) != 2 {
				t.Fatalf("sync = %+v", out)
			}
			old, title := out.Choices[0], out.Choices[1]
			if old.Path != "old.md" || old.Kind != merge.File || old.DraftVersion != "" || old.PublishedVersion == "" ||
				title.Path != "plan.md" || title.Kind != merge.Setting || title.Key != "title" || title.Draft != "title: Drafted\n" || title.Published != "title: Published\n" {
				t.Fatalf("choices %+v", out.Choices)
			}
			some := []map[string]any{{"path": "plan.md", "kind": "setting", "key": "title", "take": side}}
			if got := g.sync(t, map[string]any{"head": out.Head, "trunk": out.Trunk, "choices": some}); got.Status != statusConflict || len(got.Choices) != 1 || got.Choices[0].Path != "old.md" {
				t.Fatalf("with one choice = %+v", got)
			}
			all := append(some, map[string]any{"path": "old.md", "kind": "file", "take": side})
			if got := g.sync(t, map[string]any{"head": out.Head, "trunk": out.Head, "choices": all}); got.Status != statusConflict || len(got.Choices) != 2 {
				t.Fatalf("choices about another commit = %+v", got)
			}
			if g.run(t, g.origin, "rev-parse", sopBranch) != before {
				t.Fatal("something was written")
			}
			if got := g.sync(t, map[string]any{"head": out.Head, "trunk": out.Trunk, "choices": all}); got.Status != statusSynced {
				t.Fatalf("with both = %+v", got)
			}
			gotTitle, gotOld := g.show(sopBranch, "plan.md"), g.show(sopBranch, "old.md")
			if side == merge.Draft && (!strings.Contains(gotTitle, "title: Drafted") || gotOld != "") ||
				side == merge.Published && (!strings.Contains(gotTitle, "title: Published") || !strings.Contains(gotOld, "published")) {
				t.Errorf("took %s: %q, %q", side, gotTitle, gotOld)
			}
			if side == merge.Draft {
				g.mustPublish(t, nil)
			}
		})
	}
}

// TestE2E_SyncStops proves that a merge that was not made leaves no suggestions
// behind, and that one whose answer was lost keeps them.
func TestE2E_SyncStops(t *testing.T) {
	t.Parallel()
	for _, made := range []bool{false, true} {
		g := newGitRig(t, plainFiles())
		plan := plainFiles()["plan.md"]
		g.draft(t, map[string]string{"plan.md": with(plan, "Two.", "Two, drafted.")})
		g.push(t, "Publish", map[string]string{"plan.md": with(plan, "Two.", "Two, published.")})
		g.pull(t)
		g.failOnce("git.commit", 2, made) // the first finds the conflict
		out, err := g.trySync(nil)
		g.onFail(nil)
		if n := len(g.review(t, "plan.md").Suggestions); made && (err != nil || out.Status != statusSynced || n == 0) || !made && (err == nil || n > 0) {
			t.Errorf("made %v: %+v, %v, %d suggestions", made, out, err, n)
		}
	}
}

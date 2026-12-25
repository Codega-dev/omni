package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

const sopDetails = "garnish-draft-meta/sop"

// TestE2E_Review follows reviews through the real git plugin: several people
// writing at once from two wiki processes, what is stored where, a save with a
// pending suggestion, and a publish refused and then allowed.
func TestE2E_Review(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, map[string]string{"home.md": page("Home", "Hi."), "guides/ü a.md": page("A", "Keep it."), "old.md": page("Old", "")})
	const path = "guides/ü a.md"
	text := page("A", "Keep it cold.")
	g.draft(t, map[string]string{path: text})
	head := g.run(t, g.origin, "rev-parse", sopBranch)

	// Everyone at once: a comment and a suggestion each on one page, while others
	// comment on another page and on the draft.
	two := &server{src: g.git, gitAt: g.s.gitAt}
	two.signs.people = g.people
	var wg sync.WaitGroup
	do := func(who plugin.Identity, fn plugin.HandleFunc, req map[string]any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req["draft"] = "sop"
			if err := call(as(who), fn, req, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	for i, who := range []plugin.Identity{ana, ben} {
		s := []*server{g.s, two}[i]
		do(who, s.reviewWrite, map[string]any{"path": path, "review": json.RawMessage(fmt.Sprintf(`{"v":1,"comments":[%s],"suggestions":[%s]}`,
			jComment(fmt.Sprintf("c%d", i), "Hm"), jInsert(fmt.Sprintf("s%d", i), "very ", who.UserID)))})
		do(who, s.reviewComment, map[string]any{"path": "home.md", "review": comments(jComment(fmt.Sprintf("h%d", i), "Hm"))})
		do(who, s.draftComment, map[string]any{"comment": "Look"})
	}
	wg.Wait()
	read := func(p string) revOut {
		t.Helper()
		var out revOut
		if err := call(as(cam), g.s.reviewRead, map[string]any{"draft": "sop", "path": p}, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := read(path)
	if got.ids() != "c0 c1 s0 s1" || read("home.md").ids() != "h0 h1" {
		t.Fatalf("kept %s and %s", got.ids(), read("home.md").ids())
	}
	for _, c := range got.Review.Comments {
		if want := map[string]string{"c0": anaID, "c1": benID}[c.ID]; c.Author != want {
			t.Errorf("%s is by %s", c.ID, c.Author)
		}
	}
	if g.show(sopDetails, "review/"+path+".json") == "" || g.run(t, g.origin, "rev-parse", sopDetails+":review/"+path+".json") != got.Version {
		t.Error("the version is not the stored file's blob id")
	}
	if n := strings.Count(g.show(sopDetails, commentsFile), "\n"); n != 2 {
		t.Errorf("%d draft comments", n)
	}
	if by := g.run(t, g.origin, "log", "--format=%ae", sopDetails); !strings.Contains(by, "ana@example.com") || !strings.Contains(by, "ben@example.com") {
		t.Errorf("the details commits are by %s", by)
	}

	// A save of the same text with one more suggestion: no new version of the
	// page, and the version read before says what Cam did not touch.
	var saved saveOut
	if err := call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "Suggest", "files": []any{file(path, text, map[string]any{
		"base_version": ver(text), "review": suggests(jInsert("s2", "ice ", camID)), "review_version": got.Version})}}, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Versions[path] != ver(text) || saved.Reviews[path].ids() != "c0 c1 s0 s1 s2" || g.run(t, g.origin, "rev-parse", sopBranch) != head {
		t.Errorf("save: %+v", saved)
	}

	// Nothing that looks at the draft's pages sees a review.
	for name, fn := range map[string]plugin.HandleFunc{"draft.pages": g.s.draftPages, "validate": g.s.validate, "signatures.state": g.s.signaturesState, "tree": g.s.tree} {
		var out json.RawMessage
		if err := call(as(cam), fn, map[string]any{"draft": "sop", "scope": "draft"}, &out); err != nil || strings.Contains(string(out), "review") {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	if ch, err := g.git.Changes(context.Background(), "sop"); err != nil || len(ch.Files) != 1 || ch.Files[0].Path != path {
		t.Errorf("changes: %+v %v", ch, err)
	}
	if rows := listDrafts(t, g.s, as(cam), nil); len(rows) != 1 || rows[0].Review == nil || *rows[0].Review != (rowReview{CommentsOpen: 4, Suggestions: 3}) {
		t.Errorf("rows: %+v", rows)
	}

	// Moving a page and deleting another take their reviews along, in one commit.
	if err := call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "Move", "files": []any{file("moved.md", text, map[string]any{"base_version": "", "moved_from": path})},
		"deletes": []any{map[string]any{"path": path}, map[string]any{"path": "old.md"}}}, &saved); err != nil || saved.Reviews["moved.md"].ids() != "c0 c1 s0 s1 s2" {
		t.Fatalf("move: %v %+v", err, saved)
	}

	main := g.main(t)
	out, err := g.publish(nil)
	if err != nil || out.Status != statusUnresolved || len(out.Suggestions) != 1 || out.Suggestions[0] != (pendingPage{Path: "moved.md", Count: 3}) || g.main(t) != main {
		t.Fatalf("publish: %+v %v", out, err)
	}
	if err := call(as(cam), g.s.reviewWrite, map[string]any{"draft": "sop", "path": "moved.md", "review": removes("s0", "s1", "s2")}, nil); err != nil {
		t.Fatal(err)
	}
	g.mustPublish(t, nil)
	if files := g.run(t, g.origin, "ls-tree", "-r", "--name-only", "main"); files != "home.md\nmoved.md" {
		t.Errorf("main has %s", files)
	}
	g.wantGone(t)
}

// TestE2E_KeptDraftKeepsReviews: a publish that keeps the draft leaves its
// details, reviews included, and brings none of them to main.
func TestE2E_KeptDraftKeepsReviews(t *testing.T) {
	t.Parallel()
	g := newGitRig(t, map[string]string{"home.md": page("Home", "Hi.")})
	g.draft(t, map[string]string{"home.md": page("Home", "Hello.")})
	if err := call(as(ana), g.s.reviewComment, map[string]any{"draft": "sop", "path": "home.md", "review": comments(jComment("c1", "Hm"))}, nil); err != nil {
		t.Fatal(err)
	}
	ch, err := g.git.Changes(context.Background(), "sop")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := g.git.Publish(as(cam), backend.PublishRequest{Draft: "sop", ExpectHead: ch.Head, KeepDraft: true}); err != nil || res.Status != backend.PublishPublished {
		t.Fatalf("publish: %+v %v", res, err)
	}
	var out revOut
	if err := call(as(cam), g.s.reviewRead, map[string]any{"draft": "sop", "path": "home.md"}, &out); err != nil || out.ids() != "c1" {
		t.Errorf("after the publish: %v %s", err, out.ids())
	}
	if files := g.run(t, g.origin, "ls-tree", "-r", "--name-only", "main"); files != "home.md" {
		t.Errorf("main has %s", files)
	}
}

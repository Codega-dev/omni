package gitrepo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// reopen opens a second Repo on the same origin in an empty directory: a fresh
// clone, as after losing the plugin's disk.
func reopen(t *testing.T, origin string) *Repo {
	t.Helper()
	r, err := Open(Config{URL: "file://" + origin, Dir: filepath.Join(t.TempDir(), "fresh")})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// localCommit commits a file straight into a draft's worktree without
// pushing, as a plugin whose push failed would have left it.
func localCommit(t *testing.T, r *Repo, id, file, body string) string {
	t.Helper()
	dir := filepath.Join(r.worktreeRoot, id)
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(dir, "add", file); err != nil {
		t.Fatal(err)
	}
	if _, err := runAuthored(dir, "ana", "ana@example.com", "commit", "-q", "-m", "local "+file); err != nil {
		t.Fatal(err)
	}
	return draftHead(t, r, id)
}

// TestRestore_FreshCloneBringsBackDraftsAndDetails proves an empty directory
// opened on an origin with two drafts gets both worktrees (with their content)
// and both details branches, and that restoring again changes nothing.
func TestRestore_FreshCloneBringsBackDraftsAndDetails(t *testing.T) {
	r1, origin := commitFixture(t)
	a := mustDraft(t, r1, "notes.md", "one\n", "Add notes")
	b := mustDraft(t, r1, "guides/new.md", "two\n", "Add new guide")
	if _, err := r1.WriteMeta(a, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("c1\n")}}, "bob", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	st1, _ := r1.ReadMeta(a)

	r2 := reopen(t, origin)
	for id, file := range map[string]string{a: "notes.md", b: "guides/new.md"} {
		if _, err := os.Stat(filepath.Join(r2.worktreeRoot, id)); err != nil {
			t.Fatalf("draft %s has no worktree: %v", id, err)
		}
		if got, err := r2.Read(id, file); err != nil || len(got) == 0 {
			t.Errorf("draft %s: read %s = %q %v", id, file, got, err)
		}
		if draftHead(t, r2, id) != originRef(t, origin, "garnish-draft/"+id) {
			t.Errorf("draft %s is not at origin's head", id)
		}
		draftClean(t, r2, id)
	}
	st2, err := r2.ReadMeta(a)
	if err != nil || st2.Version != st1.Version || string(st2.Files["comments.jsonl"]) != "c1\n" {
		t.Errorf("details of %s = %+v %v, want version %s", a, st2, err, st1.Version)
	}
	if got := readDraftJSON(t, r2, b); got.Creator != "ana@example.com" {
		t.Errorf("restored creator = %q", got.Creator)
	}
	// A restored draft is a working draft: commit to it and push.
	if res, err := r2.Commit(CommitRequest{Worktree: a, Message: "More", Ops: []CommitOp{{Op: OpWrite, Path: "more.md", Content: []byte("m\n")}}}); err != nil || res.Status != StatusCommitted {
		t.Errorf("commit to a restored draft = %+v %v", res, err)
	}

	// Idempotent: nothing moves on a second run, or a reopen of the same dir.
	snapshot := func() string {
		d, err := r2.Drafts()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(d)
		return string(b)
	}
	before := snapshot()
	if err := r2.Restore(); err != nil {
		t.Fatal(err)
	}
	if err := r2.Restore(); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Errorf("restore changed state:\nbefore %s\nafter  %s", before, after)
	}
	r3, err := Open(Config{URL: "file://" + origin, Dir: filepath.Dir(r2.mainDir)})
	if err != nil {
		t.Fatal(err)
	}
	if wts, _ := r3.Worktrees(); len(wts) != 2 {
		t.Errorf("worktrees after reopen = %v", wts)
	}
	// Details never get a worktree.
	if _, err := os.Stat(filepath.Join(r2.worktreeRoot, "garnish-draft-meta")); err == nil {
		t.Error("a details worktree was created")
	}
}

// TestRestore_AheadIsPushedNotReset proves a draft and a details branch that
// are ahead of origin are pushed on Restore, never reset to origin.
func TestRestore_AheadIsPushedNotReset(t *testing.T) {
	r1, origin := commitFixture(t)
	id := mustDraft(t, r1, "notes.md", "one\n", "Add notes")
	r2 := reopen(t, origin)

	head := localCommit(t, r2, id, "extra.md", "extra\n")
	st, _ := r2.ReadMeta(id)
	ahead, err := r2.writeMetaLocked(id, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("offline\n")}}, "a", "a@x", false)
	if err != nil {
		t.Fatal(err)
	}
	if ahead.Version == st.Version || originRef(t, origin, metaRef(id)) != st.Version {
		t.Fatal("setup: details not ahead")
	}
	infos, _ := r2.Drafts()
	if len(infos) != 1 || infos[0].Pushed || infos[0].Ahead != 2 {
		t.Errorf("list before restore = %+v, want unpushed with 2 own commits", infos)
	}

	if err := r2.Restore(); err != nil {
		t.Fatal(err)
	}
	if draftHead(t, r2, id) != head || originRef(t, origin, "garnish-draft/"+id) != head {
		t.Errorf("draft not pushed or was reset: local %s origin %s want %s", draftHead(t, r2, id), originRef(t, origin, "garnish-draft/"+id), head)
	}
	if localRef(t, r2, metaRef(id)) != ahead.Version || originRef(t, origin, metaRef(id)) != ahead.Version {
		t.Error("details not pushed or were reset")
	}
	if infos, _ = r2.Drafts(); !infos[0].Pushed {
		t.Errorf("list after restore = %+v, want pushed", infos)
	}
}

// TestRestore_BehindFastForwards proves a draft and a details branch that
// origin has advanced (another clone's work) are fast-forwarded, worktree
// included, and that an origin-less local draft is kept.
func TestRestore_BehindFastForwards(t *testing.T) {
	r1, origin := commitFixture(t)
	id := mustDraft(t, r1, "notes.md", "one\n", "Add notes")
	r2 := reopen(t, origin)
	lonely := mustDraft(t, r2, "lonely.md", "l\n", "Lonely draft")

	if _, err := r1.Commit(CommitRequest{Worktree: id, Message: "Advance", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "advance.md", Content: []byte("adv\n")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r1.WriteMeta(id, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("later\n")}}, "a", "a@x"); err != nil {
		t.Fatal(err)
	}
	gone := originRef(t, origin, "garnish-draft/"+lonely)
	gitOut(t, origin, "update-ref", "-d", "refs/heads/garnish-draft/"+lonely)
	gitOut(t, origin, "update-ref", "-d", "refs/heads/"+metaRef(lonely))

	if err := r2.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, err := r2.Read(id, "advance.md"); err != nil || string(got) != "adv\n" {
		t.Errorf("worktree not fast-forwarded: %q %v", got, err)
	}
	st, _ := r2.ReadMeta(id)
	if string(st.Files["comments.jsonl"]) != "later\n" {
		t.Errorf("details not fast-forwarded: %q", st.Files)
	}
	if draftHead(t, r2, lonely) != gone || localRef(t, r2, metaRef(lonely)) == "" {
		t.Error("a local draft whose origin branch is gone was not kept")
	}
	if originRef(t, origin, "garnish-draft/"+lonely) != "" {
		t.Error("restore resurrected a draft that origin dropped")
	}
}

// TestDrafts_ListContents proves git.drafts.list's rows: ids sorted, head,
// committer date, own commit count, pushed, details version and the details
// themselves, and that a draft with no details lists without them.
func TestDrafts_ListContents(t *testing.T) {
	r, _ := commitFixture(t)
	b := mustDraft(t, r, "b.md", "b\n", "Beta page")
	a := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	if _, err := r.Commit(CommitRequest{Worktree: a, Message: "Second", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "a2.md", Content: []byte("a2\n")}}}); err != nil {
		t.Fatal(err)
	}
	bare, err := r.CreateWorktree("", "bare")
	if err != nil {
		t.Fatal(err)
	}

	got, err := r.Drafts()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range got {
		ids = append(ids, d.ID)
	}
	if strings.Join(ids, ",") != a+","+b+","+bare.ID {
		t.Fatalf("ids = %v, want %s, %s, %s", ids, a, b, bare.ID)
	}
	da, db, dbare := got[0], got[1], got[2]
	if da.Branch != "garnish-draft/"+a || da.Head != draftHead(t, r, a) || da.Ahead != 2 || !da.Pushed || da.Updated == "" {
		t.Errorf("row a = %+v", da)
	}
	if db.Ahead != 1 || !db.Pushed {
		t.Errorf("row b = %+v", db)
	}
	st, _ := r.ReadMeta(a)
	if da.MetaVersion != st.Version {
		t.Errorf("meta_version = %q want %q", da.MetaVersion, st.Version)
	}
	var d draftDetails
	if err := json.Unmarshal(da.Details, &d); err != nil || d.Creator != "ana@example.com" || d.Name != "Alpha page" || d.Assignee != "" {
		t.Errorf("details = %s (%v)", da.Details, err)
	}
	if dbare.MetaVersion != "" || dbare.Details != nil || dbare.Ahead != 0 {
		t.Errorf("bare row = %+v", dbare)
	}
}

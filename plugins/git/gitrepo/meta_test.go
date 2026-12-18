package gitrepo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// metaRef is a draft's details branch name.
func metaRef(id string) string { return "garnish-draft-meta/" + id }

// localRef returns a local branch's commit, "" when absent.
func localRef(t *testing.T, r *Repo, branch string) string {
	t.Helper()
	out, err := run(r.mainDir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// readDraftJSON decodes a draft's draft.json.
func readDraftJSON(t *testing.T, r *Repo, id string) draftDetails {
	t.Helper()
	st, err := r.ReadMeta(id)
	if err != nil {
		t.Fatal(err)
	}
	var d draftDetails
	if err := json.Unmarshal(st.Files["draft.json"], &d); err != nil {
		t.Fatalf("draft.json %q: %v", st.Files["draft.json"], err)
	}
	return d
}

// TestMeta_CreationRecordsTheCreator proves a draft made by Commit gets its
// first details record (creator, created time, name, no assignee) on the
// details branch, pushed with the draft in one push, and that caller meta ops
// are added to it.
func TestMeta_CreationRecordsTheCreator(t *testing.T) {
	r, origin := commitFixture(t)
	before := time.Now().UTC().Add(-time.Minute)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	if n := pushCount(t, origin); n != 1 {
		t.Errorf("a new draft took %d pushes, want 1 (draft and details together)", n)
	}

	d := readDraftJSON(t, r, id)
	created, err := time.Parse(time.RFC3339, d.Created)
	if err != nil || created.Before(before) {
		t.Errorf("created = %q (%v)", d.Created, err)
	}
	if d.Schema != 1 || d.ID != id || d.Creator != "ana@example.com" || d.Assignee != "" || d.Name != "Add notes" {
		t.Errorf("draft.json = %+v", d)
	}
	st, _ := r.ReadMeta(id)
	if st.Version == "" || originRef(t, origin, metaRef(id)) != st.Version {
		t.Errorf("details %q not on origin (%q)", st.Version, originRef(t, origin, metaRef(id)))
	}

	// Caller ops ride along; a caller draft.json replaces the default.
	res, err := r.Commit(CommitRequest{
		Message: "Add more", AuthorEmail: "bob@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "more.md", Content: []byte("m\n")}},
		Meta: []MetaOp{
			{Op: MetaPut, Name: "draft.json", Content: []byte(`{"schema":1,"creator":"custom"}`)},
			{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("{\"text\":\"hi\"}\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, _ = r.ReadMeta(res.Worktree)
	if string(st.Files["draft.json"]) != `{"schema":1,"creator":"custom"}` || string(st.Files["comments.jsonl"]) != "{\"text\":\"hi\"}\n" {
		t.Errorf("details = %q", st.Files)
	}

	// Meta on an existing draft is refused and writes nothing.
	if _, err := r.Commit(CommitRequest{
		Worktree: id, Message: "Again",
		Ops:  []CommitOp{{Op: OpWrite, Path: "x.md", Content: []byte("x\n")}},
		Meta: []MetaOp{{Op: MetaPut, Name: "a", Content: nil}},
	}); err == nil {
		t.Error("meta on an existing draft succeeded")
	}
}

// TestMeta_FailedCreationLeavesNoDetails proves a rejected push leaves no
// draft, no details branch locally, and none on origin.
func TestMeta_FailedCreationLeavesNoDetails(t *testing.T) {
	r, origin := commitFixture(t)
	rejectDraftPushes(t, origin)
	if _, err := r.Write("", "notes.md", []byte("one\n"), "ana", "ana@example.com", "Add notes"); err == nil {
		t.Fatal("write succeeded against a frozen origin")
	}
	if got := localRef(t, r, metaRef("ana-add-notes")); got != "" {
		t.Errorf("local details branch left behind: %s", got)
	}
	if got := originRef(t, origin, metaRef("ana-add-notes")); got != "" {
		t.Errorf("origin details branch left behind: %s", got)
	}
	noDraftBranches(t, r)
}

// TestMeta_PutAppendDeleteAndCAS proves the three ops, nested names, the
// compare-and-swap on base, and that every write is pushed.
func TestMeta_PutAppendDeleteAndCAS(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	st, _ := r.ReadMeta(id)
	v0 := st.Version

	res, err := r.WriteMeta(id, strp(v0), []MetaOp{
		{Op: MetaPut, Name: "comments.jsonl", Content: []byte("a\n")},
		{Op: MetaPut, Name: "review/one.json", Content: []byte("{}")},
	}, "ana", "ana@example.com")
	if err != nil || res.Status != StatusWritten || res.Version == v0 {
		t.Fatalf("put = %+v %v", res, err)
	}
	v1 := res.Version
	if originRef(t, origin, metaRef(id)) != v1 {
		t.Error("put was not pushed")
	}

	// A put with the old base is stale, reports the real version, and writes nothing.
	res, err = r.WriteMeta(id, strp(v0), []MetaOp{{Op: MetaPut, Name: "comments.jsonl", Content: []byte("lost\n")}}, "bob", "bob@example.com")
	if err != nil || res.Status != StatusStale || res.Version != v1 {
		t.Fatalf("stale put = %+v %v, want stale at %s", res, err, v1)
	}
	if got := localRef(t, r, metaRef(id)); got != v1 {
		t.Errorf("a stale put moved the branch to %s", got)
	}

	// Append needs no base and adds to the end; two in one call both land.
	res, err = r.WriteMeta(id, nil, []MetaOp{
		{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("b\n")},
		{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("c\n")},
		{Op: MetaAppend, Name: "fresh.txt", Content: []byte("new\n")},
	}, "bob", "bob@example.com")
	if err != nil || res.Status != StatusWritten {
		t.Fatalf("append = %+v %v", res, err)
	}
	st, _ = r.ReadMeta(id)
	if string(st.Files["comments.jsonl"]) != "a\nb\nc\n" || string(st.Files["fresh.txt"]) != "new\n" ||
		string(st.Files["review/one.json"]) != "{}" || string(st.Files["draft.json"]) == "" {
		t.Errorf("files = %q", st.Files)
	}

	// Delete a file and a folder; deleting what is absent changes nothing.
	res, err = r.WriteMeta(id, nil, []MetaOp{{Op: MetaDelete, Name: "fresh.txt"}, {Op: MetaDelete, Name: "review"}}, "ana", "ana@example.com")
	if err != nil || res.Status != StatusWritten {
		t.Fatal(res, err)
	}
	st, _ = r.ReadMeta(id)
	names := []string{}
	for n := range st.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "comments.jsonl,draft.json" {
		t.Errorf("files after delete = %v", names)
	}
	again, err := r.WriteMeta(id, nil, []MetaOp{{Op: MetaDelete, Name: "nope"}}, "ana", "ana@example.com")
	if err != nil || again.Version != st.Version {
		t.Errorf("no-op delete = %+v %v, want unchanged %s", again, err, st.Version)
	}
	if originRef(t, origin, metaRef(id)) != st.Version {
		t.Error("origin does not hold the latest details")
	}

	// Refusals: a folder/file clash, an escaping name, a bad op, an unknown draft.
	for name, op := range map[string]MetaOp{
		"clash":  {Op: MetaPut, Name: "comments.jsonl/x", Content: []byte("x")},
		"escape": {Op: MetaPut, Name: "../x", Content: []byte("x")},
		"git":    {Op: MetaPut, Name: ".git/x", Content: []byte("x")},
		"kind":   {Op: "rewrite", Name: "x"},
	} {
		if _, err := r.WriteMeta(id, nil, []MetaOp{op}, "ana", "ana@example.com"); err == nil {
			t.Errorf("%s: write succeeded", name)
		}
	}
	if _, err := r.WriteMeta("nope", nil, []MetaOp{{Op: MetaPut, Name: "x"}}, "a", "a@x"); err == nil {
		t.Error("unknown draft accepted")
	}
	if _, err := r.WriteMeta(id, nil, nil, "a", "a@x"); err == nil {
		t.Error("empty op list accepted")
	}
	if got := localRef(t, r, metaRef(id)); got != st.Version {
		t.Errorf("a refused write moved the branch to %s", got)
	}
}

// TestMeta_FirstWriteCreatesDetailsAndBaseEmptyMeansNone proves a draft with
// no details branch (made by git.worktrees.create) reads as version "" and
// gets one on the first write, where base "" is the compare-and-swap.
func TestMeta_FirstWriteCreatesDetailsAndBaseEmptyMeansNone(t *testing.T) {
	r, origin := commitFixture(t)
	wt, err := r.CreateWorktree("", "plain")
	if err != nil {
		t.Fatal(err)
	}
	st, err := r.ReadMeta(wt.ID)
	if err != nil || st.Version != "" || len(st.Files) != 0 {
		t.Fatalf("details of a bare draft = %+v %v", st, err)
	}
	res, err := r.WriteMeta(wt.ID, strp(""), []MetaOp{{Op: MetaPut, Name: "draft.json", Content: []byte("{}")}}, "ana", "ana@example.com")
	if err != nil || res.Status != StatusWritten {
		t.Fatalf("first write = %+v %v", res, err)
	}
	if originRef(t, origin, metaRef(wt.ID)) != res.Version {
		t.Error("first write not pushed")
	}
	res2, _ := r.WriteMeta(wt.ID, strp(""), []MetaOp{{Op: MetaPut, Name: "draft.json", Content: []byte("{1}")}}, "ana", "ana@example.com")
	if res2.Status != StatusStale || res2.Version != res.Version {
		t.Errorf("second base-\"\" write = %+v, want stale", res2)
	}
}

// TestMeta_PushFailureRollsBack proves a push origin refuses leaves the
// details branch where it was.
func TestMeta_PushFailureRollsBack(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	st, _ := r.ReadMeta(id)
	hook := "#!/bin/sh\nwhile read old new ref; do\n  case \"$ref\" in refs/heads/garnish-draft-meta/*) echo frozen >&2; exit 1;; esac\ndone\n"
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WriteMeta(id, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("x\n")}}, "a", "a@x"); err == nil ||
		!strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("err = %v, want a nothing-was-saved error", err)
	}
	if got := localRef(t, r, metaRef(id)); got != st.Version {
		t.Errorf("branch = %s, want rolled back to %s", got, st.Version)
	}
}

// TestMeta_ConcurrentAppendsAllSurvive proves 20 goroutines appending at once
// lose nothing and keep the history linear (run with -race).
func TestMeta_ConcurrentAppendsAllSurvive(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	const n = 20
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.WriteMeta(id, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: fmt.Appendf(nil, "comment %02d\n", i)}}, "u", "u@example.com")
			if err != nil || res.Status != StatusWritten {
				t.Errorf("append %d = %+v %v", i, res, err)
			}
		}()
	}
	wg.Wait()
	st, _ := r.ReadMeta(id)
	lines := strings.Split(strings.TrimSpace(string(st.Files["comments.jsonl"])), "\n")
	sort.Strings(lines)
	if len(lines) != n {
		t.Fatalf("%d comments survived, want %d: %q", len(lines), n, lines)
	}
	for i, l := range lines {
		if l != fmt.Sprintf("comment %02d", i) {
			t.Errorf("line %d = %q", i, l)
		}
	}
	if originRef(t, origin, metaRef(id)) != st.Version {
		t.Error("origin is not at the final details commit")
	}
	// Linear: the first commit plus one per append, no merges.
	cnt, _ := run(r.mainDir, "rev-list", "--count", "--min-parents=2", st.Version)
	total, _ := run(r.mainDir, "rev-list", "--count", st.Version)
	if strings.TrimSpace(cnt) != "0" || strings.TrimSpace(total) != fmt.Sprint(n+1) {
		t.Errorf("history: %s merges, %s commits, want 0 and %d", cnt, total, n+1)
	}
}

// TestMeta_NeverReachesTrunk is the invariant test: the details branch shares
// no history with trunk, and after a publish neither trunk's tree nor origin's
// has a details file.
func TestMeta_NeverReachesTrunk(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	if _, err := r.WriteMeta(id, nil, []MetaOp{{Op: MetaAppend, Name: "comments.jsonl", Content: []byte("c\n")}}, "a", "a@x"); err != nil {
		t.Fatal(err)
	}
	st, _ := r.ReadMeta(id)
	if _, err := run(r.mainDir, "merge-base", st.Version, "refs/heads/main"); err == nil {
		t.Error("the details branch shares history with trunk")
	}

	mr, err := r.Merge(id, false, "ana", "ana@example.com")
	if err != nil || !mr.Merged {
		t.Fatalf("merge = %+v %v", mr, err)
	}
	for _, where := range []struct{ dir, ref string }{{r.mainDir, "refs/heads/main"}, {origin, "refs/heads/main"}} {
		out, err := run(where.dir, "ls-tree", "-r", "--name-only", where.ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range strings.Fields(out) {
			if strings.HasSuffix(f, "draft.json") || strings.HasSuffix(f, "comments.jsonl") {
				t.Errorf("%s holds details file %s", where.dir, f)
			}
		}
	}
	if notes, _ := r.Read("", "notes.md"); string(notes) != "one\n" {
		t.Errorf("the draft's own page did not publish: %q", notes)
	}
	// Without delete_after the draft, and so its details, stay.
	if localRef(t, r, metaRef(id)) != st.Version {
		t.Error("a merge without delete_after removed the details")
	}
}

// TestMeta_DeletedAfterPublishKeptOtherwise proves a landed publish with
// delete_after removes the details branch locally and on origin, while a
// conflicted merge and a failed push keep it.
func TestMeta_DeletedAfterPublishKeptOtherwise(t *testing.T) {
	r, origin := commitFixture(t)
	a := mustDraft(t, r, "README.md", "A\n", "Edit A")
	b := mustDraft(t, r, "README.md", "B\n", "Edit B")
	c := mustDraft(t, r, "fresh.md", "C\n", "Add fresh")
	for _, id := range []string{a, b, c} {
		if originRef(t, origin, metaRef(id)) == "" {
			t.Fatalf("draft %s has no details on origin", id)
		}
	}

	// A conflict keeps the details.
	if mr, err := r.Merge(a, true, "ann", "ann@x"); err != nil || !mr.Merged {
		t.Fatalf("merge A = %+v %v", mr, err)
	}
	if mr, err := r.Merge(b, true, "bob", "bob@x"); err != nil || !mr.Conflict {
		t.Fatalf("merge B = %+v %v, want a conflict", mr, err)
	}
	if localRef(t, r, metaRef(b)) == "" || originRef(t, origin, metaRef(b)) == "" {
		t.Error("a conflicted publish removed the details")
	}

	// A failed push keeps them too.
	rejectMainPushes(t, origin)
	if _, err := r.Merge(c, true, "cat", "cat@x"); err == nil {
		t.Fatal("merge against a protected trunk succeeded")
	}
	if localRef(t, r, metaRef(c)) == "" || originRef(t, origin, metaRef(c)) == "" {
		t.Error("a failed publish removed the details")
	}
	_ = os.Remove(filepath.Join(origin, "hooks", "pre-receive"))

	// The landed publish removed A's, both places; the retry removes C's.
	if localRef(t, r, metaRef(a)) != "" || originRef(t, origin, metaRef(a)) != "" {
		t.Error("a landed publish left the details of A")
	}
	if mr, err := r.Merge(c, true, "cat", "cat@x"); err != nil || !mr.Merged {
		t.Fatalf("retry merge C = %+v %v", mr, err)
	}
	if localRef(t, r, metaRef(c)) != "" || originRef(t, origin, metaRef(c)) != "" {
		t.Error("the retried publish left the details of C")
	}
	if originRef(t, origin, "garnish-draft/"+c) != "" {
		t.Error("the published draft branch is still on origin")
	}
}

// TestMeta_DiscardDeletesDetails proves DeleteWorktree removes the details
// branch too, locally and on origin, and that the id is free again.
func TestMeta_DiscardDeletesDetails(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	if err := r.DeleteWorktree(id); err != nil {
		t.Fatal(err)
	}
	if localRef(t, r, metaRef(id)) != "" || originRef(t, origin, metaRef(id)) != "" {
		t.Error("discarding left the details behind")
	}
	if id2 := mustDraft(t, r, "notes.md", "two\n", "Add notes"); id2 != id {
		t.Errorf("reused id = %s, want %s", id2, id)
	}
}

// TestMeta_OrphanDetailsReserveTheId proves an id whose details branch is
// still around (a failed origin delete) is never handed to a new draft.
func TestMeta_OrphanDetailsReserveTheId(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	// Remove the draft but keep its details, as a failed delete would.
	_, _ = run(r.mainDir, "worktree", "remove", "--force", filepath.Join(r.worktreeRoot, id))
	_, _ = run(r.mainDir, "branch", "-D", "garnish-draft/"+id)
	_, _ = run(r.mainDir, "push", "origin", "--delete", "garnish-draft/"+id)
	if id2 := mustDraft(t, r, "notes.md", "two\n", "Add notes"); id2 != id+"-2" {
		t.Errorf("id = %s, want %s-2", id2, id)
	}
}

// TestMeta_AllowEmptyDraftRecordsCreator proves a draft made with no ops and
// AllowEmpty has one empty commit of its own, a draft.json naming its creator
// and the message as its name, and that AllowEmpty on an existing draft is
// refused.
func TestMeta_AllowEmptyDraftRecordsCreator(t *testing.T) {
	r, origin := commitFixture(t)
	res, err := r.Commit(CommitRequest{
		Message: "Refund rewrite", DraftName: "Refund rewrite", AllowEmpty: true,
		AuthorName: "ana", AuthorEmail: "ana@example.com",
	})
	if err != nil || res.Status != StatusCommitted || !res.Created {
		t.Fatalf("empty create = %+v, %v", res, err)
	}
	id := res.Worktree
	if n := pushCount(t, origin); n != 1 {
		t.Errorf("an empty draft took %d pushes, want 1", n)
	}
	d := readDraftJSON(t, r, id)
	if d.Creator != "ana@example.com" || d.Name != "Refund rewrite" || d.ID != id {
		t.Errorf("draft.json = %+v", d)
	}
	infos, err := r.Drafts()
	if err != nil || len(infos) != 1 || infos[0].Ahead != 1 {
		t.Errorf("drafts = %+v, %v; want one draft with one own commit", infos, err)
	}
	if _, err := r.Commit(CommitRequest{Worktree: id, Message: "m", AllowEmpty: true}); err == nil {
		t.Error("allow_empty on an existing draft succeeded")
	}
	if _, err := r.Commit(CommitRequest{Message: "m"}); err == nil {
		t.Error("an empty commit without allow_empty succeeded")
	}
}

// TestMeta_AppendHonoursBaseAndDoesNotAddNewlines proves an append with a base
// is a compare-and-swap (stale when the branch moved, accepted when it did not,
// and "" matches a draft whose details branch is gone), and that append adds
// exactly the bytes given: a file with no final newline is not repaired.
func TestMeta_AppendHonoursBaseAndDoesNotAddNewlines(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	st, _ := r.ReadMeta(id)
	app := func(base *string, s string) MetaWriteResult {
		res, err := r.WriteMeta(id, base, []MetaOp{{Op: MetaAppend, Name: "c.jsonl", Content: []byte(s)}}, "a", "a@x")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := app(&st.Version, "no newline"); res.Status != StatusWritten {
		t.Fatalf("append with the current base = %+v", res)
	}
	if res := app(&st.Version, "x"); res.Status != StatusStale {
		t.Errorf("append with an old base = %+v, want stale", res)
	}
	now, _ := r.ReadMeta(id)
	if res := app(&now.Version, "\nnext\n"); res.Status != StatusWritten {
		t.Fatalf("second append = %+v", res)
	}
	got, _ := r.ReadMeta(id)
	if string(got.Files["c.jsonl"]) != "no newline\nnext\n" {
		t.Errorf("c.jsonl = %q", got.Files["c.jsonl"])
	}
}

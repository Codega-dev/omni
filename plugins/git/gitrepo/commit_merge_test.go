package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// parentsOf returns the parent commits of sha in the clone.
func parentsOf(t *testing.T, r *Repo, sha string) []string {
	t.Helper()
	out, err := run(r.mainDir, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(out)[1:]
}

// noMergeInProgress fails the test if the draft's worktree holds a merge.
func noMergeInProgress(t *testing.T, r *Repo, id string) {
	t.Helper()
	if _, err := run(filepath.Join(r.worktreeRoot, id), "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		t.Error("a merge is left in progress in the draft")
	}
}

// conflictedDraft builds the scenario every test starts from: a draft that
// edits guides/refunds.md while trunk edits it too, then a publish that
// conflicts. It returns the draft id and the publish answer.
func conflictedDraft(t *testing.T, r *Repo, origin string) (string, PublishResult) {
	t.Helper()
	id := mustDraft(t, r, "guides/refunds.md", "Refunds within 30 days.\n", "Longer window")
	advanceOrigin(t, origin, "guides/refunds.md", "Refunds within 7 days.\n")
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	if err != nil || res.Status != PublishConflict || len(res.Files) != 1 {
		t.Fatalf("fixture: publish = %+v err=%v, want one conflict", res, err)
	}
	return id, res
}

// resolveOps reads the conflict's three versions and returns a write op that
// merges them, guarded by the draft version.
func resolveOps(t *testing.T, r *Repo, f ConflictFile) []CommitOp {
	t.Helper()
	for _, v := range []string{f.BaseVersion, f.DraftVersion, f.TrunkVersion} {
		if _, err := r.ReadVersion(v); err != nil {
			t.Fatalf("version %s: %v", v, err)
		}
	}
	return []CommitOp{{Op: OpWrite, Path: f.Path, Content: []byte("Refunds within 14 days, or 30 days for members.\n"), Base: strp(f.DraftVersion)}}
}

// TestCommitMerge_FullCycle proves publish, conflict, read the three versions,
// resolve with merge_trunk, publish again lands; the merge commit has the draft
// head and the trunk commit as parents; and the details branch is untouched.
func TestCommitMerge_FullCycle(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	before := draftHead(t, r, id)
	metaBefore := originRef(t, origin, r.metaBranch(id))

	res, err := r.Commit(CommitRequest{
		Worktree: id, ExpectHead: before, MergeTrunk: conflict.Trunk,
		Message: "Fold in published pages", AuthorName: "ana", AuthorEmail: "ana@example.com",
		Ops: resolveOps(t, r, conflict.Files[0]),
	})
	if err != nil || res.Status != StatusCommitted || !res.Merged || !res.Pushed {
		t.Fatalf("commit = %+v err=%v", res, err)
	}
	if got := parentsOf(t, r, res.Commit); len(got) != 2 || got[0] != before || got[1] != conflict.Trunk {
		t.Errorf("parents = %v, want [%s %s]", got, before, conflict.Trunk)
	}
	if res.Commit != draftHead(t, r, id) || res.Commit != originRef(t, origin, r.draftPrefix+"/"+id) {
		t.Error("the merge commit is not the draft head on both sides")
	}
	if res.Versions["guides/refunds.md"] == "" {
		t.Errorf("versions = %v", res.Versions)
	}
	draftClean(t, r, id)
	noMergeInProgress(t, r, id)
	if originRef(t, origin, r.metaBranch(id)) != metaBefore {
		t.Error("the details branch changed")
	}

	pub, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: res.Commit, ExpectTrunk: conflict.Trunk, DeleteAfter: true})
	if err != nil || pub.Status != PublishPublished {
		t.Fatalf("publish = %+v err=%v", pub, err)
	}
	if pub.TrunkAfter != trunkTip(t, origin) {
		t.Error("trunk on origin is not the published commit")
	}
	body, err := r.Read("", "guides/refunds.md")
	if err != nil || string(body) != "Refunds within 14 days, or 30 days for members.\n" {
		t.Errorf("trunk body = %q err=%v", body, err)
	}
	if _, err := run(r.mainDir, "cat-file", "-e", "HEAD:draft.json"); err == nil {
		t.Error("details reached trunk")
	}
}

// TestCommitMerge_CleanTrunkChangeNeedsNoOps proves a trunk change in another
// file arrives with no ops, as a merge commit, and a publish then fast-forwards
// in effect (clean).
func TestCommitMerge_CleanTrunkChangeNeedsNoOps(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "New.\n", "Add new page")
	advanceOrigin(t, origin, "other.md", "from trunk\n")
	tip := trunkTip(t, origin)
	head := draftHead(t, r, id)

	res, err := r.Commit(CommitRequest{Worktree: id, ExpectHead: head, MergeTrunk: tip, Message: "Update from published", AuthorEmail: "ana@example.com"})
	if err != nil || res.Status != StatusCommitted || !res.Merged {
		t.Fatalf("commit = %+v err=%v", res, err)
	}
	if got := parentsOf(t, r, res.Commit); len(got) != 2 || got[0] != head || got[1] != tip {
		t.Errorf("parents = %v", got)
	}
	if b, err := os.ReadFile(filepath.Join(r.worktreeRoot, id, "other.md")); err != nil || string(b) != "from trunk\n" {
		t.Errorf("trunk's file did not arrive: %q %v", b, err)
	}
	pub, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: res.Commit, ExpectTrunk: tip})
	if err != nil || pub.Status != PublishPublished {
		t.Fatalf("publish = %+v err=%v", pub, err)
	}
	// Already contained: a second fold is an ordinary commit, not a merge.
	if res, err = r.Commit(CommitRequest{Worktree: id, MergeTrunk: tip, Message: "Again", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "guides/new.md", Content: []byte("Newer.\n")}}}); err != nil || res.Status != StatusCommitted || res.Merged {
		t.Fatalf("second fold = %+v err=%v", res, err)
	}
}

// TestCommitMerge_UnresolvedConflictWritesNothing proves ops that leave a
// conflicted file unresolved answer conflict with the open files, and leave
// the draft, its worktree and origin as they were.
func TestCommitMerge_UnresolvedConflictWritesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	head := draftHead(t, r, id)
	remote := originRef(t, origin, r.draftPrefix+"/"+id)

	for name, ops := range map[string][]CommitOp{
		"no ops":        nil,
		"another file":  {{Op: OpWrite, Path: "guides/other.md", Content: []byte("x\n")}},
		"a sibling dir": {{Op: OpRemove, Path: "guides/refunds.md.d"}},
	} {
		res, err := r.Commit(CommitRequest{Worktree: id, MergeTrunk: conflict.Trunk, Message: "Fold", AuthorEmail: "ana@example.com", Ops: ops})
		if name == "a sibling dir" {
			if err == nil {
				t.Fatalf("%s: removing a missing path should fail, got %+v", name, res)
			}
		} else if err != nil || res.Status != StatusConflict || res.Trunk != conflict.Trunk || res.Head != head ||
			len(res.Files) != 1 || res.Files[0] != conflict.Files[0] {
			t.Fatalf("%s: result = %+v err=%v", name, res, err)
		}
		if draftHead(t, r, id) != head || originRef(t, origin, r.draftPrefix+"/"+id) != remote {
			t.Errorf("%s: the draft moved", name)
		}
		draftClean(t, r, id)
		noMergeInProgress(t, r, id)
		if _, err := os.Stat(filepath.Join(r.worktreeRoot, id, "guides", "other.md")); err == nil {
			t.Errorf("%s: an op was left in the worktree", name)
		}
	}
}

// TestCommitMerge_TrunkMovedAgain proves trunk advancing after the conflict
// does not break the fold: the older trunk commit is still on trunk, the
// guarded publish then answers trunk_moved, and a retry lands cleanly.
func TestCommitMerge_TrunkMovedAgain(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	advanceOrigin(t, origin, "guides/second.md", "Added again on trunk.\n")
	tip := trunkTip(t, origin)

	res, err := r.Commit(CommitRequest{Worktree: id, ExpectHead: draftHead(t, r, id), MergeTrunk: conflict.Trunk,
		Message: "Fold", AuthorEmail: "ana@example.com", Ops: resolveOps(t, r, conflict.Files[0])})
	if err != nil || res.Status != StatusCommitted || !res.Merged {
		t.Fatalf("commit = %+v err=%v", res, err)
	}
	pub, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: res.Commit, ExpectTrunk: conflict.Trunk})
	if err != nil || pub.Status != PublishTrunkMoved || pub.Trunk != tip {
		t.Fatalf("publish = %+v err=%v, want trunk_moved at %s", pub, err, tip)
	}
	// Folding the newer tip needs no ops and a publish then lands.
	res2, err := r.Commit(CommitRequest{Worktree: id, ExpectHead: res.Commit, MergeTrunk: tip, Message: "Fold again", AuthorEmail: "ana@example.com"})
	if err != nil || res2.Status != StatusCommitted || !res2.Merged {
		t.Fatalf("second fold = %+v err=%v", res2, err)
	}
	if pub, err = r.Publish(PublishRequest{Worktree: id, ExpectHead: res2.Commit, ExpectTrunk: tip}); err != nil || pub.Status != PublishPublished {
		t.Fatalf("publish = %+v err=%v", pub, err)
	}
}

// TestCommitMerge_TrunkMovedInSameFileConflictsAgain proves a newer trunk
// edit to the resolved file conflicts again, with the new three versions.
func TestCommitMerge_TrunkMovedInSameFileConflictsAgain(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	res, err := r.Commit(CommitRequest{Worktree: id, MergeTrunk: conflict.Trunk, Message: "Fold", AuthorEmail: "ana@example.com",
		Ops: resolveOps(t, r, conflict.Files[0])})
	if err != nil || res.Status != StatusCommitted {
		t.Fatalf("commit = %+v err=%v", res, err)
	}
	advanceOrigin(t, origin, "guides/refunds.md", "Refunds within 3 days.\n")
	pub, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: res.Commit})
	if err != nil || pub.Status != PublishConflict || len(pub.Files) != 1 {
		t.Fatalf("publish = %+v err=%v, want a new conflict", pub, err)
	}
	if pub.Trunk == conflict.Trunk || pub.Files[0].DraftVersion != res.Versions["guides/refunds.md"] {
		t.Errorf("conflict = %+v", pub)
	}
}

// TestCommitMerge_StaleBasesWriteNothing proves bases are checked against the
// draft head before the merge starts, so a stale one leaves no merge behind.
func TestCommitMerge_StaleBasesWriteNothing(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	head := draftHead(t, r, id)
	ops := resolveOps(t, r, conflict.Files[0])
	ops[0].Base = strp(conflict.Files[0].BaseVersion) // the version before the draft's own edit

	res, err := r.Commit(CommitRequest{Worktree: id, MergeTrunk: conflict.Trunk, Message: "Fold", AuthorEmail: "ana@example.com", Ops: ops})
	if err != nil || res.Status != StatusStale || res.Head != head || len(res.Stale) != 1 ||
		res.Stale[0].Path != "guides/refunds.md" || res.Stale[0].Current != conflict.Files[0].DraftVersion {
		t.Fatalf("result = %+v err=%v", res, err)
	}
	if draftHead(t, r, id) != head || originRef(t, origin, r.draftPrefix+"/"+id) != head {
		t.Error("the draft moved")
	}
	draftClean(t, r, id)
	noMergeInProgress(t, r, id)

	// expect_head is checked before the merge too.
	res, err = r.Commit(CommitRequest{Worktree: id, ExpectHead: conflict.Trunk, MergeTrunk: conflict.Trunk, Message: "Fold", AuthorEmail: "ana@example.com"})
	if err != nil || res.Status != StatusMoved || res.Head != head {
		t.Fatalf("result = %+v err=%v, want moved", res, err)
	}
}

// TestCommitMerge_PushRejectedRollsBack proves a refused push resets the draft
// to its old head with no merge in progress, and that the retry lands.
func TestCommitMerge_PushRejectedRollsBack(t *testing.T) {
	r, origin := commitFixture(t)
	id, conflict := conflictedDraft(t, r, origin)
	head := draftHead(t, r, id)
	allow := rejectDraftPushes(t, origin)

	req := CommitRequest{Worktree: id, ExpectHead: head, MergeTrunk: conflict.Trunk, Message: "Fold", AuthorEmail: "ana@example.com",
		Ops: resolveOps(t, r, conflict.Files[0])}
	_, err := r.Commit(req)
	if err == nil || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("err = %v, want a nothing-was-saved error", err)
	}
	if draftHead(t, r, id) != head || originRef(t, origin, r.draftPrefix+"/"+id) != head {
		t.Error("the draft or origin moved")
	}
	draftClean(t, r, id)
	noMergeInProgress(t, r, id)
	if b, _ := os.ReadFile(filepath.Join(r.worktreeRoot, id, "guides", "refunds.md")); string(b) != "Refunds within 30 days.\n" {
		t.Errorf("worktree file = %q, want the draft's own", b)
	}

	allow()
	res, err := r.Commit(req)
	if err != nil || res.Status != StatusCommitted || !res.Merged {
		t.Fatalf("retry = %+v err=%v", res, err)
	}
}

// TestCommitMerge_RefusesWhatIsNotTrunk proves a commit that is not on trunk
// answers trunk_moved, a malformed id is an error, and a new draft cannot merge.
func TestCommitMerge_RefusesWhatIsNotTrunk(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "New.\n", "Add new page")
	head := draftHead(t, r, id)
	tip := trunkTip(t, origin)

	// The draft's own head is a real commit, but not on trunk.
	res, err := r.Commit(CommitRequest{Worktree: id, MergeTrunk: head, Message: "Fold", AuthorEmail: "ana@example.com"})
	if err != nil || res.Status != StatusTrunkMoved || res.Trunk != tip || res.Head != head {
		t.Fatalf("draft commit: %+v err=%v", res, err)
	}
	// An id that names no commit.
	res, err = r.Commit(CommitRequest{Worktree: id, MergeTrunk: strings.Repeat("a", 40), Message: "Fold", AuthorEmail: "ana@example.com"})
	if err != nil || res.Status != StatusTrunkMoved {
		t.Fatalf("unknown commit: %+v err=%v", res, err)
	}
	if _, err = r.Commit(CommitRequest{Worktree: id, MergeTrunk: "main", Message: "Fold"}); err == nil {
		t.Error("a branch name was accepted as merge_trunk")
	}
	if _, err = r.Commit(CommitRequest{MergeTrunk: tip, Message: "Fold", Ops: []CommitOp{{Op: OpWrite, Path: "x.md", Content: []byte("x")}}}); err == nil {
		t.Error("a new draft accepted merge_trunk")
	}
	if draftHead(t, r, id) != head {
		t.Error("the draft moved")
	}
	draftClean(t, r, id)
	// Without merge_trunk, no ops is still an error.
	if _, err = r.Commit(CommitRequest{Worktree: id, Message: "Nothing"}); err == nil {
		t.Error("an empty commit without merge_trunk succeeded")
	}
}

// TestCommitMerge_KeepsADeletion proves a file the draft deleted and trunk
// changed can be resolved either way: deleted for good, or taken from trunk.
func TestCommitMerge_KeepsADeletion(t *testing.T) {
	for _, c := range []struct {
		name string
		op   CommitOp
		want string
	}{
		{"deleted", CommitOp{Op: OpRemove, Path: "guides/refunds.md"}, ""},
		{"kept", CommitOp{Op: OpWrite, Path: "guides/refunds.md", Content: []byte("Refunds within 7 days.\n")}, "Refunds within 7 days.\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, origin := commitFixture(t)
			id := mustDraft(t, r, "guides/new.md", "New.\n", "Drop refunds")
			del, err := r.Commit(CommitRequest{Worktree: id, Message: "Drop refunds", Ops: []CommitOp{{Op: OpRemove, Path: "guides/refunds.md"}}})
			if err != nil {
				t.Fatal(err)
			}
			advanceOrigin(t, origin, "guides/refunds.md", "Refunds within 7 days.\n")
			tip := trunkTip(t, origin)
			req := CommitRequest{Worktree: id, ExpectHead: del.Commit, MergeTrunk: tip, Message: "Bring in the published changes"}
			res, err := r.Commit(req)
			if err != nil || res.Status != StatusConflict || len(res.Files) != 1 || res.Files[0].DraftVersion != "" || res.Files[0].TrunkVersion == "" {
				t.Fatalf("unresolved = %+v err=%v", res, err)
			}
			req.Ops = []CommitOp{c.op}
			if res, err = r.Commit(req); err != nil || res.Status != StatusCommitted || !res.Merged {
				t.Fatalf("resolved = %+v err=%v", res, err)
			}
			if got, _ := r.Read(id, "guides/refunds.md"); string(got) != c.want {
				t.Errorf("the draft has %q, want %q", got, c.want)
			}
			draftClean(t, r, id)
		})
	}
}

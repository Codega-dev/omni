package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// originCommit pushes to origin's branch to a commit made on top of base in
// another clone, one this repo has never seen, and returns it.
func originCommit(t *testing.T, origin, base, to string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gitOut(t, filepath.Dir(other), "clone", "-q", origin, other)
	gitOut(t, other, "checkout", "-q", "--detach", base)
	gitOut(t, other, "commit", "-q", "--allow-empty", "-m", "elsewhere")
	gitOut(t, other, "push", "-q", "origin", "HEAD:refs/heads/"+to)
	return gitOut(t, other, "rev-parse", "HEAD")
}

// draftWhole fails the test unless the draft and its details are all still
// here, and its details still on origin.
func draftWhole(t *testing.T, r *Repo, origin, id string) {
	t.Helper()
	if !draftExists(t, r, id) || !hasLocalRef(r, r.metaBranch(id)) || originRef(t, origin, r.metaBranch(id)) == "" {
		t.Error("a refused delete removed something")
	}
}

// draftGone fails the test if anything of the draft is left, here or on origin.
func draftGone(t *testing.T, r *Repo, origin, id string) {
	t.Helper()
	noDraftBranches(t, r)
	for _, b := range []string{r.draftPrefix + "/" + id, r.metaBranch(id)} {
		if hasLocalRef(r, b) || originRef(t, origin, b) != "" {
			t.Errorf("%s was kept", b)
		}
	}
}

// TestDeleteWorktreeAt_Deletes proves a draft still at the commit its caller
// saw is deleted with its details, here and on origin.
func TestDeleteWorktreeAt_Deletes(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	res, err := r.DeleteWorktreeAt(id, draftHead(t, r, id))
	if err != nil || res != (DeleteResult{Status: DeleteDeleted}) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	draftGone(t, r, origin, id)
	if _, err := r.DeleteWorktreeAt(id, "x"); err == nil {
		t.Error("deleting it again is not an error")
	}
}

// TestDeleteWorktreeAt_MovedDeletesNothing proves a commit saved after the
// caller looked is kept, here and on origin, and is named in the answer.
func TestDeleteWorktreeAt_MovedDeletesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	seen := draftHead(t, r, id)
	if _, err := r.Write(id, "notes.md", []byte("two\n"), "ben", "ben@example.com", "More"); err != nil {
		t.Fatal(err)
	}
	head := draftHead(t, r, id)
	for _, expect := range []string{seen, head[:10], "HEAD"} {
		res, err := r.DeleteWorktreeAt(id, expect)
		if err != nil || res != (DeleteResult{Status: PublishMoved, Head: head}) {
			t.Errorf("expect %s: %+v, %v; want moved at %s", expect, res, err, head)
		}
	}
	draftWhole(t, r, origin, id)
	if got := originRef(t, origin, r.draftPrefix+"/"+id); got != head {
		t.Errorf("origin's branch = %q, want %s", got, head)
	}
}

// TestDeleteWorktreeAt_KeepsWorkOnlyOriginHas proves a commit pushed to the
// draft's branch from elsewhere stops the delete, though the draft here is
// still where the caller saw it.
func TestDeleteWorktreeAt_KeepsWorkOnlyOriginHas(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	head := draftHead(t, r, id)
	theirs := originCommit(t, origin, head, r.draftPrefix+"/"+id)
	for range 2 { // the same while the commit is unknown here and once fetched
		res, err := r.DeleteWorktreeAt(id, head)
		if err != nil || res != (DeleteResult{Status: PublishMoved, Head: theirs}) {
			t.Fatalf("result = %+v, %v; want moved at %s", res, err, theirs)
		}
		draftWhole(t, r, origin, id)
		if got := originRef(t, origin, r.draftPrefix+"/"+id); got != theirs {
			t.Fatalf("origin's branch = %q, want %s", got, theirs)
		}
		gitOut(t, r.mainDir, "fetch", "-q", "origin")
	}
}

// TestDeleteWorktreeAt_PushDuringDelete proves a push that lands after origin
// was looked at and before its branch is deleted is kept too.
func TestDeleteWorktreeAt_PushDuringDelete(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	branch := r.draftPrefix + "/" + id
	head := draftHead(t, r, id)
	theirs := originCommit(t, origin, head, "side")
	// Origin's branch moves as soon as it has answered a question about it.
	script := filepath.Join(t.TempDir(), "upload-pack")
	body := fmt.Sprintf("#!/bin/sh\ngit-upload-pack \"$@\"\ns=$?\ngit -C '%s' update-ref 'refs/heads/%s' %s\nexit $s\n", origin, branch, theirs)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, r.mainDir, "config", "remote.origin.uploadpack", script)

	res, err := r.DeleteWorktreeAt(id, head)
	if err != nil || res != (DeleteResult{Status: PublishMoved, Head: theirs}) {
		t.Fatalf("result = %+v, %v; want moved at %s", res, err, theirs)
	}
	draftWhole(t, r, origin, id)
	if got := originRef(t, origin, branch); got != theirs {
		t.Errorf("origin's branch = %q, want %s", got, theirs)
	}
}

// TestDeleteWorktreeAt_OriginBehindOrAbsent proves a draft origin has no more
// of than the caller saw can be deleted: never pushed, or an older commit.
func TestDeleteWorktreeAt_OriginBehindOrAbsent(t *testing.T) {
	r, origin := commitFixture(t)
	if _, err := r.CreateWorktree("", "local"); err != nil {
		t.Fatal(err)
	}
	if res, err := r.DeleteWorktreeAt("local", draftHead(t, r, "local")); err != nil || res.Status != DeleteDeleted {
		t.Errorf("never pushed: %+v, %v", res, err)
	}
	draftGone(t, r, origin, "local")

	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	old := draftHead(t, r, id)
	if _, err := r.Write(id, "notes.md", []byte("two\n"), "ana", "ana@example.com", "More"); err != nil {
		t.Fatal(err)
	}
	gitOut(t, origin, "update-ref", "refs/heads/"+r.draftPrefix+"/"+id, old)
	if res, err := r.DeleteWorktreeAt(id, draftHead(t, r, id)); err != nil || res.Status != DeleteDeleted {
		t.Errorf("origin behind: %+v, %v", res, err)
	}
	draftGone(t, r, origin, id)
}

// TestDeleteWorktreeAt_OriginRefusesOrGone proves nothing is deleted here when
// origin will not delete its branch or cannot be asked, while the unguarded
// delete still goes ahead, as it always did.
func TestDeleteWorktreeAt_OriginRefusesOrGone(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	head := draftHead(t, r, id)
	allow := rejectDraftPushes(t, origin)
	if res, err := r.DeleteWorktreeAt(id, head); err == nil {
		t.Errorf("origin refuses: %+v, want an error", res)
	}
	draftWhole(t, r, origin, id)
	allow()

	away := origin + ".away"
	if err := os.Rename(origin, away); err != nil {
		t.Fatal(err)
	}
	if res, err := r.DeleteWorktreeAt(id, head); err == nil {
		t.Errorf("origin gone: %+v, want an error", res)
	}
	draftWhole(t, r, away, id)
	if err := r.DeleteWorktree(id); err != nil {
		t.Errorf("unguarded delete with origin gone: %v", err)
	}
	noDraftBranches(t, r)
}

package gitrepo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// trunkTip is origin's trunk commit.
func trunkTip(t *testing.T, origin string) string {
	t.Helper()
	return originRef(t, origin, "main")
}

// hasLocalRef reports whether the main clone holds the named branch.
func hasLocalRef(r *Repo, branch string) bool {
	_, err := run(r.mainDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// TestPublish_CleanDeletesDraftAndDetails proves a validated publish lands on
// origin, reports both trunk commits, and removes the draft, its details and
// both origin branches.
func TestPublish_CleanDeletesDraftAndDetails(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "New page.\n", "Add new page")
	if !hasLocalRef(r, r.metaBranch(id)) || originRef(t, origin, r.metaBranch(id)) == "" {
		t.Fatal("fixture: the draft has no details branch")
	}
	before := trunkTip(t, origin)
	res, err := r.Publish(PublishRequest{
		Worktree: id, ExpectHead: draftHead(t, r, id), ExpectTrunk: before,
		Message: "Publish: Add new page", DeleteAfter: true, AuthorName: "ana", AuthorEmail: "ana@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishPublished || res.TrunkBefore != before || res.TrunkAfter != trunkTip(t, origin) || res.Commit != res.TrunkAfter {
		t.Fatalf("result = %+v, origin trunk %s (before %s)", res, trunkTip(t, origin), before)
	}
	if out, _ := run(origin, "log", "-1", "--format=%s", "main"); strings.TrimSpace(out) != "Publish: Add new page" {
		t.Errorf("merge subject = %q", out)
	}
	if mainHead(t, r) != res.TrunkAfter {
		t.Error("main is not level with origin")
	}
	if _, err := r.Read("", "guides/new.md"); err != nil {
		t.Errorf("published file missing: %v", err)
	}
	noDraftBranches(t, r)
	if hasLocalRef(r, r.metaBranch(id)) {
		t.Error("details branch kept locally")
	}
	for _, b := range []string{r.draftPrefix + "/" + id, r.metaBranch(id)} {
		if originRef(t, origin, b) != "" {
			t.Errorf("origin still has %s", b)
		}
	}
	if _, err := run(r.mainDir, "cat-file", "-e", "HEAD:draft.json"); err == nil {
		t.Error("details reached trunk")
	}
}

// TestPublish_MovedMergesNothing proves a draft that changed after validation
// answers moved, with trunk, origin and the draft untouched.
func TestPublish_MovedMergesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "v1\n", "Add new page")
	validated := draftHead(t, r, id)
	if _, err := r.Commit(CommitRequest{Worktree: id, Message: "More", AuthorName: "ana", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "guides/new.md", Content: []byte("v2\n")}}}); err != nil {
		t.Fatal(err)
	}
	tip := trunkTip(t, origin)
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: validated, DeleteAfter: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishMoved || res.Head != draftHead(t, r, id) {
		t.Fatalf("result = %+v", res)
	}
	if trunkTip(t, origin) != tip || mainHead(t, r) != tip || !draftExists(t, r, id) || !hasLocalRef(r, r.metaBranch(id)) {
		t.Error("a moved publish changed something")
	}
}

// TestPublish_RequiresExpectHead proves the guard cannot be skipped.
func TestPublish_RequiresExpectHead(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "x\n", "Add")
	if _, err := r.Publish(PublishRequest{Worktree: id}); err == nil {
		t.Fatal("publish without expect_head succeeded")
	}
	if _, err := r.Publish(PublishRequest{Worktree: "nope", ExpectHead: "abc"}); err == nil {
		t.Fatal("unknown draft is not an error")
	}
}

// TestPublish_TrunkMovedMergesNothing proves another clone pushing to trunk
// after validation answers trunk_moved with the new tip, and that retrying
// with that tip lands.
func TestPublish_TrunkMovedMergesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "x\n", "Add")
	validatedTrunk := trunkTip(t, origin)
	advanceOrigin(t, origin, "other.md", "other\n")
	tip := trunkTip(t, origin)
	req := PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id), ExpectTrunk: validatedTrunk, DeleteAfter: true}
	res, err := r.Publish(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishTrunkMoved || res.Trunk != tip {
		t.Fatalf("result = %+v, want trunk_moved at %s", res, tip)
	}
	if trunkTip(t, origin) != tip || !draftExists(t, r, id) {
		t.Error("a trunk_moved publish changed something")
	}
	req.ExpectTrunk = tip
	if res, err = r.Publish(req); err != nil || res.Status != PublishPublished {
		t.Fatalf("retry = %+v err=%v", res, err)
	}
}

// TestPublish_ConflictCarriesThreeVersions proves a conflict lists base,
// trunk and draft versions per file, each readable, and keeps the draft, its
// details, trunk and the main checkout as they were.
func TestPublish_ConflictCarriesThreeVersions(t *testing.T) {
	r, origin := commitFixture(t)
	baseBody, err := r.Read("", "guides/refunds.md")
	if err != nil {
		t.Fatal(err)
	}
	id := mustDraft(t, r, "guides/refunds.md", "Refunds within 30 days.\n", "Longer window")
	advanceOrigin(t, origin, "guides/refunds.md", "Refunds within 7 days.\n")
	tip := trunkTip(t, origin)
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id), DeleteAfter: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishConflict || res.Trunk != tip || len(res.Files) != 1 {
		t.Fatalf("result = %+v", res)
	}
	f := res.Files[0]
	if f.Path != "guides/refunds.md" {
		t.Errorf("path = %q", f.Path)
	}
	for name, want := range map[string][2]string{
		"base": {f.BaseVersion, string(baseBody)}, "draft": {f.DraftVersion, "Refunds within 30 days.\n"}, "trunk": {f.TrunkVersion, "Refunds within 7 days.\n"},
	} {
		got, err := r.ReadVersion(want[0])
		if err != nil || string(got) != want[1] {
			t.Errorf("%s version reads %q err=%v, want %q", name, got, err, want[1])
		}
	}
	if trunkTip(t, origin) != tip || mainHead(t, r) != tip {
		t.Error("trunk or main moved")
	}
	if out, _ := run(r.mainDir, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Errorf("main is dirty after a conflict:\n%s", out)
	}
	if !draftExists(t, r, id) || !hasLocalRef(r, r.metaBranch(id)) {
		t.Error("draft or details deleted on conflict")
	}
}

// movedOntoAFolder makes a draft whose merge git cannot abort: the draft moves
// notes.md into the folder b and edits it, and trunk edits the same line and
// has a file named b. It returns the draft.
func movedOntoAFolder(t *testing.T, r *Repo, origin string) string {
	t.Helper()
	body := func(third string) string { return "one\ntwo\n" + third + "\nfour\nfive\nsix\nseven\n" }
	advanceOrigin(t, origin, "notes.md", body("three"))
	if _, err := r.Pull(); err != nil {
		t.Fatal(err)
	}
	id := mustDraft(t, r, "b/notes.md", body("ana's three"), "Edit")
	res, err := r.Commit(CommitRequest{Worktree: id, Message: "Move", AuthorName: "ana", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpRemove, Path: "notes.md"}}})
	if err != nil || res.Status != StatusCommitted {
		t.Fatalf("move: %+v, %v", res, err)
	}
	advanceOrigin(t, origin, "notes.md", body("bea's three"))
	advanceOrigin(t, origin, "b", "A file.\n")
	return id
}

// publishesOthers proves that another person's draft can be published.
func publishesOthers(t *testing.T, r *Repo) {
	t.Helper()
	id := mustDraft(t, r, "guides/new.md", "New page.\n", "Add new page")
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	if err != nil || res.Status != PublishPublished {
		t.Errorf("the next publish: %+v, %v", res, err)
	}
}

// TestPublish_ConflictThatGitCannotAbort proves that a conflict leaves the main
// checkout clean also when "git merge --abort" refuses, so that it does not
// stop everybody's later publishes.
func TestPublish_ConflictThatGitCannotAbort(t *testing.T) {
	r, origin := commitFixture(t)
	id := movedOntoAFolder(t, r, origin)
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	if err != nil || res.Status != PublishConflict || len(res.Files) == 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if out, _ := run(r.mainDir, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Errorf("main is dirty after a conflict:\n%s", out)
	}
	if mainHead(t, r) != trunkTip(t, origin) || !draftExists(t, r, id) {
		t.Error("main moved, or the draft is gone")
	}
	publishesOthers(t, r)
}

// TestPublish_AfterAnUnfinishedMerge proves that a main checkout which was left
// in the middle of a merge recovers by itself, and keeps untracked files.
func TestPublish_AfterAnUnfinishedMerge(t *testing.T) {
	t.Run("publish", func(t *testing.T) { afterUnfinishedMerge(t, publishesOthers) })
	t.Run("pull", func(t *testing.T) {
		afterUnfinishedMerge(t, func(t *testing.T, r *Repo) {
			if _, err := r.Pull(); err != nil {
				t.Error(err)
			}
			if out, _ := run(r.mainDir, "status", "--porcelain", "-uno"); strings.TrimSpace(out) != "" {
				t.Errorf("main is dirty after a pull:\n%s", out)
			}
		})
	})
}

func afterUnfinishedMerge(t *testing.T, then func(*testing.T, *Repo)) {
	t.Helper()
	r, origin := commitFixture(t)
	id := movedOntoAFolder(t, r, origin)
	if _, err := r.Pull(); err != nil {
		t.Fatal(err)
	}
	if _, err := run(r.mainDir, "merge", "--no-ff", "-m", "m", r.draftPrefix+"/"+id); err == nil {
		t.Fatal("fixture: the merge has no conflict")
	}
	if _, err := run(r.mainDir, "merge", "--abort"); err == nil {
		t.Skip("this git can abort the merge")
	}
	mine := filepath.Join(r.mainDir, "untracked.txt")
	if err := os.WriteFile(mine, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	then(t, r)
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("an untracked file: %v", err)
	}
}

// TestMerge_NoFolderIsTakenForRenamed proves that no file is lost when ana moves
// the last file of a folder away and bea moves another one into it, whichever
// of the two is merged into the other.
func TestMerge_NoFolderIsTakenForRenamed(t *testing.T) {
	body := func(name, first string) string {
		return first + "\n" + strings.Repeat(name+" has lines of its own.\n", 12)
	}
	for _, how := range []string{"publish", "fold trunk in"} {
		t.Run(how, func(t *testing.T) {
			r, origin := commitFixture(t)
			for path, text := range map[string]string{"a/x.md": body("x", "x"), "a/y.md": body("y", "y"), "b/n.md": body("n", "n")} {
				advanceOrigin(t, origin, path, text)
			}
			if _, err := r.Pull(); err != nil {
				t.Fatal(err)
			}
			change := func(id string, ops ...CommitOp) string {
				t.Helper()
				res, err := r.Commit(CommitRequest{Worktree: id, Message: "Move", AuthorName: "ana", AuthorEmail: "ana@example.com", Ops: ops})
				if err != nil || res.Status != StatusCommitted {
					t.Fatalf("commit: %+v, %v", res, err)
				}
				return res.Worktree
			}
			ana := change("", CommitOp{Op: OpWrite, Path: "a/x.md", Content: []byte(body("x", "ana's x"))},
				CommitOp{Op: OpWrite, Path: "a/n.md", Content: []byte(body("n", "n"))}, CommitOp{Op: OpRemove, Path: "b/n.md"})
			bea := change("", CommitOp{Op: OpWrite, Path: "b/x.md", Content: []byte(body("x", "x"))}, CommitOp{Op: OpRemove, Path: "a/x.md"})
			if res, err := r.Publish(PublishRequest{Worktree: bea, ExpectHead: draftHead(t, r, bea)}); err != nil || res.Status != PublishPublished {
				t.Fatalf("bea's publish: %+v, %v", res, err)
			}
			if how != "publish" {
				res, err := r.Commit(CommitRequest{Worktree: ana, MergeTrunk: trunkTip(t, origin), Message: "Fold", AuthorEmail: "ana@example.com"})
				if err != nil || res.Status != StatusCommitted {
					t.Fatalf("fold: %+v, %v", res, err)
				}
			}
			if res, err := r.Publish(PublishRequest{Worktree: ana, ExpectHead: draftHead(t, r, ana)}); err != nil || res.Status != PublishPublished {
				t.Fatalf("ana's publish: %+v, %v", res, err)
			}
			for path, want := range map[string]string{"a/y.md": body("y", "y"), "a/n.md": body("n", "n"), "b/x.md": body("x", "ana's x")} {
				if got, err := r.Read("", path); err != nil || string(got) != want {
					t.Errorf("%s reads %.20q, %v", path, got, err)
				}
			}
		})
	}
}

// TestPublish_ConflictDeleteVsEditHasEmptyVersion proves a side without the
// file reports an empty version.
func TestPublish_ConflictDeleteVsEditHasEmptyVersion(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/old.md", "Edited.\n", "Edit old")
	other := filepath.Join(t.TempDir(), "other")
	gitOut(t, filepath.Dir(other), "clone", "-q", "file://"+origin, other)
	gitOut(t, other, "rm", "-q", "guides/old.md")
	gitOut(t, other, "commit", "-q", "-m", "Remove old")
	gitOut(t, other, "push", "-q", "origin", "main")
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != PublishConflict || len(res.Files) != 1 {
		t.Fatalf("result = %+v", res)
	}
	f := res.Files[0]
	if f.TrunkVersion != "" || f.BaseVersion == "" || f.DraftVersion == "" {
		t.Errorf("versions = %+v, want trunk empty, base and draft set", f)
	}
}

// TestPublish_PushRejectedResetsMainAndKeepsDraft proves a refused push is an
// error, resets main to origin, and keeps the draft and its details.
func TestPublish_PushRejectedResetsMainAndKeepsDraft(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "x\n", "Add")
	rejectMainPushes(t, origin)
	tip := trunkTip(t, origin)
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id), DeleteAfter: true})
	if err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("result = %+v err=%v, want a did-not-land error", res, err)
	}
	if mainHead(t, r) != tip || trunkTip(t, origin) != tip {
		t.Error("main did not return to origin's head")
	}
	if _, err := r.Read("", "guides/new.md"); err == nil {
		t.Error("unpublished file visible on main")
	}
	if !draftExists(t, r, id) || !hasLocalRef(r, r.metaBranch(id)) || originRef(t, origin, r.metaBranch(id)) == "" {
		t.Error("draft or details lost after a failed publish")
	}
	if _, err := os.Stat(filepath.Join(r.mainDir, ".git", "MERGE_HEAD")); err == nil {
		t.Error("merge left in progress")
	}
}

// TestPublish_KeepsDraftWithoutDeleteAfter proves delete_after false leaves
// the draft and details after a landed publish, and that the old Merge
// answers the same shape on the shared path.
func TestPublish_KeepsDraftWithoutDeleteAfter(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "guides/new.md", "x\n", "Add")
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	if err != nil || res.Status != PublishPublished {
		t.Fatalf("result = %+v err=%v", res, err)
	}
	if !draftExists(t, r, id) || !hasLocalRef(r, r.metaBranch(id)) {
		t.Error("draft deleted without delete_after")
	}
	id2 := mustDraft(t, r, "guides/two.md", "y\n", "Add two")
	mr, err := r.Merge(id2, true, "ana", "ana@example.com")
	if err != nil || !mr.Merged || mr.Commit == "" {
		t.Fatalf("Merge = %+v err=%v", mr, err)
	}
	if draftExists(t, r, id2) || hasLocalRef(r, r.metaBranch(id2)) {
		t.Error("Merge with deleteAfter kept the draft or details")
	}
}

// TestPublisherThatDies is not a test but the program that diesInAPublish starts.
func TestPublisherThatDies(t *testing.T) {
	dir := os.Getenv("DIES_IN")
	if dir == "" {
		t.Skip("run by diesInAPublish")
	}
	r, err := Open(Config{URL: os.Getenv("DIES_URL"), Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\nrm -f \"$0\"\nkill -9 " + strconv.Itoa(os.Getpid()) + "\nexit 1\n"
	if err := os.MkdirAll(filepath.Join(r.mainDir, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.mainDir, ".git", "hooks", "pre-push"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	id := os.Getenv("DIES_DRAFT")
	res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)})
	t.Fatalf("lived to say %+v, %v", res, err)
}

// diesInAPublish has another program publish draft id from r's clone and be killed when
// it has merged and is about to push.
func diesInAPublish(t *testing.T, r *Repo, origin, id string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPublisherThatDies$")
	cmd.Env = append(os.Environ(), "DIES_IN="+filepath.Dir(r.mainDir), "DIES_URL=file://"+origin, "DIES_DRAFT="+id)
	out, err := cmd.CombinedOutput()
	if mainHead(t, r) == originRef(t, origin, "main") || strings.Contains(string(out), "lived") {
		t.Fatalf("no merge was left: %v\n%s", err, out)
	}
}

// A publish that the plugin did not live to push is not published: readers do not keep it,
// and somebody else's publish does not take it along, also when origin has moved on.
func TestPublish_EndedBeforeThePush(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, then := range []string{"start", "pull", "publish"} {
			t.Run(fmt.Sprintf("%s, origin moved %v", then, moved), func(t *testing.T) {
				r, origin := commitFixture(t)
				alpha := mustDraft(t, r, "a.md", "a\n", "Alpha page")
				beta := mustDraft(t, r, "b.md", "b\n", "Beta page")
				diesInAPublish(t, r, origin, alpha)
				if moved {
					advanceOrigin(t, origin, "news.md", "news\n")
				}
				switch then {
				case "start":
					var err error
					if r, err = Open(Config{URL: "file://" + origin, Dir: filepath.Dir(r.mainDir)}); err != nil {
						t.Fatal(err)
					}
					if got, err := r.Read("", "a.md"); err == nil {
						t.Errorf("the first reader is given %q", got)
					}
				case "pull":
					if changed, err := r.Pull(); err != nil || !changed || mainHead(t, r) != originRef(t, origin, "main") {
						t.Errorf("the pull says %v, %v", changed, err)
					}
				}
				if res, err := r.Publish(PublishRequest{Worktree: beta, ExpectHead: draftHead(t, r, beta)}); err != nil || res.Status != PublishPublished {
					t.Fatalf("says %+v, %v", res, err)
				}
				if _, err := run(origin, "cat-file", "-e", "main:a.md"); err == nil {
					t.Error("the other draft was published with it")
				}
				if res, err := r.Publish(PublishRequest{Worktree: alpha, ExpectHead: draftHead(t, r, alpha)}); err != nil || res.Status != PublishPublished {
					t.Errorf("the other draft: %+v, %v", res, err)
				}
			})
		}
	}
}

// Where origin's history was rewritten a pull changes nothing, however often it runs.
func TestPull_OriginRewritten(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	if res, err := r.Publish(PublishRequest{Worktree: id, ExpectHead: draftHead(t, r, id)}); err != nil || res.Status != PublishPublished {
		t.Fatalf("says %+v, %v", res, err)
	}
	was := mainHead(t, r)
	gitOut(t, origin, "update-ref", "refs/heads/main", was+"^1")
	for range 2 {
		_, _ = r.Pull()
		if now := mainHead(t, r); now != was {
			t.Fatalf("main is at %s, was at %s", now, was)
		}
	}
	advanceOrigin(t, origin, "news.md", "news\n")
	for range 2 {
		if _, err := r.Pull(); err == nil || mainHead(t, r) != was {
			t.Errorf("says %v; main is at %s, was at %s", err, mainHead(t, r), was)
		}
	}
	if err := r.Follow(); err != nil || mainHead(t, r) != originRef(t, origin, "main") {
		t.Errorf("follow says %v", err)
	}
}

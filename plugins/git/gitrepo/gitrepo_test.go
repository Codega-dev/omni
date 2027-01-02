package gitrepo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// seedGit runs a git command in dir with a fixed identity, failing the
// test on error. Used to build the throwaway origin.
func seedGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=seed", "GIT_AUTHOR_EMAIL=seed@x",
		"GIT_COMMITTER_NAME=seed", "GIT_COMMITTER_EMAIL=seed@x")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// setupOrigin builds a bare origin with one commit on `main` and
// returns its path. Everything is local — no network.
func setupOrigin(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "-b", "main", seed).CombinedOutput(); err != nil {
		t.Skipf("git init unsupported here: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit(t, seed, "add", "README.md")
	seedGit(t, seed, "commit", "-m", "init")
	if out, err := exec.Command("git", "init", "--bare", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v %s", err, out)
	}
	seedGit(t, origin, "config", "uploadpack.allowFilter", "true")
	seedGit(t, seed, "remote", "add", "origin", origin)
	seedGit(t, seed, "push", "origin", "main")
	// A bare repo created with `git init --bare` keeps HEAD pointing at
	// its own default branch (often master), so a fresh clone would
	// check out the wrong/unborn branch. Point origin's HEAD at main so
	// clones resolve correctly — a real remote (GitLab) already does.
	seedGit(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")
	return origin
}

// TestGitRepo_History proves Log lists touching commits newest-first and
// Show returns the per-commit diff, while untouched paths read empty.
func TestGitRepo_History(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	res, err := r.Write("", "docs/hist.md", []byte("v1\n"), "Ada", "ada@x", "Add hist")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	// Ride the forked draft: both commits land on one branch.
	if _, err := r.Write(res.Worktree, "docs/hist.md", []byte("v2\n"), "Bo Berg", "bo@x", "Revise hist"); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Main never sees draft commits — history reads the worktree.
	mainLog, err := r.Log("", "docs/hist.md", 10)
	if err != nil {
		t.Fatalf("Log main: %v", err)
	}
	if len(mainLog) != 0 {
		t.Errorf("main history = %d entries, want 0 (drafts are invisible there)", len(mainLog))
	}
	log, err := r.Log(res.Worktree, "docs/hist.md", 10)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(log) != 2 {
		t.Fatalf("log entries = %d, want 2", len(log))
	}
	if log[0].Message != "Revise hist" || log[1].Message != "Add hist" {
		t.Errorf("order/messages = %+v, want newest first", log)
	}
	if log[0].Author != "Bo Berg" || log[1].Author != "Ada" {
		t.Errorf("authors = %+v", log)
	}
	if len(log[0].Sha) != 40 || log[0].Date == "" {
		t.Errorf("entry missing sha/date: %+v", log[0])
	}
	diff, err := r.Show(res.Worktree, log[0].Sha, "docs/hist.md")
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !strings.Contains(diff, "+v2") {
		t.Errorf("diff missing +v2 line:\n%s", diff)
	}
	empty, err := r.Log(res.Worktree, "docs/untouched.md", 10)
	if err != nil {
		t.Fatalf("Log untouched: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("untouched path history = %d entries, want 0", len(empty))
	}
	if _, err := r.Show(res.Worktree, "not-a-sha!!", "docs/hist.md"); err == nil {
		t.Error("Show with invalid sha succeeded")
	}
	if _, err := r.Log("wt-nope", "docs/hist.md", 10); err == nil {
		t.Error("Log on unknown worktree succeeded")
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct{ in, want string }{
		// Credentialed HTTPS — the password must go.
		{"https://oauth2:glpat-SECRET@gitlab.com/org/repo.git", "https://oauth2:***@gitlab.com/org/repo.git"},
		{"https://x-token:abc123@github.com/o/r.git", "https://x-token:***@github.com/o/r.git"},
		// Embedded in free-form git stderr.
		{"fatal: could not read from https://u:p@gitlab.com/o/r.git: bad", "fatal: could not read from https://u:***@gitlab.com/o/r.git: bad"},
		// No secret — must pass through untouched.
		{"git@gitlab.com:org/repo.git", "git@gitlab.com:org/repo.git"},
		{"ssh://git@gitlab.com/org/repo.git", "ssh://git@gitlab.com/org/repo.git"},
		{"https://gitlab.com/org/repo.git", "https://gitlab.com/org/repo.git"},
		{"clone -c core.autocrlf=false", "clone -c core.autocrlf=false"},
	}
	for _, c := range cases {
		if got := RedactURL(c.in); got != c.want {
			t.Errorf("RedactURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestGitRepo_RoundTrip(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if r.DefaultBranch() != "main" {
		t.Fatalf("default branch = %q, want main", r.DefaultBranch())
	}

	// Read main.
	got, err := r.Read("", "README.md")
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("Read main: %q err=%v", got, err)
	}

	// Write with no worktree → creates one named ada-<slug>.
	res, err := r.Write("", "docs/new.md", []byte("a new doc\n"),
		"Ada Lovelace", "ada@example.com", "Add new doc")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if res.Worktree != "ada-add-new-doc" {
		t.Errorf("worktree id = %q, want ada-add-new-doc", res.Worktree)
	}
	if res.Commit == "" {
		t.Error("empty commit sha")
	}

	// List shows the draft.
	wts, err := r.Worktrees()
	if err != nil {
		t.Fatalf("Worktrees: %v", err)
	}
	if len(wts) != 1 || wts[0].ID != "ada-add-new-doc" {
		t.Fatalf("worktrees = %+v", wts)
	}

	// Read the new file from the draft worktree (and confirm main can't see it yet).
	got, err = r.Read(res.Worktree, "docs/new.md")
	if err != nil || string(got) != "a new doc\n" {
		t.Errorf("Read draft: %q err=%v", got, err)
	}
	if _, err := r.Read("", "docs/new.md"); err == nil {
		t.Error("main should not see the draft file before merge")
	}

	// Merge into main, delete the draft after.
	mr, err := r.Merge(res.Worktree, true, "Ada Lovelace", "ada@example.com")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !mr.Merged || mr.Conflict {
		t.Fatalf("merge result = %+v", mr)
	}
	// Now main has it.
	got, err = r.Read("", "docs/new.md")
	if err != nil || string(got) != "a new doc\n" {
		t.Errorf("Read main after merge: %q err=%v", got, err)
	}
	// Draft is gone.
	if wts, _ := r.Worktrees(); len(wts) != 0 {
		t.Errorf("worktrees after merge+delete = %+v", wts)
	}
}

// TestGitRepo_ReadMissingNamesOnlyThePath: the error reaches people, so it does not
// say where the server keeps the repository.
func TestGitRepo_ReadMissingNamesOnlyThePath(t *testing.T) {
	r, err := Open(Config{URL: setupOrigin(t), Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, err = r.Read("", "docs/gone.md")
	if !errors.Is(err, os.ErrNotExist) || err.Error() != "open docs/gone.md: no such file or directory" {
		t.Errorf("Read = %v", err)
	}
}

func TestGitRepo_ReadDir(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Root of main has README.md.
	entries, err := r.ReadDir("", "")
	if err != nil {
		t.Fatalf("ReadDir root: %v", err)
	}
	found := false
	for _, e := range entries {
		if e.Name == "README.md" && !e.IsDir {
			found = true
		}
		if e.Name == ".git" {
			t.Error(".git must be excluded from ReadDir results")
		}
	}
	if !found {
		t.Errorf("ReadDir root = %+v; want README.md entry", entries)
	}

	// Write a file into a subdirectory in a draft, then ReadDir the subdir.
	res, err := r.Write("", "docs/guide.md", []byte("guide\n"), "ann", "ann@x", "Add guide")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	sub, err := r.ReadDir(res.Worktree, "docs")
	if err != nil {
		t.Fatalf("ReadDir docs/: %v", err)
	}
	if len(sub) != 1 || sub[0].Name != "guide.md" {
		t.Errorf("ReadDir docs = %+v; want [{guide.md}]", sub)
	}

	// "/" and "" are both valid roots.
	rootSlash, err := r.ReadDir(res.Worktree, "/")
	if err != nil {
		t.Fatalf("ReadDir /: %v", err)
	}
	if len(rootSlash) == 0 {
		t.Error("ReadDir / returned empty; expected at least README.md and docs/")
	}
}

func TestGitRepo_Remove(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write a file into a draft, then remove it.
	res, err := r.Write("", "temp.md", []byte("temp\n"), "ann", "ann@x", "Add temp")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := r.Remove(res.Worktree, "temp.md", "ann", "ann@x"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	// File is gone from the draft.
	if _, err := r.Read(res.Worktree, "temp.md"); err == nil {
		t.Error("Read after Remove should fail")
	}

	// Remove on default branch is rejected.
	if err := r.Remove("", "README.md", "ann", "ann@x"); err == nil {
		t.Error("Remove on default branch must return an error")
	}
}

func TestGitRepo_Rename(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write a file, then rename it within the same draft.
	res, err := r.Write("", "old.md", []byte("content\n"), "ann", "ann@x", "Add old")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := r.Rename(res.Worktree, "old.md", "new.md", "ann", "ann@x"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := r.Read(res.Worktree, "old.md"); err == nil {
		t.Error("Read old path after Rename should fail")
	}
	got, err := r.Read(res.Worktree, "new.md")
	if err != nil || string(got) != "content\n" {
		t.Errorf("Read new path after Rename: %q err=%v", got, err)
	}

	// Rename on default branch is rejected.
	if err := r.Rename("", "README.md", "RENAMED.md", "ann", "ann@x"); err == nil {
		t.Error("Rename on default branch must return an error")
	}
}

func TestGitRepo_MergeConflictFails(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Two drafts edit the same file off the same base.
	a, err := r.Write("", "README.md", []byte("hello from A\n"), "ann", "ann@x", "Edit A")
	if err != nil {
		t.Fatalf("write A: %v", err)
	}
	b, err := r.Write("", "README.md", []byte("hello from B\n"), "bob", "bob@x", "Edit B")
	if err != nil {
		t.Fatalf("write B: %v", err)
	}

	// First merge succeeds.
	if mr, err := r.Merge(a.Worktree, false, "ann", "ann@x"); err != nil || !mr.Merged {
		t.Fatalf("merge A: %+v err=%v", mr, err)
	}
	// Second conflicts and is reported (main stays clean).
	mr, err := r.Merge(b.Worktree, false, "bob", "bob@x")
	if err != nil {
		t.Fatalf("merge B returned error (should report conflict, not error): %v", err)
	}
	if !mr.Conflict {
		t.Fatalf("expected conflict, got %+v", mr)
	}
	found := false
	for _, f := range mr.Files {
		if strings.HasSuffix(f, "README.md") {
			found = true
		}
	}
	if !found {
		t.Errorf("conflict files = %v, want README.md", mr.Files)
	}
	// main is clean and still merged A's content.
	got, _ := r.Read("", "README.md")
	if string(got) != "hello from A\n" {
		t.Errorf("main after aborted conflict = %q, want A's content", got)
	}
}

// originHead returns the SHA of branch in the bare origin.
func originHead(t *testing.T, origin, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", origin, "rev-parse", "refs/heads/"+branch).Output()
	if err != nil {
		t.Fatalf("origin rev-parse %s: %v", branch, err)
	}
	return strings.TrimSpace(string(out))
}

// mainHead returns the SHA of the main checkout's HEAD.
func mainHead(t *testing.T, r *Repo) string {
	t.Helper()
	out, err := run(r.mainDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// advanceOrigin commits a new file on origin's main through a separate clone,
// the way another editor's publish would.
func advanceOrigin(t *testing.T, origin, file, content string) {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	if out, err := exec.Command("git", "clone", origin, other).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(other, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit(t, other, "add", file)
	seedGit(t, other, "commit", "-m", "other "+file)
	seedGit(t, other, "push", "origin", "main")
}

// draftExists reports whether the draft's worktree dir and local branch survive.
func draftExists(t *testing.T, r *Repo, id string) bool {
	t.Helper()
	if _, err := os.Stat(filepath.Join(r.worktreeRoot, id)); err != nil {
		return false
	}
	_, err := run(r.mainDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.draftPrefix+"/"+id)
	return err == nil
}

// TestGitRepo_MergePublishesCleanly proves a clean publish merges, pushes to
// origin, leaves main level with origin, and deletes the draft.
func TestGitRepo_MergePublishesCleanly(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	w, err := r.Write("", "new.md", []byte("new\n"), "ann", "ann@x", "Add new")
	if err != nil {
		t.Fatal(err)
	}
	mr, err := r.Merge(w.Worktree, true, "ann", "ann@x")
	if err != nil || !mr.Merged || mr.Conflict {
		t.Fatalf("merge = %+v err=%v", mr, err)
	}
	if got := originHead(t, origin, "main"); got != mainHead(t, r) || got != mr.Commit {
		t.Errorf("origin=%s main=%s commit=%s, want all equal", got, mainHead(t, r), mr.Commit)
	}
	if draftExists(t, r, w.Worktree) {
		t.Error("delete_after left the draft behind")
	}
}

// TestGitRepo_MergeConflictKeepsDraftAndMain proves a conflict names the
// files, leaves main equal to origin, keeps the draft even with delete_after,
// and does not push.
func TestGitRepo_MergeConflictKeepsDraftAndMain(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := r.Write("", "README.md", []byte("A\n"), "ann", "ann@x", "Edit A")
	b, _ := r.Write("", "README.md", []byte("B\n"), "bob", "bob@x", "Edit B")
	if mr, err := r.Merge(a.Worktree, true, "ann", "ann@x"); err != nil || !mr.Merged {
		t.Fatalf("merge A: %+v %v", mr, err)
	}
	before := originHead(t, origin, "main")
	mr, err := r.Merge(b.Worktree, true, "bob", "bob@x")
	if err != nil || !mr.Conflict || len(mr.Files) != 1 || mr.Files[0] != "README.md" {
		t.Fatalf("merge B = %+v err=%v, want conflict on README.md", mr, err)
	}
	if mainHead(t, r) != before || originHead(t, origin, "main") != before {
		t.Error("main or origin moved on a conflicted merge")
	}
	if out, _ := run(r.mainDir, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Errorf("main not clean: %q", out)
	}
	if !draftExists(t, r, b.Worktree) {
		t.Error("conflicted draft was deleted")
	}
}

// TestGitRepo_MergeFetchesOriginFirst proves a publish merges against
// current origin: a non-conflicting change another editor pushed meanwhile is
// kept, and the published tree holds both.
func TestGitRepo_MergeFetchesOriginFirst(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	w, _ := r.Write("", "mine.md", []byte("mine\n"), "ann", "ann@x", "Add mine")
	advanceOrigin(t, origin, "theirs.md", "theirs\n") // origin moves; Pull has not run

	mr, err := r.Merge(w.Worktree, true, "ann", "ann@x")
	if err != nil || !mr.Merged {
		t.Fatalf("merge = %+v err=%v", mr, err)
	}
	for _, f := range []string{"mine.md", "theirs.md"} {
		if _, err := r.Read("", f); err != nil {
			t.Errorf("main lacks %s: %v", f, err)
		}
	}
	if originHead(t, origin, "main") != mainHead(t, r) {
		t.Error("origin and main differ after publish")
	}
}

// TestGitRepo_MergeRecoversDivergedMain proves a main checkout holding a
// local-only commit (the aftermath of an old failed push) is put back on
// origin before merging, so the stray commit never reaches origin.
func TestGitRepo_MergeRecoversDivergedMain(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	w, _ := r.Write("", "mine.md", []byte("mine\n"), "ann", "ann@x", "Add mine")
	if err := os.WriteFile(filepath.Join(r.mainDir, "stray.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit(t, r.mainDir, "add", "stray.md")
	seedGit(t, r.mainDir, "commit", "-m", "stray local commit")
	advanceOrigin(t, origin, "theirs.md", "theirs\n") // diverge: ff-only cannot work

	if mr, err := r.Merge(w.Worktree, true, "ann", "ann@x"); err != nil || !mr.Merged {
		t.Fatalf("merge = %+v err=%v", mr, err)
	}
	if _, err := r.Read("", "stray.md"); err == nil {
		t.Error("stray local-only commit survived into main")
	}
	if _, err := r.Read("", "theirs.md"); err != nil {
		t.Errorf("origin's change missing: %v", err)
	}
	if originHead(t, origin, "main") != mainHead(t, r) {
		t.Error("origin and main differ")
	}
}

// rejectMainPushes installs a pre-receive hook on the bare origin that
// refuses updates to refs/heads/main but allows draft branches.
func rejectMainPushes(t *testing.T, origin string) {
	t.Helper()
	hook := "#!/bin/sh\nwhile read old new ref; do\n  if [ \"$ref\" = refs/heads/main ]; then echo 'main is protected' >&2; exit 1; fi\ndone\n"
	if err := os.MkdirAll(filepath.Join(origin, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestGitRepo_MergePushRejectedResetsMain proves a push origin rejects leaves
// main reset to origin (no local-only commit), keeps the draft, and returns an
// error saying the publish did not land; the next Pull still works.
func TestGitRepo_MergePushRejectedResetsMain(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	w, err := r.Write("", "new.md", []byte("new\n"), "ann", "ann@x", "Add new")
	if err != nil {
		t.Fatal(err)
	}
	rejectMainPushes(t, origin)
	before := originHead(t, origin, "main")

	mr, err := r.Merge(w.Worktree, true, "ann", "ann@x")
	if err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("merge = %+v err=%v, want a did-not-land error", mr, err)
	}
	if mr.Merged {
		t.Errorf("result reports Merged on a failed push: %+v", mr)
	}
	if mainHead(t, r) != before || originHead(t, origin, "main") != before {
		t.Error("main did not return to origin's head")
	}
	if _, err := r.Read("", "new.md"); err == nil {
		t.Error("unpublished file is visible on main")
	}
	if !draftExists(t, r, w.Worktree) {
		t.Error("draft was deleted after a failed publish")
	}
	if _, err := r.Pull(); err != nil {
		t.Errorf("Pull after failed publish: %v", err)
	}
}

// TestGitRepo_MergeUnknownDraftIsError proves a missing draft is an error,
// not a conflict with no files.
func TestGitRepo_MergeUnknownDraftIsError(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	mr, err := r.Merge("nope", false, "ann", "ann@x")
	if err == nil || mr.Conflict {
		t.Errorf("merge = %+v err=%v, want an error", mr, err)
	}
}

// openPartial opens a Repo on a partial clone (file:// honours --filter; Open
// no longer makes shallow clones, so these publish tests now cover the
// partial clone the plugin actually serves).
func openPartial(t *testing.T, origin string) *Repo {
	t.Helper()
	r, err := Open(Config{URL: "file://" + origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := run(r.mainDir, "config", "remote.origin.promisor"); strings.TrimSpace(out) != "true" {
		t.Fatalf("clone is not partial: %q", out)
	}
	return r
}

// TestGitRepo_MergeShallowOriginAdvancedAfterDraft proves a publish works on a
// shallow clone when origin moved after the draft was committed.
func TestGitRepo_MergeShallowOriginAdvancedAfterDraft(t *testing.T) {
	origin := setupOrigin(t)
	r := openPartial(t, origin)
	w, err := r.Write("", "mine.md", []byte("mine\n"), "ann", "ann@x", "Add mine")
	if err != nil {
		t.Fatal(err)
	}
	advanceOrigin(t, origin, "theirs.md", "theirs\n")
	mr, err := r.Merge(w.Worktree, true, "ann", "ann@x")
	if err != nil || !mr.Merged {
		t.Fatalf("merge = %+v err=%v", mr, err)
	}
	for _, f := range []string{"mine.md", "theirs.md"} {
		if _, err := r.Read("", f); err != nil {
			t.Errorf("main lacks %s: %v", f, err)
		}
	}
	if originHead(t, origin, "main") != mainHead(t, r) {
		t.Error("origin and main differ")
	}
}

// TestGitRepo_MergeShallowOriginAdvancedBeforeAndAfterDraft proves it also
// works when origin advanced before the draft was cut (the draft branches from
// the shallow tip after a Pull) and then advanced again.
func TestGitRepo_MergeShallowOriginAdvancedBeforeAndAfterDraft(t *testing.T) {
	origin := setupOrigin(t)
	r := openPartial(t, origin)
	advanceOrigin(t, origin, "one.md", "1\n")
	if changed, err := r.Pull(); err != nil || !changed {
		t.Fatalf("Pull = %v, %v", changed, err)
	}
	w, err := r.Write("", "mine.md", []byte("mine\n"), "ann", "ann@x", "Add mine")
	if err != nil {
		t.Fatal(err)
	}
	advanceOrigin(t, origin, "two.md", "2\n")
	mr, err := r.Merge(w.Worktree, true, "ann", "ann@x")
	if err != nil || !mr.Merged {
		t.Fatalf("merge = %+v err=%v", mr, err)
	}
	for _, f := range []string{"mine.md", "one.md", "two.md"} {
		if _, err := r.Read("", f); err != nil {
			t.Errorf("main lacks %s: %v", f, err)
		}
	}
}

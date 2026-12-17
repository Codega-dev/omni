package gitrepo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// commitFixture builds a bare file:// origin that accepts partial-clone
// filters and logs every push (one line per receive, however many refs), and
// opens a Repo on it. The fixture asserts the clone is partial, so every
// Commit test runs on the clone the plugin actually serves.
func commitFixture(t *testing.T) (r *Repo, origin string) {
	t.Helper()
	url, _ := filterOrigin(t)
	origin = strings.TrimPrefix(url, "file://")
	hook := "#!/bin/sh\necho push >> pushes.log\n"
	if err := os.WriteFile(filepath.Join(origin, "hooks", "post-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	// filterOrigin has README.md, docs/a.md, docs/b.md and img/pic.png.
	// Add a guides folder so the tests read like a wiki.
	seed := filepath.Join(t.TempDir(), "seed2")
	gitOut(t, filepath.Dir(seed), "clone", "-q", url, seed)
	for p, body := range map[string]string{
		"guides/refunds.md": "Refunds within 14 days.\n",
		"guides/old.md":     "An old page.\n",
	} {
		full := filepath.Join(seed, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-q", "-m", "Add guides")
	gitOut(t, seed, "push", "-q", "origin", "main")
	_ = os.Remove(filepath.Join(origin, "pushes.log"))

	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := run(r.mainDir, "config", "remote.origin.promisor"); strings.TrimSpace(out) != "true" {
		t.Fatalf("clone is not partial: %q", out)
	}
	return r, origin
}

// pushCount is how many pushes origin received since the fixture was built.
func pushCount(t *testing.T, origin string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(origin, "pushes.log"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// originRef returns branch's commit on origin, or "" if origin lacks it.
func originRef(t *testing.T, origin, branch string) string {
	t.Helper()
	out, err := run(origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// draftHead returns a draft worktree's HEAD.
func draftHead(t *testing.T, r *Repo, id string) string {
	t.Helper()
	out, err := run(filepath.Join(r.worktreeRoot, id), "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// draftClean fails the test if a draft worktree has uncommitted changes.
func draftClean(t *testing.T, r *Repo, id string) {
	t.Helper()
	out, err := run(filepath.Join(r.worktreeRoot, id), "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("draft %s is dirty:\n%s", id, out)
	}
}

// trunkVersions maps each trunk path to its version.
func trunkVersions(t *testing.T, r *Repo) map[string]string {
	t.Helper()
	ls, err := r.Ls("", "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range ls.Files {
		out[f.Path] = f.Version
	}
	return out
}

func strp(s string) *string { return &s }

// mustDraft creates a draft with one write and returns its id.
func mustDraft(t *testing.T, r *Repo, path, body, message string) string {
	t.Helper()
	w, err := r.Write("", path, []byte(body), "ana", "ana@example.com", message)
	if err != nil {
		t.Fatal(err)
	}
	return w.Worktree
}

// noDraftBranches fails the test if any local draft branch or worktree exists.
func noDraftBranches(t *testing.T, r *Repo) {
	t.Helper()
	out, _ := run(r.mainDir, "for-each-ref", "--format=%(refname)", "refs/heads/"+r.draftPrefix+"/")
	if strings.TrimSpace(out) != "" {
		t.Errorf("draft branches left behind: %s", out)
	}
	if entries, _ := os.ReadDir(r.worktreeRoot); len(entries) != 0 {
		t.Errorf("worktree dirs left behind: %v", entries)
	}
}

// TestCommit_ThreeOpsOneCommitOnePush proves several ops land as one commit
// and one push, on a partial clone, with bases taken from git.ls, and that the
// answer's versions are the new blob ids.
func TestCommit_ThreeOpsOneCommitOnePush(t *testing.T) {
	r, origin := commitFixture(t)
	v := trunkVersions(t, r)
	trunk := mainHead(t, r)
	before := pushCount(t, origin)

	refunds := []byte("Refunds within 30 days.\n")
	page := []byte("---\ntitle: New page\n---\nHello.\n")
	res, err := r.Commit(CommitRequest{
		Message: "Fix the refund window\n\nLonger body.", AuthorName: "Ana", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "guides/refunds.md", Content: refunds, Base: strp(v["guides/refunds.md"])},
			{Op: OpWrite, Path: "guides/new-page.md", Content: page, Base: strp("")},
			{Op: OpRemove, Path: "guides/old.md", Base: strp(v["guides/old.md"])},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusCommitted || !res.Created || !res.Pushed {
		t.Fatalf("result = %+v", res)
	}
	if res.Worktree != "ana-fix-the-refund-window" || res.Branch != "garnish-draft/ana-fix-the-refund-window" {
		t.Errorf("worktree/branch = %q %q", res.Worktree, res.Branch)
	}
	if got := pushCount(t, origin) - before; got != 1 {
		t.Errorf("pushes = %d, want 1", got)
	}
	if originRef(t, origin, res.Branch) != res.Commit {
		t.Error("origin's draft branch is not the commit")
	}
	if n := gitOut(t, origin, "rev-list", "--count", trunk+".."+res.Commit); n != "1" {
		t.Errorf("commits on the draft = %s, want 1", n)
	}
	want := map[string]string{
		"guides/refunds.md":  Version(refunds),
		"guides/new-page.md": Version(page),
		"guides/old.md":      "",
	}
	for p, wv := range want {
		if res.Versions[p] != wv {
			t.Errorf("versions[%s] = %q, want %q", p, res.Versions[p], wv)
		}
	}
	tree := gitOut(t, origin, "ls-tree", "-r", "--name-only", res.Commit)
	if !strings.Contains(tree, "guides/new-page.md") || strings.Contains(tree, "guides/old.md") {
		t.Errorf("origin tree:\n%s", tree)
	}
	draftClean(t, r, res.Worktree)
	if mainHead(t, r) != trunk {
		t.Error("the main checkout moved")
	}

	// A second commit on the draft, guarded by expect_head, adds one more.
	res2, err := r.Commit(CommitRequest{
		Worktree: res.Worktree, ExpectHead: res.Commit, Message: "Tidy",
		AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "guides/refunds.md", Content: []byte("x\n"), Base: strp(Version(refunds))},
			{Op: OpRemove, Path: "docs"},
		},
	})
	if err != nil || res2.Status != StatusCommitted || res2.Created {
		t.Fatalf("second commit = %+v, %v", res2, err)
	}
	if got := pushCount(t, origin) - before; got != 2 {
		t.Errorf("pushes = %d, want 2", got)
	}
	if n := gitOut(t, origin, "rev-list", "--count", res.Commit+".."+res2.Commit); n != "1" {
		t.Errorf("second commit count = %s, want 1", n)
	}
	if _, err := r.Read(res.Worktree, "docs/a.md"); err == nil {
		t.Error("folder remove left docs/a.md")
	}
}

// TestCommit_StaleWritesNothing proves one stale base refuses the whole
// commit, for a new draft and an existing one, and covers a create over an
// existing file and a remove of a changed file.
func TestCommit_StaleWritesNothing(t *testing.T) {
	r, origin := commitFixture(t)
	v := trunkVersions(t, r)
	trunk := mainHead(t, r)
	before := pushCount(t, origin)

	// New draft: one good base, one stale.
	res, err := r.Commit(CommitRequest{
		Message: "Two files", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "guides/refunds.md", Content: []byte("a\n"), Base: strp(v["guides/refunds.md"])},
			{Op: OpWrite, Path: "docs/a.md", Content: []byte("b\n"), Base: strp(Version([]byte("alpha\n")))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStale || res.Worktree != "" || res.Head != trunk {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Stale) != 1 || res.Stale[0].Path != "docs/a.md" || res.Stale[0].Current != v["docs/a.md"] {
		t.Errorf("stale = %+v", res.Stale)
	}
	noDraftBranches(t, r)

	// Create (base "") over an existing file is stale.
	res, err = r.Commit(CommitRequest{
		Message: "Create", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "README.md", Content: []byte("x\n"), Base: strp("")}},
	})
	if err != nil || res.Status != StatusStale || res.Stale[0].Current != v["README.md"] || res.Stale[0].Base != "" {
		t.Fatalf("create over existing = %+v, %v", res, err)
	}
	noDraftBranches(t, r)
	if pushCount(t, origin) != before {
		t.Error("a stale commit pushed")
	}

	// Existing draft: remove of a file the draft changed since it was read.
	id := mustDraft(t, r, "docs/a.md", "changed\n", "Change a")
	head := draftHead(t, r, id)
	before = pushCount(t, origin)
	res, err = r.Commit(CommitRequest{
		Worktree: id, Message: "Remove a", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "docs/b.md", Content: []byte("b2\n"), Base: strp(v["docs/b.md"])},
			{Op: OpRemove, Path: "docs/a.md", Base: strp(v["docs/a.md"])},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStale || res.Worktree != id || res.Head != head {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Stale) != 1 || res.Stale[0].Current != Version([]byte("changed\n")) {
		t.Errorf("stale = %+v", res.Stale)
	}
	if draftHead(t, r, id) != head || pushCount(t, origin) != before {
		t.Error("a stale commit changed the draft")
	}
	if b, _ := r.Read(id, "docs/b.md"); string(b) != "beta\n" {
		t.Errorf("docs/b.md = %q, want it untouched", b)
	}
	draftClean(t, r, id)
}

// TestCommit_ExpectHeadMismatchIsMoved proves a draft that moved past
// expect_head is refused with its real head and nothing written.
func TestCommit_ExpectHeadMismatchIsMoved(t *testing.T) {
	r, origin := commitFixture(t)
	trunk := mainHead(t, r)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	head := draftHead(t, r, id)
	before := pushCount(t, origin)

	res, err := r.Commit(CommitRequest{
		Worktree: id, ExpectHead: trunk, Message: "Again", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte("two\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusMoved || res.Head != head || res.Worktree != id {
		t.Fatalf("result = %+v", res)
	}
	if draftHead(t, r, id) != head || pushCount(t, origin) != before {
		t.Error("a moved commit wrote")
	}
	if b, _ := r.Read(id, "notes.md"); string(b) != "one\n" {
		t.Errorf("notes.md = %q", b)
	}
	res, err = r.Commit(CommitRequest{
		Worktree: id, ExpectHead: head, Message: "Again", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte("two\n")}},
	})
	if err != nil || res.Status != StatusCommitted {
		t.Fatalf("matching expect_head = %+v, %v", res, err)
	}
}

// TestCommit_ConcurrentSameBaseOneWins proves the lock makes the base check
// and the commit one step: of several commits from one base, one lands and
// the rest are stale.
func TestCommit_ConcurrentSameBaseOneWins(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "start\n", "Add notes")
	base := Version([]byte("start\n"))

	const n = 6
	var wg sync.WaitGroup
	results := make([]CommitResult, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = r.Commit(CommitRequest{
				Worktree: id, Message: fmt.Sprintf("Edit %d", i), AuthorEmail: "ana@example.com",
				Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte(fmt.Sprintf("edit %d\n", i)), Base: &base}},
			})
		}(i)
	}
	wg.Wait()
	committed, stale := 0, 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("commit %d: %v", i, errs[i])
		}
		switch results[i].Status {
		case StatusCommitted:
			committed++
		case StatusStale:
			stale++
		}
	}
	if committed != 1 || stale != n-1 {
		t.Errorf("committed=%d stale=%d, want 1 and %d", committed, stale, n-1)
	}
}

// rejectDraftPushes installs a pre-receive hook on origin that refuses every
// draft branch update; it returns a function that removes the hook.
func rejectDraftPushes(t *testing.T, origin string) func() {
	t.Helper()
	hook := "#!/bin/sh\nwhile read old new ref; do\n  case \"$ref\" in refs/heads/garnish-draft/*) echo 'drafts are frozen' >&2; exit 1;; esac\ndone\n"
	p := filepath.Join(origin, "hooks", "pre-receive")
	if err := os.WriteFile(p, []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(p) }
}

// TestCommit_PushRejectedRollsBack proves a push origin refuses leaves no
// local commit and no new draft, so the clone never holds work origin lacks,
// and that the next commit after origin recovers lands normally.
func TestCommit_PushRejectedRollsBack(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	head := draftHead(t, r, id)
	allow := rejectDraftPushes(t, origin)

	// New draft: error, and no worktree or branch survives.
	_, err := r.Commit(CommitRequest{
		Message: "Brand new", AuthorEmail: "ben@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "new.md", Content: []byte("new\n")}},
	})
	if err == nil || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("err = %v, want a nothing-was-saved error", err)
	}
	if draftExists(t, r, "ben-brand-new") || originRef(t, origin, "garnish-draft/ben-brand-new") != "" {
		t.Error("the rejected new draft survived")
	}
	if _, err := os.Stat(filepath.Join(r.worktreeRoot, "ben-brand-new")); err == nil {
		t.Error("the rejected new draft's directory survived")
	}

	// Existing draft: error, head and files as before, clean.
	_, err = r.Commit(CommitRequest{
		Worktree: id, Message: "Edit", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "notes.md", Content: []byte("two\n")},
			{Op: OpRemove, Path: "README.md"},
		},
	})
	if err == nil {
		t.Fatal("commit with a rejected push succeeded")
	}
	if draftHead(t, r, id) != head || originRef(t, origin, "garnish-draft/"+id) != head {
		t.Error("draft head moved after a rejected push")
	}
	if b, _ := r.Read(id, "notes.md"); string(b) != "one\n" {
		t.Errorf("notes.md = %q, want the old content", b)
	}
	if _, err := r.Read(id, "README.md"); err != nil {
		t.Error("README.md was removed by a rolled-back commit")
	}
	draftClean(t, r, id)

	// Origin recovers: the same commit now lands.
	allow()
	res, err := r.Commit(CommitRequest{
		Worktree: id, ExpectHead: head, Message: "Edit", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte("two\n")}},
	})
	if err != nil || res.Status != StatusCommitted || originRef(t, origin, "garnish-draft/"+id) != res.Commit {
		t.Fatalf("retry = %+v, %v", res, err)
	}
}

// TestCommit_FailureMidApplyRollsBack proves an op that fails after earlier
// ops changed the worktree rolls everything back: a new draft vanishes, an
// existing one is clean at its old head.
func TestCommit_FailureMidApplyRollsBack(t *testing.T) {
	r, origin := commitFixture(t)

	// "notes.md/inner.md" can't be written once notes.md is a file.
	_, err := r.Commit(CommitRequest{
		Message: "Broken", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "notes.md", Content: []byte("n\n")},
			{Op: OpWrite, Path: "notes.md/inner.md", Content: []byte("i\n")},
		},
	})
	if err == nil {
		t.Fatal("commit succeeded")
	}
	noDraftBranches(t, r)

	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	head := draftHead(t, r, id)
	before := pushCount(t, origin)
	// "docs" is a folder: the second write fails after the first changed README.
	_, err = r.Commit(CommitRequest{
		Worktree: id, Message: "Broken", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "README.md", Content: []byte("changed\n")},
			{Op: OpRemove, Path: "img/pic.png"},
			{Op: OpWrite, Path: "docs", Content: []byte("not a folder\n")},
		},
	})
	if err == nil {
		t.Fatal("commit succeeded")
	}
	if draftHead(t, r, id) != head || pushCount(t, origin) != before {
		t.Error("a failed commit moved the draft or pushed")
	}
	if b, _ := r.Read(id, "README.md"); string(b) != "hello\n" {
		t.Errorf("README.md = %q, want the old content", b)
	}
	if _, err := r.Read(id, "img/pic.png"); err != nil {
		t.Error("img/pic.png was not restored")
	}
	draftClean(t, r, id)
}

// TestCommit_FromPinsTheTrunkCommit proves from branches a new draft off
// exactly that trunk commit, and refuses a commit that is not on trunk.
func TestCommit_FromPinsTheTrunkCommit(t *testing.T) {
	r, origin := commitFixture(t)
	old := mainHead(t, r)
	advanceOrigin(t, origin, "later.md", "later\n")
	if changed, err := r.Pull(); err != nil || !changed {
		t.Fatalf("Pull = %v, %v", changed, err)
	}
	res, err := r.Commit(CommitRequest{
		From: old, Message: "Pinned", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "pinned.md", Content: []byte("p\n")}},
	})
	if err != nil || res.Status != StatusCommitted {
		t.Fatalf("commit = %+v, %v", res, err)
	}
	if parent := gitOut(t, origin, "rev-parse", res.Commit+"^"); parent != old {
		t.Errorf("parent = %s, want %s", parent, old)
	}
	if _, err := r.Read(res.Worktree, "later.md"); err == nil {
		t.Error("the pinned draft holds a later trunk file")
	}

	for name, req := range map[string]CommitRequest{
		"unknown commit":     {From: strings.Repeat("ab", 20)},
		"not a commit id":    {From: "main"},
		"a draft commit":     {From: res.Commit},
		"existing draft":     {Worktree: res.Worktree, From: old},
		"expect_head on new": {ExpectHead: old},
	} {
		req.Message, req.AuthorEmail = "Bad from", "ana@example.com"
		req.Ops = []CommitOp{{Op: OpWrite, Path: "x.md", Content: []byte("x\n")}}
		if res, err := r.Commit(req); err == nil {
			t.Errorf("%s: commit = %+v, want an error", name, res)
		}
	}
}

// TestCommit_RenameIsUnsupported proves a rename op refuses the whole commit.
func TestCommit_RenameIsUnsupported(t *testing.T) {
	r, _ := commitFixture(t)
	_, err := r.Commit(CommitRequest{
		Message: "Move", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{
			{Op: OpWrite, Path: "x.md", Content: []byte("x\n")},
			{Op: OpRename, From: "README.md", To: "START.md"},
		},
	})
	if !errors.Is(err, ErrRenameUnsupported) {
		t.Fatalf("err = %v, want ErrRenameUnsupported", err)
	}
	noDraftBranches(t, r)
}

// TestCommit_RefusesMalformedRequests proves bad requests are errors that
// write nothing.
func TestCommit_RefusesMalformedRequests(t *testing.T) {
	r, _ := commitFixture(t)
	w := func(p string) CommitOp { return CommitOp{Op: OpWrite, Path: p, Content: []byte("x\n")} }
	cases := map[string]CommitRequest{
		"blank message":      {Message: "  ", Ops: []CommitOp{w("a.md")}},
		"no ops":             {Message: "m"},
		"unknown op":         {Message: "m", Ops: []CommitOp{{Op: "chmod", Path: "a.md"}}},
		"duplicate path":     {Message: "m", Ops: []CommitOp{w("a.md"), w("./a.md")}},
		"escaping path":      {Message: "m", Ops: []CommitOp{w("../outside.md")}},
		"git dir":            {Message: "m", Ops: []CommitOp{w(".git/config")}},
		"root":               {Message: "m", Ops: []CommitOp{w("/")}},
		"remove missing":     {Message: "m", Ops: []CommitOp{{Op: OpRemove, Path: "missing.md"}}},
		"remove base empty":  {Message: "m", Ops: []CommitOp{{Op: OpRemove, Path: "README.md", Base: strp("")}}},
		"malformed base":     {Message: "m", Ops: []CommitOp{{Op: OpWrite, Path: "a.md", Base: strp("HEAD")}}},
		"unknown worktree":   {Worktree: "nobody-here", Message: "m", Ops: []CommitOp{w("a.md")}},
		"worktree into main": {Worktree: "../main", Message: "m", Ops: []CommitOp{w("a.md")}},
	}
	for name, req := range cases {
		if res, err := r.Commit(req); err == nil {
			t.Errorf("%s: commit = %+v, want an error", name, res)
		}
	}
	noDraftBranches(t, r)
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.mainDir), "outside.md")); err == nil {
		t.Error("a path escaped the worktree")
	}
}

// TestCommit_UnchangedWriteOnExistingDraft proves a write that changes
// nothing answers committed with the current head and makes no commit.
func TestCommit_UnchangedWriteOnExistingDraft(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "same\n", "Add notes")
	head := draftHead(t, r, id)
	res, err := r.Commit(CommitRequest{
		Worktree: id, Message: "Same", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte("same\n")}},
	})
	if err != nil || res.Status != StatusCommitted || res.Commit != head {
		t.Fatalf("result = %+v, %v (head %s)", res, err, head)
	}
	// On a new draft the same thing is an error and leaves nothing.
	if _, err := r.Commit(CommitRequest{
		Message: "Same as trunk", AuthorEmail: "ben@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "README.md", Content: []byte("hello\n")}},
	}); err == nil {
		t.Error("a new draft with no changes succeeded")
	}
	if draftExists(t, r, "ben-same-as-trunk") {
		t.Error("an empty new draft survived")
	}
}

// TestRemoveAndRenamePush proves git.remove and git.rename, now single-op
// commits, push their commit to origin (they did not before).
func TestRemoveAndRenamePush(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "n\n", "Add notes")
	branch := r.draftPrefix + "/" + id
	before := pushCount(t, origin)

	if err := r.Remove(id, "docs/b.md", "ana", "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	if originRef(t, origin, branch) != draftHead(t, r, id) {
		t.Error("Remove did not push")
	}
	if err := r.Rename(id, "notes.md", "guides/notes.md", "ana", "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	if originRef(t, origin, branch) != draftHead(t, r, id) {
		t.Error("Rename did not push")
	}
	if got := pushCount(t, origin) - before; got != 2 {
		t.Errorf("pushes = %d, want 2", got)
	}
	if msg := gitOut(t, origin, "log", "-1", "--format=%s", "refs/heads/"+branch); msg != "Rename notes.md to guides/notes.md" {
		t.Errorf("message = %q", msg)
	}
	tree := gitOut(t, origin, "ls-tree", "-r", "--name-only", "refs/heads/"+branch)
	if strings.Contains(tree, "docs/b.md") || !strings.Contains(tree, "guides/notes.md") {
		t.Errorf("origin tree:\n%s", tree)
	}
	draftClean(t, r, id)
}

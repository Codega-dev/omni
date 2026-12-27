package gitrepo

import (
	"archive/tar"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests pin what a commit of many ops does, so that staging the files
// together changes only how many git processes run. All but the process-count
// ones hold for one `git add` or `git rm` per op as well.

// traceGit records every git command run from here on and returns a function
// that counts the ones whose subcommand is one of subs.
func traceGit(t *testing.T) func(subs ...string) int {
	t.Helper()
	log := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE2_EVENT", log)
	return func(subs ...string) int {
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.Contains(line, `"event":"cmd_name"`) {
				continue
			}
			for _, s := range subs {
				if strings.Contains(line, `"name":"`+s+`"`) {
					n++
				}
			}
		}
		return n
	}
}

// commitOps commits ops to draft id ("" for a new draft) as ana.
func commitOps(r *Repo, id string, ops ...CommitOp) (CommitResult, error) {
	return r.Commit(CommitRequest{Worktree: id, Message: "Many", AuthorEmail: "ana@example.com", Ops: ops})
}

func wr(p, body string) CommitOp { return CommitOp{Op: OpWrite, Path: p, Content: []byte(body)} }
func rm(p string) CommitOp       { return CommitOp{Op: OpRemove, Path: p} }

// treeAt maps every path of draft id's HEAD to its committed bytes.
func treeAt(t *testing.T, r *Repo, id string) map[string]string {
	t.Helper()
	dir := filepath.Join(r.worktreeRoot, id)
	raw, err := run(dir, "archive", "--format=tar", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	tr := tar.NewReader(strings.NewReader(raw))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = string(body)
	}
}

// TestCommit_ManyFilesFewGitCalls proves the git processes that stage a commit
// do not grow with its files, whatever order writes and removes come in: they
// run under the repository lock, so every other caller waits for them.
func TestCommit_ManyFilesFewGitCalls(t *testing.T) {
	r, _ := commitFixture(t)
	const n = 200
	var ops []CommitOp
	for i := range n {
		ops = append(ops, wr(fmt.Sprintf("many/%d/page.md", i), fmt.Sprintf("page %d\n", i)))
	}
	start := time.Now()
	res, err := commitOps(r, "", ops...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d writes: %v", n, time.Since(start))
	id := res.Worktree
	tree := treeAt(t, r, id)
	for _, op := range ops {
		if tree[op.Path] != string(op.Content) {
			t.Fatalf("%s = %q, want %q", op.Path, tree[op.Path], op.Content)
		}
	}

	// Alternating kinds: files moved one by one, then files that become folders.
	var mixed []CommitOp
	for i, op := range ops[:n/2] {
		moved := filepath.Dir(op.Path) + "/new.md"
		if i%2 == 1 {
			moved = op.Path + "/new.md"
		}
		mixed = append(mixed, rm(op.Path), wr(moved, "new\n"))
	}
	count := traceGit(t)
	start = time.Now()
	if _, err := commitOps(r, id, mixed...); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d writes and %d removes: %v", n/2, n/2, time.Since(start))
	if got := count("add", "rm"); got > 4 {
		t.Errorf("staging %d ops ran %d git processes, want at most 4", len(mixed), got)
	}
	tree = treeAt(t, r, id)
	for _, op := range mixed {
		if got := tree[op.Path]; got != string(op.Content) {
			t.Fatalf("%s = %q, want %q", op.Path, got, op.Content)
		}
	}
	draftClean(t, r, id)
}

// TestCommit_OddPathsTogether proves names git could read as options, pathspec
// magic, globs or quoting are staged as exactly themselves, written and
// removed.
func TestCommit_OddPathsTogether(t *testing.T) {
	r, _ := commitFixture(t)
	odd := []string{
		"-A", "--all", ":(glob)x", ":!docs", ":(top)y", "*.md", "[ab].md", `"quoted".md`,
		"back\\slash.md", "new\nline.md", "tab\there.md", " lead and trail ", "#hash", "é/ünï.md", "--/x.md",
	}
	var writes, removes []CommitOp
	for _, p := range odd {
		writes = append(writes, wr(p, "body of "+p))
		removes = append(removes, rm(p))
	}
	res, err := commitOps(r, "", writes...)
	if err != nil {
		t.Fatal(err)
	}
	base := trunkVersions(t, r)
	tree := treeAt(t, r, res.Worktree)
	if len(tree) != len(base)+len(odd) {
		t.Errorf("%d files committed, want %d", len(tree)-len(base), len(odd))
	}
	for _, p := range odd {
		if tree[p] != "body of "+p {
			t.Errorf("%q = %q", p, tree[p])
		}
	}
	if _, err := commitOps(r, res.Worktree, removes...); err != nil {
		t.Fatal(err)
	}
	tree = treeAt(t, r, res.Worktree)
	if len(tree) != len(base) {
		t.Errorf("after the removes %d files are left, want trunk's %d: %v", len(tree), len(base), tree)
	}
}

// TestCommit_LaterOpsSeeEarlierOnes proves ops on related paths take effect in
// the order given.
func TestCommit_LaterOpsSeeEarlierOnes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ops     []CommitOp
		want    map[string]string // path to content; "" means absent
		wantErr string            // the whole error, or "" for success
	}{
		{
			name: "a folder's last files go and a file takes its name",
			ops:  []CommitOp{rm("guides/old.md"), rm("guides/refunds.md"), wr("guides", "a file")},
			want: map[string]string{"guides": "a file", "guides/old.md": "", "guides/refunds.md": ""},
		},
		{
			name: "a file becomes a folder",
			ops:  []CommitOp{rm("README.md"), wr("README.md/index.md", "in")},
			want: map[string]string{"README.md": "", "README.md/index.md": "in"},
		},
		{
			name: "a move: the new name is written and the old one removed",
			ops:  []CommitOp{wr("docs/moved.md", "aa\n"), rm("docs/a.md"), wr("img/also.md", "z"), rm("img/pic.png")},
			want: map[string]string{"docs/moved.md": "aa\n", "docs/a.md": "", "img/also.md": "z", "img/pic.png": ""},
		},
		{
			name:    "a file is written where a folder still is",
			ops:     []CommitOp{wr("z.md", "z"), rm("guides/old.md"), wr("guides", "a file"), rm("README.md")},
			wantErr: "gitrepo: write guides: it is a folder (nothing was saved)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := commitFixture(t)
			id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
			before, head := treeAt(t, r, id), draftHead(t, r, id)
			_, err := commitOps(r, id, tc.ops...)
			draftClean(t, r, id)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("err = %v\nwant  %s", err, tc.wantErr)
				}
				if draftHead(t, r, id) != head {
					t.Error("a failed commit moved the draft")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after := treeAt(t, r, id)
			for p, want := range tc.want {
				if got, ok := after[p]; got != want || ok != (want != "") {
					t.Errorf("%s = %q (present %v), want %q", p, got, ok, want)
				}
				delete(before, p)
				delete(after, p)
			}
			if !maps.Equal(before, after) {
				t.Errorf("other files changed:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

// TestCommit_IgnoredFiles proves an ignored file is refused by name, as the
// first op at fault, and leaves nothing behind; that a tracked file an ignore
// rule covers can still be written; and that an ignore rule applies to the
// writes after it, not to those before.
func TestCommit_IgnoredFiles(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "kept.log", "tracked\n", "Add a log")

	// Written before the rule, so it is staged; the rule itself lands too.
	res, err := commitOps(r, id, wr("early.log", "early\n"), wr("docs/c.md", "c\n"), wr(".gitignore", "*.log\nbuild/\n"))
	if err != nil {
		t.Fatal(err)
	}
	tree := treeAt(t, r, id)
	if tree["early.log"] != "early\n" || tree[".gitignore"] == "" || tree["docs/c.md"] != "c\n" {
		t.Errorf("tree = %v", tree)
	}
	if _, err := commitOps(r, id, wr("kept.log", "changed\n"), wr("a.md", "a\n")); err != nil {
		t.Errorf("writing a tracked file under an ignore rule: %v", err)
	}
	head := draftHead(t, r, id)
	if head == res.Commit {
		t.Fatal("the draft did not move")
	}

	var ops []CommitOp
	for i := range 30 {
		ops = append(ops, wr(fmt.Sprintf("ok/%d.md", i), "ok\n"))
	}
	ops[11] = wr("build/deep/out.md", "out\n")
	ops[25] = wr("late.log", "late\n")
	_, err = commitOps(r, id, append(ops, rm("README.md"))...)
	want := "git --literal-pathspecs add -- build/deep/out.md: exit status 1: The following paths are ignored by one of your .gitignore files:\nbuild"
	if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), "(nothing was saved)") {
		t.Errorf("err = %v\nwant  %s...", err, want)
	}
	if draftHead(t, r, id) != head {
		t.Error("a failed commit moved the draft")
	}
	draftClean(t, r, id)
	for _, p := range []string{"late.log", "ok"} {
		if _, err := os.Lstat(filepath.Join(r.worktreeRoot, id, p)); err == nil {
			t.Errorf("%s was left in the worktree", p)
		}
	}
	if b, err := r.Read(id, "README.md"); err != nil || string(b) != "hello\n" {
		t.Errorf("README.md = %q, %v", b, err)
	}

	// A rule that goes first no longer applies to the writes after it.
	if _, err := commitOps(r, id, rm(".gitignore"), wr("late.log", "late\n")); err != nil {
		t.Errorf("writing after the rule was removed: %v", err)
	}
}

// TestCommit_FiltersApply proves a clean filter named by .gitattributes (as
// Git LFS is) runs on every file staged, and that attributes apply to the
// writes after them, not to those before.
func TestCommit_FiltersApply(t *testing.T) {
	r, _ := commitFixture(t)
	if _, err := run(r.mainDir, "config", "filter.shout.clean", "tr a-z A-Z"); err != nil {
		t.Fatal(err)
	}
	res, err := commitOps(r, "",
		wr("before.big", "before"),
		wr(".gitattributes", "*.big filter=shout\n"),
		wr("one.big", "one"), wr("two.big", "two"), wr("plain.md", "plain"))
	if err != nil {
		t.Fatal(err)
	}
	tree := treeAt(t, r, res.Worktree)
	for p, want := range map[string]string{"before.big": "before", "one.big": "ONE", "two.big": "TWO", "plain.md": "plain"} {
		if tree[p] != want {
			t.Errorf("%s = %q, want %q", p, tree[p], want)
		}
	}
}

// TestCommit_FirstFailingOpIsReported proves that when several ops of one
// commit would fail, the error is the first one's, whichever kind it is.
func TestCommit_FirstFailingOpIsReported(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, ".gitignore", "*.log\n", "Ignore logs")
	folder := wr("docs", "not a folder")
	ignored := wr("x.log", "x")
	for _, tc := range []struct {
		ops  []CommitOp
		want string
	}{
		{[]CommitOp{wr("a.md", "a"), ignored, folder}, "add -- x.log"},
		{[]CommitOp{wr("a.md", "a"), folder, ignored}, "write docs: it is a folder"},
		{[]CommitOp{rm("README.md"), folder, wr("b.md", "b"), ignored}, "write docs: it is a folder"},
	} {
		_, err := commitOps(r, id, tc.ops...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("err = %v, want %q", err, tc.want)
		}
		draftClean(t, r, id)
	}
}

// TestApplyOps_FolderOrder proves the staging step itself keeps the order of
// ops on a folder and on what is in it. Commit refuses most of these requests
// before it gets here.
func TestApplyOps_FolderOrder(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	dir := filepath.Join(r.worktreeRoot, id)
	for _, tc := range []struct {
		name    string
		ops     []CommitOp
		want    string // git status, on success
		wantErr string
	}{
		{
			name: "removed, then written into",
			ops:  []CommitOp{wr("x.md", "x"), rm("docs"), wr("docs/new.md", "new"), wr("docs/a.md", "again")},
			want: "M  docs/a.md\nD  docs/b.md\nA  docs/new.md\nA  x.md\n",
		},
		{
			name:    "written into, then removed",
			ops:     []CommitOp{wr("z.md", "z"), wr("docs/new.md", "new"), rm("docs")},
			wantErr: "git --literal-pathspecs rm -r -q -- docs: exit status 1: error: the following file has changes staged in the index:\n    docs/new.md\n(use --cached to keep the file, or -f to force removal)",
		},
		{
			name:    "removed, then a file in it removed",
			ops:     []CommitOp{rm("README.md"), rm("docs"), rm("docs/a.md")},
			wantErr: "git --literal-pathspecs rm -r -q -- docs/a.md: exit status 128: fatal: pathspec 'docs/a.md' did not match any files",
		},
		{
			name:    "a remove fails after a write that fails too",
			ops:     []CommitOp{rm("README.md"), wr("docs", "file"), rm("gone.md")},
			wantErr: "gitrepo: write docs: it is a folder",
		},
		{
			name:    "a remove fails before a write that fails too",
			ops:     []CommitOp{wr("z.md", "z"), rm("README.md"), rm("gone.md"), rm("img"), wr("docs", "file")},
			wantErr: "git --literal-pathspecs rm -r -q -- gone.md: exit status 128: fatal: pathspec 'gone.md' did not match any files",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := applyOps(dir, tc.ops)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("err = %v\nwant  %s", err, tc.wantErr)
				}
			case err != nil:
				t.Error(err)
			default:
				if got, _ := run(dir, "status", "--porcelain"); got != tc.want {
					t.Errorf("status:\n%swant:\n%s", got, tc.want)
				}
			}
			gitOut(t, dir, "reset", "-q", "--hard")
			gitOut(t, dir, "clean", "-q", "-fd")
		})
	}
}

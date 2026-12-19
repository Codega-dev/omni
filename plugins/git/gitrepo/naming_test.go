package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

func TestDefaultDraftID(t *testing.T) {
	long := "Explain how a refund window is counted when the order ships in parts over several weeks"
	cases := []struct{ name, email, message, want string }{
		{"Ana", "ana@example.com", "Fix the refund window", "ana-fix-the-refund-window"},
		{"Ana", "", "Fix it", "ana-fix-it"},
		{"", "", "Fix it", "anon-fix-it"},
		{"Ben", "ben.lee@example.com", "First line\n\nbody text", "ben-lee-first-line"},
		{"", "ana@example.com", "!!! ???", "ana"},
		{"", "ana@example.com", long, "ana-explain-how-a-refund-window-is-counted-when-the-order"},
	}
	for _, c := range cases {
		got := defaultDraftID(c.name, c.email, c.message)
		if got != c.want {
			t.Errorf("defaultDraftID(%q, %q, %q) = %q, want %q", c.name, c.email, c.message, got, c.want)
		}
		if len(got) > maxDraftID {
			t.Errorf("%q is longer than %d", got, maxDraftID)
		}
	}
	if got := customDraftID("Refund window!"); got != "refund-window" {
		t.Errorf("customDraftID = %q", got)
	}
}

func TestCutAtDash(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"abc-def-ghi", 7, "abc-def"},
		{"abc-def-ghi", 8, "abc-def"},
		{"abc-def-ghi", 6, "abc"},
		{"abcdefghij", 4, "abcd"},
	}
	for _, c := range cases {
		if got := cutAtDash(c.in, c.n); got != c.want {
			t.Errorf("cutAtDash(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func newDraft(t *testing.T, r *Repo, email, message, draftName string) CommitResult {
	t.Helper()
	res, err := r.Commit(CommitRequest{
		Message: message, AuthorEmail: email, DraftName: draftName,
		Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte(message + "\n")}},
	})
	if err != nil || res.Status != StatusCommitted {
		t.Fatalf("commit = %+v, %v", res, err)
	}
	return res
}

// TestCommit_SameMessageGetsSuffix proves a taken id is never reused: the
// second and third drafts with one message get -2 and -3, and each is its
// own branch.
func TestCommit_SameMessageGetsSuffix(t *testing.T) {
	r, _ := commitFixture(t)
	ids := []string{
		newDraft(t, r, "ana@example.com", "Fix the refund window", "").Worktree,
		newDraft(t, r, "ana@example.com", "Fix the refund window", "").Worktree,
		newDraft(t, r, "ana@example.com", "Fix the refund window", "").Worktree,
	}
	want := []string{"ana-fix-the-refund-window", "ana-fix-the-refund-window-2", "ana-fix-the-refund-window-3"}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("ids = %v, want %v", ids, want)
			break
		}
	}
}

// TestCommit_NameTakenOnOriginOnly proves a draft branch another clone pushed
// counts as taken, though this clone never fetched it.
func TestCommit_NameTakenOnOriginOnly(t *testing.T) {
	r, origin := commitFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	gitOut(t, filepath.Dir(other), "clone", "-q", "file://"+origin, other)
	gitOut(t, other, "push", "-q", "origin", "HEAD:refs/heads/garnish-draft/ana-fix-the-refund-window")
	if got := newDraft(t, r, "ana@example.com", "Fix the refund window", "").Worktree; got != "ana-fix-the-refund-window-2" {
		t.Errorf("id = %q, want the -2 suffix", got)
	}
}

// TestCommit_CustomAndReservedNames proves draft_name is slugged without the
// user prefix, cut at a dash with room for a suffix, and that empty and
// reserved names are refused with nothing created.
func TestCommit_CustomAndReservedNames(t *testing.T) {
	r, _ := commitFixture(t)
	if got := newDraft(t, r, "ana@example.com", "Anything", "Refund window!").Worktree; got != "refund-window" {
		t.Errorf("custom id = %q", got)
	}
	long := strings.Repeat("word-", 12) + "end" // 63 characters
	a := newDraft(t, r, "ana@example.com", "Long one", long).Worktree
	b := newDraft(t, r, "ana@example.com", "Long two", long).Worktree
	if len(a) > maxDraftID || len(b) > maxDraftID || !strings.HasSuffix(b, "-2") || strings.HasSuffix(a, "-") {
		t.Errorf("long ids = %q, %q", a, b)
	}
	if a != strings.TrimSuffix(strings.Repeat("word-", 12), "-") {
		t.Errorf("long id = %q, want it cut at a dash", a)
	}

	entries, _ := os.ReadDir(r.worktreeRoot)
	for _, name := range []string{"Main", "master", "HEAD", "!!!"} {
		if res, err := r.Commit(CommitRequest{
			Message: "Reserved", AuthorEmail: "ana@example.com", DraftName: name,
			Ops: []CommitOp{{Op: OpWrite, Path: "x.md", Content: []byte("x\n")}},
		}); err == nil {
			t.Errorf("draft_name %q: commit = %+v, want an error", name, res)
		}
	}
	if after, _ := os.ReadDir(r.worktreeRoot); len(after) != len(entries) {
		t.Error("a refused name created a draft")
	}
}

// TestCommit_ConcurrentFirstSavesGetDistinctNames proves first saves racing
// with one message each get their own draft: the name pick and the worktree
// creation happen under one lock.
func TestCommit_ConcurrentFirstSavesGetDistinctNames(t *testing.T) {
	r, origin := commitFixture(t)
	const n = 6
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := r.Commit(CommitRequest{
				Message: "Fix the refund window", AuthorEmail: "ana@example.com",
				Ops: []CommitOp{{Op: OpWrite, Path: "notes.md", Content: []byte(fmt.Sprintf("save %d\n", i))}},
			})
			ids[i], errs[i] = res.Worktree, err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	sort.Strings(ids)
	want := []string{"ana-fix-the-refund-window"}
	for i := 2; i <= n; i++ {
		want = append(want, fmt.Sprintf("ana-fix-the-refund-window-%d", i))
	}
	sort.Strings(want)
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
		if originRef(t, origin, "garnish-draft/"+ids[i]) == "" {
			t.Errorf("origin lacks %s", ids[i])
		}
	}
}

//go:build unix

package gitrepo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// countGit has every git command counted from here on; the answer tells how many there were
// since it was asked last.
func countGit(t *testing.T) func() int {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho x >> '"+log+"'\nexec '"+git+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		raw, _ := os.ReadFile(log)
		_ = os.Remove(log)
		return strings.Count(string(raw), "x")
	}
}

// Listing the drafts with what each changes costs a git command for each draft when no
// commit is new, and a commit on either side is seen.
func TestTheListOfDraftsAsksGitOnce(t *testing.T) {
	r, _ := commitFixture(t)
	a := mustDraft(t, r, "a.md", "a\n", "Alpha page")
	mustDraft(t, r, "b.md", "b\n", "Beta page")
	mustDraft(t, r, "c.md", "c\n", "Gamma page")
	commands := countGit(t)
	type row struct {
		head, details  string
		ahead, changed int
		trunk          string
	}
	list := func() map[string]row {
		t.Helper()
		drafts, err := r.Drafts()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]row{}
		for _, d := range drafts {
			ch, err := r.Changes(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if ls, err := r.Ls(d.ID, "\x00"); err != nil || ls.Head != d.Head || len(ls.Files) != 0 {
				t.Errorf("the head alone: %+v, %v", ls, err)
			}
			out[d.ID] = row{d.Head, string(d.Details), d.Ahead, len(ch.Files), ch.Trunk}
			clear(ch.Files) // the caller's own
		}
		return out
	}
	first := list()
	commands()
	again := list()
	if n := commands(); n > 2+2*len(first) {
		t.Errorf("%d git commands for %d drafts that nobody touched", n, len(first))
	}
	for id := range first {
		if again[id] != first[id] {
			t.Errorf("%s was %+v and is %+v", id, first[id], again[id])
		}
	}

	if _, err := r.Commit(CommitRequest{Worktree: a, Message: "Second", AuthorEmail: "ana@example.com",
		Ops: []CommitOp{{Op: OpWrite, Path: "a2.md", Content: []byte("a2\n")}}}); err != nil {
		t.Fatal(err)
	}
	if got := list()[a]; got.head == first[a].head || got.ahead != 2 || got.changed != 2 {
		t.Errorf("after a save it is %+v", got)
	}
	if _, err := r.WriteMeta(a, nil, []MetaOp{{Op: MetaPut, Name: draftFile, Content: []byte(`{"name":"Other"}`)}}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := list()[a]; got.details != `{"name":"Other"}` {
		t.Errorf("after another name it is %+v", got)
	}
	if res, err := r.Merge(a, true, "", ""); err != nil || !res.Merged {
		t.Fatalf("%+v, %v", res, err)
	}
	for id, got := range list() {
		if id == a || got.trunk == first[id].trunk || got.ahead != 1 || got.changed != 1 {
			t.Errorf("after a publish %s is %+v", id, got)
		}
	}
}

func TestKept(t *testing.T) {
	var c kept[string]
	asked := 0
	get := func(draft, at string) {
		t.Helper()
		got, err := c.get(draft, at, func() (string, error) { asked++; return draft + at, nil })
		if err != nil || got != draft+at {
			t.Errorf("%s at %s is %q, %v", draft, at, got, err)
		}
	}
	for i := range maxKept {
		get(strconv.Itoa(i), "a")
		get(strconv.Itoa(i), "b")
	}
	asked = 0
	get("0", "b")
	if get("999", "b"); asked != 0 {
		t.Errorf("asked %d times for what is kept", asked)
	}
	get("one more", "a")
	get("1", "b")
	if get("0", "b"); asked != 2 || len(c.of) != maxKept || len(c.order) != maxKept {
		t.Errorf("asked %d times, for a new draft and the oldest; keeps %d and %d", asked, len(c.of), len(c.order))
	}
	if _, err := c.get("1", "c", func() (string, error) { return "", errTooLong }); err != errTooLong {
		t.Errorf("says %v", err)
	}
	get("1", "c")
}

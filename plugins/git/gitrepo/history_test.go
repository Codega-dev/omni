package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestVersions: a file's versions are what the branch got. A published draft is
// one, with its writers and not its publisher as authors, and the ids and the
// diff of each version are there, though a partial clone had none of the texts.
func TestVersions(t *testing.T) {
	url, seed := filterOrigin(t)
	page := filepath.Join(seed, "a[1].md") // a name that is also a pattern
	texts := []string{"one\n", "two\n", "three\n"}
	for i, s := range texts {
		if err := os.WriteFile(page, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, seed, "add", ".")
		gitOut(t, seed, "commit", "-m", fmt.Sprintf("Change %d", i))
	}
	gitOut(t, seed, "push", "origin", "main")
	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	if n := localMissing(t, r.mainDir, []string{Version([]byte("one\n")), Version([]byte("two\n"))}); n != 2 {
		t.Fatalf("fixture: %d old texts missing, want both", n)
	}
	before := packs(t, r.mainDir)
	w, err := r.Write("", "a[1].md", []byte("three\nana\n"), "Ana", "ana@example.com", "First save")
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"Ana", "Zoe"} {
		if _, err := r.Write(w.Worktree, "a[1].md", []byte("three\nana\n"+who+"\n"), who, who+"@example.com", "Save"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Write(w.Worktree, "other.md", []byte("x\n"), "Cam", "cam@example.com", "Another page"); err != nil {
		t.Fatal(err)
	}

	inDraft, err := r.Versions(w.Worktree, "a[1].md", 0)
	if err != nil || len(inDraft) != 6 {
		t.Fatalf("in the draft: %d versions, %v, want its 3 saves and the 3 published", len(inDraft), err)
	}
	if n := packs(t, r.mainDir) - before; n > 1 {
		t.Errorf("%d fetches for the old texts, want one", n)
	}

	res, err := r.Publish(PublishRequest{Worktree: w.Worktree, ExpectHead: draftHead(t, r, w.Worktree),
		Message: "New hours\n\nDetails", AuthorName: "Pia", AuthorEmail: "pia@example.com", DeleteAfter: true})
	if err != nil || res.Status != PublishPublished {
		t.Fatalf("%+v, %v", res, err)
	}
	list, err := r.Versions("", "a[1].md", 3)
	if err != nil || len(list) != 3 || list[2].Before == "" {
		t.Fatalf("%+v, %v", list, err)
	}
	top := list[0]
	last := Version([]byte("three\nana\nZoe\n"))
	if top.Sha != res.Commit || top.Message != "New hours\n\nDetails" || top.Author != "Pia" || top.Date == "" ||
		!slices.Equal(top.Authors, []string{"Zoe", "Ana"}) || top.Version != last || top.Before != Version([]byte("three\n")) {
		t.Errorf("the publish: %+v", top)
	}
	if !strings.HasPrefix(top.Diff, "diff --git") || !strings.Contains(top.Diff, "+ana\n+Zoe\n") {
		t.Errorf("its diff: %q", top.Diff)
	}
	if v := list[1]; v.Message != "Change 2" || v.Before != Version([]byte("two\n")) || !strings.Contains(v.Diff, "-two\n+three\n") || !slices.Equal(v.Authors, []string{"seed"}) {
		t.Errorf("the one before: %+v", v)
	}
	all, err := r.Versions("", "a[1].md", 0)
	if err != nil || len(all) != 4 || all[3].Before != "" || all[3].Version != Version([]byte("one\n")) {
		t.Errorf("all: %+v, %v", all, err)
	}
	if none, err := r.Versions("", "no.md", 0); err != nil || none == nil || len(none) != 0 {
		t.Errorf("no such file: %v, %v", none, err)
	}
	if _, err := r.Versions("wt-nope", "a.md", 0); err == nil {
		t.Error("an unknown draft has versions")
	}
}

// TestVersions_Deleted: the commit that deletes a file is an entry without one.
func TestVersions_Deleted(t *testing.T) {
	url, seed := filterOrigin(t)
	gitOut(t, seed, "rm", "-q", "docs/b.md")
	gitOut(t, seed, "commit", "-m", "Remove b")
	gitOut(t, seed, "push", "origin", "main")
	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	list, err := r.Versions("", "docs/b.md", 0)
	if err != nil || len(list) < 2 || list[0].Version != "" || list[0].Before == "" || list[1].Version != list[0].Before {
		t.Errorf("%+v, %v", list, err)
	}
}

package gitrepo

import (
	"os"
	"strings"
	"testing"
)

// checkContains fails the test unless Contains answers status against trunk.
func checkContains(t *testing.T, r *Repo, what, commit, status, trunk string) {
	t.Helper()
	res, err := r.Contains(commit)
	if err != nil || res != (ContainsResult{Status: status, Trunk: trunk}) {
		t.Errorf("%s: %+v, %v; want %s at %s", what, res, err, status, trunk)
	}
}

// TestContains_PublishedDiscardedUnknown proves the answer tells a draft that
// was published from one that was discarded, after both are deleted, and an
// id nobody knows from either.
func TestContains_PublishedDiscardedUnknown(t *testing.T) {
	r, origin := commitFixture(t)
	first := trunkTip(t, origin)
	pub := mustDraft(t, r, "a.md", "a\n", "Add a")
	pubHead := draftHead(t, r, pub)
	checkContains(t, r, "open draft", pubHead, ContainsNo, first)
	if res, err := r.Publish(PublishRequest{Worktree: pub, ExpectHead: pubHead, DeleteAfter: true}); err != nil || res.Status != PublishPublished {
		t.Fatalf("publish = %+v, %v", res, err)
	}
	gone := mustDraft(t, r, "b.md", "b\n", "Add b")
	goneHead := draftHead(t, r, gone)
	if err := r.DeleteWorktree(gone); err != nil {
		t.Fatal(err)
	}

	tip := trunkTip(t, origin)
	checkContains(t, r, "published draft", pubHead, ContainsYes, tip)
	checkContains(t, r, "trunk itself", tip, ContainsYes, tip)
	checkContains(t, r, "older trunk", first, ContainsYes, tip)
	checkContains(t, r, "discarded draft", goneHead, ContainsNo, tip)
	checkContains(t, r, "no such commit", strings.Repeat("ab", 20), ContainsUnknown, tip)
	checkContains(t, r, "a file, not a commit", Version([]byte("a\n")), ContainsUnknown, tip)

	// Once the clone has dropped the discarded commit it is not known.
	gitOut(t, r.mainDir, "reflog", "expire", "--expire=now", "--all")
	gitOut(t, r.mainDir, "gc", "-q", "--prune=now")
	checkContains(t, r, "pruned draft", goneHead, ContainsUnknown, tip)

	for _, bad := range []string{"", "HEAD", "main", tip[:10], strings.ToUpper(strings.Repeat("ab", 20)), "--all"} {
		if res, err := r.Contains(bad); err == nil {
			t.Errorf("Contains(%q) = %+v, want an error", bad, res)
		}
	}
}

// TestContains_TrunkMovedElsewhere proves a "no" is never given from a trunk
// that is out of date: origin is fetched first, and if it cannot be, the
// answer is an error. A "yes" the clone can give needs no origin. The main
// checkout does not move, so the next pull still announces the change.
func TestContains_TrunkMovedElsewhere(t *testing.T) {
	r, origin := commitFixture(t)
	before := trunkTip(t, origin)
	advanceOrigin(t, origin, "other.md", "other\n")
	tip := trunkTip(t, origin)
	checkContains(t, r, "trunk moved", tip, ContainsYes, tip)
	if mainHead(t, r) != before {
		t.Error("asking moved the main checkout")
	}
	if changed, err := r.Pull(); err != nil || !changed {
		t.Errorf("the pull after it: changed %v, %v", changed, err)
	}

	id := mustDraft(t, r, "a.md", "a\n", "Add a")
	head := draftHead(t, r, id)
	if err := os.Rename(origin, origin+".away"); err != nil {
		t.Fatal(err)
	}
	checkContains(t, r, "origin gone, on trunk", tip, ContainsYes, tip)
	for _, c := range []string{head, strings.Repeat("ab", 20)} {
		if res, err := r.Contains(c); err == nil {
			t.Errorf("origin gone: Contains(%s) = %+v, want an error", c, res)
		}
	}
}

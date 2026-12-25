package gitrepo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// metaNames returns the sorted file names of st.
func metaNames(st MetaState) []string {
	names := []string{}
	for n := range st.Files {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// putMeta writes each name with its own name as content and returns the new
// details version.
func putMeta(t *testing.T, r *Repo, id string, names ...string) string {
	t.Helper()
	ops := make([]MetaOp, len(names))
	for i, n := range names {
		ops[i] = MetaOp{Op: MetaPut, Name: n, Content: []byte(n)}
	}
	res, err := r.WriteMeta(id, nil, ops, "ana", "ana@example.com")
	if err != nil || res.Status != StatusWritten {
		t.Fatalf("put %v = %+v %v", names, res, err)
	}
	return res.Version
}

// metaTreeListing lists every entry, folders included, of a details commit.
func metaTreeListing(t *testing.T, r *Repo, version string) []string {
	t.Helper()
	out, err := run(r.mainDir, "ls-tree", "-r", "-t", "-z", "--name-only", version)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
}

// TestMeta_FilteredRead proves names, prefix and their union pick exactly the
// matching files, a missing name is absent, the zero filter returns all, and
// the version is the details commit in every case.
func TestMeta_FilteredRead(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	v := putMeta(t, r, id, "comments.jsonl", "review/guides/setup.md.json", "review/guides/use.md.json", "review/top.json", "reviews.txt")
	all := []string{"comments.jsonl", "draft.json", "review/guides/setup.md.json", "review/guides/use.md.json", "review/top.json", "reviews.txt"}

	for name, tc := range map[string]struct {
		filter MetaFilter
		want   []string
	}{
		"zero":          {MetaFilter{}, all},
		"names":         {MetaFilter{Names: []string{"review/top.json", "comments.jsonl", "nope", "review/nope.json"}}, []string{"comments.jsonl", "review/top.json"}},
		"folder name":   {MetaFilter{Names: []string{"review/guides"}}, []string{}},
		"empty names":   {MetaFilter{Names: []string{}}, []string{}},
		"folder prefix": {MetaFilter{Prefix: "review/"}, []string{"review/guides/setup.md.json", "review/guides/use.md.json", "review/top.json"}},
		"plain prefix":  {MetaFilter{Prefix: "review"}, []string{"review/guides/setup.md.json", "review/guides/use.md.json", "review/top.json", "reviews.txt"}},
		"no match":      {MetaFilter{Prefix: "absent/"}, []string{}},
		"union":         {MetaFilter{Names: []string{"draft.json", "review/top.json"}, Prefix: "review/"}, []string{"draft.json", "review/guides/setup.md.json", "review/guides/use.md.json", "review/top.json"}},
	} {
		st, err := r.ReadMetaFiltered(id, tc.filter)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if st.Version != v {
			t.Errorf("%s: version = %q, want %q", name, st.Version, v)
		}
		if got := metaNames(st); !slices.Equal(got, tc.want) {
			t.Errorf("%s: files = %q, want %q", name, got, tc.want)
		}
		for n, b := range st.Files {
			if n != "draft.json" && string(b) != n {
				t.Errorf("%s: %s holds %q", name, n, b)
			}
		}
	}
	if _, err := r.ReadMetaFiltered(id, MetaFilter{Names: []string{"../x"}}); err == nil {
		t.Error("an invalid name was accepted in a read")
	}
}

// TestMeta_FilteredReadLeavesOtherBlobsAlone proves a filtered read never
// opens a blob it does not return: with that blob gone from the object store
// and origin unreachable, the filtered read still answers while a full read
// fails.
func TestMeta_FilteredReadLeavesOtherBlobsAlone(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	v := putMeta(t, r, id, "review/a.json", "review/b.json")
	blob, err := run(r.mainDir, "rev-parse", v+":review/b.json")
	if err != nil {
		t.Fatal(err)
	}
	blob = strings.TrimSpace(blob)
	// The clone is partial: without this, git would fetch the blob back.
	if _, err := run(r.mainDir, "remote", "set-url", "origin", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	object := filepath.Join(r.mainDir, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	for _, f := range []MetaFilter{{Names: []string{"review/a.json"}}, {Prefix: "review/a"}} {
		st, err := r.ReadMetaFiltered(id, f)
		if err != nil || string(st.Files["review/a.json"]) != "review/a.json" || len(st.Files) != 1 {
			t.Errorf("%+v = %q %v", f, st.Files, err)
		}
	}
	if _, err := r.ReadMeta(id); err == nil {
		t.Error("a full read succeeded without one of its blobs")
	}
}

// TestMeta_NameValidation proves which names every write op and a read's
// names accept, that an accepted name is stored unchanged, and that a refused
// one writes nothing.
func TestMeta_NameValidation(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")

	good := []string{
		"review/guides/setup.md.json", "review/Ünïcode/日本語 ページ.md.json", "a b/c",
		".gitignore", "x/.github/y", "..a/b..",
		strings.Repeat("abcdefg/", maxMetaName/8-1) + "abcdefgh", // exactly maxMetaName
	}
	putMeta(t, r, id, good...)
	st, err := r.ReadMetaFiltered(id, MetaFilter{Names: good})
	if err != nil || len(st.Files) != len(good) {
		t.Fatalf("read back = %q %v", metaNames(st), err)
	}
	before := st.Version

	bad := []string{
		"", "/a", "a/", "a//b", ".", "..", "./a", "a/.", "a/./b", "../a", "a/../b", "a/..",
		`a\b`, "a\x00b", "a\nb", "a\tb", "a\x7fb", "a\u0085b", "a\xffb",
		".git", ".git/x", "a/.git", "a/.GIT/b", "a/.Git",
		strings.Repeat("n", maxMetaName+1),
	}
	for _, name := range bad {
		for _, kind := range []string{MetaPut, MetaAppend, MetaDelete} {
			if _, err := r.WriteMeta(id, nil, []MetaOp{
				{Op: MetaPut, Name: "fine", Content: []byte("x")},
				{Op: kind, Name: name, Content: []byte("x")},
			}, "a", "a@x"); err == nil {
				t.Errorf("%s %.40q succeeded", kind, name)
			}
		}
		if _, err := r.ReadMetaFiltered(id, MetaFilter{Names: []string{name}}); err == nil {
			t.Errorf("read of %.40q succeeded", name)
		}
	}
	if got := localRef(t, r, metaRef(id)); got != before {
		t.Errorf("a refused write moved the branch to %s", got)
	}
}

// TestMeta_NestedTrees proves nested entries are created, replaced, appended
// to and removed, that no empty folder survives a removal, that compare-and-
// swap covers nested names and that each result reaches origin.
func TestMeta_NestedTrees(t *testing.T) {
	r, origin := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	v1 := putMeta(t, r, id, "review/a/b/one.json", "review/a/b/two.json", "review/a/three.json")

	write := func(base *string, ops ...MetaOp) MetaWriteResult {
		t.Helper()
		res, err := r.WriteMeta(id, base, ops, "a", "a@x")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := write(&v1,
		MetaOp{Op: MetaPut, Name: "review/a/b/one.json", Content: []byte("new\n")},
		MetaOp{Op: MetaAppend, Name: "review/a/b/one.json", Content: []byte("more\n")},
		MetaOp{Op: MetaAppend, Name: "review/c/d/log.jsonl", Content: []byte("l\n")},
	)
	if res.Status != StatusWritten {
		t.Fatalf("nested write = %+v", res)
	}
	if stale := write(&v1, MetaOp{Op: MetaDelete, Name: "review/a"}); stale.Status != StatusStale || stale.Version != res.Version {
		t.Fatalf("stale nested delete = %+v", stale)
	}
	st, _ := r.ReadMeta(id)
	if string(st.Files["review/a/b/one.json"]) != "new\nmore\n" || string(st.Files["review/c/d/log.jsonl"]) != "l\n" ||
		string(st.Files["review/a/b/two.json"]) != "review/a/b/two.json" {
		t.Fatalf("files = %q", st.Files)
	}

	// Removing the last file of a folder removes the folder, at every level.
	res = write(&st.Version,
		MetaOp{Op: MetaDelete, Name: "review/a/b/one.json"},
		MetaOp{Op: MetaDelete, Name: "review/a/b/two.json"},
		MetaOp{Op: MetaDelete, Name: "review/c/d/log.jsonl"},
	)
	want := []string{"draft.json", "review", "review/a", "review/a/three.json"}
	if got := metaTreeListing(t, r, res.Version); !slices.Equal(got, want) {
		t.Errorf("tree = %q, want %q", got, want)
	}
	// Removing a folder removes what is under it, and the emptied parent.
	res = write(nil, MetaOp{Op: MetaDelete, Name: "review/a"})
	if got := metaTreeListing(t, r, res.Version); !slices.Equal(got, []string{"draft.json"}) {
		t.Errorf("tree = %q, want draft.json only", got)
	}
	if originRef(t, origin, metaRef(id)) != res.Version {
		t.Error("origin does not hold the latest details")
	}
}

// TestMeta_FileFolderClashIsRefused proves no write can leave one name both a
// file and a folder, at any depth, while replacing one with the other in one
// call is allowed.
func TestMeta_FileFolderClashIsRefused(t *testing.T) {
	r, _ := commitFixture(t)
	id := mustDraft(t, r, "notes.md", "one\n", "Add notes")
	v := putMeta(t, r, id, "review/a/page", "review/a/dir/leaf")

	for name, ops := range map[string][]MetaOp{
		"file under a file":   {{Op: MetaPut, Name: "review/a/page/x", Content: []byte("x")}},
		"file over a folder":  {{Op: MetaPut, Name: "review/a/dir", Content: []byte("x")}},
		"append to a folder":  {{Op: MetaAppend, Name: "review", Content: []byte("x")}},
		"both in one call":    {{Op: MetaPut, Name: "n/o", Content: []byte("x")}, {Op: MetaPut, Name: "n/o/p", Content: []byte("x")}},
		"with a sorted extra": {{Op: MetaPut, Name: "review/a/page.json", Content: []byte("x")}, {Op: MetaPut, Name: "review/a/page/x", Content: []byte("x")}},
	} {
		if res, err := r.WriteMeta(id, nil, ops, "a", "a@x"); err == nil {
			t.Errorf("%s: write = %+v", name, res)
		}
	}
	if got := localRef(t, r, metaRef(id)); got != v {
		t.Fatalf("a refused write moved the branch to %s", got)
	}

	res, err := r.WriteMeta(id, &v, []MetaOp{
		{Op: MetaDelete, Name: "review/a/dir"},
		{Op: MetaPut, Name: "review/a/dir", Content: []byte("now a file")},
	}, "a", "a@x")
	if err != nil || res.Status != StatusWritten {
		t.Fatalf("folder to file = %+v %v", res, err)
	}
}

// TestMeta_NestedDetailsGoWithTheDraft proves discarding and publishing a
// draft delete its whole details branch, nested files included, locally and on
// origin, and leave none of them on trunk.
func TestMeta_NestedDetailsGoWithTheDraft(t *testing.T) {
	r, origin := commitFixture(t)
	for name, end := range map[string]func(id string){
		"discard": func(id string) {
			if err := r.DeleteWorktree(id); err != nil {
				t.Fatal(err)
			}
		},
		"publish": func(id string) {
			if mr, err := r.Merge(id, true, "ana", "ana@example.com"); err != nil || !mr.Merged {
				t.Fatalf("merge = %+v %v", mr, err)
			}
		},
	} {
		id := mustDraft(t, r, name+".md", "one\n", "Add "+name)
		putMeta(t, r, id, "review/guides/setup.md.json", "review/日本語.json")
		if originRef(t, origin, metaRef(id)) == "" {
			t.Fatalf("%s: no details on origin", name)
		}
		end(id)
		if localRef(t, r, metaRef(id)) != "" || originRef(t, origin, metaRef(id)) != "" {
			t.Errorf("%s left the details branch behind", name)
		}
	}
	out, err := run(origin, "ls-tree", "-r", "--name-only", "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "review/") {
		t.Errorf("trunk holds details files: %s", out)
	}
}

package backend

import (
	"context"
	"slices"
	"testing"
	"time"
)

// repoStub is a repository in memory, with the paths it was asked about.
type repoStub struct {
	Store // nil: only what is below is called
	Publisher
	DraftFiles
	files   []FileMeta
	changes Changes
	diff    string
	commit  CommitRequest
	asked   []string
}

func (r *repoStub) Capabilities() []Capability {
	return []Capability{CapReader, CapVersions, CapCommit, CapDrafts, CapBlobs}
}
func (r *repoStub) List(context.Context) ([]FileMeta, error)   { return r.files, nil }
func (r *repoStub) Assets(context.Context) ([]FileMeta, error) { return r.files, nil }
func (r *repoStub) Listing(context.Context) (Listing, error) {
	return Listing{Head: "h", Assets: r.files}, nil
}
func (r *repoStub) Read(_ context.Context, p string) ([]byte, error) {
	r.asked = append(r.asked, p)
	return nil, nil
}
func (r *repoStub) Head(context.Context) (string, error)                { return "h", nil }
func (r *repoStub) ReadVersion(context.Context, string) ([]byte, error) { return nil, nil }
func (r *repoStub) History(_ context.Context, _, p string, _ int) ([]HistoryEntry, error) {
	r.asked = append(r.asked, p)
	return []HistoryEntry{{Diff: r.diff}}, nil
}
func (r *repoStub) Changed(_ context.Context, _, p string) (time.Time, error) {
	r.asked = append(r.asked, p)
	return time.Unix(7, 0), nil
}
func (r *repoStub) Commit(_ context.Context, req CommitRequest) (CommitResult, error) {
	r.commit = req
	return CommitResult{Versions: map[string]string{req.Ops[0].Path: "v"}, Files: []ConflictFile{{Path: "ci.yml"}}}, nil
}
func (r *repoStub) Drafts(context.Context) ([]DraftRow, error)         { return nil, nil }
func (r *repoStub) CreateDraft(context.Context, string) (Draft, error) { return Draft{}, nil }
func (r *repoStub) DiscardDraft(context.Context, string) error         { return nil }
func (r *repoStub) Changes(context.Context, string) (Changes, error)   { return r.changes, nil }
func (r *repoStub) Stat(context.Context, string, string) (bool, string, error) {
	return false, "", nil
}
func (r *repoStub) WriteFile(context.Context, string, string, string, string, string) (string, error) {
	return "", nil
}
func (r *repoStub) Export(context.Context, string, string, string) (string, bool, error) {
	return "", false, nil
}

func paths(l []FileMeta) []string {
	var out []string
	for _, f := range l {
		out = append(out, f.Path)
	}
	return out
}

// TestInFolder_Paths proves which files a wiki in a folder has, under which
// names, and that a name leads back to the file it was listed for.
func TestInFolder_Paths(t *testing.T) {
	repo := &repoStub{files: []FileMeta{
		{Path: "port docs/_index.md"}, {Path: "port docs/guides/tides.md"}, {Path: "port docs/images/a.png"},
		{Path: "port docs/static/notes.md"}, {Path: "port docs/static/tour.ss"}, {Path: "static/tour.ss"}, {Path: "port docs/static/lost.png"},
		{Path: "static/images/a.png"}, {Path: "static/readme.md"}, {Path: "pdf/guides/tides/x.pdf"},
		{Path: "_drafts/d_comments.json"}, {Path: "README.md"}, {Path: "ci.yml"}, {Path: "port docs 2/x.md"},
	}}
	s := InFolder(repo, "port docs")
	want := map[string]string{
		"_index.md":               "port docs/_index.md",
		"guides/tides.md":         "port docs/guides/tides.md",
		"images/a.png":            "port docs/images/a.png",
		"static/notes.md":         "port docs/static/notes.md",
		"static/tour.ss":          "port docs/static/tour.ss",
		"static/images/a.png":     "static/images/a.png",
		"pdf/guides/tides/x.pdf":  "pdf/guides/tides/x.pdf",
		"_drafts/d_comments.json": "_drafts/d_comments.json",
	}
	got, err := s.List(context.Background())
	if err != nil || len(got) != len(want) {
		t.Fatalf("lists %q, %v", paths(got), err)
	}
	for _, f := range got {
		if _, err := s.Read(context.Background(), f.Path); err != nil {
			t.Fatal(err)
		}
		if at := repo.asked[len(repo.asked)-1]; at != want[f.Path] {
			t.Errorf("%s is read from %q, want %q", f.Path, at, want[f.Path])
		}
	}
	n := len(repo.asked)
	for _, p := range []string{"", ".", "..", "../README.md", "/README.md", "static/../../ci.yml", "a//b.md", "guides/"} {
		if _, err := s.Read(context.Background(), p); err == nil {
			t.Errorf("%q was read", p)
		}
	}
	if len(repo.asked) != n {
		t.Errorf("asked the repository for %q", repo.asked[n:])
	}
	if InFolder(repo, "") != Store(repo) {
		t.Error("the root folder changes the store")
	}
}

// TestInFolder_Answers proves paths in answers are the wiki's: in diffs, commits
// and changes, where those outside the folder are told apart.
func TestInFolder_Answers(t *testing.T) {
	ctx := context.Background()
	repo := &repoStub{
		diff:    "diff --git a/docs/en/x.md b/docs/en/x.md\n--- a/docs/en/x.md\n+++ b/docs/en/x.md\n@@ -1 +1 @@\n-see a/docs/en/y.md\n+see b/docs/en/y.md\n",
		changes: Changes{Files: []Change{{Path: "docs/en/x.md"}, {Path: "static/a.png"}, {Path: "README.md"}, {Path: "docs/z.md"}}},
	}
	s := InFolder(repo, "docs/en").(folderStore)

	h, err := s.History(ctx, "", "x.md", 1)
	wantDiff := "diff --git a/x.md b/x.md\n--- a/x.md\n+++ b/x.md\n@@ -1 +1 @@\n-see a/docs/en/y.md\n+see b/docs/en/y.md\n"
	if err != nil || h[0].Diff != wantDiff || repo.asked[0] != "docs/en/x.md" {
		t.Errorf("history of %q: %q, %v", repo.asked, h[0].Diff, err)
	}

	if at, err := s.Changed(ctx, "", "x.md"); err != nil || at.Unix() != 7 || repo.asked[1] != "docs/en/x.md" {
		t.Errorf("changed at %v, %v, asked of %q", at, err, repo.asked)
	}

	c, err := s.Changes(ctx, "d")
	if err != nil || len(c.Files) != 2 || c.Files[0].Path != "x.md" || c.Files[1].Path != "static/a.png" ||
		!slices.Equal(c.Outside, []string{"README.md", "docs/z.md"}) {
		t.Errorf("changes %+v, %v", c, err)
	}

	ops := []CommitOp{{Op: OpWrite, Path: "guides/x.md"}, {Op: OpRemove, Path: "static/a.png"}}
	res, err := s.Commit(ctx, CommitRequest{Ops: ops})
	if err != nil || repo.commit.Ops[0].Path != "docs/en/guides/x.md" || repo.commit.Ops[1].Path != "static/a.png" {
		t.Errorf("committed %+v, %v", repo.commit.Ops, err)
	}
	if ops[0].Path != "guides/x.md" {
		t.Error("the caller's operations were changed")
	}
	if res.Versions["guides/x.md"] != "v" || res.Files[0].Path != "../../ci.yml" {
		t.Errorf("answered %+v", res)
	}
	if _, err := s.Commit(ctx, CommitRequest{Ops: []CommitOp{{Op: OpWrite, Path: "../ci.yml"}}}); err == nil {
		t.Error("a write outside the wiki was committed")
	}
}

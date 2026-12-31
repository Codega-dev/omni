package gitrepo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitOut runs git in dir with a clean environment (no inherited GIT_DIR) and
// returns trimmed output.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	env := []string{}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env,
		"GIT_AUTHOR_NAME=seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// filterOrigin builds a bare origin with several commits that accepts
// partial-clone filters, and returns its file:// URL and the seed checkout.
func filterOrigin(t *testing.T) (url, seed string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	seed = filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
	gitOut(t, root, "init", "-b", "main", seed)
	write := func(rel, body string) {
		p := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "hello\n")
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "first")
	write("docs/a.md", "alpha\n")
	write("docs/b.md", "beta\n")
	write("img/pic.png", "\x89PNG\x00\x01")
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "second")
	write("docs/a.md", "alpha two\n")
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "third")
	gitOut(t, root, "init", "--bare", origin)
	gitOut(t, origin, "config", "uploadpack.allowFilter", "true")
	gitOut(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	gitOut(t, seed, "remote", "add", "origin", origin)
	gitOut(t, seed, "push", "origin", "main")
	gitOut(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")
	return "file://" + origin, seed
}

func TestVersion_MatchesHashObject(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	cases := map[string][]byte{
		"empty":  {},
		"crlf":   []byte("one\r\ntwo\r\n"),
		"bom":    []byte("\xef\xbb\xbftitle\n"),
		"binary": {0x00, 0xff, 0x10, 0x80, 0x00},
		"text":   []byte("plain\n"),
	}
	for name, b := range cases {
		cmd := exec.Command("git", "hash-object", "--stdin")
		cmd.Stdin = strings.NewReader(string(b))
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := Version(b), strings.TrimSpace(string(out)); got != want {
			t.Errorf("%s: Version = %s, want %s", name, got, want)
		}
	}
}

func TestReadVersion_OldVersionAfterOverwrite(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Write("", "docs/p.md", []byte("v1\n"), "Ada", "ada@example.com", "Add p")
	if err != nil {
		t.Fatal(err)
	}
	v1 := Version([]byte("v1\n"))
	if _, err := r.Write(res.Worktree, "docs/p.md", []byte("v2\n"), "Ada", "ada@example.com", "Edit p"); err != nil {
		t.Fatal(err)
	}
	cur, _ := r.Read(res.Worktree, "docs/p.md")
	if string(cur) != "v2\n" {
		t.Fatalf("current = %q", cur)
	}
	old, err := r.ReadVersion(v1)
	if err != nil || string(old) != "v1\n" {
		t.Fatalf("ReadVersion(v1) = %q, %v", old, err)
	}
	for _, bad := range []string{"", "xyz", "--help", "HEAD", strings.Repeat("g", 40), strings.ToUpper(v1), strings.Repeat("0", 40)} {
		if _, err := r.ReadVersion(bad); err == nil {
			t.Errorf("ReadVersion(%q) succeeded", bad)
		}
	}
	// A tree id is not a version.
	tree := gitOut(t, r.mainDir, "rev-parse", "HEAD^{tree}")
	if _, err := r.ReadVersion(tree); err == nil {
		t.Error("ReadVersion(tree id) succeeded")
	}
}

func TestLs_MatchesLsTreeAndPrefix(t *testing.T) {
	origin := setupOrigin(t)
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Write("", "docs/x.md", []byte("xx\n"), "Ada", "ada@example.com", "Add x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write(res.Worktree, "img/p.png", []byte{0, 1, 2}, "Ada", "ada@example.com", "Add p"); err != nil {
		t.Fatal(err)
	}
	all, err := r.Ls(res.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	want := gitOut(t, r.dirFor(res.Worktree), "ls-tree", "-r", "--name-only", "HEAD")
	var got []string
	for _, f := range all.Files {
		got = append(got, f.Path)
		b, _ := r.Read(res.Worktree, f.Path)
		if f.Version != Version(b) || f.Size != int64(len(b)) {
			t.Errorf("%s: version/size %s/%d, want %s/%d", f.Path, f.Version, f.Size, Version(b), len(b))
		}
	}
	if strings.Join(got, "\n") != want {
		t.Errorf("paths = %v, want %q", got, want)
	}
	if all.Head != gitOut(t, r.dirFor(res.Worktree), "rev-parse", "HEAD") {
		t.Errorf("head = %s", all.Head)
	}
	docs, err := r.Ls(res.Worktree, "docs/")
	if err != nil || len(docs.Files) != 1 || docs.Files[0].Path != "docs/x.md" {
		t.Errorf("prefix docs/ = %+v, %v", docs, err)
	}
	none, err := r.Ls("", "nope/")
	if err != nil || none.Files == nil || len(none.Files) != 0 {
		t.Errorf("empty prefix result = %+v, %v", none, err)
	}
	if _, err := r.Ls("wt-nope", ""); err == nil {
		t.Error("Ls on unknown worktree succeeded")
	}
}

func TestChanges_AgainstMergeBaseAfterTrunkMoved(t *testing.T) {
	url, seed := filterOrigin(t)
	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	wt, err := r.CreateWorktree("", "ada-draft")
	if err != nil {
		t.Fatal(err)
	}
	a1 := Version([]byte("alpha two\n"))
	// Draft: modify docs/a.md, add docs/new.md, delete docs/b.md.
	if _, err := r.Write(wt.ID, "docs/a.md", []byte("alpha draft\n"), "Ada", "ada@example.com", "Edit a"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write(wt.ID, "docs/new.md", []byte("fresh\n"), "Ada", "ada@example.com", "Add new"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(wt.ID, "docs/b.md", "Ada", "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	// Trunk moves on with an unrelated file.
	if err := os.WriteFile(filepath.Join(seed, "other.md"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "trunk moves")
	gitOut(t, seed, "push", "origin", "main")
	if _, err := r.Pull(); err != nil {
		t.Fatal(err)
	}
	res, err := r.Changes(wt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Base == res.Trunk || res.Base == "" {
		t.Errorf("base %s should differ from moved trunk %s", res.Base, res.Trunk)
	}
	if res.Trunk != gitOut(t, r.mainDir, "rev-parse", "main") || res.Head != gitOut(t, r.dirFor(wt.ID), "rev-parse", "HEAD") {
		t.Errorf("head/trunk wrong: %+v", res)
	}
	want := []Change{
		{Path: "docs/a.md", Status: "M", Version: Version([]byte("alpha draft\n")), OldVersion: a1},
		{Path: "docs/b.md", Status: "D", Version: "", OldVersion: Version([]byte("beta\n"))},
		{Path: "docs/new.md", Status: "A", Version: Version([]byte("fresh\n")), OldVersion: ""},
	}
	if len(res.Files) != len(want) {
		t.Fatalf("files = %+v", res.Files)
	}
	for i, w := range want {
		if res.Files[i] != w {
			t.Errorf("file %d = %+v, want %+v", i, res.Files[i], w)
		}
	}
	trunk, err := r.Changes("")
	if err != nil || trunk.Files == nil || len(trunk.Files) != 0 {
		t.Errorf("trunk changes = %+v, %v", trunk, err)
	}
	if _, err := r.Changes("wt-nope"); err == nil {
		t.Error("Changes on unknown worktree succeeded")
	}
}

func TestOpen_FreshCloneIsPartialWithHistory(t *testing.T) {
	url, _ := filterOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	r, err := Open(Config{URL: url, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, r.mainDir, "config", "remote.origin.promisor"); got != "true" {
		t.Errorf("remote.origin.promisor = %q, want true", got)
	}
	if got := gitOut(t, r.mainDir, "rev-parse", "--is-shallow-repository"); got != "false" {
		t.Errorf("shallow = %q", got)
	}
	log, err := r.Log("", "README.md", 10)
	if err != nil || len(log) != 1 || log[0].Message != "first" {
		t.Fatalf("log reaches first commit: %+v, %v", log, err)
	}
	if _, err := r.Show("", log[0].Sha, "README.md"); err != nil {
		t.Errorf("Show: %v", err)
	}
}

func TestOpen_ConvertsShallowCloneInPlace(t *testing.T) {
	url, _ := filterOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	mainDir := filepath.Join(dir, "main")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "clone", "--depth", "1", "-c", "core.autocrlf=false", url, mainDir)
	if gitOut(t, mainDir, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("setup: clone is not shallow")
	}
	// A draft worktree made before the conversion.
	gitOut(t, mainDir, "worktree", "add", "-b", "garnish-draft/old-draft", filepath.Join(dir, "worktrees", "old-draft"), "main")

	r, err := Open(Config{URL: url, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if gitOut(t, mainDir, "rev-parse", "--is-shallow-repository") != "false" {
		t.Error("still shallow after Open")
	}
	if gitOut(t, mainDir, "config", "remote.origin.promisor") != "true" {
		t.Error("not converted to a partial clone")
	}
	wts, err := r.Worktrees()
	if err != nil || len(wts) != 1 || wts[0].ID != "old-draft" {
		t.Errorf("worktrees after conversion: %+v, %v", wts, err)
	}
	// History is available.
	if n := gitOut(t, mainDir, "rev-list", "--count", "HEAD"); n != "3" {
		t.Errorf("commits = %s, want 3", n)
	}
	log, err := r.Log("", "README.md", 10)
	if err != nil || len(log) != 1 || log[0].Message != "first" {
		t.Errorf("log: %+v, %v", log, err)
	}
	// Blobs of old commits were not fetched, and come back on demand.
	old := Version([]byte("alpha\n")) // docs/a.md at the second commit
	if exec.Command("git", "-C", mainDir, "--no-lazy-fetch", "cat-file", "-e", old).Run() == nil {
		t.Error("old blob already local; conversion fetched blobs")
	}
	got, err := r.ReadVersion(old)
	if err != nil || string(got) != "alpha\n" {
		t.Errorf("ReadVersion(old) = %q, %v", got, err)
	}
	// Reopening is a no-op.
	if _, err := Open(Config{URL: url, Dir: dir}); err != nil {
		t.Errorf("reopen: %v", err)
	}
}

// TestReadDir_Contract pins the search plugin's contract: names, kinds and
// sizes come back as they are on disk, with .git excluded.
func TestReadDir_Contract(t *testing.T) {
	url, _ := filterOrigin(t)
	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	ents, err := r.ReadDir("", "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name)
		if e.Name == "README.md" && (e.IsDir || e.Size != 6 || e.Modified.IsZero()) {
			t.Errorf("README entry = %+v", e)
		}
	}
	if strings.Join(names, ",") != "README.md,docs,img" {
		t.Errorf("names = %v", names)
	}
}

// TestWorktreeIDIsAPlainName: every operation takes a draft's id and nothing else.
func TestWorktreeIDIsAPlainName(t *testing.T) {
	r, err := Open(Config{URL: setupOrigin(t), Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Write("", "a.md", []byte("x"), "A", "a@example.test", "Real")
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(r.worktreeRoot), "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "a.png"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"..", ".", "../other", "../" + filepath.Base(r.mainDir), res.Worktree + "/../../other", "../..", other, `..\other`} {
		if b, err := r.Read(id, "a.png"); err == nil {
			t.Errorf("Read(%q) = %q", id, b)
		}
		if _, err := r.ReadDir(id, ""); err == nil {
			t.Errorf("ReadDir(%q) succeeded", id)
		}
		if _, err := r.Ls(id, ""); err == nil {
			t.Errorf("Ls(%q) succeeded", id)
		}
		if _, err := r.Log(id, "a.png", 1); err == nil {
			t.Errorf("Log(%q) succeeded", id)
		}
		if _, err := r.Show(id, "abcdef0", "a.png"); err == nil || !strings.Contains(err.Error(), "unknown worktree") {
			t.Errorf("Show(%q): %v", id, err)
		}
		if _, err := r.CreateWorktree("", id); err == nil {
			t.Errorf("CreateWorktree(%q) succeeded", id)
		}
		if err := r.DeleteWorktree(id); err == nil {
			t.Errorf("DeleteWorktree(%q) succeeded", id)
		}
	}
	if b, err := r.Read(res.Worktree, "a.md"); err != nil || string(b) != "x" {
		t.Errorf("the real draft: %q, %v", b, err)
	}
}

// A file is read from the worktree's own files, also through a symbolic link.
func TestRead_TheWorktreesFiles(t *testing.T) {
	r, origin := commitFixture(t)
	outside := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(outside, []byte("not the wiki's"), 0o600); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(t.TempDir(), "seed3")
	gitOut(t, filepath.Dir(seed), "clone", "-q", origin, seed)
	for name, to := range map[string]string{"in.txt": "docs/a.md", "folder": "docs", "out.txt": outside, "conf.txt": ".git/config", "up": ".."} {
		if err := os.Symlink(to, filepath.Join(seed, name)); err != nil {
			t.Fatal(err)
		}
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-q", "-m", "Links")
	gitOut(t, seed, "push", "-q", "origin", "main")
	if _, err := r.Pull(); err != nil {
		t.Fatal(err)
	}
	want, err := r.Read("", "docs/a.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"in.txt", "folder/a.md"} {
		if got, err := r.Read("", p); err != nil || string(got) != string(want) {
			t.Errorf("%s is %q, %v", p, got, err)
		}
	}
	for _, p := range []string{"out.txt", "conf.txt", ".git/config", ".git"} {
		if got, err := r.Read("", p); err == nil {
			t.Errorf("%s is %q", p, got)
		}
	}
	for _, p := range []string{"up", ".git", "none"} {
		if got, err := r.ReadDir("", p); err == nil {
			t.Errorf("%s has %v", p, got)
		}
	}
	if got, err := r.ReadDir("", "folder"); err != nil || len(got) == 0 {
		t.Errorf("folder has %v, %v", got, err)
	}
	if _, err := r.Read("", "none.txt"); !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), r.mainDir) {
		t.Errorf("a file that is not there: %v", err)
	}
}

func TestReadUpTo(t *testing.T) {
	r, _ := commitFixture(t)
	size := int64(len("Refunds within 14 days.\n"))
	if got, err := r.ReadUpTo("", "guides/refunds.md", size); err != nil || int64(len(got)) != size {
		t.Errorf("at the limit: %q, %v", got, err)
	}
	if got, err := r.ReadUpTo("", "guides/refunds.md", size-1); !errors.Is(err, ErrTooLarge) || got != nil {
		t.Errorf("over the limit: %q, %v", got, err)
	}
}

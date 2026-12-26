package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni-plugin-git/gitrepo"
	"example.com/omni/plugin"
)

// fakeStore is the test fileStore: it answers canned metadata and bytes,
// and its export is content-addressed by filename so a second export of
// the same bytes is a reuse, not an upload.
type fakeStore struct {
	metaVal fileMeta
	metaErr error
	data    []byte
	fetches int
	puts    int
	names   []string
	ids     map[string]string
}

func (f *fakeStore) meta(context.Context, string) (fileMeta, error) {
	if f.metaErr != nil {
		return fileMeta{}, f.metaErr
	}
	return f.metaVal, nil
}

func (f *fakeStore) fetch(context.Context, string, int64) ([]byte, error) {
	f.fetches++
	return f.data, nil
}

func (f *fakeStore) export(_ context.Context, _, filename, _ string, _ []byte) (string, error) {
	if id, ok := f.ids[filename]; ok {
		return id, nil
	}
	f.puts++
	f.names = append(f.names, filename)
	if f.ids == nil {
		f.ids = map[string]string{}
	}
	id := fmt.Sprintf("export-%d", f.puts)
	f.ids[filename] = id
	return id, nil
}

func humanCtx(groups ...string) context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "human", GroupIDs: groups})
}

func pluginCtx() context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "plugin"})
}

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

// testRepo builds a throwaway local origin with one commit and clones it,
// returning the Repo and the main checkout's directory.
func testRepo(t *testing.T) (*gitrepo.Repo, string) {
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
	seedGit(t, seed, "remote", "add", "origin", origin)
	seedGit(t, seed, "push", "origin", "main")
	seedGit(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")
	dir := filepath.Join(root, "clone")
	r, err := gitrepo.Open(gitrepo.Config{URL: origin, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// Open keeps the main checkout at Dir/main (drafts under Dir/worktrees).
	return r, filepath.Join(dir, "main")
}

func decodeJSON(t *testing.T, out []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(out, into); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
}

func TestWriteFromFileID(t *testing.T) {
	repo, _ := testRepo(t)
	files := &fakeStore{
		metaVal: fileMeta{groupID: "g1", size: int64(len("from files")), confirmed: true},
		data:    []byte("from files"),
	}
	srv := &server{repo: repo, files: files}
	out, err := srv.write(humanCtx("g1"), []byte(`{"path":"a.txt","file_id":"f1","message":"add a"}`))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	var wr struct {
		Worktree string `json:"worktree"`
	}
	decodeJSON(t, out, &wr)
	got, err := repo.Read(wr.Worktree, "a.txt")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "from files" {
		t.Fatalf("committed %q, want %q", got, "from files")
	}
	if files.fetches != 1 {
		t.Fatalf("fetches = %d, want 1", files.fetches)
	}
}

func TestWriteRefusesBothOrNeither(t *testing.T) {
	srv := &server{files: &fakeStore{}}
	for _, body := range []string{
		`{"path":"a.txt","content_b64":"aGk=","file_id":"f1","message":"m"}`,
		`{"path":"a.txt","message":"m"}`,
	} {
		if _, err := srv.write(humanCtx("g1"), []byte(body)); err == nil {
			t.Fatalf("%s: want an error", body)
		}
	}
}

func TestWriteFileIDOtherGroupRefused(t *testing.T) {
	repo, _ := testRepo(t)
	files := &fakeStore{
		metaVal: fileMeta{groupID: "g2", size: 2, confirmed: true},
		data:    []byte("hi"),
	}
	srv := &server{repo: repo, files: files}
	_, err := srv.write(humanCtx("g1"), []byte(`{"path":"a.txt","file_id":"f1","message":"m"}`))
	if err == nil || !strings.Contains(err.Error(), "group you are not in") {
		t.Fatalf("err = %v, want the group refusal", err)
	}
	if files.fetches != 0 {
		t.Fatalf("fetches = %d, want 0", files.fetches)
	}
}

func TestWriteFileIDFromPluginCaller(t *testing.T) {
	repo, _ := testRepo(t)
	files := &fakeStore{
		metaVal: fileMeta{groupID: "g2", size: 3, confirmed: true},
		data:    []byte("hey"),
	}
	srv := &server{repo: repo, files: files}
	out, err := srv.write(pluginCtx(), []byte(`{"path":"a.txt","file_id":"f1","message":"m"}`))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	var wr struct {
		Worktree string `json:"worktree"`
	}
	decodeJSON(t, out, &wr)
	got, err := repo.Read(wr.Worktree, "a.txt")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "hey" {
		t.Fatalf("committed %q, want %q", got, "hey")
	}
}

func TestWriteFileIDUnconfirmedRefused(t *testing.T) {
	srv := &server{files: &fakeStore{metaVal: fileMeta{groupID: "g1", size: 2}}}
	_, err := srv.write(humanCtx("g1"), []byte(`{"path":"a.txt","file_id":"f1","message":"m"}`))
	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("err = %v, want the unconfirmed refusal", err)
	}
}

func TestStatReportsHash(t *testing.T) {
	repo, dir := testRepo(t)
	data := []byte("stat me")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &server{repo: repo}
	out, err := srv.stat(context.Background(), []byte(`{"path":"a.txt"}`))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	var res struct {
		Exists bool   `json:"exists"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"`
	}
	decodeJSON(t, out, &res)
	if !res.Exists || res.Size != len(data) || res.SHA256 != sha256Hex(data) {
		t.Fatalf("stat = %+v, want exists size %d sha %s", res, len(data), sha256Hex(data))
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.stat(context.Background(), []byte(`{"path":"sub"}`)); err == nil {
		t.Fatal("stat of a directory: want an error")
	}
}

func TestStatMissing(t *testing.T) {
	repo, _ := testRepo(t)
	srv := &server{repo: repo}
	out, err := srv.stat(context.Background(), []byte(`{"path":"nope.txt"}`))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	var res struct {
		Exists bool `json:"exists"`
	}
	decodeJSON(t, out, &res)
	if res.Exists {
		t.Fatal("exists = true for a missing file")
	}
}

func TestExportUploadsOnce(t *testing.T) {
	repo, dir := testRepo(t)
	data := []byte("png bytes")
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	files := &fakeStore{}
	srv := &server{repo: repo, files: files}
	body := []byte(`{"path":"pic.png","group_id":"g1"}`)
	out1, err := srv.export(humanCtx("g1"), body)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	out2, err := srv.export(humanCtx("g1"), body)
	if err != nil {
		t.Fatalf("export again: %v", err)
	}
	var e1, e2 struct {
		FileID string `json:"file_id"`
		SHA256 string `json:"sha256"`
	}
	decodeJSON(t, out1, &e1)
	decodeJSON(t, out2, &e2)
	if e1.FileID == "" || e1.FileID != e2.FileID {
		t.Fatalf("ids = %q, %q; want the same non-empty id", e1.FileID, e2.FileID)
	}
	if files.puts != 1 {
		t.Fatalf("puts = %d, want 1", files.puts)
	}
	if len(files.names) != 1 || files.names[0] != sha256Hex(data)+".png" {
		t.Fatalf("names = %v, want [%s]", files.names, sha256Hex(data)+".png")
	}
	if e1.SHA256 != sha256Hex(data) {
		t.Fatalf("sha = %q, want %q", e1.SHA256, sha256Hex(data))
	}
}

func TestExportMissing(t *testing.T) {
	repo, _ := testRepo(t)
	files := &fakeStore{}
	srv := &server{repo: repo, files: files}
	out, err := srv.export(humanCtx("g1"), []byte(`{"path":"nope.png","group_id":"g1"}`))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var res struct {
		Missing bool `json:"missing"`
	}
	decodeJSON(t, out, &res)
	if !res.Missing {
		t.Fatalf("res = %s, want missing", out)
	}
	if files.puts != 0 {
		t.Fatalf("puts = %d, want 0", files.puts)
	}
}

func TestExportOtherGroupRefused(t *testing.T) {
	repo, dir := testRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := &fakeStore{}
	srv := &server{repo: repo, files: files}
	_, err := srv.export(humanCtx("g1"), []byte(`{"path":"pic.png","group_id":"g2"}`))
	if err == nil || !strings.Contains(err.Error(), "group you are not in") {
		t.Fatalf("err = %v, want the group refusal", err)
	}
	if files.puts != 0 {
		t.Fatalf("puts = %d, want 0", files.puts)
	}
}

func TestRolesReaderStatsAndExports(t *testing.T) {
	roles, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatalf("LoadRoles: %v", err)
	}
	var reader []plugin.Grant
	for _, r := range roles {
		if r.Name == "git_reader" {
			reader = r.Grants
		}
	}
	if reader == nil {
		t.Fatal("no git_reader role")
	}
	for _, want := range []string{"handler:git.read_many", "handler:git.stat", "handler:git.export"} {
		found := false
		for _, g := range reader {
			if g.Action == "invoke" && g.Resource == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("git_reader lacks invoke %s: %+v", want, reader)
		}
	}
}

// TestWriteFileIDPinned: a caller that checked a file's bytes names their
// sha256, and bytes that were swapped meanwhile are not committed.
func TestWriteFileIDPinned(t *testing.T) {
	repo, _ := testRepo(t)
	good := []byte("checked")
	s := &server{repo: repo, files: &fakeStore{metaVal: fileMeta{groupID: "g1", size: int64(len(good)), confirmed: true}, data: good}}
	write := func(req map[string]any) ([]byte, error) {
		req["path"], req["message"] = "images/x.png", "Add"
		body, _ := json.Marshal(req)
		return s.write(pluginCtx(), body)
	}
	if _, err := write(map[string]any{"file_id": "f", "sha256": sha256Hex([]byte("swapped"))}); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("other bytes than the ones checked: %v", err)
	}
	if wts, err := repo.Worktrees(); err != nil || len(wts) != 0 {
		t.Errorf("a refused write left %v, %v", wts, err)
	}
	if _, err := write(map[string]any{"content_b64": "eA==", "sha256": sha256Hex([]byte("x"))}); err == nil {
		t.Error("sha256 without file_id was accepted, and would not have been looked at")
	}
	if _, err := write(map[string]any{"file_id": "f", "sha256": sha256Hex(good)}); err != nil {
		t.Errorf("the bytes that were checked: %v", err)
	}
}

// TestTransferErrorsHoldNoLink: a presigned address works for whoever reads it,
// so a failed transfer must not put one in an error.
func TestTransferErrorsHoldNoLink(t *testing.T) {
	_, err := http.Get("http://127.0.0.1:1/bucket/key?sig=topsecret")
	if err == nil || !strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("http.Client's error: %v", err)
	}
	if got := withoutURL(err); got == nil || strings.Contains(got.Error(), "topsecret") || strings.Contains(got.Error(), "bucket") {
		t.Errorf("withoutURL: %v", got)
	}
}

// TestReadManyHandler: the wire shape of git.read_many.
func TestReadManyHandler(t *testing.T) {
	repo, _ := testRepo(t)
	s := &server{repo: repo}
	hello, err := repo.Read("", "README.md")
	if err != nil {
		t.Fatal(err)
	}
	id := gitrepo.Version(hello)
	out, err := s.readMany(context.Background(), []byte(`{"versions":["`+id+`","`+id+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"files":{"` + id + `":"` + base64.StdEncoding.EncodeToString(hello) + `"},"rest":[],"too_large":[]}`
	if string(out) != want {
		t.Fatalf("answer = %s, want %s", out, want)
	}
	if _, err := s.readMany(context.Background(), []byte(`{"versions":["HEAD"]}`)); err == nil {
		t.Fatal("a ref name was accepted")
	}
}

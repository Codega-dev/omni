package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// png1x1 is a valid one-pixel PNG, encoded once for the tests.
func png1x1(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// fakeFiles is an in-memory fileStore recording what was fetched. Like omni it
// answers the plugin's key about every file, and a caller's token only about the
// files readers gives it.
type fakeFiles struct {
	metas   map[string]fileMeta
	data    map[string][]byte
	readers map[string][]string // token to file ids
	fetched []string
	staged  []string // "group filename mime size ttl"
	linked  []string // "id ttl"
}

// omniKeys tells the plugin's key from a caller's token, as a request does.
var omniKeys, _ = plugin.NewClient(plugin.Credentials{Endpoint: "http://127.0.0.1:1/query", APIKey: "plugin-key"})

func (f *fakeFiles) meta(ctx context.Context, id string) (fileMeta, error) {
	m, ok := f.metas[id]
	if who := omniKeys.Bearer(ctx); !ok || who != "plugin-key" && !slices.Contains(f.readers[who], id) {
		return fileMeta{}, fmt.Errorf("no file %s", id)
	}
	return m, nil
}

func (f *fakeFiles) link(_ context.Context, id string, ttl time.Duration) (string, error) {
	f.linked = append(f.linked, fmt.Sprint(id, " ", ttl))
	return "https://storage.test/" + id + "?sig=s", nil
}

func (f *fakeFiles) stage(_ context.Context, group, filename, mime string, size int64, ttl time.Duration) (stagedUpload, error) {
	id := fmt.Sprintf("staged-%d", len(f.staged)+1)
	f.staged = append(f.staged, fmt.Sprint(group, " ", filename, " ", mime, " ", size, " ", ttl))
	if f.metas == nil {
		f.metas, f.data = map[string]fileMeta{}, map[string][]byte{}
	}
	f.metas[id] = fileMeta{groupID: group, size: size}
	return stagedUpload{ID: id, URL: "https://storage.test/" + id + "?sig=put", Method: "PUT", Headers: []uploadHeader{{"Content-Type", mime}}}, nil
}

func (f *fakeFiles) confirm(_ context.Context, id string) error {
	m, ok := f.metas[id]
	if d, sent := f.data[id]; !ok || !sent || int64(len(d)) != m.size {
		return errors.New("stat /srv/storage/" + id + ": no such file")
	}
	m.confirmed = true
	f.metas[id] = m
	return nil
}

func (f *fakeFiles) fetch(_ context.Context, id string, size int64) ([]byte, error) {
	f.fetched = append(f.fetched, id)
	d, ok := f.data[id]
	if !ok {
		return nil, fmt.Errorf("no bytes for %s", id)
	}
	if int64(len(d)) != size {
		return nil, fmt.Errorf("got %d bytes, want %d", len(d), size)
	}
	return d, nil
}

// fakeImageWrite records one WriteFile call.
type fakeImageWrite struct {
	worktree, path, fileID, sha256, message string
}

// fakeImageExport records one Export call.
type fakeImageExport struct {
	worktree, path, groupID string
}

// fakeImageGit is an in-memory Blobs: a draft-scoped path→content map that
// forks "wt-fork" off the default worktree on the first write, like git.
type fakeImageGit struct {
	files     map[string][]byte
	writes    []fakeImageWrite
	exports   []fakeImageExport
	exportID  string
	missing   bool
	exportErr error
}

// noBlobs stands in for the Blobs methods a fake has no use for.
type noBlobs struct{}

func (noBlobs) Assets(context.Context) ([]backend.FileMeta, error) {
	return nil, errors.New("fake: no assets")
}
func (noBlobs) Stat(context.Context, string, string) (bool, string, error) {
	return false, "", errors.New("fake: no stat")
}
func (noBlobs) WriteFile(context.Context, string, string, string, string, string) (string, error) {
	return "", errors.New("fake: no write_file")
}
func (noBlobs) Export(context.Context, string, string, string) (string, bool, error) {
	return "", false, errors.New("fake: no export")
}

func (f *fakeImageGit) Assets(context.Context) ([]backend.FileMeta, error) {
	return nil, errors.New("fake: no assets")
}

func (f *fakeImageGit) Listing(context.Context) (backend.Listing, error) {
	return backend.Listing{}, errors.New("fake: no listing")
}

// imageSrc is a page source that also has blobs.
type imageSrc struct {
	*fakeSource
	*fakeImageGit
}

func (s imageSrc) Capabilities() []backend.Capability {
	return append(s.fakeSource.Capabilities(), backend.CapBlobs)
}

func (s imageSrc) Listing(ctx context.Context) (backend.Listing, error) {
	pages, err := s.List(ctx)
	return backend.Listing{Pages: pages}, err
}

func (f *fakeImageGit) Export(_ context.Context, worktree, path, groupID string) (string, bool, error) {
	f.exports = append(f.exports, fakeImageExport{worktree, path, groupID})
	if f.exportErr != nil {
		return "", false, f.exportErr
	}
	if f.missing {
		return "", true, nil
	}
	if f.exportID != "" {
		return f.exportID, false, nil
	}
	return "file:" + path, false, nil
}

func (f *fakeImageGit) Stat(_ context.Context, _, path string) (bool, string, error) {
	d, ok := f.files[path]
	if !ok {
		return false, "", nil
	}
	return true, sha256Hex(d), nil
}

func (f *fakeImageGit) WriteFile(_ context.Context, worktree, path, fileID, sha256, message string) (string, error) {
	if f.files == nil {
		f.files = map[string][]byte{}
	}
	f.writes = append(f.writes, fakeImageWrite{worktree, path, fileID, sha256, message})
	f.files[path] = []byte("written:" + fileID)
	if worktree == "" {
		return "wt-fork", nil
	}
	return worktree, nil
}

// imageServer builds a wiki server over dept/page.md with the given stores.
func imageServer(t *testing.T, files fileStore, git *fakeImageGit) *server {
	t.Helper()
	fs := newFakeSource(map[string]string{"dept/page.md": "1"})
	s := &server{src: fs, files: files}
	if git != nil {
		s.src = imageSrc{fs, git}
	}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s
}

// asCaller wraps a handler so the test calls it as the person u-1 in group g1,
// the way the server attaches identity and token, while reusing callHandler and
// callHandlerErr.
func asCaller(fn func(context.Context, []byte) ([]byte, error)) func(context.Context, []byte) ([]byte, error) {
	return asPerson("u-1", fn)
}

// asPerson is asCaller for another person of the group.
func asPerson(user string, fn func(context.Context, []byte) ([]byte, error)) func(context.Context, []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		return fn(plugin.WithIdentity(plugin.WithCallerToken(ctx, "token-"+user), plugin.Identity{
			UserID: user, GroupIDs: []string{"g1"},
		}), body)
	}
}

// callImage runs imageSave as a g1 caller and decodes its answer.
func callImage(t *testing.T, s *server, req any) map[string]any {
	t.Helper()
	out := callHandler(t, asCaller(s.imageSave), req)
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// uploadFiles is a fakeFiles holding one confirmed upload in g1, which u-1 may
// read.
func uploadFiles(data []byte) *fakeFiles {
	return &fakeFiles{
		readers: map[string][]string{"token-u-1": {"f1"}},
		metas: map[string]fileMeta{"f1": {groupID: "g1", size: int64(len(data)), confirmed: true}},
		data:  map[string][]byte{"f1": data},
	}
}

func TestImageSave_WritesIntoDraft(t *testing.T) {
	png := png1x1(t)
	files, git := uploadFiles(png), &fakeImageGit{}
	s := imageServer(t, files, git)

	resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1"})
	if resp["draft"] != "wt-fork" || resp["path"] != "dept/images/x.png" ||
		resp["ref"] != "images/x.png" || resp["written"] != true {
		t.Errorf("answer = %v", resp)
	}
	if len(git.writes) != 1 {
		t.Fatalf("writes = %+v, want one", git.writes)
	}
	w := git.writes[0]
	if w.path != "dept/images/x.png" || w.fileID != "f1" || w.sha256 != sha256Hex(png) || w.message != "Add image dept/images/x.png" {
		t.Errorf("write = %+v", w)
	}
}

func TestImageSave_RidesGivenDraft(t *testing.T) {
	png := png1x1(t)
	git := &fakeImageGit{files: map[string][]byte{"dept/page.md": []byte("x")}}
	s := imageServer(t, uploadFiles(png), git)

	resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1", "draft": "wt-d"})
	if resp["draft"] != "wt-d" {
		t.Errorf("draft = %v, want the given wt-d", resp["draft"])
	}
	if len(git.writes) != 1 || git.writes[0].worktree != "wt-d" {
		t.Errorf("writes = %+v, want one riding wt-d", git.writes)
	}
}

func TestImageSave_SharedGoesToStatic(t *testing.T) {
	png := png1x1(t)
	git := &fakeImageGit{}
	s := imageServer(t, uploadFiles(png), git)

	resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "/images/x.png", "file_id": "f1"})
	if resp["path"] != "static/images/x.png" || resp["ref"] != "/images/x.png" {
		t.Errorf("answer = %v, want the shared static path under the /images/ ref", resp)
	}
	if len(git.writes) != 1 || git.writes[0].path != "static/images/x.png" {
		t.Errorf("writes = %+v", git.writes)
	}
}

func TestImageSave_SameBytesReused(t *testing.T) {
	png := png1x1(t)
	git := &fakeImageGit{files: map[string][]byte{"dept/images/x.png": png, "dept/page.md": []byte("x")}}
	s := imageServer(t, uploadFiles(png), git)

	resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1", "draft": "wt-d"})
	if resp["written"] != false || resp["path"] != "dept/images/x.png" || resp["ref"] != "images/x.png" {
		t.Errorf("answer = %v, want the existing name reused", resp)
	}
	if resp["draft"] != "wt-d" {
		t.Errorf("draft = %v, want the request draft on a reuse", resp["draft"])
	}
	if len(git.writes) != 0 {
		t.Errorf("reuse wrote %+v", git.writes)
	}
}

func TestImageSave_ClashSavesNumbered(t *testing.T) {
	png := png1x1(t)
	git := &fakeImageGit{files: map[string][]byte{"dept/images/x.png": []byte("other")}}
	s := imageServer(t, uploadFiles(png), git)

	resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1"})
	if resp["path"] != "dept/images/x_1.png" || resp["ref"] != "images/x_1.png" {
		t.Errorf("answer = %v, want the _1 name and its ref", resp)
	}

	git.files["dept/images/x_1.png"] = []byte("also other")
	resp = callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1"})
	if resp["path"] != "dept/images/x_2.png" || resp["ref"] != "images/x_2.png" {
		t.Errorf("answer = %v, want the _2 name and its ref", resp)
	}
}

func TestImageSave_RefusesOtherGroupsUpload(t *testing.T) {
	png := png1x1(t)
	files := uploadFiles(png)
	files.metas["f1"] = fileMeta{groupID: "g2", size: int64(len(png)), confirmed: true}
	git := &fakeImageGit{}
	s := imageServer(t, files, git)

	err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1"})
	if err == nil || !strings.Contains(err.Error(), "not yours") {
		t.Errorf("err = %v, want the not-yours message", err)
	}
	if len(files.fetched) != 0 {
		t.Errorf("fetched %v before refusing the group", files.fetched)
	}
	if len(git.writes) != 0 {
		t.Errorf("wrote %+v", git.writes)
	}
}

func TestImageSave_RejectsBadInput(t *testing.T) {
	png := png1x1(t)
	jpegish := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	cases := []struct {
		name  string
		ref   string
		files *fakeFiles
	}{
		{"escaping ref", "../x.png", uploadFiles(png)},
		{"non-image extension", "images/x.txt", uploadFiles(png)},
		{"outside images", "pics/x.png", uploadFiles(png)},
		{"unconfirmed upload", "images/x.png", &fakeFiles{
			readers: map[string][]string{"token-u-1": {"f1"}},
			metas: map[string]fileMeta{"f1": {groupID: "g1", size: int64(len(png))}},
			data:  map[string][]byte{"f1": png},
		}},
		{"over the size limit", "images/x.png", &fakeFiles{
			readers: map[string][]string{"token-u-1": {"f1"}},
			metas: map[string]fileMeta{"f1": {groupID: "g1", size: 25<<20 + 1, confirmed: true}},
			data:  map[string][]byte{"f1": png},
		}},
		{"jpeg bytes as png", "images/x.png", uploadFiles(jpegish)},
	}
	for _, tc := range cases {
		git := &fakeImageGit{}
		s := imageServer(t, tc.files, git)
		err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": tc.ref, "file_id": "f1"})
		if err == nil {
			t.Errorf("%s: succeeded, want an error", tc.name)
		}
		if len(git.writes) != 0 {
			t.Errorf("%s: wrote %+v", tc.name, git.writes)
		}
	}
}

func TestImageSave_ServerBackendRefused(t *testing.T) {
	s := imageServer(t, uploadFiles(png1x1(t)), nil)
	err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "f1"})
	if err == nil || !strings.Contains(err.Error(), "git backend") {
		t.Errorf("err = %v, want the git-backend message", err)
	}
}

func TestImageSave_UnknownPage(t *testing.T) {
	git := &fakeImageGit{}
	s := imageServer(t, uploadFiles(png1x1(t)), git)
	err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "nope", "ref": "images/x.png", "file_id": "f1"})
	if err == nil || !strings.Contains(err.Error(), "page not found") {
		t.Errorf("err = %v, want the page-not-found message", err)
	}
	if len(git.writes) != 0 {
		t.Errorf("wrote %+v", git.writes)
	}
}

// callRead runs imageRead as the given caller and decodes its answer.
func callRead(t *testing.T, s *server, id plugin.Identity, req any) map[string]any {
	t.Helper()
	out := callHandler(t, func(ctx context.Context, body []byte) ([]byte, error) {
		return s.imageRead(plugin.WithIdentity(ctx, id), body)
	}, req)
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestImageRead_AnswersFileID(t *testing.T) {
	git := &fakeImageGit{exportID: "f-read"}
	s := imageServer(t, uploadFiles(png1x1(t)), git)

	resp := callRead(t, s, plugin.Identity{UserID: "u-1", GroupIDs: []string{"g1"}},
		map[string]any{"slug": "dept/page", "ref": "images/x.png"})
	if resp["path"] != "dept/images/x.png" || resp["file_id"] != "f-read" || resp["url"] != "https://storage.test/f-read?sig=s" {
		t.Errorf("answer = %v", resp)
	}
	if len(git.exports) != 1 {
		t.Fatalf("exports = %+v, want one", git.exports)
	}
	e := git.exports[0]
	if e.path != "dept/images/x.png" || e.groupID != "g1" || e.worktree != "" {
		t.Errorf("export = %+v", e)
	}
}

func TestImageRead_DraftScoped(t *testing.T) {
	git := &fakeImageGit{exportID: "f-draft"}
	s := imageServer(t, uploadFiles(png1x1(t)), git)

	resp := callRead(t, s, plugin.Identity{UserID: "u-1", GroupIDs: []string{"g1"}},
		map[string]any{"slug": "dept/page", "ref": "images/x.png", "draft": "wt-d"})
	if resp["path"] != "dept/images/x.png" || resp["file_id"] != "f-draft" {
		t.Errorf("answer = %v", resp)
	}
	if len(git.exports) != 1 || git.exports[0].worktree != "wt-d" {
		t.Errorf("exports = %+v, want one scoped to wt-d", git.exports)
	}
}

func TestImageRead_MissingIsReported(t *testing.T) {
	git := &fakeImageGit{missing: true}
	s := imageServer(t, uploadFiles(png1x1(t)), git)

	resp := callRead(t, s, plugin.Identity{UserID: "u-1", GroupIDs: []string{"g1"}},
		map[string]any{"slug": "dept/page", "ref": "images/x.png"})
	if resp["missing"] != true || resp["path"] != "dept/images/x.png" {
		t.Errorf("answer = %v, want missing at dept/images/x.png", resp)
	}
	if _, ok := resp["file_id"]; ok {
		t.Errorf("answer = %v, want no file_id on a missing image", resp)
	}
}

func TestImageRead_BillingGroupWins(t *testing.T) {
	git := &fakeImageGit{exportID: "f-billing"}
	s := imageServer(t, uploadFiles(png1x1(t)), git)

	callRead(t, s, plugin.Identity{
		UserID: "u-1", GroupIDs: []string{"g2", "g1"}, BillingGroupID: "g9",
	}, map[string]any{"slug": "dept/page", "ref": "images/x.png"})
	if len(git.exports) != 1 || git.exports[0].groupID != "g9" {
		t.Errorf("exports = %+v, want the billing group g9", git.exports)
	}

	git.exports = nil
	callRead(t, s, plugin.Identity{
		UserID: "u-1", GroupIDs: []string{"g2", "g1"},
	}, map[string]any{"slug": "dept/page", "ref": "images/x.png"})
	if len(git.exports) != 1 || git.exports[0].groupID != "g1" {
		t.Errorf("exports = %+v, want the smallest group g1", git.exports)
	}
}

func TestImageRead_RejectsOutsideAndNonImage(t *testing.T) {
	git := &fakeImageGit{}
	s := imageServer(t, uploadFiles(png1x1(t)), git)
	id := plugin.Identity{UserID: "u-1", GroupIDs: []string{"g1"}}
	for _, ref := range []string{"../../x.png", "images/x.txt", "https://x.test/a.png"} {
		err := callHandlerErr(t, func(ctx context.Context, body []byte) ([]byte, error) {
			return s.imageRead(plugin.WithIdentity(ctx, id), body)
		}, map[string]any{"slug": "dept/page", "ref": ref})
		if err == nil {
			t.Errorf("%s: succeeded, want an error", ref)
		}
	}
	if len(git.exports) != 0 {
		t.Errorf("exports = %+v, want none", git.exports)
	}
}

func TestImageRead_ServerBackendRefused(t *testing.T) {
	s := imageServer(t, uploadFiles(png1x1(t)), nil)
	err := callHandlerErr(t, func(ctx context.Context, body []byte) ([]byte, error) {
		return s.imageRead(plugin.WithIdentity(ctx, plugin.Identity{
			UserID: "u-1", GroupIDs: []string{"g1"},
		}), body)
	}, map[string]any{"slug": "dept/page", "ref": "images/x.png"})
	if err == nil || !strings.Contains(err.Error(), "git backend") {
		t.Errorf("err = %v, want the git-backend message", err)
	}
}

func TestRolesReaderReadsImages(t *testing.T) {
	roles, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatalf("LoadRoles: %v", err)
	}
	var reader []plugin.Grant
	for _, r := range roles {
		if r.Name == "wiki_reader" {
			reader = r.Grants
		}
	}
	if reader == nil {
		t.Fatal("no wiki_reader role")
	}
	hasRead, hasSave := false, false
	for _, g := range reader {
		if g.Action != "invoke" {
			continue
		}
		if g.Resource == "handler:wiki.image.read" {
			hasRead = true
		}
		if g.Resource == "handler:wiki.image.save" {
			hasSave = true
		}
	}
	if !hasRead {
		t.Errorf("wiki_reader lacks invoke handler:wiki.image.read: %+v", reader)
	}
	if hasSave {
		t.Errorf("wiki_reader holds invoke handler:wiki.image.save: %+v", reader)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

type uploadAnswer struct {
	Upload, URL, Method string
	Headers             []uploadHeader
	ExpiresAt           time.Time `json:"expires_at"`
}

// askUpload asks for an upload link as user.
func askUpload(t *testing.T, s *server, user, name, mime string, size int) uploadAnswer {
	t.Helper()
	var out uploadAnswer
	if err := json.Unmarshal(callHandler(t, asPerson(user, s.imageUpload), map[string]any{"name": name, "type": mime, "size": size}), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestImageUpload_LinkThenSave is an editor's whole way: a link, the bytes, the
// commit. The row is made in the editor's group by the plugin and confirmed at
// the save, so the editor needs nothing of Files.
func TestImageUpload_LinkThenSave(t *testing.T) {
	png := png1x1(t)
	files, git := &fakeFiles{}, &fakeImageGit{}
	s := imageServer(t, files, git)

	before := time.Now().Truncate(time.Second)
	up := askUpload(t, s, "u-1", "Pier Photo.PNG", "image/png", len(png))
	if up.URL != "https://storage.test/staged-1?sig=put" || up.Method != "PUT" || len(up.Headers) != 1 || up.Headers[0] != (uploadHeader{"Content-Type", "image/png"}) {
		t.Errorf("answer = %+v", up)
	}
	if d := up.ExpiresAt.Sub(before); d < imageLinkTTL-time.Second || d > imageLinkTTL+5*time.Second {
		t.Errorf("the link works for %v", d)
	}
	if want := "g1 upload.png image/png " + itoa(len(png)) + " 5m0s"; len(files.staged) != 1 || files.staged[0] != want {
		t.Errorf("staged %q, want %q", files.staged, want)
	}

	save := map[string]any{"slug": "dept/page", "ref": "images/x.png", "upload": up.Upload}
	// Before the bytes are there, and without telling where they would be.
	err := callHandlerErr(t, asCaller(s.imageSave), save)
	if codeOf(err) != plugin.CodeNotAllowed || strings.Contains(err.Error(), "/srv") {
		t.Errorf("saved before it was sent: %v", err)
	}
	files.data["staged-1"] = png
	resp := callImage(t, s, save)
	if resp["written"] != true || resp["path"] != "dept/images/x.png" {
		t.Errorf("answer = %v", resp)
	}
	if len(git.writes) != 1 || git.writes[0].fileID != "staged-1" || git.writes[0].sha256 != sha256Hex(png) {
		t.Errorf("writes = %+v, want the staged file pinned to the bytes that were checked", git.writes)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// TestImageSave_OnlyTheCallersUpload tries every way to have the plugin read a
// file with its own key for somebody who may not.
func TestImageSave_OnlyTheCallersUpload(t *testing.T) {
	png := png1x1(t)
	files, git := &fakeFiles{}, &fakeImageGit{}
	s := imageServer(t, files, git)
	mine := askUpload(t, s, "u-1", "a.png", "image/png", len(png)).Upload
	files.data["staged-1"] = png
	files.metas["secret"], files.data["secret"] = fileMeta{groupID: "g1", size: int64(len(png)), confirmed: true}, png

	payload, sum, _ := strings.Cut(mine, ".")
	forge := func(tk uploadTicket) string {
		raw, _ := json.Marshal(tk)
		return base64.RawURLEncoding.EncodeToString(raw) + "." + sum
	}
	later := time.Now().Add(time.Hour).Unix()
	other := imageServer(t, files, git) // another process has another key
	for what, c := range map[string]struct {
		user string
		req  map[string]any
	}{
		"somebody else's upload":             {"u-2", map[string]any{"upload": mine}},
		"somebody else's upload, by its id":  {"u-2", map[string]any{"file_id": "staged-1"}},
		"one's own upload, by its id":        {"u-1", map[string]any{"file_id": "staged-1"}},
		"any file of the group, by its id":   {"u-1", map[string]any{"file_id": "secret"}},
		"an id for a ticket":                 {"u-1", map[string]any{"upload": "secret"}},
		"a ticket changed to another file":   {"u-1", map[string]any{"upload": forge(uploadTicket{"secret", "u-1", later})}},
		"a ticket changed to another person": {"u-2", map[string]any{"upload": forge(uploadTicket{"staged-1", "u-2", later})}},
		"a ticket without a seal":            {"u-1", map[string]any{"upload": payload + "."}},
		"a ticket of another process":        {"u-1", map[string]any{"upload": other.uploads.seal(uploadTicket{"secret", "u-1", later})}},
		"an old ticket":                      {"u-1", map[string]any{"upload": s.uploads.seal(uploadTicket{"staged-1", "u-1", time.Now().Unix()})}},
		"a ticket for nobody":                {"", map[string]any{"upload": s.uploads.seal(uploadTicket{"staged-1", "", later})}},
		"nothing":                            {"u-1", map[string]any{}},
		"an upload and a file":               {"u-1", map[string]any{"upload": mine, "file_id": "secret"}},
	} {
		c.req["slug"], c.req["ref"] = "dept/page", "images/x.png"
		if err := callHandlerErr(t, asPerson(c.user, s.imageSave), c.req); err == nil {
			t.Errorf("%s was saved", what)
		}
	}
	// A caller omni gives no token, such as a plugin, has no files of its own.
	noToken := func(ctx context.Context, body []byte) ([]byte, error) {
		return s.imageSave(plugin.WithIdentity(ctx, plugin.Identity{UserID: "p", Kind: "plugin", GroupIDs: []string{"g1"}}), body)
	}
	if err := callHandlerErr(t, noToken, map[string]any{"slug": "dept/page", "ref": "images/x.png", "file_id": "secret"}); codeOf(err) != plugin.CodeNotAllowed {
		t.Errorf("without a caller token: %v", err)
	}
	if len(files.fetched) != 0 || len(git.writes) != 0 {
		t.Errorf("refusals fetched %v and wrote %+v", files.fetched, git.writes)
	}
	// The ticket itself is still good for the person it was made for.
	if resp := callImage(t, s, map[string]any{"slug": "dept/page", "ref": "images/x.png", "upload": mine}); resp["written"] != true {
		t.Errorf("answer = %v", resp)
	}
}

func TestImageUpload_Refuses(t *testing.T) {
	files := &fakeFiles{}
	s := imageServer(t, files, &fakeImageGit{})
	for _, c := range []struct {
		name, mime string
		size       int
	}{
		{"x.svg", "image/svg+xml", 9}, {"x.png", "image/svg+xml", 9}, {"x.svg", "image/png", 9},
		{"x.html", "text/html", 9}, {"x.png", "text/html", 9}, {"x.png", "image/jpeg", 9}, {"x.png", "", 9}, {"x", "image/png", 9},
		{"../x.png", "image/png", 9}, {"a/x.png", "image/png", 9}, {`a\x.png`, "image/png", 9}, {"", "image/png", 9},
		{"x.png", "image/png", 0}, {"x.png", "image/png", -1}, {"x.png", "image/png", 25<<20 + 1},
	} {
		err := callHandlerErr(t, asCaller(s.imageUpload), map[string]any{"name": c.name, "type": c.mime, "size": c.size})
		if codeOf(err) != plugin.CodeNotAllowed {
			t.Errorf("%+v: %v, want NOT_ALLOWED", c, err)
		}
	}
	if err := callHandlerErr(t, s.imageUpload, map[string]any{"name": "x.png", "type": "image/png", "size": 9}); codeOf(err) != plugin.CodeNotAllowed {
		t.Errorf("nobody: %v", err)
	}
	if len(files.staged) != 0 {
		t.Errorf("refusals staged %q", files.staged)
	}
}

// TestImageSave_LooksAtTheBytes: the declared type and name are the uploader's
// word; what arrived is what counts.
func TestImageSave_LooksAtTheBytes(t *testing.T) {
	png := png1x1(t)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	webp := append([]byte("RIFF\x10\x00\x00\x00WEBP"), "<script>alert(1)</script>"...)
	for what, c := range map[string]struct {
		ref  string
		data []byte
	}{
		"a page":                       {"images/x.png", []byte("<html><script>alert(1)</script></html>")},
		"SVG called PNG":               {"images/x.png", svg},
		"SVG saved as SVG":             {"images/x.svg", svg},
		"PNG saved as JPEG":            {"images/x.jpg", png},
		"the first bytes of WebP only": {"images/x.webp", webp},
		"the first bytes of BMP only":  {"images/x.bmp", []byte("BM<script>alert(1)</script>")},
	} {
		files, git := &fakeFiles{}, &fakeImageGit{}
		s := imageServer(t, files, git)
		up := askUpload(t, s, "u-1", "x.png", "image/png", len(c.data))
		files.data["staged-1"] = c.data
		if err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": c.ref, "upload": up.Upload}); err == nil || len(git.writes) != 0 {
			t.Errorf("%s: %v, wrote %+v", what, err, git.writes)
		}
	}
	// More than was declared: the row says so once it is confirmed, and even if a
	// row said otherwise nothing over the limit is read.
	files, git := &fakeFiles{}, &fakeImageGit{}
	s := imageServer(t, files, git)
	up := askUpload(t, s, "u-1", "x.png", "image/png", 9)
	files.data["staged-1"] = bytes.Repeat([]byte("x"), 10)
	if err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": "images/x.png", "upload": up.Upload}); codeOf(err) != plugin.CodeNotAllowed {
		t.Errorf("10 bytes for 9: %v", err)
	}
	files.metas["staged-1"] = fileMeta{groupID: "g1", size: 25<<20 + 1, confirmed: true}
	files.data["staged-1"] = make([]byte, 25<<20+1)
	if err := callHandlerErr(t, asCaller(s.imageSave), map[string]any{"slug": "dept/page", "ref": "images/x.png", "upload": up.Upload}); err == nil || len(files.fetched) != 0 {
		t.Errorf("over the limit: %v, fetched %v", err, files.fetched)
	}
}

// TestImageSave_PageOnlyInDraft: a page that exists only in the draft takes
// images, and one the draft has deleted, or never had, does not.
func TestImageSave_PageOnlyInDraft(t *testing.T) {
	png := png1x1(t)
	git := &fakeImageGit{files: map[string][]byte{"dept/new.md": []byte("x")}}
	s := imageServer(t, uploadFiles(png), git)
	req := func(slug, draft string) map[string]any {
		return map[string]any{"slug": slug, "ref": "images/x.png", "file_id": "f1", "draft": draft}
	}
	if err := callHandlerErr(t, asCaller(s.imageSave), req("dept/new", "")); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("without the draft: %v", err)
	}
	if err := callHandlerErr(t, asCaller(s.imageSave), req("dept/page", "wt-d")); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("a page the draft deleted: %v", err)
	}
	for _, slug := range []string{"../page", "/dept/new", "dept//new", ".git/x", ""} {
		if err := callHandlerErr(t, asCaller(s.imageSave), req(slug, "wt-d")); err == nil {
			t.Errorf("slug %q was accepted", slug)
		}
	}
	if resp := callImage(t, s, req("dept/new", "wt-d")); resp["path"] != "dept/images/x.png" || resp["draft"] != "wt-d" || len(git.writes) != 1 {
		t.Errorf("answer = %v, writes = %+v", resp, git.writes)
	}
}

// TestImageRead_ShortLink: a reader gets a link beside the id, to the export
// this read made and nothing else, for five minutes.
func TestImageRead_ShortLink(t *testing.T) {
	files, git := &fakeFiles{}, &fakeImageGit{exportID: "f-read"}
	s := imageServer(t, files, git)
	var out struct {
		FileID    string `json:"file_id"`
		URL       string
		ExpiresAt time.Time `json:"expires_at"`
	}
	req := map[string]any{"slug": "dept/page", "ref": "images/x.png"}
	if err := json.Unmarshal(callHandler(t, asCaller(s.imageRead), req), &out); err != nil {
		t.Fatal(err)
	}
	if left := time.Until(out.ExpiresAt); out.URL != "https://storage.test/f-read?sig=s" || left > imageLinkTTL || left < imageLinkTTL-5*time.Second {
		t.Errorf("answer = %+v", out)
	}
	if len(files.linked) != 1 || files.linked[0] != "f-read 5m0s" {
		t.Errorf("linked %q", files.linked)
	}
	git.missing = true
	callHandler(t, asCaller(s.imageRead), req)
	for _, ref := range []string{"../../../x.png", "page.md", "images/%2e%2e/%2e%2e/%2e%2e/x.png", "file:///x.png", "//host/x.png", `..\x.png`} {
		if err := callHandlerErr(t, asCaller(s.imageRead), map[string]any{"slug": "dept/page", "ref": ref}); err == nil {
			t.Errorf("%q was read", ref)
		}
	}
	if len(files.linked) != 1 {
		t.Errorf("links for images that are missing or refused: %q", files.linked)
	}
}

// TestFileStore_AsksOmni runs the production store against a fake omni: the
// folder, the time limits, what the sweep asks for, and no link in an error.
func TestFileStore_AsksOmni(t *testing.T) {
	var asked []string
	omni := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vars, _ := json.Marshal(req.Variables)
		asked = append(asked, req.Query+" "+string(vars))
		data := `{}`
		switch q := req.Query; {
		case strings.Contains(q, "createFolders"):
			data = `{"createFolders":{"id":"made"}}`
		case strings.Contains(q, "folders("):
			data = `{"folders":[]}`
			if req.Variables["g"] == nil {
				data = `{"folders":[{"id":"root"}]}`
			}
		case strings.Contains(q, "requestUploadFiles"):
			data = `{"requestUploadFiles":{"id":"f","presignedURL":"http://127.0.0.1:1/k?sig=topsecret","method":"PUT","headers":[]}}`
		case strings.Contains(q, "filesDownloadURL"):
			data = `{"filesDownloadURL":"http://127.0.0.1:1/k?sig=topsecret"}`
		case strings.Contains(q, "files("):
			data = `{"files":[{"id":"f","uploadedAt":"2026-01-01T00:00:00Z"}]}`
		case strings.Contains(q, "deleteFiles"):
			data = `{"deleteFiles":true}`
		}
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	}))
	defer omni.Close()
	p, err := plugin.New(plugin.Credentials{Endpoint: omni.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	f, ctx := pluginFileStore{p: p}, context.Background()

	up, err := f.stage(ctx, "g1", "upload.png", "image/png", 9, 5*time.Minute)
	if err != nil || up.ID != "f" || up.Method != "PUT" {
		t.Fatalf("stage: %+v, %v", up, err)
	}
	all := strings.Join(asked, "\n")
	for _, want := range []string{`{"input":{"groupId":"g1","name":".wiki-images"}}`, `{"input":{"groupId":"g1","name":"uploads","parentId":"made"}}`,
		`"folderId":"made"`, `"ttl":300`, `"sizeBytes":9`} {
		if !strings.Contains(all, want) {
			t.Errorf("stage did not send %s:\n%s", want, all)
		}
	}
	if _, err := f.fetch(ctx, "f", 9); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("fetch from a storage that is down: %v", err)
	}
	if _, err := f.storePDF(ctx, "g1", "x.pdf", []byte("x")); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("a PDF to a storage that is down: %v", err)
	}

	asked = nil
	if n, err := sweepStaging(ctx, f, time.Now()); n != 1 || err != nil {
		t.Errorf("sweep: %d, %v", n, err)
	}
	all = strings.Join(asked, "\n")
	if strings.Contains(all, "confirmedAt") || !strings.Contains(all, "purge: true") {
		t.Errorf("the sweep leaves uploads nobody finished, or their bytes:\n%s", all)
	}
}

// brokenLinks is a store whose links cannot be made.
type brokenLinks struct{ *fakeFiles }

func (brokenLinks) link(context.Context, string, time.Duration) (string, error) {
	return "", errors.New("no link")
}

func TestImageRead_NoLinkIsAnError(t *testing.T) {
	s := imageServer(t, brokenLinks{&fakeFiles{}}, &fakeImageGit{exportID: "f"})
	if err := callHandlerErr(t, asCaller(s.imageRead), map[string]any{"slug": "dept/page", "ref": "images/x.png"}); err == nil {
		t.Error("an answer with no link looks like one from an older plugin")
	}
}

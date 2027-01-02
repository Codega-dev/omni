package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni/plugin"
)

// putFiles is fakeFiles with a storage that takes the bytes of staged uploads.
type putFiles struct {
	*fakeFiles
	at string
}

func (f putFiles) stage(ctx context.Context, group, filename, mime string, size int64, ttl time.Duration) (stagedUpload, error) {
	up, err := f.fakeFiles.stage(ctx, group, filename, mime, size, ttl)
	up.URL = f.at + "/" + up.ID
	return up, err
}

func TestImageImport(t *testing.T) {
	png := png1x1(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pic" {
			http.Error(w, "sign in", http.StatusForbidden)
			return
		}
		w.Write(png)
	}))
	defer site.Close()
	files, git := &fakeFiles{}, &fakeImageGit{}
	storage := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		files.data[strings.TrimPrefix(r.URL.Path, "/")], _ = io.ReadAll(r.Body)
	}))
	defer storage.Close()
	s := imageServer(t, files, git)
	s.files = putFiles{files, storage.URL}
	ask := func(url string) map[string]any {
		return map[string]any{"slug": "dept/page", "ref": "images/page", "url": url}
	}

	// As it ships, the server does not reach its own machine.
	if err := callHandlerErr(t, asCaller(s.imageImport), ask(site.URL+"/pic")); codeOf(err) != plugin.CodeNotAllowed || len(files.staged) != 0 {
		t.Fatalf("a site of this network was asked: %v", err)
	}
	s.fetcher = images.Fetcher{Allowed: func(netip.AddrPort) bool { return true }}

	var resp map[string]any
	if err := json.Unmarshal(callHandler(t, asCaller(s.imageImport), ask(site.URL+"/pic")), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["written"] != true || resp["ref"] != "images/page.png" || resp["path"] != "dept/images/page.png" {
		t.Errorf("answer = %v", resp)
	}
	if len(git.writes) != 1 || git.writes[0].sha256 != sha256Hex(png) {
		t.Errorf("writes = %+v", git.writes)
	}
	for _, bad := range []map[string]any{ask(site.URL + "/private"), ask("file:///etc/passwd"),
		{"slug": "dept/page", "ref": "../page", "url": site.URL + "/pic"}} {
		if err := callHandlerErr(t, asCaller(s.imageImport), bad); codeOf(err) != plugin.CodeNotAllowed {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if len(git.writes) != 1 || len(files.staged) != 1 {
		t.Errorf("refusals wrote %d and staged %d", len(git.writes), len(files.staged))
	}
}

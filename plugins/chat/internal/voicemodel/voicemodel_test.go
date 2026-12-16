package voicemodel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func smallManifest(files map[string][]byte) Manifest {
	var names []string
	for n := range files {
		names = append(names, n)
	}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	m := Manifest{Version: "test", Files: []File{}}
	for _, n := range names {
		data := files[n]
		m.Files = append(m.Files, File{Name: n, Size: int64(len(data)), SHA256: shaHex(data)})
	}
	return m
}

func TestManifestPinned(t *testing.T) {
	want := []File{
		{Name: "encoder.int8.onnx", Size: 653312901, SHA256: "269c3819b33395c9a85b68afa6378d76cb52ccb2f38cb9e657285c23e0a1ebe8"},
		{Name: "decoder.int8.onnx", Size: 11845274, SHA256: "0222a86147299d4dee90edf95b6d13827edb42ad8b7c9cf0b2582f030937c0b5"},
		{Name: "joiner.int8.onnx", Size: 6355277, SHA256: "cbd02f3696e9944970111fb439d9c3fd365a80374565f13f2b9c7007d253fc98"},
		{Name: "tokens.txt", Size: 93939, SHA256: "d58544679ea4bc6ac563d1f545eb7d474bd6cfa467f0a6e2c1dc1c7d37e3c35d"},
	}
	const wantVersion = "parakeet-tdt-0.6b-v3-int8-1"
	if Version != wantVersion || PinnedManifest.Version != wantVersion {
		t.Errorf("version = %q / %q, want %q", Version, PinnedManifest.Version, wantVersion)
	}
	const wantBase = "https://github.com/Codega-dev/omni-models/releases/download/parakeet-tdt-0.6b-v3-int8-1"
	if BaseURL != wantBase || PinnedManifest.BaseURL != wantBase {
		t.Errorf("base URL = %q / %q, want %q", BaseURL, PinnedManifest.BaseURL, wantBase)
	}
	if len(PinnedManifest.Files) != len(want) {
		t.Fatalf("got %d files, want %d", len(PinnedManifest.Files), len(want))
	}
	for i, f := range want {
		if PinnedManifest.Files[i] != f {
			t.Errorf("file %d = %+v, want %+v", i, PinnedManifest.Files[i], f)
		}
	}
}

type requestLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *requestLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, s)
}

func (l *requestLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

// newFakeRelease serves files from a map. cutFiles lists files whose
// first request serves only half the bytes and then closes (a cut
// connection). ranges enables Range request support.
func newFakeRelease(files map[string][]byte, ranges bool, cutFiles map[string]bool) (*httptest.Server, *requestLog) {
	rec := &requestLog{}
	cutDone := map[string]bool{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Header.Get("Range"))
		name := filepath.Base(r.URL.Path)
		data, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if cutFiles[name] && !cutDone[name] {
			cutDone[name] = true
			half := len(data) / 2
			if _, err := w.Write(data[:half]); err != nil {
				panic(err)
			}
			return
		}
		if ranges && r.Header.Get("Range") != "" {
			var from int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err != nil {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			if _, err := w.Write(data[from:]); err != nil {
				panic(err)
			}
			return
		}
		w.Write(data)
	})), rec
}

func TestDownloadVerifies(t *testing.T) {
	files := map[string][]byte{
		"a.bin": []byte("0123456789"),
		"b.bin": []byte("wxyz"),
		"c.bin": []byte("abcdef"),
		"d.bin": []byte("ghijkl"),
	}
	m := smallManifest(files)
	srv, _ := newFakeRelease(files, true, nil)
	defer srv.Close()
	m.BaseURL = srv.URL
	dir := t.TempDir()
	if err := DownloadWith(context.Background(), dir, m, WithTestServer()); err != nil {
		t.Fatalf("download: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 4 {
		t.Fatalf("dir contents = %v, want exactly the four files", names)
	}

	// A file with one changed byte: deleted, not renamed, the error
	// names the file and both checksums.
	bad := map[string][]byte{}
	for n, data := range files {
		bad[n] = append([]byte(nil), data...)
	}
	bad["b.bin"][0] = 'X'
	mb := smallManifest(files)
	srv2, _ := newFakeRelease(bad, true, nil)
	defer srv2.Close()
	mb.BaseURL = srv2.URL
	dir2 := t.TempDir()
	err = DownloadWith(context.Background(), dir2, mb, WithTestServer())
	if err == nil {
		t.Fatal("download of a changed file succeeded")
	}
	if _, serr := os.Stat(filepath.Join(dir2, "b.bin")); serr == nil {
		t.Error("b.bin was renamed into place despite checksum mismatch")
	}
	msg := err.Error()
	wantFile := mb.Files[1].Name
	wantSum := mb.Files[1].SHA256
	gotSum := shaHex(bad["b.bin"])
	if !strings.Contains(msg, wantFile) || !strings.Contains(msg, wantSum) || !strings.Contains(msg, gotSum) {
		t.Errorf("error %q does not name the file and both checksums", msg)
	}
}

func TestDownloadResumes(t *testing.T) {
	files := map[string][]byte{
		"a.bin": []byte("0123456789abcdef"),
		"b.bin": []byte("wxyz"),
	}
	m := smallManifest(files)
	srv, rec := newFakeRelease(files, true, map[string]bool{"a.bin": true})
	defer srv.Close()
	m.BaseURL = srv.URL
	dir := t.TempDir()
	if err := DownloadWith(context.Background(), dir, m, WithTestServer()); err != nil {
		t.Fatalf("download: %v", err)
	}
	for n, data := range files {
		got, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(data) {
			t.Errorf("%s content = %q", n, got)
		}
	}
	ranges := rec.snapshot()
	found := false
	for _, r := range ranges {
		if r != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("no range request recorded: %v", ranges)
	}
}

func TestDownloadRefusesPlainHTTP(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("hello")}
	m := smallManifest(files)
	m.BaseURL = "http://127.0.0.1:1/x"
	dir := t.TempDir()
	err := DownloadWith(context.Background(), dir, m)
	if err == nil {
		t.Fatal("plain http was followed")
	}
	if !strings.Contains(err.Error(), "refusing non-https") {
		t.Errorf("error %q does not refuse http", err)
	}
}

func TestDownloadRejectsOversizedBody(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("hello")}
	bad := map[string][]byte{"a.bin": []byte("hello!")}
	mb := smallManifest(files)
	srv, _ := newFakeRelease(bad, false, nil)
	defer srv.Close()
	mb.BaseURL = srv.URL
	dir := t.TempDir()
	err := DownloadWith(context.Background(), dir, mb, WithTestServer())
	if err == nil {
		t.Fatal("oversized body accepted")
	}
	if !strings.Contains(err.Error(), "longer than the manifest size") {
		t.Errorf("error %q", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "a.bin")); serr == nil {
		t.Error("a.bin renamed into place despite oversized body")
	}
}

func TestDownloadSkipsCompleteFiles(t *testing.T) {
	files := map[string][]byte{
		"a.bin": []byte("0123456789"),
		"b.bin": []byte("wxyz"),
	}
	m := smallManifest(files)
	dir := t.TempDir()
	writeAll(t, dir, files)
	m.BaseURL = "http://127.0.0.1:1/unreachable"
	if err := DownloadWith(context.Background(), dir, m); err != nil {
		t.Fatalf("download over complete files: %v", err)
	}
	for n, data := range files {
		got, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(data) {
			t.Errorf("%s content = %q", n, got)
		}
	}
}

func writeAll(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for n, data := range files {
		if err := os.WriteFile(filepath.Join(dir, n), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDownloadRefusesHTTPRedirect(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("hello")}
	m := smallManifest(files)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/x", http.StatusFound)
	}))
	defer srv.Close()
	m.BaseURL = srv.URL
	dir := t.TempDir()
	hc := srv.Client()
	err := DownloadWith(context.Background(), dir, m, WithHTTPClient(hc))
	if err == nil {
		t.Fatal("redirect to http was followed")
	}
	if !strings.Contains(err.Error(), "refusing non-https") {
		t.Errorf("error %q does not refuse the http redirect", err)
	}
}

func TestDownloadStopsOnCancel(t *testing.T) {
	files := map[string][]byte{"a.bin": make([]byte, 1<<20)}
	m := smallManifest(files)
	reqStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-r.Context().Done()
	}))
	defer srv.Close()
	m.BaseURL = srv.URL
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- DownloadWith(ctx, dir, m, WithTestServer())
	}()
	<-reqStarted
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("download with cancelled context succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("download did not stop after cancel")
	}
}

func TestDownloadResumesWithoutRangeSupport(t *testing.T) {
	files := map[string][]byte{
		"a.bin": []byte("0123456789abcdef"),
		"b.bin": []byte("wxyz"),
	}
	m := smallManifest(files)
	srv, rec := newFakeRelease(files, false, map[string]bool{"a.bin": true})
	defer srv.Close()
	m.BaseURL = srv.URL
	dir := t.TempDir()
	if err := DownloadWith(context.Background(), dir, m, WithTestServer()); err != nil {
		t.Fatalf("download: %v", err)
	}
	for n, data := range files {
		got, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(data) {
			t.Errorf("%s content = %q", n, got)
		}
	}
	// The client tried to resume with a range request even though the
	// server ignores ranges.
	found := false
	for _, r := range rec.snapshot() {
		if r != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("no range request recorded: %v", rec.snapshot())
	}
}

func TestDownloadProgressIsWholeModel(t *testing.T) {
	files := map[string][]byte{
		"a.bin": []byte("0123456789"),
		"b.bin": []byte("wxyz"),
		"c.bin": []byte("abcdef"),
		"d.bin": []byte("ghijkl"),
	}
	m := smallManifest(files)
	srv, _ := newFakeRelease(files, true, nil)
	defer srv.Close()
	m.BaseURL = srv.URL
	var want int64
	for _, f := range m.Files {
		want += f.Size
	}
	var last int64 = -1
	err := DownloadWith(context.Background(), t.TempDir(), m, WithTestServer(), WithProgress(func(done, total int64) {
		if total != want {
			t.Errorf("total = %d, want %d", total, want)
		}
		if done < last || done > total {
			t.Errorf("done = %d after %d, total %d", done, last, total)
		}
		last = done
	}))
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if last != want {
		t.Fatalf("final done = %d, want %d", last, want)
	}
}

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestWebappHandler verifies the static web-app handler serves index.html at
// the root and forces application/wasm for .wasm (the MIME WebAssembly
// instantiateStreaming requires, which Linux hosts often lack in mime.types).
func TestWebappHandler(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html>hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "garnish.wasm"), []byte("\x00asm\x01\x00\x00\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := webappHandler(dir, "https://codega.io", nil)

	cases := []struct {
		path       string
		wantStatus int
		wantCTHas  string
		wantCache  string
	}{
		{"/", http.StatusOK, "text/html", "no-cache"},
		// http.FileServer canonicalises /index.html → / (301); browsers follow it.
		{"/index.html", http.StatusMovedPermanently, "", ""},
		{"/garnish.wasm", http.StatusOK, "application/wasm", "immutable"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.wantStatus {
			t.Errorf("%s: status = %d, want %d", c.path, rec.Code, c.wantStatus)
		}
		if ct := rec.Header().Get("Content-Type"); c.wantCTHas != "" && !contains(ct, c.wantCTHas) {
			t.Errorf("%s: Content-Type = %q, want containing %q", c.path, ct, c.wantCTHas)
		}
		if cc := rec.Header().Get("Cache-Control"); c.wantCache != "" && !contains(cc, c.wantCache) {
			t.Errorf("%s: Cache-Control = %q, want containing %q", c.path, cc, c.wantCache)
		}
	}
}

// TestWebappHandlerBrotli verifies that when a <file>.br sibling exists and the
// client accepts br, the handler serves the precompressed bytes with
// Content-Encoding: br while keeping Content-Type: application/wasm — and that a
// client that does NOT accept br still gets the raw wasm.
func TestWebappHandlerBrotli(t *testing.T) {
	dir := t.TempDir()
	raw := []byte("\x00asm\x01\x00\x00\x00rawbytes")
	brBytes := []byte("brotli-encoded-stand-in")
	if err := os.WriteFile(filepath.Join(dir, "garnish.wasm"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "garnish.wasm.br"), brBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	h := webappHandler(dir, "https://codega.io", nil)

	// Accepts br → precompressed.
	req := httptest.NewRequest(http.MethodGet, "/garnish.wasm", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "br" {
		t.Errorf("with br: Content-Encoding = %q, want br", got)
	}
	if got := rec.Header().Get("Content-Type"); !contains(got, "application/wasm") {
		t.Errorf("with br: Content-Type = %q, want application/wasm", got)
	}
	if rec.Body.String() != string(brBytes) {
		t.Errorf("with br: body = %q, want the .br bytes", rec.Body.String())
	}

	// No br in Accept-Encoding → raw wasm, no Content-Encoding.
	req2 := httptest.NewRequest(http.MethodGet, "/garnish.wasm", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("without br: Content-Encoding = %q, want empty", got)
	}
	if rec2.Body.String() != string(raw) {
		t.Errorf("without br: body = %q, want the raw bytes", rec2.Body.String())
	}
}

// TestWebappHandlerFonts verifies hashed .ttf fonts are served as font/ttf
// with immutable caching, unhashed .ttf files get no-cache, a missing hashed
// font gets 404 without immutable caching, and a .br sibling is served when
// the client accepts br.
func TestWebappHandlerFonts(t *testing.T) {
	dir := t.TempDir()
	raw := []byte("font-bytes")
	brBytes := []byte("brotli-font-bytes")
	if err := os.MkdirAll(filepath.Join(dir, "fonts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fonts", "a.0123456789ab.ttf"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fonts", "a.0123456789ab.ttf.br"), brBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fonts", "a.ttf"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h := webappHandler(dir, "https://codega.io", nil)

	// Raw hashed font.
	req := httptest.NewRequest(http.MethodGet, "/fonts/a.0123456789ab.ttf", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("hashed raw: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); !contains(got, "font/ttf") {
		t.Errorf("hashed raw: Content-Type = %q, want font/ttf", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("hashed raw: Cache-Control = %q, want immutable", got)
	}
	if rec.Body.String() != string(raw) {
		t.Errorf("hashed raw: body = %q, want raw bytes", rec.Body.String())
	}

	// Brotli hashed font.
	req2 := httptest.NewRequest(http.MethodGet, "/fonts/a.0123456789ab.ttf", nil)
	req2.Header.Set("Accept-Encoding", "gzip, br")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Errorf("hashed br: status = %d, want %d", rec2.Code, http.StatusOK)
	}
	if got := rec2.Header().Get("Content-Encoding"); got != "br" {
		t.Errorf("hashed br: Content-Encoding = %q, want br", got)
	}
	if got := rec2.Header().Get("Content-Type"); !contains(got, "font/ttf") {
		t.Errorf("hashed br: Content-Type = %q, want font/ttf", got)
	}
	if got := rec2.Header().Get("Vary"); !contains(got, "Accept-Encoding") {
		t.Errorf("hashed br: Vary = %q, want Accept-Encoding", got)
	}
	if rec2.Body.String() != string(brBytes) {
		t.Errorf("hashed br: body = %q, want the .br bytes", rec2.Body.String())
	}

	// Unhashed font.
	req3 := httptest.NewRequest(http.MethodGet, "/fonts/a.ttf", nil)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Errorf("unhashed: status = %d, want %d", rec3.Code, http.StatusOK)
	}
	if got := rec3.Header().Get("Content-Type"); !contains(got, "font/ttf") {
		t.Errorf("unhashed: Content-Type = %q, want font/ttf", got)
	}
	if got := rec3.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("unhashed: Cache-Control = %q, want no-cache", got)
	}

	// Missing hashed font.
	req4 := httptest.NewRequest(http.MethodGet, "/fonts/missing.0123456789ab.ttf", nil)
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusNotFound {
		t.Errorf("missing: status = %d, want %d", rec4.Code, http.StatusNotFound)
	}
	if got := rec4.Header().Get("Cache-Control"); contains(got, "immutable") {
		t.Errorf("missing: Cache-Control = %q, want no immutable header", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestWebappHandler_NotFoundPage: an app's 404.html answers a browser that goes to
// an address without a file, and nothing else changes.
func TestWebappHandler_NotFoundPage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "app")
	write("app.js", "code")
	h := webappHandler(dir, "https://wiki.example.com", nil)
	get := func(path, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const navigates = "text/html,application/xhtml+xml,*/*;q=0.8"
	if rec := get("/guides/setup/", navigates); rec.Code != 404 || contains(rec.Body.String(), "moved") {
		t.Errorf("without 404.html: %d %q", rec.Code, rec.Body)
	}
	write("404.html", "<script>moved()</script>")
	for _, path := range []string{"/guides/setup/", "/guides/v1.2/setup.md", "/guides/../old"} {
		rec := get(path, navigates)
		if rec.Code != 404 || rec.Body.String() != "<script>moved()</script>" {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Body)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !contains(csp, cspHash([]byte("moved()"))) {
			t.Errorf("%s: the page's own script may not run: %s", path, csp)
		}
	}
	if rec := get("/", navigates); rec.Code != 200 || rec.Body.String() != "app" {
		t.Errorf("/: %d %q", rec.Code, rec.Body)
	}
	if rec := get("/app.js", navigates); rec.Code != 200 || rec.Body.String() != "code" {
		t.Errorf("/app.js: %d %q", rec.Code, rec.Body)
	}
	if rec := get("/gone.js", "*/*"); rec.Code != 404 || contains(rec.Body.String(), "moved") {
		t.Errorf("a script that is not there: %d %q", rec.Code, rec.Body)
	}
}

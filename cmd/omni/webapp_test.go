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
	h := webappHandler(dir, "https://codega.io")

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
	h := webappHandler(dir, "https://codega.io")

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

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

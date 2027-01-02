package main

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const cspTestPage = "<!DOCTYPE html><html><head><style>body{margin:0}</style></head><body>\n" +
	"<script src=\"wasm_exec.js\"></script>\n" +
	"<script>\r\n  const KEY = \"garnish_apikey\";\r\n</script>\n</body></html>"

func TestWebappCSP(t *testing.T) {
	policy := webappCSP([]byte(cspTestPage), "https://codega.io", nil)
	sum := sha256.Sum256([]byte("\n  const KEY = \"garnish_apikey\";\n"))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	for _, part := range []string{
		"script-src 'self' 'wasm-unsafe-eval' " + want,
		"connect-src 'self' https://codega.io wss://codega.io",
		"object-src 'none'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
	} {
		if !strings.Contains(policy, part) {
			t.Errorf("policy lacks %q:\n%s", part, policy)
		}
	}
	if strings.Count(policy, "'sha256-") != 1 {
		t.Errorf("only the inline script is hashed; the external one rides 'self':\n%s", policy)
	}
	if strings.Contains(policy, "unsafe-eval'") && !strings.Contains(policy, "wasm-unsafe-eval") {
		t.Error("scripts must never get unsafe-eval")
	}
}

// TestWebappCSPFrames: a page names the sites it frames, and only sites.
func TestWebappCSPFrames(t *testing.T) {
	for _, c := range []struct{ meta, want string }{
		{"", "frame-src 'self';"},
		{`<meta name="omni-frame-src" content="https://video.example  https://*.maps.example">`, "frame-src 'self' https://video.example https://*.maps.example;"},
		{`<meta name="omni-frame-src" content="* https: http://plain.example https://* https://a.example;script-src data: 'unsafe-inline'">`, "frame-src 'self';"},
	} {
		policy := webappCSP([]byte(c.meta+cspTestPage), "https://codega.io", nil)
		if !strings.Contains(policy, c.want) {
			t.Errorf("%q: policy lacks %q:\n%s", c.meta, c.want, policy)
		}
		if strings.Count(policy, "script-src") != 1 {
			t.Errorf("%q: the page wrote a directive of its own:\n%s", c.meta, policy)
		}
	}
}

func TestWebappServesCSPOnIndexOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(cspTestPage), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wasm_exec.js"), []byte("//"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := webappHandler(dir, "https://codega.io", nil)
	get := func(path string) http.Header {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Header()
	}
	if get("/").Get("Content-Security-Policy") == "" {
		t.Error("the app document carries no Content-Security-Policy")
	}
	if get("/wasm_exec.js").Get("Content-Security-Policy") != "" {
		t.Error("only documents need the policy")
	}
}

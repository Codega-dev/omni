package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/storage"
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

// connectSrc extracts the connect-src directive from a policy.
func connectSrc(t *testing.T, policy string) string {
	t.Helper()
	for _, part := range strings.Split(policy, "; ") {
		if strings.HasPrefix(part, "connect-src") {
			return part
		}
	}
	t.Fatalf("no connect-src in policy:\n%s", policy)
	return ""
}

func cspOriginOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u.Scheme + "://" + u.Host
}

// cspStorageHandler serves index.html with the CSP origins of one backend
// opened with fake credentials.
func cspStorageHandler(t *testing.T, name string, cfg map[string]string, creds storage.Credentials) http.Handler {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(cspTestPage), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := storage.OpenWith(name, cfg, creds)
	if err != nil {
		t.Fatal(err)
	}
	origins := storage.BrowserOrigins(context.Background(), st)
	return webappHandler(dir, "https://codega.io", func() []string { return origins })
}

func cspFetchConnectSrc(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	policy := rec.Header().Get("Content-Security-Policy")
	if policy == "" {
		t.Fatal("no Content-Security-Policy on GET /")
	}
	return connectSrc(t, policy)
}

func TestWebappCSPStorageOrigins(t *testing.T) {
	aws := storage.Credentials{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret"}

	t.Run("s3 default", func(t *testing.T) {
		st, err := storage.OpenWith("s3", map[string]string{"bucket": "b", "region": "us-east-1"}, aws)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		up, err := st.PresignedUpload(ctx, "probe", storage.UploadOptions{TTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		dn, err := st.PresignedDownload(ctx, "probe", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		origins := storage.BrowserOrigins(ctx, st)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(cspTestPage), 0o644); err != nil {
			t.Fatal(err)
		}
		h := webappHandler(dir, "https://codega.io", func() []string { return origins })
		got := cspFetchConnectSrc(t, h)
		for _, want := range []string{cspOriginOf(t, up.URL), cspOriginOf(t, dn.URL)} {
			if !strings.Contains(got, want) {
				t.Errorf("connect-src %q missing origin %q of a presigned URL", got, want)
			}
		}
		if strings.Contains(got, "*") {
			t.Errorf("connect-src contains a wildcard: %q", got)
		}
	})

	t.Run("s3 minio path_style", func(t *testing.T) {
		h := cspStorageHandler(t, "s3", map[string]string{"bucket": "b", "region": "us-east-1", "endpoint": "https://minio.example:9000", "path_style": "true"}, aws)
		got := cspFetchConnectSrc(t, h)
		if !strings.Contains(got, "https://minio.example:9000") {
			t.Errorf("connect-src %q missing https://minio.example:9000", got)
		}
		if strings.Contains(got, "https://b.") {
			t.Errorf("connect-src %q has a virtual-hosted origin for path-style storage", got)
		}
		if strings.Contains(got, "*") {
			t.Errorf("connect-src contains a wildcard: %q", got)
		}
	})

	t.Run("s3 r2", func(t *testing.T) {
		h := cspStorageHandler(t, "s3", map[string]string{"bucket": "b", "region": "auto", "endpoint": "https://r2.example"}, aws)
		got := cspFetchConnectSrc(t, h)
		if !strings.Contains(got, "https://b.r2.example") {
			t.Errorf("connect-src %q missing https://b.r2.example", got)
		}
		if strings.Contains(got, "*") {
			t.Errorf("connect-src contains a wildcard: %q", got)
		}
	})

	t.Run("local", func(t *testing.T) {
		h := cspStorageHandler(t, "local", map[string]string{"root": t.TempDir()}, nil)
		if got := cspFetchConnectSrc(t, h); got != "connect-src 'self' https://codega.io wss://codega.io" {
			t.Errorf("connect-src = %q, want exactly the API origins", got)
		}
	})

	t.Run("wildcard origin dropped", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(cspTestPage), 0o644); err != nil {
			t.Fatal(err)
		}
		h := webappHandler(dir, "https://codega.io", func() []string {
			return []string{"https://*.backblazeb2.com"}
		})
		got := cspFetchConnectSrc(t, h)
		if strings.Contains(got, "*") {
			t.Errorf("connect-src contains a wildcard: %q", got)
		}
	})
}

func TestWebappCSP_StorageOriginsFollowEngineReload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(cspTestPage), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := parser.Parse("before.dsl", []byte("table Alphas {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{IR: before})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	h := webappHandler(dir, "https://codega.io", eng.StorageOrigins)
	if got := cspFetchConnectSrc(t, h); strings.Contains(got, "s3.us-east-1") {
		t.Fatalf("connect-src %q names a bucket origin before any file block", got)
	}

	t.Cleanup(func() { storage.SetCredentials(nil) })
	storage.SetCredentials(storage.Credentials{
		"AWS_ACCESS_KEY_ID":     "id",
		"AWS_SECRET_ACCESS_KEY": "secret",
	})
	after, err := parser.Parse("after.dsl", []byte(`file Attachments {
  id           uuid pk
  filename     text
  mime_type    text
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(s3, bucket=b, region=us-east-1)
}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Reload(after); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := cspFetchConnectSrc(t, h); !strings.Contains(got, "https://b.s3.us-east-1.amazonaws.com") {
		t.Errorf("connect-src %q missing https://b.s3.us-east-1.amazonaws.com after Reload", got)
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

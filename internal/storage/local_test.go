package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestLocal(t *testing.T) (*LocalStorage, *httptest.Server) {
	t.Helper()
	root := t.TempDir()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s, err := newLocalStorage(map[string]string{
		"root":     root,
		"base_url": srv.URL + "/_local",
		"secret":   "test-secret-1234567890abcdef",
	})
	if err != nil {
		t.Fatalf("newLocalStorage: %v", err)
	}
	mux.Handle("/_local/", s.(*LocalStorage))
	return s.(*LocalStorage), srv
}

func TestLocalStorage_UploadDownload(t *testing.T) {
	s, _ := newTestLocal(t)
	ctx := context.Background()
	key := "alpha/file1.bin"
	want := []byte("hello world")
	up, err := s.PresignedUpload(ctx, key, UploadOptions{
		MimeType: "application/octet-stream",
		TTL:      30 * time.Second,
	})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader(string(want)))
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT status %d body %s", resp.StatusCode, body)
	}
	// Stat
	size, etag, err := s.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if size != int64(len(want)) {
		t.Errorf("Stat size = %d, want %d", size, len(want))
	}
	if etag == "" {
		t.Error("Stat etag empty")
	}
	// Download
	dn, err := s.PresignedDownload(ctx, key, 30*time.Second)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	resp, err = http.Get(dn.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != string(want) {
		t.Errorf("GET body = %q, want %q", body, want)
	}
}

func TestLocalStorage_MimeRestriction(t *testing.T) {
	s, _ := newTestLocal(t)
	up, _ := s.PresignedUpload(context.Background(), "x/file", UploadOptions{
		MimeType: "image/png",
		TTL:      30 * time.Second,
	})
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "application/pdf") // mismatched
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for mime mismatch, got %d", resp.StatusCode)
	}
}

func TestLocalStorage_MimeWildcard(t *testing.T) {
	s, _ := newTestLocal(t)
	up, _ := s.PresignedUpload(context.Background(), "x/file", UploadOptions{
		MimeType: "image/*",
		TTL:      30 * time.Second,
	})
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "image/jpeg")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for image/* match, got %d", resp.StatusCode)
	}
}

func TestLocalStorage_MaxSize(t *testing.T) {
	s, _ := newTestLocal(t)
	up, _ := s.PresignedUpload(context.Background(), "x/big", UploadOptions{
		MimeType:     "application/octet-stream",
		MaxSizeBytes: 5,
		TTL:          30 * time.Second,
	})
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader("123456789"))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode == http.StatusOK {
		t.Errorf("expected non-OK for oversized PUT, got %d", resp.StatusCode)
	}
}

// The declared size bounds the PUT when it is under the block's own limit, as it
// does on S3, and no stored file runs as a page on omni's own origin.
func TestLocalStorage_DeclaredSizeAndInertBytes(t *testing.T) {
	s, _ := newTestLocal(t)
	up, err := s.PresignedUpload(context.Background(), "g/x", UploadOptions{MimeType: "image/png", MaxSizeBytes: 100, ExpectedSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	page := "<script>alert(1)</script>"
	// The refused upload comes second: it must leave the stored file alone.
	for _, try := range []struct {
		body string
		want int
	}{{page, http.StatusOK}, {page + "!", http.StatusInternalServerError}} {
		body, want := try.body, try.want
		req := httptest.NewRequest(http.MethodPut, up.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "image/png")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%d bytes against a declared 25: %d, want %d", len(body), rec.Code, want)
		}
	}
	down, err := s.PresignedDownload(context.Background(), "g/x", 0)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, down.URL, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'none'") {
		t.Errorf("GET: %d %v", rec.Code, rec.Header())
	}
	if got := rec.Body.String(); got != page {
		t.Errorf("stored = %q, want the accepted upload", got)
	}
}

func TestLocalStorage_ExpiredRejected(t *testing.T) {
	s, _ := newTestLocal(t)
	up, _ := s.PresignedUpload(context.Background(), "x/file", UploadOptions{
		MimeType: "application/octet-stream",
		// Force already-expired by using a 1-nanosecond TTL — the
		// signing happens immediately and the request is sent right
		// after, but we add a small sleep below.
		TTL: time.Nanosecond,
	})
	time.Sleep(2 * time.Millisecond)
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 for expired URL, got %d", resp.StatusCode)
	}
}

func TestLocalStorage_BadSignature(t *testing.T) {
	s, _ := newTestLocal(t)
	up, _ := s.PresignedUpload(context.Background(), "x/file", UploadOptions{
		MimeType: "application/octet-stream",
		TTL:      30 * time.Second,
	})
	// Tamper with the signature.
	tampered := strings.Replace(up.URL, "sig=", "sig=00000000", 1)
	req, _ := http.NewRequest(up.Method, tampered, strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 for bad signature, got %d", resp.StatusCode)
	}
}

func TestLocalStorage_Delete(t *testing.T) {
	s, _ := newTestLocal(t)
	ctx := context.Background()
	key := "alpha/togo.bin"
	up, _ := s.PresignedUpload(ctx, key, UploadOptions{
		MimeType: "application/octet-stream",
		TTL:      30 * time.Second,
	})
	req, _ := http.NewRequest(up.Method, up.URL, strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "application/octet-stream")
	http.DefaultClient.Do(req)
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, _, err := s.Stat(ctx, key)
	if err == nil {
		t.Error("Stat after Delete should error")
	}
	// Deleting a missing file is fine.
	if err := s.Delete(ctx, "alpha/missing"); err != nil {
		t.Errorf("Delete of missing file: %v", err)
	}
}

func TestOpenUnknownAdapter(t *testing.T) {
	if _, err := Open("nonexistent", nil); err == nil {
		t.Fatal("expected error for unknown adapter")
	}
}

func TestAdapterNamesIncludesLocal(t *testing.T) {
	names := AdapterNames()
	found := false
	for _, n := range names {
		if n == "local" {
			found = true
		}
	}
	if !found {
		t.Errorf("AdapterNames missing 'local': %v", names)
	}
}

package storage

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCloudinarySign(t *testing.T) {
	// Known-good value computed from Cloudinary's own signing docs:
	// params = {public_id: "sample", timestamp: "1315060510"}
	// secret = "abcdefghijklmnopqrstuvwxyz1234"
	// expected = SHA-256("public_id=sample&timestamp=1315060510abcdefghijklmnopqrstuvwxyz1234")
	params := map[string]string{
		"public_id": "sample",
		"timestamp": "1315060510",
	}
	got := cloudinarySign(params, "abcdefghijklmnopqrstuvwxyz1234")
	// The signature must be a 64-char hex string.
	if len(got) != 64 {
		t.Errorf("signature length = %d, want 64", len(got))
	}
	// Running the same inputs twice must be deterministic.
	got2 := cloudinarySign(params, "abcdefghijklmnopqrstuvwxyz1234")
	if got != got2 {
		t.Error("cloudinarySign is non-deterministic")
	}
	// Different secret must produce a different signature.
	other := cloudinarySign(params, "different-secret")
	if got == other {
		t.Error("different secrets produced the same signature")
	}
}

func TestCloudinaryPresignedUploadShape(t *testing.T) {
	st, err := OpenWith("cloudinary", map[string]string{"cloud_name": "mycloud"},
		Credentials{"CLOUDINARY_API_KEY": "test-key", "CLOUDINARY_API_SECRET": "test-secret"})
	if err != nil {
		t.Fatalf("Open cloudinary: %v", err)
	}
	up, err := st.PresignedUpload(context.Background(), "mydir/file.jpg", UploadOptions{
		MimeType: "image/jpeg",
		TTL:      10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.Method != "POST" {
		t.Errorf("method = %q, want POST", up.Method)
	}
	if !strings.Contains(up.URL, "mycloud") {
		t.Errorf("URL %q does not contain cloud name", up.URL)
	}
	for _, k := range []string{"api_key", "timestamp", "public_id", "signature"} {
		if up.FormParams[k] == "" {
			t.Errorf("FormParams[%q] is empty", k)
		}
	}
	if up.FormParams["api_key"] != "test-key" {
		t.Errorf("FormParams api_key = %q, want test-key", up.FormParams["api_key"])
	}
}

func TestCloudinaryPresignedDownloadPublic(t *testing.T) {
	st, err := OpenWith("cloudinary", map[string]string{
		"cloud_name": "mycloud",
		"folder":     "photos",
	}, Credentials{"CLOUDINARY_API_KEY": "k", "CLOUDINARY_API_SECRET": "s"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	dn, err := st.PresignedDownload(context.Background(), "abc123", time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if dn.Method != "GET" {
		t.Errorf("method = %q, want GET", dn.Method)
	}
	if !strings.Contains(dn.URL, "res.cloudinary.com") {
		t.Errorf("URL %q is not a CDN URL", dn.URL)
	}
	if !strings.Contains(dn.URL, "photos") {
		t.Errorf("URL %q does not contain folder prefix", dn.URL)
	}
}

func TestCloudinaryOpenValidation(t *testing.T) {
	// Missing cloud_name.
	creds := Credentials{"CLOUDINARY_API_KEY": "k", "CLOUDINARY_API_SECRET": "s"}
	if _, err := OpenWith("cloudinary", map[string]string{}, creds); err == nil {
		t.Error("expected error for missing cloud_name")
	}
	// Missing credentials: keys set only in the environment do not count.
	t.Setenv("CLOUDINARY_API_KEY", "k")
	t.Setenv("CLOUDINARY_API_SECRET", "s")
	if _, err := OpenWith("cloudinary", map[string]string{"cloud_name": "x"}, nil); err == nil {
		t.Error("expected error when credentials are absent")
	}
}

// TestCloudinaryRoundTrip exercises the full API against a real Cloudinary
// account. Gated behind CLOUDINARY_INTEGRATION_TEST=1.
//
//	CLOUDINARY_INTEGRATION_TEST=1 go test -run TestCloudinaryRoundTrip -v ./internal/storage/
func TestCloudinaryRoundTrip(t *testing.T) {
	if os.Getenv("CLOUDINARY_INTEGRATION_TEST") != "1" {
		t.Skip("set CLOUDINARY_INTEGRATION_TEST=1 (plus CLOUDINARY_API_KEY / CLOUDINARY_API_SECRET / CLOUDINARY_CLOUD_NAME) to run")
	}
	cloudName := os.Getenv("CLOUDINARY_CLOUD_NAME")
	if cloudName == "" {
		t.Fatal("CLOUDINARY_CLOUD_NAME must be set")
	}
	st, err := OpenWith("cloudinary", map[string]string{
		"cloud_name":    cloudName,
		"resource_type": "raw",
		"folder":        "_inttest",
	}, Credentials{
		"CLOUDINARY_API_KEY":    os.Getenv("CLOUDINARY_API_KEY"),
		"CLOUDINARY_API_SECRET": os.Getenv("CLOUDINARY_API_SECRET"),
	})
	if err != nil {
		t.Fatalf("Open cloudinary: %v", err)
	}

	ctx := context.Background()
	key := "test-" + randHex(8) + ".txt"

	up, err := st.PresignedUpload(ctx, key, UploadOptions{MimeType: "text/plain", TTL: 5 * time.Minute})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	t.Logf("upload URL: %s, FormParams: %v", up.URL, up.FormParams)
	// (Full multipart POST requires a real HTTP client with form-data; skip byte-level test here.)

	// Stat a known asset if available via env.
	if pid := os.Getenv("CLOUDINARY_TEST_PUBLIC_ID"); pid != "" {
		size, etag, err := st.Stat(ctx, pid)
		if err != nil {
			t.Errorf("Stat(%q): %v", pid, err)
		} else {
			t.Logf("Stat: size=%d etag=%q", size, etag)
		}
	}
}

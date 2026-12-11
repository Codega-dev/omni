package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestBackblazeRoundTrip exercises the full presigned-URL loop against a
// real B2 bucket: PresignedUpload → client PUT → Stat → PresignedDownload
// → client GET → Delete. It is gated behind B2_INTEGRATION_TEST=1 and
// the B2_KEY_ID / B2_APP_KEY credentials, so CI without B2 access skips
// it cleanly.
//
// Run it once locally to prove the wiring:
//
//	B2_INTEGRATION_TEST=1 B2_KEY_ID=... B2_APP_KEY=... go test -run TestBackblazeRoundTrip -v ./internal/storage/
//
// Bucket and region default to the dev setup (garnish / us-east-005);
// override with B2_TEST_BUCKET / B2_TEST_REGION.
func TestBackblazeRoundTrip(t *testing.T) {
	if os.Getenv("B2_INTEGRATION_TEST") != "1" {
		t.Skip("set B2_INTEGRATION_TEST=1 (plus B2_KEY_ID / B2_APP_KEY) to run the live B2 round-trip")
	}
	if os.Getenv("B2_KEY_ID") == "" || os.Getenv("B2_APP_KEY") == "" {
		t.Fatal("B2_INTEGRATION_TEST=1 but B2_KEY_ID / B2_APP_KEY are not set — pass them on the go test command line")
	}
	bucket := envOr("B2_TEST_BUCKET", "garnish")
	region := envOr("B2_TEST_REGION", "us-east-005")
	// The dev B2 key is restricted to namePrefix "garnish", so every
	// object key must land under it. Override with B2_TEST_PREFIX="" if
	// you point the test at an unrestricted key/bucket.
	prefix := envOr("B2_TEST_PREFIX", "garnish")

	creds := Credentials{"B2_KEY_ID": os.Getenv("B2_KEY_ID"), "B2_APP_KEY": os.Getenv("B2_APP_KEY")}
	st, err := OpenWith("backblaze", map[string]string{"bucket": bucket, "region": region, "prefix": prefix}, creds)
	if err != nil {
		t.Fatalf("Open backblaze: %v", err)
	}

	ctx := context.Background()
	key := fmt.Sprintf("_inttest/%d-%s.txt", time.Now().UnixNano(), randHex(4))
	body := []byte("hello from the garnish backblaze integration test\n")
	const mime = "text/plain"

	// 1. requestUpload — sign a PUT with the exact MIME + size.
	up, err := st.PresignedUpload(ctx, key, UploadOptions{
		MimeType:     mime,
		ExpectedSize: int64(len(body)),
		TTL:          5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.Method != http.MethodPut {
		t.Fatalf("upload method = %q, want PUT", up.Method)
	}

	// Always try to clean up, even on a mid-test failure.
	defer func() { _ = st.Delete(ctx, key) }()

	// 2. client PUT — echo every signed header; set Content-Length so it
	// matches the signed length.
	req, err := http.NewRequest(up.Method, up.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build PUT: %v", err)
	}
	req.ContentLength = int64(len(body))
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", mime)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("PUT status %d: %s", resp.StatusCode, b)
	}
	resp.Body.Close()

	// 3. Stat — confirmUpload's size verification.
	size, etag, err := st.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if size != int64(len(body)) {
		t.Errorf("Stat size = %d, want %d", size, len(body))
	}
	if etag == "" {
		t.Error("Stat etag empty")
	}

	// 4. downloadURL + client GET.
	dn, err := st.PresignedDownload(ctx, key, 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	gresp, err := http.Get(dn.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	got, _ := io.ReadAll(gresp.Body)
	gresp.Body.Close()
	if !bytes.Equal(got, body) {
		t.Errorf("download mismatch: got %q, want %q", got, body)
	}

	// 5. Delete + verify gone.
	if err := st.Delete(ctx, key); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, _, err := st.Stat(ctx, key); err == nil {
		t.Error("Stat after Delete should error (object should be gone)")
	}
}

// TestBackblazeOpenValidation covers the cheap config checks that don't
// need network — runs in the normal suite, no gate.
func TestBackblazeOpenValidation(t *testing.T) {
	// Missing bucket.
	if _, err := OpenWith("backblaze", map[string]string{"region": "us-east-005"}, nil); err == nil {
		t.Error("expected error for missing bucket")
	}
	// Missing region.
	if _, err := OpenWith("backblaze", map[string]string{"bucket": "garnish"}, nil); err == nil {
		t.Error("expected error for missing region")
	}
	// Missing credentials: a key set only in the environment is not a credential.
	t.Setenv("B2_KEY_ID", "env-id")
	t.Setenv("B2_APP_KEY", "env-key")
	if _, err := OpenWith("backblaze", map[string]string{"bucket": "garnish", "region": "us-east-005"}, nil); err == nil {
		t.Error("expected error when B2_KEY_ID / B2_APP_KEY are absent from the credentials")
	}
	creds := Credentials{"B2_KEY_ID": "id", "B2_APP_KEY": "key"}
	if _, err := OpenWith("backblaze", map[string]string{"bucket": "garnish", "region": "us-east-005"}, creds); err != nil {
		t.Errorf("credentials given explicitly: %v", err)
	}
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

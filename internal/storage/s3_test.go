package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestS3OpenValidation covers config checks that don't need network.
func TestS3OpenValidation(t *testing.T) {
	// Missing bucket.
	if _, err := OpenWith("s3", map[string]string{"region": "us-east-1"}, nil); err == nil {
		t.Error("expected error for missing bucket")
	}
	// Missing region.
	if _, err := OpenWith("s3", map[string]string{"bucket": "test"}, nil); err == nil {
		t.Error("expected error for missing region")
	}
	// Missing credentials: keys set only in the environment do not count.
	t.Setenv("AWS_ACCESS_KEY_ID", "env-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	if _, err := OpenWith("s3", map[string]string{"bucket": "test", "region": "us-east-1"}, nil); err == nil {
		t.Error("expected error when AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY are absent from the credentials")
	}
	// Custom credential names are looked up in the credentials too.
	creds := Credentials{"AWS_SECRET_ACCESS_KEY": "secret"}
	cfg := map[string]string{
		"bucket":         "test",
		"region":         "us-east-1",
		"key_id_env":     "MY_KEY_ID",
		"secret_key_env": "AWS_SECRET_ACCESS_KEY",
	}
	if _, err := OpenWith("s3", cfg, creds); err == nil {
		t.Error("expected error when custom key_id_env name is absent from the credentials")
	}
	creds["MY_KEY_ID"] = "id"
	if _, err := OpenWith("s3", cfg, creds); err != nil {
		t.Errorf("custom names present in the credentials: %v", err)
	}
}

// TestS3RoundTrip exercises the full presigned-URL loop against a real S3
// bucket. Gated behind S3_INTEGRATION_TEST=1 and AWS credentials.
//
//	S3_INTEGRATION_TEST=1 go test -run TestS3RoundTrip -v ./internal/storage/
//
// Override bucket/region with S3_TEST_BUCKET / S3_TEST_REGION.
func TestS3RoundTrip(t *testing.T) {
	if os.Getenv("S3_INTEGRATION_TEST") != "1" {
		t.Skip("set S3_INTEGRATION_TEST=1 (plus AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY) to run")
	}
	if os.Getenv("AWS_ACCESS_KEY_ID") == "" || os.Getenv("AWS_SECRET_ACCESS_KEY") == "" {
		t.Fatal("S3_INTEGRATION_TEST=1 but AWS credentials are not set")
	}
	bucket := envOr("S3_TEST_BUCKET", "garnish-test")
	region := envOr("S3_TEST_REGION", "us-east-1")

	st, err := OpenWith("s3", map[string]string{"bucket": bucket, "region": region}, Credentials{
		"AWS_ACCESS_KEY_ID":     os.Getenv("AWS_ACCESS_KEY_ID"),
		"AWS_SECRET_ACCESS_KEY": os.Getenv("AWS_SECRET_ACCESS_KEY"),
	})
	if err != nil {
		t.Fatalf("Open s3: %v", err)
	}

	ctx := context.Background()
	key := fmt.Sprintf("_inttest/%d-%s.txt", time.Now().UnixNano(), randHex(4))
	body := []byte("hello from the omni s3 integration test\n")
	const mime = "text/plain"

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

	defer func() { _ = st.Delete(ctx, key) }()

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

	if err := st.Delete(ctx, key); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, _, err := st.Stat(ctx, key); err == nil {
		t.Error("Stat after Delete should error")
	}
}

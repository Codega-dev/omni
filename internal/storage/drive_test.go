package storage

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDriveIsReference(t *testing.T) {
	st, err := Open("drive", map[string]string{})
	if err != nil {
		t.Fatalf("Open drive: %v", err)
	}
	ref, ok := st.(ReferenceStorage)
	if !ok {
		t.Fatal("drive storage does not implement ReferenceStorage")
	}
	if !ref.IsReference() {
		t.Error("IsReference() = false, want true")
	}
}

func TestDrivePresignedUploadReturnsPicker(t *testing.T) {
	st, err := Open("drive", map[string]string{})
	if err != nil {
		t.Fatalf("Open drive: %v", err)
	}
	up, err := st.PresignedUpload(context.Background(), "some-key", UploadOptions{TTL: time.Hour})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.Method != "PICKER" {
		t.Errorf("method = %q, want PICKER", up.Method)
	}
	if up.FormParams["picker_type"] != "google-drive" {
		t.Errorf("FormParams picker_type = %q, want google-drive", up.FormParams["picker_type"])
	}
}

func TestDrivePresignedDownloadNoSA(t *testing.T) {
	st, err := Open("drive", map[string]string{})
	if err != nil {
		t.Fatalf("Open drive: %v", err)
	}
	dn, err := st.PresignedDownload(context.Background(), "1BxiMVs0XRA5nFMdK", time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if dn.Method != "GET" {
		t.Errorf("method = %q, want GET", dn.Method)
	}
	if !strings.Contains(dn.URL, "drive.google.com") {
		t.Errorf("URL %q does not point to Google Drive", dn.URL)
	}
	if !strings.Contains(dn.URL, "1BxiMVs0XRA5nFMdK") {
		t.Errorf("URL %q does not contain the file ID", dn.URL)
	}
}

func TestDriveStatNoSAReturnsSoftZero(t *testing.T) {
	st, err := Open("drive", map[string]string{})
	if err != nil {
		t.Fatalf("Open drive: %v", err)
	}
	// Without a service account, Stat must succeed with zero values (soft pass).
	size, etag, err := st.Stat(context.Background(), "any-file-id")
	if err != nil {
		t.Errorf("Stat without SA returned error: %v", err)
	}
	if size != 0 {
		t.Errorf("Stat size = %d, want 0 (soft)", size)
	}
	_ = etag
}

func TestDriveDeleteIsNoOp(t *testing.T) {
	st, err := Open("drive", map[string]string{})
	if err != nil {
		t.Fatalf("Open drive: %v", err)
	}
	if err := st.Delete(context.Background(), "any-file-id"); err != nil {
		t.Errorf("Delete returned error: %v", err)
	}
}

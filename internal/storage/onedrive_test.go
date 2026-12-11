package storage

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestOneDriveIsReference(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	ref, ok := st.(ReferenceStorage)
	if !ok {
		t.Fatal("onedrive storage does not implement ReferenceStorage")
	}
	if !ref.IsReference() {
		t.Error("IsReference() = false, want true")
	}
}

func TestOneDrivePresignedUploadReturnsPicker(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	up, err := st.PresignedUpload(context.Background(), "key", UploadOptions{TTL: time.Hour})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.Method != "PICKER" {
		t.Errorf("method = %q, want PICKER", up.Method)
	}
	if up.FormParams["picker_type"] != "onedrive" {
		t.Errorf("picker_type = %q, want onedrive", up.FormParams["picker_type"])
	}
}

func TestOneDrivePresignedDownloadShareURL(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	shareURL := "https://1drv.ms/b/s!AbcXyz"
	dn, err := st.PresignedDownload(context.Background(), shareURL, time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if dn.URL != shareURL {
		t.Errorf("URL = %q, want %q", dn.URL, shareURL)
	}
}

func TestOneDrivePresignedDownloadItemID(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	dn, err := st.PresignedDownload(context.Background(), "ITEM123", time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if !strings.Contains(dn.URL, "onedrive.live.com") {
		t.Errorf("URL %q does not point to OneDrive", dn.URL)
	}
}

func TestOneDriveStatNoCredsReturnsSoftZero(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	size, _, err := st.Stat(context.Background(), "ITEM123")
	if err != nil {
		t.Errorf("Stat without creds returned error: %v", err)
	}
	if size != 0 {
		t.Errorf("Stat size = %d, want 0 (soft)", size)
	}
}

func TestOneDriveDeleteIsNoOp(t *testing.T) {
	st, err := Open("onedrive", map[string]string{})
	if err != nil {
		t.Fatalf("Open onedrive: %v", err)
	}
	if err := st.Delete(context.Background(), "ITEM123"); err != nil {
		t.Errorf("Delete returned error: %v", err)
	}
}

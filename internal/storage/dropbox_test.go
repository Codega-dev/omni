package storage

import (
	"context"
	"testing"
	"time"
)

func TestDropboxIsReference(t *testing.T) {
	st, err := Open("dropbox", map[string]string{})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	ref, ok := st.(ReferenceStorage)
	if !ok {
		t.Fatal("dropbox storage does not implement ReferenceStorage")
	}
	if !ref.IsReference() {
		t.Error("IsReference() = false, want true")
	}
}

func TestDropboxPresignedUploadReturnsPicker(t *testing.T) {
	st, err := Open("dropbox", map[string]string{})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	up, err := st.PresignedUpload(context.Background(), "key", UploadOptions{TTL: time.Hour})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.Method != "PICKER" {
		t.Errorf("method = %q, want PICKER", up.Method)
	}
	if up.FormParams["picker_type"] != "dropbox" {
		t.Errorf("picker_type = %q, want dropbox", up.FormParams["picker_type"])
	}
}

func TestDropboxPresignedUploadIncludesAppKey(t *testing.T) {
	st, err := OpenWith("dropbox", map[string]string{}, Credentials{"DROPBOX_APP_KEY": "myappkey"})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	up, err := st.PresignedUpload(context.Background(), "key", UploadOptions{TTL: time.Hour})
	if err != nil {
		t.Fatalf("PresignedUpload: %v", err)
	}
	if up.FormParams["app_key"] != "myappkey" {
		t.Errorf("app_key = %q, want myappkey", up.FormParams["app_key"])
	}
}

func TestDropboxPresignedDownloadReturnsShareLink(t *testing.T) {
	st, err := Open("dropbox", map[string]string{})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	shareLink := "https://www.dropbox.com/s/abc123/file.pdf?dl=0"
	dn, err := st.PresignedDownload(context.Background(), shareLink, time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if dn.URL != shareLink {
		t.Errorf("URL = %q, want %q", dn.URL, shareLink)
	}
}

func TestDropboxStatNoCredsReturnsSoftZero(t *testing.T) {
	st, err := Open("dropbox", map[string]string{})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	size, _, err := st.Stat(context.Background(), "https://www.dropbox.com/s/abc/file.pdf")
	if err != nil {
		t.Errorf("Stat without creds returned error: %v", err)
	}
	if size != 0 {
		t.Errorf("Stat size = %d, want 0 (soft)", size)
	}
}

func TestDropboxDeleteIsNoOp(t *testing.T) {
	st, err := Open("dropbox", map[string]string{})
	if err != nil {
		t.Fatalf("Open dropbox: %v", err)
	}
	if err := st.Delete(context.Background(), "any"); err != nil {
		t.Errorf("Delete returned error: %v", err)
	}
}

func TestDropboxDirectURL(t *testing.T) {
	got := dropboxDirectURL("https://www.dropbox.com/s/abc/file.pdf?dl=0")
	if got == "" {
		t.Error("dropboxDirectURL returned empty string")
	}
	// dl=0 → dl=1
	if got == "https://www.dropbox.com/s/abc/file.pdf?dl=0" {
		t.Error("dropboxDirectURL did not change dl param")
	}
}

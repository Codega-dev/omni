package inbound

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

const rawWithAttachments = "From: ada@example.com\r\n" +
	"To: support@example.com\r\n" +
	"Subject: crash log\r\n" +
	"Message-ID: <att-1@example.com>\r\n" +
	"Content-Type: multipart/mixed; boundary=\"BOUND\"\r\n" +
	"\r\n" +
	"--BOUND\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"see attached\r\n" +
	"--BOUND\r\n" +
	"Content-Type: image/png\r\n" +
	"Content-Disposition: attachment; filename=\"shot.png\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"iVBORw0KGgo=\r\n" +
	"--BOUND\r\n" +
	"Content-Type: application/octet-stream\r\n" +
	"Content-Disposition: attachment; filename=\"run.exe\"\r\n" +
	"\r\n" +
	"binarybytes\r\n" +
	"--BOUND--\r\n"

func TestParseExtractsAndBlocks(t *testing.T) {
	m, err := Parse([]byte(rawWithAttachments))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Text, "see attached") {
		t.Fatalf("body = %q", m.Text)
	}
	if len(m.Attachments) != 2 {
		t.Fatalf("attachments = %d, want 2 (png + blocked exe)", len(m.Attachments))
	}
	png := m.Attachments[0]
	if png.Filename != "shot.png" || png.Kind != "screenshot" || png.Blocked || png.Encrypted {
		t.Fatalf("png = %+v", png)
	}
	exe := m.Attachments[1]
	if exe.Filename != "run.exe" || !exe.Blocked {
		t.Fatalf("exe = %+v, want blocked", exe)
	}
}

func TestZipEncryptedBits(t *testing.T) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("hi"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if zipEncrypted("application/zip", buf.Bytes()) {
		t.Fatal("plain zip must not read encrypted")
	}
	if !zipEncrypted("application/zip", []byte("not a zip")) {
		t.Fatal("unreadable zip must read uninspectable")
	}
	if zipEncrypted("image/png", []byte("x")) {
		t.Fatal("non-zip must read false")
	}
}

func TestSanitizeFilename(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc/passwd": "passwd",
		"a\x00b":           "ab",
		"":                 "attachment",
		"..":               "attachment",
		"shot.png":         "shot.png",
	} {
		if got := SanitizeFilename(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKindForMIME(t *testing.T) {
	for mime, want := range map[string]string{
		"audio/wav": "audio", "image/png": "screenshot",
		"application/pdf": "other", "": "other",
	} {
		if got := KindForMIME(mime); got != want {
			t.Errorf("kind(%q) = %q, want %q", mime, got, want)
		}
	}
}

func TestHashedNameStable(t *testing.T) {
	a := HashedName("x.png", []byte("data"))
	b := HashedName("y.png", []byte("data"))
	if a == b {
		t.Fatal("different names must hash differently (name rides the key)")
	}
	if !strings.HasPrefix(a, "att-") || !strings.HasSuffix(a, "x.png") {
		t.Fatalf("name = %q", a)
	}
}

func TestPartCapBecomesNote(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxParts = 1
	m, err := ParseWithLimits([]byte(rawWithAttachments), lim)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Attachments) != 1 || len(m.Skipped) != 1 {
		t.Fatalf("files=%d skipped=%d, want 1 and 1", len(m.Attachments), len(m.Skipped))
	}
}

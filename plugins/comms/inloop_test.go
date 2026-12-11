package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"example.com/omni-plugin-comms/internal/inbound"
	"example.com/omni-plugin-comms/internal/scan"
)

type fakeUploader struct {
	ids map[string]string
	err error
}

func (f *fakeUploader) Upload(ctx context.Context, filename, mime string, data []byte) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if id, ok := f.ids[filename]; ok {
		return id, nil
	}
	return "f-" + filename, nil
}

func attachMsg() inbound.Message {
	return inbound.Message{
		ID:   "<m-attach>",
		From: "a@example.com",
		Attachments: []inbound.Attachment{
			{Filename: "shot.png", MIME: "image/png", Data: []byte("png"), Kind: "screenshot"},
			{Filename: "run.exe", MIME: "application/octet-stream", Data: []byte("x"), Kind: "other", Blocked: true},
			{Filename: "vault.zip", MIME: "application/zip", Data: []byte("x"), Kind: "other", Encrypted: true},
		},
		Skipped: []inbound.Skipped{{Filename: "big.bin", Reason: "part exceeds 10MB"}},
	}
}

func TestPrepareAttachmentsScansUploadsNotes(t *testing.T) {
	up := &fakeUploader{}
	attached, notes, err := prepareAttachments(context.Background(),
		scan.NewFakeScanner(nil, nil), up, attachMsg())
	if err != nil {
		t.Fatal(err)
	}
	if len(attached) != 1 || attached[0].Filename != "shot.png" || attached[0].Kind != "screenshot" {
		t.Fatalf("attached=%+v", attached)
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"run.exe skipped: blocked type", "vault.zip is password-protected", "big.bin skipped: part exceeds 10MB"} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes %q missing %q", joined, want)
		}
	}
}

func TestPrepareAttachmentsInfectedNotes(t *testing.T) {
	up := &fakeUploader{}
	scanner := scan.NewFakeScanner(map[string]scan.Verdict{
		"shot.png": {Infected: true, Signature: "Eicar-Test"},
	}, nil)
	attached, notes, err := prepareAttachments(context.Background(), scanner, up, attachMsg())
	if err != nil {
		t.Fatal(err)
	}
	if len(attached) != 0 {
		t.Fatalf("attached=%+v, infected must never store", attached)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "shot.png blocked: Eicar-Test") {
		t.Fatalf("notes=%v", notes)
	}
}

func TestPrepareAttachmentsScannerFailureDefers(t *testing.T) {
	up := &fakeUploader{}
	scanner := scan.NewFakeScanner(nil, errors.New("no clamscan"))
	if _, _, err := prepareAttachments(context.Background(), scanner, up, attachMsg()); err == nil {
		t.Fatal("scanner failure must surface so the message stays unseen")
	}
}

func TestPrepareAttachmentsUploadFailureNotes(t *testing.T) {
	up := &fakeUploader{err: errors.New("storage down")}
	attached, notes, err := prepareAttachments(context.Background(),
		scan.NewFakeScanner(nil, nil), up, attachMsg())
	if err != nil {
		t.Fatalf("single upload failure must not fail the mail: %v", err)
	}
	if len(attached) != 0 || !strings.Contains(strings.Join(notes, "\n"), "failed to store") {
		t.Fatalf("attached=%v notes=%v", attached, notes)
	}
}

func TestPrepareAttachmentsEmptyIsNoop(t *testing.T) {
	attached, notes, err := prepareAttachments(context.Background(),
		scan.NewFakeScanner(nil, errors.New("must not be called")), &fakeUploader{}, inbound.Message{ID: "x"})
	if err != nil || len(attached) != 0 || len(notes) != 0 {
		t.Fatalf("empty = %v %v %v, want no scan at all", attached, notes, err)
	}
}

package main

import (
	"encoding/json"
	"testing"
)

func TestDecodeAttachments(t *testing.T) {
	if a := decodeAttachments(json.RawMessage(`[{"file_id":"f1","name":"a.png","mime":"image/png"}]`)); len(a) != 1 || a[0] != (Attachment{FileID: "f1", Name: "a.png", MIME: "image/png"}) {
		t.Errorf("attachments = %+v", a)
	}
	for _, raw := range []string{"null", "", `"not an array"`} {
		if a := decodeAttachments(json.RawMessage(raw)); len(a) != 0 {
			t.Errorf("decodeAttachments(%s) = %+v, want none", raw, a)
		}
	}
}

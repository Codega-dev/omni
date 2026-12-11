package main

import (
	"context"
	"encoding/json"
	"testing"
)

func TestListSessionMessagesDecodesAttachments(t *testing.T) {
	rows := `{"chatMessages":[
	 {"id":"1","seq":1,"role":"user","status":"done","attachments":[{"file_id":"f1","name":"a.png","mime":"image/png"}]},
	 {"id":"2","seq":2,"role":"user","status":"done","attachments":null},
	 {"id":"3","seq":3,"role":"user","status":"done","attachments":"not an array"}]}`
	st := newGraphQLStore(func(_ context.Context, _ string, _ map[string]any, into any) error {
		return json.Unmarshal([]byte(rows), into)
	})
	msgs, err := st.ListSessionMessages(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("got %d messages", len(msgs))
	}
	if a := msgs[0].Attachments; len(a) != 1 || a[0] != (Attachment{FileID: "f1", Name: "a.png", MIME: "image/png"}) {
		t.Errorf("row 1 attachments = %+v", a)
	}
	for _, i := range []int{1, 2} {
		if len(msgs[i].Attachments) != 0 {
			t.Errorf("row %d attachments = %+v, want none", i+1, msgs[i].Attachments)
		}
	}
}

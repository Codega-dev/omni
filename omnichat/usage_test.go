package omnichat

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ricochet2200/glimmer/inputs"
)

func TestServiceUsage(t *testing.T) {
	f := newFake()
	var asked any
	f.onPlugin("chat.conversation.usage", func(body any) (json.RawMessage, error) {
		asked = body.(map[string]any)["ticket_id"]
		return json.RawMessage(`{"context_tokens":1200,"context_limit":16000,"compact_at":12000,"compactions":1,
			"turn":{"input_tokens":1100,"cached_input_tokens":900,"output_tokens":100,"calls":1},
			"conversation":{"input_tokens":2000,"output_tokens":300,"calls":3,"cost_usd":0.0125}}`), nil
	})
	svc := NewService(Config{Transport: f})
	if u, err := svc.Usage(context.Background()); err != nil || asked != nil || u.Conversation.Calls != 0 {
		t.Errorf("no conversation yet: %+v, %v, asked for %v", u, err, asked)
	}
	svc.convID = "conv-1"
	u, err := svc.Usage(context.Background())
	if err != nil || asked != "conv-1" {
		t.Fatalf("asked for %v: %v", asked, err)
	}
	if u.ContextTokens != 1200 || u.CompactAt != 12000 || u.Turn.CachedInputTokens != 900 || u.Turn.CostUSD != nil || *u.Conversation.CostUSD != 0.0125 {
		t.Errorf("%+v", u)
	}
}

func TestTrustedOwnersToolsRunUnasked(t *testing.T) {
	read := map[string]any{"readOnlyHint": true}
	owner := map[string]any{"omni/owner": "wiki"}
	srv := mcpServer(t, []map[string]any{
		{"name": "wiki_read", "annotations": read, "_meta": owner},
		{"name": "wiki_write", "_meta": owner},
		{"name": "other_read", "annotations": read, "_meta": map[string]any{"omni/owner": "other"}},
	})
	defer srv.Close()
	tools, err := NewToolSource(Config{Origin: srv.URL}, "wiki").Tools(context.Background())
	if err != nil || len(tools) != 3 {
		t.Fatalf("%+v, %v", tools, err)
	}
	if tools[0].NeedsApproval || !tools[1].NeedsApproval || !tools[2].NeedsApproval {
		t.Errorf("only wiki_read runs unasked: %+v", tools)
	}
}

// A stored question shows that pictures went with it; without the list it opens all the same.
func TestLoadNamesPictures(t *testing.T) {
	for listed, want := range map[bool][]inputs.ChatAttachment{true: {{Name: "Picture 1"}, {Name: "Picture 2"}}, false: nil} {
		f := newFake()
		answer := func(data string) func(map[string]any, any) error {
			return func(_ map[string]any, into any) error { return json.Unmarshal([]byte(data), into) }
		}
		f.onQuery("ticketComments(filter", answer(`{"ticketComments":[{"id":"c1","body":"what is this?"}]}`))
		f.onQuery("ticketCommentTurns(filter", answer(`{"ticketCommentTurns":[{"id":"t1","commentId":"c1","turn":1,"role":"user","status":"done"}]}`))
		f.onQuery("ticketAttachments(filter", func(_ map[string]any, into any) error {
			if !listed {
				return errors.New("no")
			}
			return json.Unmarshal([]byte(`{"ticketAttachments":[{"commentId":"c1","kind":"screenshot"},{"commentId":"c1","kind":"audio"},{"commentId":"c1","kind":"screenshot"}]}`), into)
		})
		h, err := NewStore(Config{Transport: f}).Load(context.Background(), "c1")
		if err != nil || len(h.Rows) != 1 || len(h.Rows[0].Attachments) != len(want) {
			t.Fatalf("listed %v: %+v, %v", listed, h.Rows, err)
		}
		for i, a := range h.Rows[0].Attachments {
			if a.Name != want[i].Name {
				t.Errorf("picture %d is %q", i, a.Name)
			}
		}
	}
}

package omnichat

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ricochet2200/glimmer/inputs"
)

func TestLoadThread(t *testing.T) {
	f := newFake()
	f.onQuery("ticketComments(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketComments"`
		}{Rows: []map[string]any{
			{"id": "m1", "body": "hello", "createdAt": "2026-01-01T00:00:01Z"},
			{"id": "m2", "body": "", "createdAt": "2026-01-01T00:00:02Z"},
			{"id": "m3", "body": `{"data":{"createTicket":{"id":"t-1"},"createNote":{"id":"t-2"}}}`,
				"createdAt": "2026-01-01T00:00:03Z"},
			{"id": "m4", "body": "done", "createdAt": "2026-01-01T00:00:04Z"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	f.onQuery("ticketCommentTurns(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketCommentTurns"`
		}{Rows: []map[string]any{
			{"id": "tr1", "commentId": "m1", "turn": 1, "role": "user", "status": "done"},
			{"id": "tr2", "commentId": "m2", "turn": 2, "role": "assistant", "status": "done",
				"toolCalls": json.RawMessage(`[{"id":"call-1","type":"function","function":{"name":"mutate","arguments":"{}"}}]`)},
			{"id": "tr3", "commentId": "m3", "turn": 3, "role": "tool", "status": "done",
				"toolCallId": "call-1", "toolName": "mutate",
				"toolOutput":  `{"data":{"createTicket":{"id":"t-1"},"createNote":{"id":"t-2"}}}`,
				"toolOutcome": "ok"},
			{"id": "tr4", "commentId": "m4", "turn": 4, "role": "assistant", "status": "done"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	h, err := NewStore(Config{Transport: f}).Load(context.Background(), "c1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(h.Messages) != 4 {
		t.Fatalf("Messages = %+v, want 4", h.Messages)
	}
	roles := []string{h.Messages[0].Role, h.Messages[1].Role, h.Messages[2].Role, h.Messages[3].Role}
	if roles[0] != "user" || roles[1] != "assistant" || roles[2] != "tool" || roles[3] != "assistant" {
		t.Fatalf("Message roles = %v, want user,assistant,tool,assistant", roles)
	}
	if len(h.Messages[1].ToolCalls) != 1 || h.Messages[1].ToolCalls[0].Name != "mutate" {
		t.Fatalf("assistant tool calls = %+v, want one mutate", h.Messages[1].ToolCalls)
	}
	if h.Messages[2].ToolCallID != "call-1" {
		t.Fatalf("tool message id = %q, want call-1", h.Messages[2].ToolCallID)
	}
	if len(h.Rows) != 4 {
		t.Fatalf("Rows = %+v, want 4", h.Rows)
	}
	if h.Rows[0].Role != inputs.ChatRoleUser || h.Rows[1].Role != inputs.ChatRoleAssistant ||
		h.Rows[2].Role != inputs.ChatRoleTool || h.Rows[3].Role != inputs.ChatRoleAssistant {
		t.Fatalf("Row roles = %v,%v,%v,%v", h.Rows[0].Role, h.Rows[1].Role, h.Rows[2].Role, h.Rows[3].Role)
	}
	if h.Rows[2].Meta["status"] != "done" {
		t.Fatalf("tool row status = %q, want done", h.Rows[2].Meta["status"])
	}
	if got := h.Rows[2].Meta[MetaFiled]; got != "t-1,t-2" {
		t.Fatalf("tool row Meta[filed] = %q, want t-1,t-2", got)
	}
}

func TestFiledIDs(t *testing.T) {
	cases := []struct {
		text, want string
	}{
		{`{"data":{"createTicket":{"id":"t-1"}}}`, "t-1"},
		{`{"data":{"createMany":[{"id":"a"},{"id":"b"}]}}`, "a,b"},
		{`{"data":{"tickets":{"id":"x"}}}`, "x"},
		{`{"data":{"viewer":{"name":"n"}}}`, ""},
		{`not json`, ""},
		{``, ""},
	}
	for _, c := range cases {
		if got := filedIDs(c.text); got != c.want {
			t.Errorf("filedIDs(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

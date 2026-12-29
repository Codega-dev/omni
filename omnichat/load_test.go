package omnichat

import (
	"context"
	"encoding/json"
	"strings"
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
				"toolCalls": json.RawMessage(`[{"id":"call-1","type":"function","function":{"name":"mutate","arguments":"{\"input\":1}"}}]`)},
			{"id": "tr3", "commentId": "m3", "turn": 3, "role": "tool", "status": "done",
				"toolCallId": "call-1", "toolName": "mutate", "toolArgs": nil,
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
	// The answer that only called the tool has no text, and so no row.
	if len(h.Rows) != 3 {
		t.Fatalf("Rows = %+v, want 3", h.Rows)
	}
	if h.Rows[0].Role != inputs.ChatRoleUser || h.Rows[1].Role != inputs.ChatRoleTool ||
		h.Rows[2].Role != inputs.ChatRoleAssistant {
		t.Fatalf("Row roles = %v,%v,%v", h.Rows[0].Role, h.Rows[1].Role, h.Rows[2].Role)
	}
	if h.Rows[1].Meta["status"] != "done" {
		t.Fatalf("tool row status = %q, want done", h.Rows[1].Meta["status"])
	}
	if want := `{"input":1}` + "\n"; !strings.HasPrefix(h.Rows[1].Detail, want) {
		t.Fatalf("tool row detail = %q, want the arguments of its call first", h.Rows[1].Detail)
	}
	if got := h.Rows[1].Meta[MetaFiled]; got != "t-1,t-2" {
		t.Fatalf("tool row Meta[filed] = %q, want t-1,t-2", got)
	}
}

func TestLoadSkipsErrorAndEmptyStopped(t *testing.T) {
	f := newFake()
	f.onQuery("ticketComments(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketComments"`
		}{Rows: []map[string]any{
			{"id": "m1", "body": "first", "createdAt": "2026-01-01T00:00:01Z"},
			{"id": "m2", "body": "failed reply", "createdAt": "2026-01-01T00:00:02Z"},
			{"id": "m3", "body": "second", "createdAt": "2026-01-01T00:00:03Z"},
			{"id": "m4", "body": "  ", "createdAt": "2026-01-01T00:00:04Z"},
			{"id": "m5", "body": "third", "createdAt": "2026-01-01T00:00:05Z"},
			{"id": "m6", "body": "partial", "createdAt": "2026-01-01T00:00:06Z"},
			{"id": "m7", "body": "fourth", "createdAt": "2026-01-01T00:00:07Z"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	f.onQuery("ticketCommentTurns(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketCommentTurns"`
		}{Rows: []map[string]any{
			{"id": "tr1", "commentId": "m1", "turn": 1, "role": "user", "status": "done"},
			{"id": "tr2", "commentId": "m2", "turn": 2, "role": "assistant", "status": "error"},
			{"id": "tr3", "commentId": "m3", "turn": 3, "role": "user", "status": "done"},
			{"id": "tr4", "commentId": "m4", "turn": 4, "role": "assistant", "status": "stopped"},
			{"id": "tr5", "commentId": "m5", "turn": 5, "role": "user", "status": "done"},
			{"id": "tr6", "commentId": "m6", "turn": 6, "role": "assistant", "status": "stopped"},
			{"id": "tr7", "commentId": "m7", "turn": 7, "role": "user", "status": "done"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	h, err := NewStore(Config{Transport: f}).Load(context.Background(), "c1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantRoles := []string{"user", "user", "user", "assistant", "user"}
	if len(h.Messages) != len(wantRoles) {
		t.Fatalf("Messages = %+v, want %d", h.Messages, len(wantRoles))
	}
	for i, want := range wantRoles {
		if h.Messages[i].Role != want {
			t.Fatalf("Messages roles = %v, want %v", h.Messages, wantRoles)
		}
	}
	if h.Messages[3].Content != "partial" {
		t.Fatalf("stopped message = %q, want partial", h.Messages[3].Content)
	}
	// Rows still shows the display rows: the error row with text and the
	// stopped rows.
	if len(h.Rows) != 7 {
		t.Fatalf("Rows = %+v, want 7 display rows", h.Rows)
	}
	if h.Rows[1].Text != "failed reply" || h.Rows[5].Text != "partial" {
		t.Fatalf("Rows = %+v, want error and stopped rows kept", h.Rows)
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

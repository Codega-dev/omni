package omnichat

import (
	"context"
	"encoding/json"
	"testing"
)

// listFake serves conversations and states for Store.List.
func listFake(t *testing.T, rows []map[string]any, states []map[string]any) (*fakeTransport, *pluginRecorder) {
	t.Helper()
	f := newFake()
	rec := newRecorder()
	f.onPlugin("chat.conversations.import", func(body any) (json.RawMessage, error) {
		rec.record("chat.conversations.import", body)
		return mustJSON(t, map[string]any{"copied": 0}), nil
	})
	f.onQuery("workflowStates(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"workflowStates"`
		}{Rows: states}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	f.onQuery("conversations(orderBy", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"conversations"`
		}{Rows: rows}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	return f, rec
}

func TestStoreListExcludesArchivedNewestFirst(t *testing.T) {
	rows := []map[string]any{
		{"id": "c3", "title": "newest", "stateId": "idle", "openScope": "", "tabOrder": 0},
		{"id": "c2", "title": "archived", "stateId": "arch", "openScope": "", "tabOrder": 0},
		{"id": "c1", "title": "oldest", "stateId": "idle", "openScope": "", "tabOrder": 0},
	}
	states := []map[string]any{
		{"id": "idle", "name": "idle"}, {"id": "arch", "name": "archived"},
	}
	f, rec := listFake(t, rows, states)
	cfg := Config{Origin: "http://omni", Bearer: "person", Transport: f}
	got, err := NewStore(cfg).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].ID != "c3" || got[1].ID != "c1" {
		t.Fatalf("List = %+v, want c3 then c1 (archived excluded)", got)
	}
	if rec.count("chat.conversations.import") != 1 {
		t.Fatalf("import calls = %d, want 1", rec.count("chat.conversations.import"))
	}
	// A second Store for the same person must not import again.
	if _, err := NewStore(cfg).List(context.Background()); err != nil {
		t.Fatalf("second List: %v", err)
	}
	if rec.count("chat.conversations.import") != 1 {
		t.Fatalf("import calls after second Store = %d, want 1", rec.count("chat.conversations.import"))
	}
	// A different person imports again.
	other := Config{Origin: "http://omni", Bearer: "other", Transport: f}
	if _, err := NewStore(other).List(context.Background()); err != nil {
		t.Fatalf("other List: %v", err)
	}
	if rec.count("chat.conversations.import") != 2 {
		t.Fatalf("import calls for other person = %d, want 2", rec.count("chat.conversations.import"))
	}
}

func TestStoreListOpenTabOrder(t *testing.T) {
	f := newFake()
	f.onQuery("conversations(filter", func(vars map[string]any, into any) error {
		if vars["s"] != "scope-1" {
			t.Fatalf("scope var = %v, want scope-1", vars["s"])
		}
		out := &struct {
			Rows []map[string]any `json:"conversations"`
		}{Rows: []map[string]any{
			{"id": "c2", "title": "second", "stateId": "idle", "openScope": "scope-1", "tabOrder": 1},
			{"id": "c1", "title": "first", "stateId": "idle", "openScope": "scope-1", "tabOrder": 0},
			{"id": "c3", "title": "third", "stateId": "idle", "openScope": "scope-1", "tabOrder": 2},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	cfg := Config{Origin: "http://omni", Transport: f}
	got, err := NewStore(cfg).ListOpen(context.Background(), "scope-1")
	if err != nil {
		t.Fatalf("ListOpen: %v", err)
	}
	if len(got) != 3 || got[0].ID != "c1" || got[1].ID != "c2" || got[2].ID != "c3" {
		t.Fatalf("ListOpen = %+v, want tab order c1,c2,c3", got)
	}
}

func TestStoreArchiveRefusedWhileStreaming(t *testing.T) {
	f := newFake()
	f.onQuery("ticketCommentTurns(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketCommentTurns"`
		}{Rows: []map[string]any{{"status": "streaming"}}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	err := NewStore(Config{Transport: f}).Archive(context.Background(), "c1")
	if err == nil {
		t.Fatal("Archive while streaming succeeded, want refusal")
	}
	if !contains(err.Error(), "stop the reply first") {
		t.Fatalf("Archive error = %q, want stop-the-reply-first wording", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

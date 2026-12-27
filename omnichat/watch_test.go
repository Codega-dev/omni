package omnichat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricochet2200/glimmer/inputs"
)

// threadState is a mutable fake thread served by Query handlers.
type threadState struct {
	mu       sync.Mutex
	comments []map[string]any
	turns    []map[string]any
}

func (s *threadState) set(comments, turns []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments, s.turns = comments, turns
}

func (s *threadState) snapshot() ([]map[string]any, []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.comments, s.turns
}

func threadFake(t *testing.T, st *threadState) *fakeTransport {
	t.Helper()
	f := newFake()
	f.onQuery("ticketComments(filter", func(vars map[string]any, into any) error {
		c, _ := st.snapshot()
		out := &struct {
			Rows []map[string]any `json:"ticketComments"`
		}{Rows: c}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	f.onQuery("ticketCommentTurns(filter", func(vars map[string]any, into any) error {
		_, turns := st.snapshot()
		out := &struct {
			Rows []map[string]any `json:"ticketCommentTurns"`
		}{Rows: turns}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	return f
}

// eventFeed delivers subscription events on demand.
type eventFeed struct {
	ch chan json.RawMessage
}

func (e *eventFeed) handler(ctx context.Context, onEvent func(json.RawMessage)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case raw := <-e.ch:
			onEvent(raw)
		}
	}
}

func (e *eventFeed) send() {
	e.ch <- json.RawMessage(`{"ticketCommentTurnsEvents":{"eventType":"TicketCommentTurns.updated","resourceID":"tr1"}}`)
}

type rowCollector struct {
	mu   sync.Mutex
	rows []inputs.ChatMessage
}

func (c *rowCollector) sink(ch inputs.ChatChunk) {
	if ch.Rows == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = append([]inputs.ChatMessage(nil), ch.Rows...)
}

func (c *rowCollector) last() []inputs.ChatMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]inputs.ChatMessage(nil), c.rows...)
}

func waitForRows(t *testing.T, c *rowCollector, want func([]inputs.ChatMessage) bool) []inputs.ChatMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rows := c.last(); want(rows) {
			return rows
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("rows never matched; last = %+v", c.last())
	return nil
}

func toolTurn(outcome string) []map[string]any {
	return []map[string]any{
		{"id": "tr1", "commentId": "c1", "turn": 1, "role": "user", "status": "done"},
		{"id": "tr2", "commentId": "c2", "turn": 2, "role": "tool", "status": "done",
			"toolName": "query", "toolArgs": json.RawMessage(`{"q":1}`),
			"toolOutput": "result", "toolOutcome": outcome},
	}
}

func toolComments() []map[string]any {
	return []map[string]any{
		{"id": "c1", "body": "do it", "createdAt": "2026-01-01T00:00:01Z"},
		{"id": "c2", "body": "", "createdAt": "2026-01-01T00:00:02Z"},
	}
}

// holdingChatServer answers one SSE reply and holds the response
// open until released, so the turn (and its watcher) stays alive.
type holdingChatServer struct {
	srv     *httptest.Server
	release chan struct{}
}

func newHoldingChatServer(t *testing.T) *holdingChatServer {
	t.Helper()
	h := &holdingChatServer{release: make(chan struct{})}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-h.release
		_, _ = w.Write([]byte("data: [DONE]\n"))
	}))
	return h
}

func TestMCITurnToolRowUpdatesInPlace(t *testing.T) {
	cs := newHoldingChatServer(t)
	defer cs.srv.Close()
	st := &threadState{}
	st.set(toolComments(), toolTurn("running"))
	feed := &eventFeed{ch: make(chan json.RawMessage, 1)}
	f := threadFake(t, st)
	f.onSubscribe(feed.handler)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	svc.mu.Lock()
	svc.convID = "conv-1"
	svc.mu.Unlock()
	col := &rowCollector{}
	done := make(chan error, 1)
	go func() {
		done <- svc.Respond(context.Background(), inputs.ChatRequest{
			Text:    "do it",
			Context: inputs.ChatContext{Values: map[string]string{"model": "mci/assistant"}},
		}, col.sink)
	}()
	rows := waitForRows(t, col, func(rs []inputs.ChatMessage) bool {
		for _, r := range rs {
			if r.Role == inputs.ChatRoleTool && r.Meta["status"] == "running" {
				return true
			}
		}
		return false
	})
	if len(rows) == 0 || rows[0].Role != inputs.ChatRoleTool {
		t.Fatalf("initial rows = %+v, want tool row first", rows)
	}
	// The tool completes server-side; the subscription event refreshes it.
	st.set(toolComments(), toolTurn("ok"))
	feed.send()
	rows = waitForRows(t, col, func(rs []inputs.ChatMessage) bool {
		n := 0
		for _, r := range rs {
			if r.Role == inputs.ChatRoleTool {
				n++
				if r.Meta["status"] != "done" {
					return false
				}
			}
		}
		return n == 1
	})
	if len(rows) == 0 || rows[0].Role != inputs.ChatRoleTool || rows[0].Meta["status"] != "done" {
		t.Fatalf("updated rows = %+v, want one done tool row", rows)
	}
	close(cs.release)
	if err := <-done; err != nil {
		t.Fatalf("Respond: %v", err)
	}
}

func TestMCITurnApprovalRowDecision(t *testing.T) {
	cs := newHoldingChatServer(t)
	defer cs.srv.Close()
	comments := []map[string]any{
		{"id": "c1", "body": "go", "createdAt": "2026-01-01T00:00:01Z"},
		{"id": "c2", "body": "", "resolution": "", "createdAt": "2026-01-01T00:00:02Z"},
	}
	turns := []map[string]any{
		{"id": "tr1", "commentId": "c1", "turn": 1, "role": "user", "status": "done"},
		{"id": "tr2", "commentId": "c2", "turn": 2, "role": "approval", "status": "done",
			"proposalId": "p-1", "proposalName": "mutate",
			"proposalSummary": "mutate: create ticket", "proposalDetail": "detail text"},
	}
	st := &threadState{}
	st.set(comments, turns)
	feed := &eventFeed{ch: make(chan json.RawMessage, 1)}
	f := threadFake(t, st)
	f.onSubscribe(feed.handler)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	svc.mu.Lock()
	svc.convID = "conv-1"
	svc.mu.Unlock()
	col := &rowCollector{}
	done := make(chan error, 1)
	go func() {
		done <- svc.Respond(context.Background(), inputs.ChatRequest{
			Text:    "go",
			Context: inputs.ChatContext{Values: map[string]string{"model": "mci/assistant"}},
		}, col.sink)
	}()
	rows := waitForRows(t, col, func(rs []inputs.ChatMessage) bool {
		for _, r := range rs {
			if r.Role == inputs.ChatRoleApproval {
				return r.Meta["proposal"] == "p-1" && r.Meta["decision"] == ""
			}
		}
		return false
	})
	if len(rows) == 0 || rows[0].Role != inputs.ChatRoleApproval {
		t.Fatalf("approval rows = %+v, want approval row first", rows)
	}
	comments[1]["resolution"] = "accepted"
	st.set(comments, turns)
	feed.send()
	waitForRows(t, col, func(rs []inputs.ChatMessage) bool {
		for _, r := range rs {
			if r.Role == inputs.ChatRoleApproval {
				return r.Meta["decision"] == "allow"
			}
		}
		return false
	})
	close(cs.release)
	if err := <-done; err != nil {
		t.Fatalf("Respond: %v", err)
	}
}

func TestDecideCallsApprove(t *testing.T) {
	f := newFake()
	rec := newRecorder()
	f.onPlugin("mci.chat.approve", func(body any) (json.RawMessage, error) {
		rec.record("mci.chat.approve", body)
		return mustJSON(t, map[string]any{"ok": true}), nil
	})
	svc := NewService(Config{Origin: "http://omni", Transport: f})
	svc.mu.Lock()
	svc.convID = "conv-9"
	svc.mu.Unlock()
	if err := svc.Decide(context.Background(), "p-42", true); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if rec.count("mci.chat.approve") != 1 {
		t.Fatalf("approve calls = %d, want 1", rec.count("mci.chat.approve"))
	}
	body, _ := json.Marshal(rec.bodies["mci.chat.approve"][0])
	for _, want := range []string{`"ticketId":"conv-9"`, `"proposalId":"p-42"`, `"allow":true`, `"remember":false`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("approve body = %s, missing %s", body, want)
		}
	}
}

func TestNonMCITurnOpensNoSubscription(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, _ := serviceTransport(t)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	if err := respond(t, svc, "hello"); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if f.subCount() != 0 {
		t.Fatalf("subscriptions = %d, want 0 for non-mci model", f.subCount())
	}
}

package omnichat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ricochet2200/glimmer/inputs"
)

// chatServer answers /v1/chat/completions with one SSE answer and
// records the conversation header and request body.
type chatServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  int
	conv   []string
	bodies [][]byte
}

func newChatServer(t *testing.T) *chatServer {
	t.Helper()
	cs := &chatServer{}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			body := make([]byte, 0, 4096)
			buf := make([]byte, 4096)
			for {
				n, err := r.Body.Read(buf)
				body = append(body, buf[:n]...)
				if err != nil {
					break
				}
			}
			cs.mu.Lock()
			cs.calls++
			cs.conv = append(cs.conv, r.Header.Get("X-Omni-Conversation"))
			cs.bodies = append(cs.bodies, body)
			cs.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n"))
			return
		}
		http.NotFound(w, r)
	}))
	return cs
}

func (cs *chatServer) count() int { cs.mu.Lock(); defer cs.mu.Unlock(); return cs.calls }

func serviceTransport(t *testing.T) (*fakeTransport, *pluginRecorder) {
	t.Helper()
	f := newFake()
	rec := newRecorder()
	f.onPlugin("chat.conversation.create", func(body any) (json.RawMessage, error) {
		rec.record("chat.conversation.create", body)
		return mustJSON(t, map[string]any{"ticket_id": "conv-1"}), nil
	})
	f.onPlugin("chat.conversation.stop", func(body any) (json.RawMessage, error) {
		rec.record("chat.conversation.stop", body)
		return mustJSON(t, map[string]any{"ok": true}), nil
	})
	return f, rec
}

func respond(t *testing.T, svc *Service, text string) error {
	t.Helper()
	return svc.Respond(context.Background(), inputs.ChatRequest{
		Text:    text,
		Context: inputs.ChatContext{Values: map[string]string{"model": "m1"}},
	}, func(inputs.ChatChunk) {})
}

func TestServiceRespondCreatesOnce(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, rec := serviceTransport(t)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	var opened []string
	svc.SubscribeConversationOpened(func(id, title string) { opened = append(opened, id) })
	if err := respond(t, svc, "hello world\nsecond line"); err != nil {
		t.Fatalf("first Respond: %v", err)
	}
	if rec.count("chat.conversation.create") != 1 {
		t.Fatalf("create calls = %d, want 1", rec.count("chat.conversation.create"))
	}
	if len(opened) != 1 || opened[0] != "conv-1" {
		t.Fatalf("opened = %v, want [conv-1]", opened)
	}
	if svc.ConversationID() != "conv-1" {
		t.Fatalf("ConversationID = %q, want conv-1", svc.ConversationID())
	}
	if err := respond(t, svc, "again"); err != nil {
		t.Fatalf("second Respond: %v", err)
	}
	if rec.count("chat.conversation.create") != 1 {
		t.Fatalf("create calls after second = %d, want 1", rec.count("chat.conversation.create"))
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.conv) != 2 || cs.conv[0] != "conv-1" || cs.conv[1] != "conv-1" {
		t.Fatalf("X-Omni-Conversation = %v, want conv-1 twice", cs.conv)
	}
}

func TestServiceRespondUploadsImage(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, _ := serviceTransport(t)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	err := svc.Respond(context.Background(), inputs.ChatRequest{
		Text:        "look",
		Attachments: []inputs.ChatAttachment{{Name: "pic.png", MIME: "image/png", Data: []byte("png")}},
		Context:     inputs.ChatContext{Values: map[string]string{"model": "m1"}},
	}, func(inputs.ChatChunk) {})
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if _, err := svc.encoder.EncodeAttachment(context.Background(), inputs.ChatAttachment{Name: "again.png", Data: []byte("png")}); err != nil {
		t.Fatal(err)
	}
	if f.uploads != 1 {
		t.Fatalf("uploads = %d, want 1 for the same picture twice", f.uploads)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.bodies) != 1 || !strings.Contains(string(cs.bodies[0]), `"image_url"`) ||
		!strings.Contains(string(cs.bodies[0]), "omni-file:file-1") {
		t.Fatalf("request body = %s, want image_url omni-file:file-1", cs.bodies)
	}
}

func TestServiceStopOnCancel(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, rec := serviceTransport(t)
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := svc.Respond(ctx, inputs.ChatRequest{
		Text:    "hi",
		Context: inputs.ChatContext{Values: map[string]string{"model": "m1"}},
	}, func(inputs.ChatChunk) {})
	_ = err
	if rec.count("chat.conversation.stop") == 0 {
		t.Fatal("cancelled Respond did not call chat.conversation.stop")
	}
	if len(rec.bodies["chat.conversation.stop"]) > 0 {
		body, _ := json.Marshal(rec.bodies["chat.conversation.stop"][0])
		if !strings.Contains(string(body), "conv-1") {
			t.Fatalf("stop body = %s, want conv-1", body)
		}
	}
}

func TestServiceOpenThenRespond(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, _ := serviceTransport(t)
	f.onQuery("ticketComments(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketComments"`
		}{Rows: []map[string]any{
			{"id": "m1", "body": "stored question", "createdAt": "2026-01-01T00:00:01Z"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	f.onQuery("ticketCommentTurns(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketCommentTurns"`
		}{Rows: []map[string]any{
			{"id": "tr1", "commentId": "m1", "turn": 1, "role": "user", "status": "done"},
		}}
		return json.Unmarshal(mustJSON(t, out), into)
	})
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	rows, err := svc.Open(context.Background(), "conv-9")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(rows) != 1 || rows[0].Text != "stored question" {
		t.Fatalf("Open rows = %+v", rows)
	}
	if svc.ConversationID() != "conv-9" {
		t.Fatalf("ConversationID = %q, want conv-9", svc.ConversationID())
	}
	if err := respond(t, svc, "new question"); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(cs.bodies))
	}
	body := string(cs.bodies[0])
	if !strings.Contains(body, "stored question") || !strings.Contains(body, "new question") {
		t.Fatalf("request body = %s, want stored then new message", body)
	}
	if cs.conv[0] != "conv-9" {
		t.Fatalf("X-Omni-Conversation = %q, want conv-9", cs.conv[0])
	}
}

// TestServiceOpenThenRespondSkipsBadRows: Open on a thread with an error
// row and an empty stopped row, then Respond, sends the stored messages
// the plugin's savedRoles rule accepts plus the new user message.
func TestServiceOpenThenRespondSkipsBadRows(t *testing.T) {
	cs := newChatServer(t)
	defer cs.srv.Close()
	f, _ := serviceTransport(t)
	f.onQuery("ticketComments(filter", func(vars map[string]any, into any) error {
		out := &struct {
			Rows []map[string]any `json:"ticketComments"`
		}{Rows: []map[string]any{
			{"id": "m1", "body": "first", "createdAt": "2026-01-01T00:00:01Z"},
			{"id": "m2", "body": "failed reply", "createdAt": "2026-01-01T00:00:02Z"},
			{"id": "m3", "body": "second", "createdAt": "2026-01-01T00:00:03Z"},
			{"id": "m4", "body": "", "createdAt": "2026-01-01T00:00:04Z"},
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
	svc := NewService(Config{Origin: cs.srv.URL, Transport: f})
	if _, err := svc.Open(context.Background(), "conv-9"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := respond(t, svc, "new question"); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(cs.bodies))
	}
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(cs.bodies[0], &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	want := []string{"user", "user", "user", "assistant", "user", "user"}
	if len(req.Messages) != len(want) {
		t.Fatalf("request messages = %+v, want roles %v", req.Messages, want)
	}
	for i, w := range want {
		if req.Messages[i].Role != w {
			t.Fatalf("request message %d role = %q, want %q (all %+v)", i, req.Messages[i].Role, w, req.Messages)
		}
	}
}

func TestServiceStopNoConversation(t *testing.T) {
	f, _ := serviceTransport(t)
	svc := NewService(Config{Origin: "http://omni", Transport: f})
	if err := svc.Stop(context.Background()); err != nil {
		t.Fatalf("Stop with no conversation: %v", err)
	}
}

var _ = fmt.Sprintf

// The server keeps what came before a failure, so the next message goes on from that.
func TestServiceGoesOnAfterAFailure(t *testing.T) {
	fails := true
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fails {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n")
	}))
	defer srv.Close()
	f, _ := serviceTransport(t)
	f.onQuery("ticketComments(filter", func(_ map[string]any, into any) error {
		return json.Unmarshal([]byte(`{"ticketComments":[{"id":"m1","body":"kept","createdAt":"2026-01-01T00:00:01Z"}]}`), into)
	})
	f.onQuery("ticketCommentTurns(filter", func(_ map[string]any, into any) error {
		return json.Unmarshal([]byte(`{"ticketCommentTurns":[{"id":"t1","commentId":"m1","turn":1,"role":"user","status":"done"}]}`), into)
	})
	svc := NewService(Config{Origin: srv.URL, Transport: f})
	if err := respond(t, svc, "kept"); err == nil {
		t.Fatal("no error")
	}
	fails = false
	if err := respond(t, svc, "next"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"kept"`) || !strings.Contains(string(body), `"next"`) {
		t.Errorf("sent %s", body)
	}
}

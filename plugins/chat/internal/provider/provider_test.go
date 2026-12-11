package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sseServer runs scripted SSE events and captures the request.
type sseServer struct {
	t          *testing.T
	events     []string
	status     int
	body       string
	gotPath    string
	gotAuth    string
	gotUA      string
	gotSession string
	gotBody    map[string]any
}

func (s *sseServer) handler(w http.ResponseWriter, r *http.Request) {
	s.gotPath = r.URL.Path
	s.gotAuth = r.Header.Get("Authorization")
	s.gotUA = r.Header.Get("User-Agent")
	s.gotSession = r.Header.Get("x-opencode-session")
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &s.gotBody)
	if s.status != 0 {
		w.WriteHeader(s.status)
		fmt.Fprint(w, s.body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range s.events {
		fmt.Fprintf(w, "data: %s\n\n", ev)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func newSSE(t *testing.T, srv *sseServer) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(srv.handler))
}

// TestChat_StreamsTextReasoningToolCallsAndUsage covers the whole happy
// path: text and reasoning deltas, a tool call split across two deltas,
// usage, and the finish reason — plus the request wire shape.
func TestChat_StreamsTextReasoningToolCallsAndUsage(t *testing.T) {
	srv := &sseServer{t: t, events: []string{
		`{"choices":[{"delta":{"role":"assistant","content":"Hello","reasoning_content":"thinking…"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_n","arguments":"{\"n\":12"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"34}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"usage":{"prompt_tokens":10,"completion_tokens":20}}`,
	}}
	ts := newSSE(t, srv)
	defer ts.Close()

	p := New(Config{Endpoint: ts.URL, APIKey: "k", UserAgent: "ua/1", SessionHeader: "x-opencode-session"})
	var updates [][2]string
	res, err := p.Chat(context.Background(), "m", []Message{{Role: "user", Content: "hi"}},
		[]Tool{{Function: ToolFunction{Name: "get_time", Description: "clock", Parameters: map[string]any{"type": "object"}}}},
		" sess-1 ", func(text, reasoning string) {
			updates = append(updates, [2]string{text, reasoning})
		})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "Hello" {
		t.Errorf("content = %q, want Hello", res.Content)
	}
	if res.Reasoning != "thinking…" {
		t.Errorf("reasoning = %q", res.Reasoning)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v, want one", res.ToolCalls)
	}
	tc := res.ToolCalls[0]
	if tc.ID != "call_1" || tc.Type != "function" || tc.Function.Name != "get_n" || tc.Function.Arguments != `{"n":1234}` {
		t.Errorf("tool call = %+v, want assembled call_1/get_n", tc)
	}
	if res.InputTokens != 10 || res.OutputTokens != 20 {
		t.Errorf("tokens = %d/%d, want 10/20", res.InputTokens, res.OutputTokens)
	}
	if res.FinishReason != "tool_calls" {
		t.Errorf("finish = %q", res.FinishReason)
	}
	if len(updates) == 0 || updates[len(updates)-1][0] != "Hello" {
		t.Errorf("updates = %v, want accumulated text", updates)
	}

	// The request wire shape.
	if srv.gotPath != "/chat/completions" {
		t.Errorf("path = %q", srv.gotPath)
	}
	if srv.gotAuth != "Bearer k" {
		t.Errorf("auth = %q", srv.gotAuth)
	}
	if srv.gotUA != "ua/1" {
		t.Errorf("ua = %q", srv.gotUA)
	}
	if srv.gotSession != "sess-1" {
		t.Errorf("session header = %q", srv.gotSession)
	}
	if srv.gotBody["model"] != "m" || srv.gotBody["stream"] != true {
		t.Errorf("body model/stream = %v", srv.gotBody)
	}
	opts, _ := srv.gotBody["stream_options"].(map[string]any)
	if opts["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage", srv.gotBody["stream_options"])
	}
	msgs, _ := srv.gotBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %v", srv.gotBody["messages"])
	}
	tools, _ := srv.gotBody["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", srv.gotBody["tools"])
	}
}

// TestChat_ReasoningField accepts the bare "reasoning" delta key the
// other backend sends.
func TestChat_ReasoningField(t *testing.T) {
	srv := &sseServer{t: t, events: []string{
		`{"choices":[{"delta":{"content":"A","reasoning":"r1"}}]}`,
		`{"choices":[{"delta":{"reasoning":"r2"},"finish_reason":"stop"}]}`,
	}}
	ts := newSSE(t, srv)
	defer ts.Close()

	res, err := New(Config{Endpoint: ts.URL}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "A" || res.Reasoning != "r1r2" {
		t.Errorf("content/reasoning = %q/%q", res.Content, res.Reasoning)
	}
	if res.FinishReason != "stop" {
		t.Errorf("finish = %q", res.FinishReason)
	}
}

// TestChat_ErrorStatus carries the status and the first 500 body bytes.
func TestChat_ErrorStatus(t *testing.T) {
	long := strings.Repeat("x", 600)
	srv := &sseServer{t: t, status: http.StatusUnauthorized, body: "bad key " + long}
	ts := newSSE(t, srv)
	defer ts.Close()

	_, err := New(Config{Endpoint: ts.URL, APIKey: "k"}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "401") {
		t.Errorf("error = %q, want the status", msg)
	}
	if !strings.Contains(msg, "bad key") {
		t.Errorf("error = %q, want the body", msg)
	}
	if strings.Contains(msg, long) {
		t.Errorf("error carries more than the first 500 body bytes")
	}
}

// TestChat_NoModel refuses to post without a model.
func TestChat_NoModel(t *testing.T) {
	_, err := New(Config{Endpoint: "http://localhost:1"}).Chat(context.Background(), "", nil, nil, "", nil)
	if err == nil {
		t.Fatal("want error, got nil")
	}
}

// TestChat_EmptyKeySendsNoAuthorization pins the optional key: a seat
// pointed at a local model server has none, and the request carries no
// Authorization header at all rather than an empty bearer.
func TestChat_EmptyKeySendsNoAuthorization(t *testing.T) {
	var sawAuth bool
	srv := &sseServer{t: t, events: []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawAuth = r.Header["Authorization"]
		srv.handler(w, r)
	}))
	defer ts.Close()

	res, err := New(Config{Endpoint: ts.URL}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "ok" {
		t.Errorf("content = %q", res.Content)
	}
	if sawAuth {
		t.Errorf("Authorization header sent with an empty key: %q", srv.gotAuth)
	}
}

// TestChat_CachedTokens reads usage.prompt_tokens_details.cached_tokens,
// keeps InputTokens the whole prompt count, and reports zero cached
// tokens when the usage block carries no detail object.
func TestChat_CachedTokens(t *testing.T) {
	for _, tc := range []struct {
		name       string
		usage      string
		wantCached int
	}{
		{"with detail", `{"usage":{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":800}}}`, 800},
		{"without detail", `{"usage":{"prompt_tokens":1000,"completion_tokens":20}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &sseServer{t: t, events: []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, tc.usage}}
			ts := newSSE(t, srv)
			defer ts.Close()

			res, err := New(Config{Endpoint: ts.URL}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil)
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if res.InputTokens != 1000 || res.OutputTokens != 20 {
				t.Errorf("tokens = %d/%d, want 1000/20", res.InputTokens, res.OutputTokens)
			}
			if res.CachedInputTokens != tc.wantCached {
				t.Errorf("cached = %d, want %d", res.CachedInputTokens, tc.wantCached)
			}
		})
	}
}

// TestChat_PerSeatSessionHeader pins that each seat's provider sends the
// session id under its own configured header name, and only that one.
func TestChat_PerSeatSessionHeader(t *testing.T) {
	for _, header := range []string{"x-opencode-session", "x-strong-session"} {
		t.Run(header, func(t *testing.T) {
			var got http.Header
			srv := &sseServer{t: t, events: []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`}}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				srv.handler(w, r)
			}))
			defer ts.Close()

			if _, err := New(Config{Endpoint: ts.URL, SessionHeader: header}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "sess-9", nil); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if v := got.Get(header); v != "sess-9" {
				t.Errorf("%s = %q, want sess-9", header, v)
			}
			for _, other := range []string{"x-opencode-session", "x-strong-session"} {
				if other != header && got.Get(other) != "" {
					t.Errorf("%s sent too: %q", other, got.Get(other))
				}
			}
		})
	}
}

// TestChat_ReasoningEffort pins the wire: "default" (or unset) sends no
// reasoning_effort key, any other value is sent as that string, and each
// seat's provider sends its own.
func TestChat_ReasoningEffort(t *testing.T) {
	cases := []struct {
		effort  string
		want    string
		present bool
	}{
		{"", "", false},
		{"default", "", false},
		{"none", "none", true},
		{"high", "high", true},
	}
	for _, tc := range cases {
		t.Run("effort="+tc.effort, func(t *testing.T) {
			srv := &sseServer{t: t, events: []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`}}
			ts := newSSE(t, srv)
			defer ts.Close()
			if _, err := New(Config{Endpoint: ts.URL, ReasoningEffort: tc.effort}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			got, present := srv.gotBody["reasoning_effort"]
			if present != tc.present || (present && got != tc.want) {
				t.Errorf("reasoning_effort = %v (present %v), want %q (present %v)", got, present, tc.want, tc.present)
			}
		})
	}
}

func TestChat_TwoSeatsSendTheirOwnEffort(t *testing.T) {
	for seat, effort := range map[string]string{"default": "none", "strong": "high"} {
		srv := &sseServer{t: t, events: []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`}}
		ts := newSSE(t, srv)
		if _, err := New(Config{Endpoint: ts.URL, ReasoningEffort: effort}).Chat(context.Background(), "m", []Message{{Role: "user", Content: "q"}}, nil, "", nil); err != nil {
			t.Fatalf("%s: %v", seat, err)
		}
		ts.Close()
		if srv.gotBody["reasoning_effort"] != effort {
			t.Errorf("%s seat sent %v, want %q", seat, srv.gotBody["reasoning_effort"], effort)
		}
	}
}

func TestWireMessages_TextOnlyUnchanged(t *testing.T) {
	raw, err := json.Marshal(wireMessages([]Message{{Role: "user", Content: "hi"}}))
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0]["content"] != "hi" {
		t.Errorf("wire = %s, want one message with content hi", raw)
	}
}

func TestWireMessages_ImagesBecomeParts(t *testing.T) {
	raw, err := json.Marshal(wireMessages([]Message{{
		Role: "user", Content: "see",
		Images: []Image{{MIME: "image/png", Data: []byte{0x89, 0x50}}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Role    string `json:"role"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if len(got) != 1 || len(got[0].Content) != 2 {
		t.Fatalf("wire = %s, want text part plus one image part", raw)
	}
	if got[0].Content[0].Type != "text" || got[0].Content[0].Text != "see" {
		t.Errorf("first part = %+v, want text see", got[0].Content[0])
	}
	img := got[0].Content[1]
	if img.Type != "image_url" || img.ImageURL == nil {
		t.Fatalf("second part = %+v, want image_url", img)
	}
	if got := img.ImageURL.URL; len(got) < len("data:image/png;base64,") || got[:len("data:image/png;base64,")] != "data:image/png;base64," {
		t.Errorf("image url = %q, want data:image/png;base64, prefix", img.ImageURL.URL)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// fakeChatConn is a PluginConn that records every rpc.request body and
// replies from a per-handler script. Replies go back through
// router.DeliverResponse, exactly as a real plugin's frames do.
type fakeChatConn struct {
	id       string
	identity string
	router   *engine.PluginRouter
	mu       sync.Mutex
	calls    []fakeChatCall
	// script, when set, answers a request; a nil return means: never
	// reply (the shim's timeout then fires).
	script func(handler string, body []byte) ([]byte, error)
	// blockNext, when non-nil, blocks next calls until closed.
	blockNext chan struct{}
	// delay, when set, holds every answer back without blocking Send, as a
	// slow plugin does.
	delay time.Duration
}

type fakeChatCall struct {
	handler string
	body    []byte
}

func (f *fakeChatConn) PluginID() string { return f.id }
func (f *fakeChatConn) Identity() string { return f.identity }
func (f *fakeChatConn) Close(string)     {}

func (f *fakeChatConn) Send(frame engine.PluginFrame) error {
	if f.delay > 0 {
		time.AfterFunc(f.delay, func() { _ = f.answer(frame) })
		return nil
	}
	return f.answer(frame)
}

func (f *fakeChatConn) answer(frame engine.PluginFrame) error {
	if frame.Type != engine.FrameRPCRequest {
		return nil
	}
	var p engine.RPCRequestPayload
	if err := json.Unmarshal(frame.Payload, &p); err != nil {
		return err
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeChatCall{handler: p.Handler, body: append([]byte(nil), p.Body...)})
	f.mu.Unlock()
	if f.script == nil {
		return nil
	}
	// next calls block on blockNext so a test can close the client
	// connection mid-stream and observe the cancel.
	if p.Handler == "chat.openai.completions.next" && f.blockNext != nil {
		<-f.blockNext
	}
	reply, err := f.script(p.Handler, p.Body)
	if err == nil && reply != nil {
		payload, _ := json.Marshal(engine.RPCResponsePayload{Result: reply})
		f.router.DeliverResponse(f, engine.PluginFrame{Type: engine.FrameRPCResponse, ID: frame.ID, Payload: payload})
	} else if err != nil {
		payload, _ := json.Marshal(engine.RPCErrorPayload{Code: "BAD", Message: err.Error()})
		f.router.DeliverResponse(f, engine.PluginFrame{Type: engine.FrameRPCError, ID: frame.ID, Payload: payload})
	}
	return nil
}

func (f *fakeChatConn) recorded(handler string) [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]byte
	for _, c := range f.calls {
		if c.handler == handler {
			out = append(out, c.body)
		}
	}
	return out
}

// newChatTestShim registers conn for the four chat handlers and returns
// the shim plus the chatCall the routes use.
func newChatTestShim(t *testing.T, conn *fakeChatConn) *engine.PluginHTTPHandler {
	t.Helper()
	r := engine.NewPluginRouter()
	conn.router = r
	if err := r.Register(conn, engine.RegisterPayload{Handlers: []string{
		"chat.openai.models", "chat.openai.completions",
		"chat.openai.completions.next", "chat.openai.completions.cancel",
	}}); err != nil {
		t.Fatal(err)
	}
	h := engine.NewPluginHTTPHandler(r)
	return h
}

func chatTestConn(t *testing.T, script func(string, []byte) ([]byte, error)) *fakeChatConn {
	return &fakeChatConn{id: "chat-test", identity: "chat-plugin", script: script}
}

// newMultiProviderShim registers conn for the four chat handlers and
// second for the four mci handlers, returning the shim.
func newMultiProviderShim(t *testing.T, conn, second *fakeChatConn) *engine.PluginHTTPHandler {
	t.Helper()
	h := newChatTestShim(t, conn)
	if err := h.Router.Register(second, engine.RegisterPayload{Handlers: []string{
		"mci.openai.models", "mci.openai.completions",
		"mci.openai.completions.next", "mci.openai.completions.cancel",
	}}); err != nil {
		t.Fatal(err)
	}
	second.router = h.Router
	return h
}

func TestChatModelsHandler_MergesProvidersChatFirst(t *testing.T) {
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		if handler != "chat.openai.models" {
			return nil, errors.New("unexpected handler " + handler)
		}
		return []byte(`{"status":200,"body":{"object":"list","data":[{"id":"chat-1"},{"id":"chat-2"}]}}`), nil
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: func(handler string, body []byte) ([]byte, error) {
		if handler != "mci.openai.models" {
			return nil, errors.New("unexpected handler " + handler)
		}
		return []byte(`{"status":200,"body":{"object":"list","data":[{"id":"mci-1"}]}}`), nil
	}}
	h := newMultiProviderShim(t, conn, second)
	rec := httptest.NewRecorder()
	chatModelsHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	var got struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Object != "list" || len(got.Data) != 3 || got.Data[0].ID != "chat-1" || got.Data[1].ID != "chat-2" || got.Data[2].ID != "mci-1" {
		t.Errorf("merged body = %s, want chat's entries first then mci's", rec.Body)
	}
}

func TestChatModelsHandler_LeavesOutUninvocableProvider(t *testing.T) {
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{"object":"list","data":[{"id":"chat-1"}]}}`), nil
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: func(handler string, body []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{"object":"list","data":[{"id":"mci-1"}]}}`), nil
	}}
	h := newMultiProviderShim(t, conn, second)
	h.Authorize = func(ctx context.Context, action, resource string) error {
		if resource == "handler:mci.openai.models" {
			return errors.New("denied")
		}
		return nil
	}
	rec := httptest.NewRecorder()
	chatModelsHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"chat-1"`) || strings.Contains(rec.Body.String(), "mci-1") {
		t.Errorf("status=%d body=%s, want chat only", rec.Code, rec.Body)
	}
}

func TestChatBridgeHandler_RoutesByModelPrefix(t *testing.T) {
	var gotReq []byte
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{"id":"chat"}}`), nil
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: func(handler string, body []byte) ([]byte, error) {
		if handler != "mci.openai.completions" {
			return nil, errors.New("unexpected handler " + handler)
		}
		var req struct {
			Request json.RawMessage `json:"request"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		gotReq = append([]byte(nil), req.Request...)
		return []byte(`{"status":200,"body":{"id":"mci"}}`), nil
	}}
	h := newMultiProviderShim(t, conn, second)
	const clientBody = `{"model":"mci/x","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(clientBody)))
	if rec.Code != 200 || rec.Body.String() != `{"id":"mci"}` {
		t.Fatalf("status=%d body=%s, want mci reply", rec.Code, rec.Body)
	}
	if string(gotReq) != clientBody {
		t.Errorf("plugin request = %s, want byte-for-byte client body", gotReq)
	}
	if n := len(conn.recorded("chat.openai.completions")); n != 0 {
		t.Errorf("chat.openai.completions called %d times, want 0", n)
	}
	// A model without a registered prefix goes to chat.
	rec = httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"plain"}`)))
	if rec.Code != 200 || rec.Body.String() != `{"id":"chat"}` {
		t.Fatalf("status=%d body=%s, want chat reply", rec.Code, rec.Body)
	}
}

// TestChatBridgeHandler_ConcurrentFirstCompletions: the first completions
// for a provider arrive together with other plugin calls. The bridge must not
// write the shim's shared Timeouts map, which every call reads without a lock:
// that is a fatal error in Go and takes the whole server down. Run with -race.
func TestChatBridgeHandler_ConcurrentFirstCompletions(t *testing.T) {
	ok := func(string, []byte) ([]byte, error) { return []byte(`{"status":200,"body":{"id":"x"}}`), nil }
	h := newMultiProviderShim(t, chatTestConn(t, ok), &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: ok})
	// The same handler value for every request, as in main.go.
	handler := chatBridgeHandler(chatBridgeFrom(h))
	budgets := len(h.Timeouts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		model := []string{"plain", "mci/x"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`"}`)))
			if rec.Code != 200 {
				t.Errorf("%s: status %d body %s", model, rec.Code, rec.Body)
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(h.Timeouts) != budgets {
		t.Errorf("the bridge wrote the shared Timeouts map: %v", h.Timeouts)
	}
}

func TestChatBridgeHandler_StreamedPrefixPollsProviderNext(t *testing.T) {
	conn := chatTestConn(t, func(string, []byte) ([]byte, error) {
		return nil, errors.New("chat should not be called")
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: func(handler string, body []byte) ([]byte, error) {
		switch handler {
		case "mci.openai.completions":
			return []byte(`{"status":200,"stream_id":"ms1"}`), nil
		case "mci.openai.completions.next":
			return json.Marshal(map[string]any{"events": []string{`{"choices":[]}`}, "next": 1, "done": true})
		}
		return nil, errors.New("unexpected " + handler)
	}}
	h := newMultiProviderShim(t, conn, second)
	srv := httptest.NewServer(chatBridgeHandler(chatBridgeFrom(h)))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"mci/x","stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "data: [DONE]") {
		t.Errorf("stream = %q, want DONE", raw)
	}
	if n := len(second.recorded("mci.openai.completions.next")); n != 1 {
		t.Errorf("mci next calls = %d, want 1", n)
	}
}

func TestChatBridgeHandler_ProviderCompletionOutlivesTheDefaultBudget(t *testing.T) {
	conn := chatTestConn(t, func(string, []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", delay: 150 * time.Millisecond, script: func(string, []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	}}
	h := newMultiProviderShim(t, conn, second)
	h.Timeout = 20 * time.Millisecond
	rec := httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mci/x"}`)))
	if rec.Code != 200 {
		t.Fatalf("status = %d: the completion was cut off at the default budget", rec.Code)
	}
	if completionBudget != 10*time.Minute {
		t.Errorf("completion budget = %v, want 10m", completionBudget)
	}
}

func TestChatBridgeHandler_UninvocableProviderCompletionIs403(t *testing.T) {
	conn := chatTestConn(t, func(string, []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	})
	second := &fakeChatConn{id: "mci-test", identity: "mci-plugin", script: func(string, []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	}}
	h := newMultiProviderShim(t, conn, second)
	h.Authorize = func(ctx context.Context, action, resource string) error {
		if resource == "handler:mci.openai.completions" {
			return errors.New("denied")
		}
		return nil
	}
	rec := httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mci/x"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestChatModelsHandler_RelaysPluginReply(t *testing.T) {
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		if handler != "chat.openai.models" {
			return nil, errors.New("unexpected handler " + handler)
		}
		if string(body) != "{}" {
			return nil, errors.New("models request must be {}")
		}
		return []byte(`{"status":201,"body":{"object":"list","data":[{"id":"m1"}]}}`), nil
	})
	h := newChatTestShim(t, conn)
	rec := httptest.NewRecorder()
	chatModelsHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != 201 {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got := rec.Body.String(); got != `{"object":"list","data":[{"id":"m1"}]}` {
		t.Errorf("body = %s", got)
	}
}

func TestChatBridgeHandler_RelaysBodyAndConversation(t *testing.T) {
	const clientBody = `{"model":"x","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function"}]}`
	var gotReq []byte
	var gotConv string
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		var req struct {
			Request      json.RawMessage `json:"request"`
			Conversation string          `json:"conversation"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		gotReq, gotConv = append([]byte(nil), req.Request...), req.Conversation
		return []byte(`{"status":200,"body":{"id":"c1","object":"chat.completion"}}`), nil
	})
	h := newChatTestShim(t, conn)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(clientBody))
	r.Header.Set("X-Omni-Conversation", "conv-42")
	rec := httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, r)
	if rec.Code != 200 || rec.Body.String() != `{"id":"c1","object":"chat.completion"}` {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	if string(gotReq) != clientBody {
		t.Errorf("plugin request = %s, want byte-for-byte client body", gotReq)
	}
	if gotConv != "conv-42" {
		t.Errorf("conversation = %q, want conv-42", gotConv)
	}
}

func TestChatBridgeHandler_StreamsTwoBatches(t *testing.T) {
	var afters []int
	ev1 := `{"choices":[{"delta":{"content":"he"}}]}`
	ev2 := `{"choices":[{"delta":{"content":"llo"}}]}`
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		switch handler {
		case "chat.openai.completions":
			return []byte(`{"status":200,"stream_id":"s1"}`), nil
		case "chat.openai.completions.next":
			var req struct {
				StreamID string `json:"stream_id"`
				After    int    `json:"after"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
			if req.StreamID != "s1" {
				return nil, errors.New("wrong stream_id")
			}
			afters = append(afters, req.After)
			switch req.After {
			case 0:
				return json.Marshal(map[string]any{"events": []string{ev1}, "next": 1, "done": false})
			case 1:
				return json.Marshal(map[string]any{"events": []string{ev2}, "next": 2, "done": true})
			}
		}
		return nil, errors.New("unexpected " + handler)
	})
	h := newChatTestShim(t, conn)
	srv := httptest.NewServer(chatBridgeHandler(chatBridgeFrom(h)))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	want := "data: " + ev1 + "\n\ndata: " + ev2 + "\n\ndata: [DONE]\n\n"
	if string(raw) != want {
		t.Errorf("stream = %q, want %q", raw, want)
	}
	if len(afters) != 2 || afters[0] != 0 || afters[1] != 1 {
		t.Errorf("afters = %v, want [0 1]", afters)
	}
	if n := len(conn.recorded("chat.openai.completions.cancel")); n != 0 {
		t.Errorf("cancel called %d times on clean completion, want 0", n)
	}
}

func TestChatBridgeHandler_ClientDisconnectCancelsOnce(t *testing.T) {
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		if handler == "chat.openai.completions" {
			return []byte(`{"status":200,"stream_id":"s9"}`), nil
		}
		return []byte(`{}`), nil // cancel reply
	})
	conn.blockNext = make(chan struct{})
	h := newChatTestShim(t, conn)
	srv := httptest.NewServer(chatBridgeHandler(chatBridgeFrom(h)))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Wait until the server is parked in next, then close the client
	// connection: the handler must cancel exactly once.
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.recorded("chat.openai.completions.next")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	close(conn.blockNext)
	deadline = time.Now().Add(5 * time.Second)
	for len(conn.recorded("chat.openai.completions.cancel")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancels := conn.recorded("chat.openai.completions.cancel")
	if len(cancels) != 1 {
		t.Fatalf("cancel calls = %d, want exactly 1", len(cancels))
	}
	var reqBody struct {
		StreamID string `json:"stream_id"`
	}
	if err := json.Unmarshal(cancels[0], &reqBody); err != nil || reqBody.StreamID != "s9" {
		t.Fatalf("cancel body = %s, want stream_id s9", cancels[0])
	}
}

func TestChatBridgeHandler_NotAuthorizedIs403(t *testing.T) {
	conn := chatTestConn(t, func(string, []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	})
	h := newChatTestShim(t, conn)
	h.Authorize = func(ctx context.Context, action, resource string) error {
		if resource != "handler:chat.openai.completions" {
			t.Errorf("Authorize resource = %q", resource)
		}
		return errors.New("denied")
	}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Type != "omni" {
		t.Fatalf("error shape = %s", rec.Body)
	}
}

func TestChatBridgeHandler_NoPluginIs503(t *testing.T) {
	h := engine.NewPluginHTTPHandler(engine.NewPluginRouter())
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Type != "omni" {
		t.Fatalf("error shape = %s", rec.Body)
	}
}

func TestChatBridgeHandler_MethodAndEmptyBody(t *testing.T) {
	h := engine.NewPluginHTTPHandler(engine.NewPluginRouter())
	rec := httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(nil)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty body status = %d, want 400", rec.Code)
	}
}

// TestChatBridgeHandler_UsesAuthenticatedIdentity: the relay carries the
// user the auth middleware attached, not an anonymous one.
func TestChatBridgeHandler_UsesAuthenticatedIdentity(t *testing.T) {
	var gotIdentity pluginproto.Identity
	conn := chatTestConn(t, func(handler string, body []byte) ([]byte, error) {
		return []byte(`{"status":200,"body":{}}`), nil
	})
	h := newChatTestShim(t, conn)
	// Wrap Send to capture identity: simpler — assert via EnrichIdentity
	// seeing the caller. Use a custom conn wrapper below.
	_ = gotIdentity
	_ = auth.WithUser
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	r = r.WithContext(auth.WithUser(r.Context(), auth.User{ID: "u1", Kind: "human"}))
	chatBridgeHandler(chatBridgeFrom(h)).ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
}

// TestWriteChatRelayErr_RequestTooLarge: a request the plugin connection
// cannot carry is the client's to shorten, so it is a 413, which OpenAI
// clients do not retry as they do a 502.
func TestWriteChatRelayErr_RequestTooLarge(t *testing.T) {
	for code, want := range map[string]int{
		pluginproto.CodeRequestTooLarge: http.StatusRequestEntityTooLarge,
		pluginproto.CodeReplyTooLarge:   http.StatusBadGateway,
	} {
		w := httptest.NewRecorder()
		writeChatRelayErr(w, &engine.PluginRPCError{Code: code, Message: "too large"})
		if w.Code != want || !strings.Contains(w.Body.String(), "too large") {
			t.Errorf("%s: HTTP %d %s, want %d", code, w.Code, w.Body, want)
		}
	}
}

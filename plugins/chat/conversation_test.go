package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// convUpstream is an SSE upstream for saved-conversation tests: it
// records the request body and streams scripted payloads.
type convUpstream struct {
	mu       sync.Mutex
	lastBody []byte
	hits     int
	script   []string // SSE data payloads
	// release blocks the handler after the first payload until closed.
	release chan struct{}
	started chan struct{}
	gap     time.Duration // pause before the first payload
	status  int           // non-zero: answer this HTTP status and no stream
	busy    int           // answer 429 this many times first
}

func (u *convUpstream) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := readAllBody(r)
	if r.URL.Path == "/chat/completions" {
		u.mu.Lock()
		u.hits++
		busy := u.hits <= u.busy
		u.lastBody = body
		u.mu.Unlock()
		if busy {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	} else {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model"}]}`))
		return
	}
	if u.status != 0 {
		w.WriteHeader(u.status)
		fmt.Fprint(w, "boom")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	fl := w.(http.Flusher)
	if u.gap > 0 {
		time.Sleep(u.gap)
	}
	for i, p := range u.script {
		fmt.Fprintf(w, "data: %s\n\n", p)
		fl.Flush()
		if i == 0 && u.started != nil {
			u.started <- struct{}{}
			if u.release != nil {
				<-u.release
			}
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	fl.Flush()
}

func readAllBody(r *http.Request) ([]byte, error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, nil
		}
	}
}

func newConvServer(t *testing.T, up *convUpstream, cfg Config) (*server, *fakeTickets, *httptest.Server) {
	t.Helper()
	srvUp := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(srvUp.Close)
	cfg.Default.Endpoint = srvUp.URL
	cfg.Default.Model = "m1"
	if cfg.TurnTimeoutSecs == 0 {
		cfg.TurnTimeoutSecs = 10
	}
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background(), tickets: ft}
	return srv, ft, srvUp
}

// convStore exposes the request-row store newConvServer built.
func convStore(srv *server) *fakeStore {
	return srv.store.(*fakeStore)
}

func convCtx() context.Context {
	return plugin.WithCallerToken(openAICtx("u-1"), "caller-tok")
}

func convRequest(t *testing.T, msgs []map[string]any, stream bool) []byte {
	t.Helper()
	req := map[string]any{"model": "m1", "messages": msgs, "stream": stream}
	body, _ := json.Marshal(map[string]any{"request": req, "conversation": "tk-1"})
	return body
}

func statusOf(t *testing.T, raw []byte) (int, string) {
	t.Helper()
	var env struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(env.Body, &b)
	return env.Status, b.Error.Code
}

func waitTurnDone(t *testing.T, ft *fakeTickets, ticketID string, wantStatus string) {
	t.Helper()
	waitCond(t, "turn "+wantStatus, func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.TicketID == ticketID && tr.Role == "assistant" && tr.Status == wantStatus {
				return true
			}
		}
		return false
	})
}

func TestConvFirstRequestSaves(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"Hello"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"content":" there"},"finish_reason":null}],"usage":{"prompt_tokens":1000000,"completion_tokens":500000,"prompt_tokens_details":{"cached_tokens":200000}}}`,
	}}
	cfg := Config{Default: Seat{InputPricePerMillion: 2, OutputPricePerMillion: 4}, TurnTimeoutSecs: 10}
	srv, ft, _ := newConvServer(t, up, cfg)
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	comments := ft.commentsSnapshot()
	if len(comments) != 2 {
		t.Fatalf("comments = %d, want 2: %+v", len(comments), comments)
	}
	if comments[0].AuthorID != "u-1" || comments[0].Body != "hi" {
		t.Errorf("person comment = %+v", comments[0])
	}
	turns := ft.turnsSnapshot()
	if len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "assistant" || turns[1].Status != "done" {
		t.Fatalf("turns = %+v", turns)
	}
	if turns[1].Model != "m1" || turns[1].InputTokens != 1000000 || turns[1].OutputTokens != 500000 {
		t.Errorf("assistant turn = %+v", turns[1])
	}
	// (1_000_000-200_000)*2 + 200_000*2 + 500_000*4 = 4_000_000 / 1e6
	// = $4.00 => 400 cents.
	if turns[1].CostCents != 400 {
		t.Errorf("cost = %d, want 400", turns[1].CostCents)
	}
	if comments[1].Body != "Hello there" {
		t.Errorf("reply body = %q", comments[1].Body)
	}
	if got := ft.movesSnapshot(); len(got) != 2 || got[0] != "tk-1:idle->running" || got[1] != "tk-1:running->idle" {
		t.Errorf("moves = %v", got)
	}
	// The reply turn names the request row the completion recorded.
	rows := requestRows(convStore(srv))
	if turns[1].RequestID == "" || rows[turns[1].RequestID].UserID != "u-1" {
		t.Errorf("assistant turn request_id = %q, rows = %+v", turns[1].RequestID, rows)
	}
}

func TestConvSecondServerTurnStoresEmptyTier(t *testing.T) {
	dUp := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"d"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	sUp := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"s"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, dUp, Config{TurnTimeoutSecs: 10})
	// The second server's upstream replaces the default's handler for
	// /models and /chat/completions via its own server.
	sSrv := httptest.NewServer(http.HandlerFunc(sUp.handler))
	t.Cleanup(sSrv.Close)
	srv.cfg.Strong = Seat{Endpoint: sSrv.URL, Model: "s-model"}
	// The second server's /models answers with the m1 entry only, so
	// use its configured model: routeModel reaches it by exact id.
	srv.cfg.Models = "s-model"
	// First turn: the default server's model.
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("default status %d: %s", status, raw)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	// Second turn: the second server's configured model (listed only
	// by the second server's endpoint).
	body, _ := json.Marshal(map[string]any{
		"request": map[string]any{
			"model":    "s-model",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}, map[string]any{"role": "assistant", "content": "d"}, map[string]any{"role": "user", "content": "again"}},
			"stream":   false,
		},
		"conversation": "tk-1",
	})
	raw, err = srv.openAICompletions(convCtx(), body)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("second status %d: %s", status, raw)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	var assistants []fakeTurn
	for _, tr := range ft.turnsSnapshot() {
		if tr.Role == "assistant" {
			assistants = append(assistants, tr)
		}
	}
	if len(assistants) != 2 {
		t.Fatalf("assistant turns = %+v", assistants)
	}
	if assistants[0].Model != "m1" || assistants[0].Tier != "" {
		t.Errorf("default turn = %+v, want model m1 tier empty", assistants[0])
	}
	if assistants[1].Model != "s-model" || assistants[1].Tier != "" {
		t.Errorf("second-server turn = %+v, want model s-model tier empty", assistants[1])
	}
}

func TestConvSecondRequestSavesOnlyNew(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"first"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	before := len(ft.commentsSnapshot())
	// Second exchange: replay [user, assistant] plus a new user.
	up.mu.Lock()
	up.script = []string{`{"choices":[{"delta":{"content":"second"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}
	up.mu.Unlock()
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
		{"role": "assistant", "content": "first"},
		{"role": "user", "content": "two"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	waitCond(t, "second reply done", func() bool { return len(ft.turnsSnapshot()) == 4 })
	if got := len(ft.commentsSnapshot()); got != before+2 {
		t.Fatalf("comments = %d, want %d (one new person + one reply)", got, before+2)
	}
	comments := ft.commentsSnapshot()
	if comments[len(comments)-2].Body != "two" || comments[len(comments)-2].AuthorID != "u-1" {
		t.Errorf("new person comment = %+v", comments[len(comments)-2])
	}
}

func TestConvMismatchAndBusy(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"r"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	// Role order differs: saved [user, assistant], request starts assistant.
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "assistant", "content": "x"},
		{"role": "user", "content": "y"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 409 || code != "conversation_mismatch" {
		t.Fatalf("got %d %s, want 409 conversation_mismatch: %s", status, code, raw)
	}
	if got := len(ft.commentsSnapshot()); got != 2 {
		t.Fatalf("wrote on mismatch: %d comments", got)
	}
	// Busy: a streaming turn on the ticket.
	ft.seedStreamingTurn("tk-1", "draft")
	raw, _ = srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
		{"role": "assistant", "content": "r"},
		{"role": "user", "content": "two"},
	}, false))
	if status, code := statusOf(t, raw); status != 409 || code != "conversation_busy" {
		t.Fatalf("got %d %s, want 409 conversation_busy: %s", status, code, raw)
	}
}

func TestConvNotFoundNoUpstream(t *testing.T) {
	up := &convUpstream{script: []string{`{"choices":[{"delta":{"content":"x"}}]}`}}
	srv, _, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	body, _ := json.Marshal(map[string]any{
		"request":      map[string]any{"model": "m1", "messages": []map[string]any{{"role": "user", "content": "hi"}}},
		"conversation": "tk-gone",
	})
	raw, err := srv.openAICompletions(convCtx(), body)
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 404 || code != "conversation_not_found" {
		t.Fatalf("got %d %s, want 404 conversation_not_found: %s", status, code, raw)
	}
	if up.hits != 0 {
		t.Fatalf("upstream hits = %d, want 0", up.hits)
	}
}

func TestConvToolResultSaved(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"done"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	// Seed a prior exchange: user + assistant with a tool call, then the
	// tool result as a new message.
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "run it"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{
			{"id": "call-1", "type": "function", "function": map[string]any{"name": "search", "arguments": "{}"}},
		}},
		{"role": "tool", "tool_call_id": "call-1", "content": "result text"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	// Saved roles are empty, so [user, assistant, tool] all arrive as new;
	// the assistant is refused. So instead: first save user only, then send
	// the assistant+tool pair via a second request is also refused. The
	// tool-message path is exercised by saving user first, then a request
	// whose matched part is [user, assistant] and new part is [tool].
	if status, _ := statusOf(t, raw); status != 409 {
		// Expected: new assistant refused. Verify nothing saved.
		if len(ft.commentsSnapshot()) != 0 {
			t.Fatalf("saved on refused assistant: %+v", ft.commentsSnapshot())
		}
	}
	// Save the first exchange properly.
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "run it"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	// Now the reply row exists; a request replaying it with a tool call
	// and its tool message: matched [user, assistant], new [tool] only if
	// the assistant message carries the call. Use the reply as assistant.
	raw, err = srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "run it"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{
			{"id": "call-1", "type": "function", "function": map[string]any{"name": "search", "arguments": "{}"}},
		}},
		{"role": "tool", "tool_call_id": "call-1", "content": "result text"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 200 {
		t.Fatalf("got %d %s, want 200: %s", status, code, raw)
	}
	waitCond(t, "tool row saved", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "tool" {
				return true
			}
		}
		return false
	})
	var toolRow *fakeTurn
	for i := range ft.turnsSnapshot() {
		if ft.turnsSnapshot()[i].Role == "tool" {
			toolRow = &ft.turnsSnapshot()[i]
		}
	}
	if toolRow == nil || toolRow.ToolCallID != "call-1" || toolRow.ToolName != "search" || toolRow.ToolOutcome != "ok" || toolRow.ToolOutput != "result text" {
		t.Fatalf("tool row = %+v", toolRow)
	}
}

func TestConvOmniFileImage(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"seen"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	cfg := Config{TurnTimeoutSecs: 10, VisionModels: []string{"m1"}}
	srv, ft, _ := newConvServer(t, up, cfg)
	srv.images = &fakeImages{data: map[string][]byte{"f1": []byte("png-bytes")}}
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": []map[string]any{
			{"type": "text", "text": "look"},
			{"type": "image_url", "image_url": map[string]any{"url": "omni-file:f1"}},
		}},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("status: %s", raw)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	atts := ft.attsSnapshot()
	if len(atts) != 1 || atts[0].FileID != "f1" || atts[0].Kind != "screenshot" {
		t.Fatalf("attachments = %+v", atts)
	}
	if !strings.Contains(string(up.lastBody), "data:") {
		t.Errorf("upstream body has no data: URI: %s", up.lastBody)
	}
	// Nine images: the ninth yields the note.
	up.mu.Lock()
	up.script = []string{`{"choices":[{"delta":{"content":"ok"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}
	up.mu.Unlock()
	var parts []map[string]any
	for i := 0; i < 9; i++ {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "omni-file:f1"}})
	}
	raw, err = srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "look"},
		{"role": "assistant", "content": "seen"},
		{"role": "user", "content": parts},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("status: %s", raw)
	}
	waitCond(t, "second reply done", func() bool { return len(ft.turnsSnapshot()) == 4 })
	if !strings.Contains(string(up.lastBody), "more than 8 images") {
		t.Errorf("ninth image note missing in upstream body: %s", up.lastBody)
	}
	// The first question's picture goes with it, though this request left it out.
	if n := strings.Count(string(up.lastBody), ";base64,"); n != 9 {
		t.Errorf("%d pictures sent, want the first question's and eight of nine", n)
	}
}

func TestConvNoConversationWritesNothing(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	body, _ := json.Marshal(map[string]any{
		"request": map[string]any{"model": "m1", "messages": []map[string]any{{"role": "user", "content": "hi"}}},
	})
	raw, err := srv.openAICompletions(convCtx(), body)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := statusOf(t, raw); status != 200 {
		t.Fatalf("status: %s", raw)
	}
	if len(ft.commentsSnapshot()) != 0 || len(ft.turnsSnapshot()) != 0 || len(ft.attsSnapshot()) != 0 {
		t.Fatalf("wrote rows without conversation: %+v %+v", ft.commentsSnapshot(), ft.turnsSnapshot())
	}
}

func TestConvCancelDoesNotStopSavedTurn(t *testing.T) {
	up := &convUpstream{
		script:  []string{`{"choices":[{"delta":{"content":"part"},"finish_reason":null}]}`},
		release: make(chan struct{}),
		started: make(chan struct{}, 1),
		gap:     350 * time.Millisecond,
	}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, true))
	if err != nil {
		t.Fatal(err)
	}
	var start struct {
		StreamID string `json:"stream_id"`
	}
	_ = json.Unmarshal(raw, &start)
	if start.StreamID == "" {
		t.Fatalf("no stream_id: %s", raw)
	}
	<-up.started
	cancelBody, _ := json.Marshal(map[string]any{"stream_id": start.StreamID})
	if _, err := srv.openAICompletionsCancel(convCtx(), cancelBody); err != nil {
		t.Fatal(err)
	}
	// The upstream is still blocked; the saved turn must not be stopped.
	close(up.release)
	waitTurnDone(t, ft, "tk-1", "done")
}

func TestConvStopStopsSavedTurn(t *testing.T) {
	up := &convUpstream{
		script:  []string{`{"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`},
		release: make(chan struct{}),
		started: make(chan struct{}, 1),
		gap:     350 * time.Millisecond,
	}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, true)); err != nil {
		t.Fatal(err)
	}
	<-up.started
	// Wait for the draft to land on the turn row.
	waitCond(t, "draft written", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.DraftBody == "partial" {
				return true
			}
		}
		return false
	})
	if _, err := srv.conversationStop(convCtx(), []byte(`{"ticket_id":"tk-1"}`)); err != nil {
		t.Fatal(err)
	}
	close(up.release)
	waitCond(t, "row stopped", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.Status == "stopped" {
				return true
			}
		}
		return false
	})
	for _, c := range ft.commentsSnapshot() {
		if c.AuthorID == ft.pluginUser && c.Body != "partial" {
			t.Errorf("reply body = %q, want draft", c.Body)
		}
	}
	// No turn running: {} again.
	if out, err := srv.conversationStop(convCtx(), []byte(`{"ticket_id":"tk-1"}`)); err != nil || string(out) != "{}" {
		t.Fatalf("second stop: %s err=%v", out, err)
	}
}

func TestConvStoppedWithTextCounts(t *testing.T) {
	up := &convUpstream{
		script:  []string{`{"choices":[{"delta":{"content":"half"},"finish_reason":null}]}`},
		release: make(chan struct{}),
		started: make(chan struct{}, 1),
		gap:     350 * time.Millisecond,
	}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, true))
	if err != nil {
		t.Fatal(err)
	}
	<-up.started
	waitCond(t, "draft", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.DraftBody == "half" {
				return true
			}
		}
		return false
	})
	if _, err := srv.conversationStop(convCtx(), []byte(`{"ticket_id":"tk-1"}`)); err != nil {
		t.Fatal(err)
	}
	close(up.release)
	waitCond(t, "stopped", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.Status == "stopped" {
				return true
			}
		}
		return false
	})
	up.mu.Lock()
	up.script = []string{`{"choices":[{"delta":{"content":"next"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}
	up.mu.Unlock()
	before := len(ft.commentsSnapshot())
	raw, err = srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "half"},
		{"role": "user", "content": "again"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 200 {
		t.Fatalf("got %d %s, want 200: %s", status, code, raw)
	}
	waitCond(t, "second done", func() bool { return len(ft.commentsSnapshot()) == before+2 })
	if c := ft.commentsSnapshot()[before]; c.Body != "again" || c.AuthorID != "u-1" {
		t.Errorf("only new user saved = %+v", c)
	}
}

func TestConvStoppedEmptySkipped(t *testing.T) {
	up := &convUpstream{
		script:  []string{`{"choices":[{"delta":{"content":"x"},"finish_reason":null}]}`},
		release: make(chan struct{}),
		started: make(chan struct{}, 1),
		gap:     350 * time.Millisecond,
	}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, true))
	if err != nil {
		t.Fatal(err)
	}
	<-up.started
	// Stop before any draft lands (the first chunk has not been flushed
	// to the row yet — stop immediately).
	if _, err := srv.conversationStop(convCtx(), []byte(`{"ticket_id":"tk-1"}`)); err != nil {
		t.Fatal(err)
	}
	close(up.release)
	waitCond(t, "stopped empty", func() bool {
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.Status == "stopped" {
				return true
			}
		}
		return false
	})
	// The stopped row's body must be empty for the skip to apply; if a
	// draft landed, this test's premise fails loudly.
	{
		comments := ft.commentsSnapshot()
		found := false
		for _, tr := range ft.turnsSnapshot() {
			if tr.Role == "assistant" && tr.Status == "stopped" {
				found = true
				for _, c := range comments {
					if c.ID == tr.CommentID && strings.TrimSpace(c.Body) != "" {
						t.Fatalf("stopped row body = %q, want empty", c.Body)
					}
				}
			}
		}
		if !found {
			t.Fatal("no stopped assistant row")
		}
	}
	up.mu.Lock()
	up.script = []string{`{"choices":[{"delta":{"content":"next"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}
	up.mu.Unlock()
	before := len(ft.commentsSnapshot())
	raw, err = srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
		{"role": "user", "content": "again"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 200 {
		t.Fatalf("got %d %s, want 200: %s", status, code, raw)
	}
	waitCond(t, "second done", func() bool { return len(ft.commentsSnapshot()) == before+2 })
	if c := ft.commentsSnapshot()[before]; c.Body != "again" || c.AuthorID != "u-1" {
		t.Errorf("only second user saved = %+v", c)
	}
}

func TestConvNewAssistantRefused(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"r"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
		{"role": "assistant", "content": "r"},
		{"role": "assistant", "content": "unsaved reply"},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	if status, code := statusOf(t, raw); status != 409 || code != "conversation_mismatch" {
		t.Fatalf("got %d %s, want 409 conversation_mismatch: %s", status, code, raw)
	}
	if len(ft.commentsSnapshot()) != 2 {
		t.Fatalf("wrote on refusal: %+v", ft.commentsSnapshot())
	}
}

// runNonStreamedWithTimeout calls openAICompletions non-streamed and fails
// if it does not return within the timeout, so a hang fails the test
// instead of the suite.
func runNonStreamedWithTimeout(t *testing.T, srv *server, body []byte) []byte {
	t.Helper()
	done := make(chan []byte, 1)
	go func() {
		raw, _ := srv.openAICompletions(convCtx(), body)
		done <- raw
	}()
	select {
	case raw := <-done:
		return raw
	case <-time.After(5 * time.Second):
		t.Fatal("openAICompletions did not return within 5s")
		return nil
	}
}

func TestConvNonStreamedUpstream500(t *testing.T) {
	up := &convUpstream{status: 500}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	raw := runNonStreamedWithTimeout(t, srv, convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, false))
	if status, code := statusOf(t, raw); status != 502 || code != "upstream_error" {
		t.Fatalf("got %d %s, want 502 upstream_error: %s", status, code, raw)
	}
	waitTurnDone(t, ft, "tk-1", "error")
}

// A saved turn asks a busy server again, streamed or not, with the whole request.
func TestConvBusyUpstreamIsAskedAgain(t *testing.T) {
	for _, stream := range []bool{false, true} {
		up := &convUpstream{busy: 2, script: []string{`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`}}
		srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 60})
		raw := runNonStreamedWithTimeout(t, srv, convRequest(t, []map[string]any{{"role": "user", "content": "hi"}}, stream))
		if status, _ := statusOf(t, raw); !stream && status != 200 {
			t.Errorf("answers %s", raw)
		}
		waitTurnDone(t, ft, "tk-1", "done")
		up.mu.Lock()
		if up.hits != 3 || !strings.Contains(string(up.lastBody), `"hi"`) {
			t.Errorf("stream %v: asked %d times, last with %s", stream, up.hits, up.lastBody)
		}
		up.mu.Unlock()
	}
}

func TestConvNonStreamedUpstreamConnectionFails(t *testing.T) {
	up := &convUpstream{script: []string{`{"choices":[{"delta":{"content":"x"}}]}`}}
	srv, ft, srvUp := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	srvUp.Close() // endpoint now refuses connections
	raw := runNonStreamedWithTimeout(t, srv, convRequest(t, []map[string]any{
		{"role": "user", "content": "hi"},
	}, false))
	if status, code := statusOf(t, raw); status != 502 || code != "upstream_error" {
		t.Fatalf("got %d %s, want 502 upstream_error: %s", status, code, raw)
	}
	waitTurnDone(t, ft, "tk-1", "error")
}

func TestSavedRolesSkipsThinkingAndSystem(t *testing.T) {
	thread := []ThreadItem{
		{Role: "user", Status: "done", Body: "hi"},
		{Role: "thinking", Status: "done", Body: "pondering"},
		{Role: "system", Status: "done", Body: "imported system row"},
		{Role: "assistant", Status: "done", Body: "reply"},
	}
	if got := savedRoles(thread); len(got) != 2 || got[0] != "user" || got[1] != "assistant" {
		t.Fatalf("savedRoles = %v, want [user assistant]", got)
	}
}

// TestConvRestartSweepCoversSavedRows: the existing sweep ends a
// streaming row a saved-conversation turn left behind.
func TestConvRestartSweepCoversSavedRows(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "running")
	c, tr := ft.seedStreamingTurn("tk-1", "draft text")
	srv := &server{store: newFakeStore(), cfg: testConfig(), rootCtx: context.Background(), tickets: ft}
	srv.interruptTicketTurns(context.Background())
	turn := ft.turnByID(tr)
	if turn == nil || turn.Status != "error" || turn.Error != ticketInterruptedByRestart {
		t.Fatalf("swept turn = %+v", turn)
	}
	if got := ft.bodyWritesFor(c); len(got) != 1 || got[0] != "draft text" {
		t.Errorf("body writes = %q", got)
	}
	_ = time.Now()
}

func TestConvRequestRowReusedAndFinishReason(t *testing.T) {
	up := &convUpstream{script: []string{
		`{"choices":[{"delta":{"content":"one"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	}}
	srv, ft, _ := newConvServer(t, up, Config{TurnTimeoutSecs: 10})
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	first := ft.turnsSnapshot()[1]
	if first.FinishReason != "stop" {
		t.Errorf("first finish_reason = %q, want stop", first.FinishReason)
	}
	up.mu.Lock()
	up.script = []string{`{"choices":[{"delta":{"content":"two"},"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}
	up.mu.Unlock()
	if _, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{
		{"role": "user", "content": "one"},
		{"role": "assistant", "content": "one"},
		{"role": "user", "content": "two"},
	}, false)); err != nil {
		t.Fatal(err)
	}
	waitCond(t, "second reply done", func() bool { return len(ft.turnsSnapshot()) == 4 })
	second := ft.turnsSnapshot()[3]
	if second.RequestID == "" || second.RequestID != first.RequestID {
		t.Errorf("request ids = %q, %q, want one shared row", first.RequestID, second.RequestID)
	}
	if len(requestRows(convStore(srv))) != 1 {
		t.Errorf("request rows = %d, want 1", len(requestRows(convStore(srv))))
	}
	if second.FinishReason != "length" {
		t.Errorf("second finish_reason = %q, want length", second.FinishReason)
	}
}

// A saved conversation goes to the model with what the client asked of it: the system text
// behind the configured one, the effort, and whether tools may be called.
func TestConvClientsWishesReachTheModel(t *testing.T) {
	up := &convUpstream{script: []string{`{"choices":[{"delta":{"content":"ok"}}]}`}}
	srv, ft, _ := newConvServer(t, up, Config{SystemPrompt: "configured", Default: Seat{ReasoningEffort: "low"}})
	body, _ := json.Marshal(map[string]any{"conversation": "tk-1", "request": map[string]any{
		"model": "m1", "tool_choice": "none", "reasoning_effort": "high",
		"messages": []map[string]any{{"role": "system", "content": "from the client"}, {"role": "user", "content": "hi"}},
	}})
	if _, err := srv.openAICompletions(convCtx(), body); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	var sent struct {
		ToolChoice string                           `json:"tool_choice"`
		Effort     string                           `json:"reasoning_effort"`
		Messages   []struct{ Role, Content string } `json:"messages"`
	}
	if err := json.Unmarshal(up.lastBody, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.ToolChoice != "none" || sent.Effort != "high" {
		t.Errorf("tool choice %q, effort %q", sent.ToolChoice, sent.Effort)
	}
	if m := sent.Messages; len(m) != 3 || m[0].Content != "configured" || m[1].Role != "system" || m[1].Content != "from the client" || m[2].Role != "user" {
		t.Errorf("messages %+v", m)
	}
	if n := len(ft.commentsSnapshot()); n != 2 {
		t.Errorf("%d comments, want the question and the answer", n)
	}
}

// A saved conversation's tools reach the model server under the OpenAI field names. The
// body is read as maps: decoding into a struct ignores case, and the names' case is what
// a server refuses.
func TestConvToolsReachTheModel(t *testing.T) {
	up := &convUpstream{script: []string{`{"choices":[{"delta":{"content":"ok"}}]}`}}
	srv, ft, _ := newConvServer(t, up, Config{})
	tools := []any{map[string]any{"type": "function", "function": map[string]any{
		"name": "query", "description": "reads rows", "parameters": map[string]any{"type": "object"},
	}}}
	body, _ := json.Marshal(map[string]any{"conversation": "tk-1", "request": map[string]any{
		"model": "m1", "tools": tools, "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}})
	if _, err := srv.openAICompletions(convCtx(), body); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ft, "tk-1", "done")
	var sent map[string]any
	if err := json.Unmarshal(up.lastBody, &sent); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent["tools"], any(tools)) {
		t.Errorf("tools sent = %v, want %v", sent["tools"], tools)
	}
}

// A streamed turn that fails tells why and ends, where its client would else poll on.
func TestConvStreamedFailureEndsTheStream(t *testing.T) {
	for name, up := range map[string]*convUpstream{
		"refused":       {status: 500},
		"in the middle": {script: []string{`{"choices":[{"delta":{"content":"half"}}]}`, `{"error":{"message":"overloaded"}}`}},
	} {
		srv, ft, _ := newConvServer(t, up, Config{})
		raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{{"role": "user", "content": "hi"}}, true))
		if err != nil {
			t.Fatal(err)
		}
		var start struct {
			StreamID string `json:"stream_id"`
		}
		_ = json.Unmarshal(raw, &start)
		var events []string
		done := false
		for after, i := 0, 0; !done && i < 10; i++ {
			body, _ := json.Marshal(map[string]any{"stream_id": start.StreamID, "after": after})
			raw, err := srv.openAICompletionsNext(convCtx(), body)
			if err != nil {
				t.Fatal(err)
			}
			var next struct {
				Events []string `json:"events"`
				Next   int      `json:"next"`
				Done   bool     `json:"done"`
			}
			_ = json.Unmarshal(raw, &next)
			events, after, done = append(events, next.Events...), next.Next, next.Done
		}
		if !done || len(events) == 0 || !strings.Contains(events[len(events)-1], "upstream_error") {
			t.Errorf("%s: done %v, events %v", name, done, events)
		}
		waitTurnDone(t, ft, "tk-1", "error")
	}
}

// A client whose tool is quick asks the next round as soon as the stream ends: the
// conversation is not busy then.
func TestConvIsFreeWhenTheStreamEnds(t *testing.T) {
	up := &convUpstream{script: []string{`{"choices":[{"delta":{"content":"Hello"}}]}`}}
	srv, ft, _ := newConvServer(t, up, Config{})
	raw, err := srv.openAICompletions(convCtx(), convRequest(t, []map[string]any{{"role": "user", "content": "hi"}}, true))
	if err != nil {
		t.Fatal(err)
	}
	var begun struct {
		StreamID string `json:"stream_id"`
	}
	if err := json.Unmarshal(raw, &begun); err != nil || begun.StreamID == "" {
		t.Fatalf("no stream: %s", raw)
	}
	for after, done := 0, false; !done; {
		body, _ := json.Marshal(map[string]any{"stream_id": begun.StreamID, "after": after})
		raw, err := srv.openAICompletionsNext(convCtx(), body)
		if err != nil {
			t.Fatal(err)
		}
		var next struct {
			Next int  `json:"next"`
			Done bool `json:"done"`
		}
		if err := json.Unmarshal(raw, &next); err != nil {
			t.Fatal(err)
		}
		after, done = next.Next, next.Done
	}
	busy, _, err := ft.TurnState(t.Context(), "tk-1")
	if err != nil || busy {
		t.Errorf("busy %v, %v", busy, err)
	}
}

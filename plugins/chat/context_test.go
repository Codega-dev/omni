package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"example.com/omni/plugin"
)

// countingModel answers every request with its number and the usage it is told, and keeps
// the messages of each. A request without streamed usage of its own has the same answer.
type countingModel struct {
	mu       sync.Mutex
	requests [][]string // "role: text" of the messages
	input    []int      // the prompt tokens told for each request, the last one for the rest
	notes    int        // the status of a request for notes, 0 for an answer
}

func (m *countingModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/chat/completions" {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model"}]}`))
		return
	}
	var req struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	m.mu.Lock()
	defer m.mu.Unlock()
	var got []string
	for _, msg := range req.Messages {
		got = append(got, msg.Role+": "+msg.Content)
	}
	m.requests = append(m.requests, got)
	n := len(m.requests)
	if m.notes != 0 && strings.HasSuffix(got[len(got)-1], compactInstruction) {
		w.WriteHeader(m.notes)
		return
	}
	in := m.input[min(n, len(m.input))-1]
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply %d\"}}]}\n\n", n)
	fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":100,\"prompt_tokens_details\":{\"cached_tokens\":%d}}}\n\ndata: [DONE]\n\n", in, in/2)
}

func countingServer(t *testing.T, m *countingModel) (*server, *fakeTickets) {
	t.Helper()
	url := httptest.NewServer(m)
	t.Cleanup(url.Close)
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	return &server{store: newFakeStore(), tickets: ft, rootCtx: t.Context(), cfg: Config{
		Default:         Seat{Endpoint: url.URL, Model: "m1", InputPricePerMillion: 2, OutputPricePerMillion: 10},
		TurnTimeoutSecs: 10, MaxContextTokens: 16000,
	}}, ft
}

// say asks the last of texts, the ones before it being the conversation so far, a
// person's and the model's in turn, and returns the status and error code.
func say(t *testing.T, srv *server, texts ...string) (int, string) {
	t.Helper()
	msgs := []map[string]any{{"role": "system", "content": "be brief"}}
	for i, text := range texts {
		msgs = append(msgs, map[string]any{"role": []string{"user", "assistant"}[i%2], "content": text})
	}
	return statusOf(t, runNonStreamedWithTimeout(t, srv, convRequest(t, msgs, false)))
}

func usageOf(t *testing.T, srv *server) (out struct {
	ContextTokens int `json:"context_tokens"`
	ContextLimit  int `json:"context_limit"`
	CompactAt     int `json:"compact_at"`
	Compactions   int
	Turn          spent
	Conversation  spent
}) {
	t.Helper()
	raw, err := srv.conversationUsage(convCtx(), []byte(`{"ticket_id":"tk-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func waitIdle(t *testing.T, ft *fakeTickets) {
	t.Helper()
	waitCond(t, "idle", func() bool { return ft.stateOf("tk-1") == "idle" })
}

// A long conversation goes on from notes: its next question has them written, and the one
// after it uses them again.
func TestALongConversationGoesOnFromNotes(t *testing.T) {
	m := &countingModel{input: []int{13000, 13100, 500, 700}}
	srv, ft := countingServer(t, m)
	say(t, srv, "one")
	waitIdle(t, ft)
	if u := usageOf(t, srv); u.ContextTokens != 13100 || u.ContextLimit != 16000 || u.CompactAt != 12000 || u.Compactions != 0 || u.Turn.Calls != 1 {
		t.Errorf("after one question %+v", u)
	}
	say(t, srv, "one", "reply 1", "two")
	waitIdle(t, ft)
	say(t, srv, "one", "reply 1", "two", "reply 3", "three")
	waitIdle(t, ft)

	want := []string{
		"system: be brief|user: one",
		"user: one|assistant: reply 1|user: " + compactInstruction,
		"system: be brief|user: " + notesHeader + "\n\nreply 2|assistant: " + notesAck + "|user: two",
		"system: be brief|user: " + notesHeader + "\n\nreply 2|assistant: " + notesAck + "|user: two|assistant: reply 3|user: three",
	}
	for i := range max(len(want), len(m.requests)) {
		if i >= len(want) || i >= len(m.requests) || strings.Join(m.requests[i], "|") != want[i] {
			t.Fatalf("request %d of %d: %q", i+1, len(m.requests), m.requests[min(i, len(m.requests)-1)])
		}
	}
	lines := 0
	for _, c := range ft.commentsSnapshot() {
		if c.Body == compactedLine {
			lines++
		}
	}
	u := usageOf(t, srv)
	if lines != 1 || u.Compactions != 1 || u.ContextTokens != 800 || u.Turn.Calls != 1 || u.Conversation.Calls != 4 {
		t.Errorf("%d lines in the thread, usage %+v", lines, u)
	}
	// 27300 prompt tokens at $2, half of them cached at the same price, and 400 at $10.
	if c := u.Conversation.CostUSD; c == nil || *c < 0.0585 || *c > 0.0587 {
		t.Errorf("cost %v", c)
	}
}

// Without notes the conversation goes on while it has room, and no further.
func TestAConversationThatCannotBeSummarised(t *testing.T) {
	for size, want := range map[int]int{13000: 200, 16000: 502} {
		m := &countingModel{input: []int{size}, notes: 500}
		srv, ft := countingServer(t, m)
		say(t, srv, "one")
		waitIdle(t, ft)
		status, _ := say(t, srv, "one", "reply 1", "two")
		waitIdle(t, ft)
		if status != want {
			t.Errorf("at %d tokens: %d, want %d", size, status, want)
		}
		if n := len(m.requests); (want == 200) != (n == 3) {
			t.Errorf("at %d tokens: %d requests", size, n)
		}
		// The same question again: the failed notes are no message of the thread.
		if status, code := say(t, srv, "one", "reply 1", "two"); want != 200 && status != 502 {
			t.Errorf("again: %d %s", status, code)
		}
	}
}

func TestUsageIsForWhoMayReadTheConversation(t *testing.T) {
	srv, _ := countingServer(t, &countingModel{input: []int{1}})
	if _, err := srv.conversationUsage(convCtx(), []byte(`{"ticket_id":"another"}`)); err == nil {
		t.Error("the usage of a conversation that cannot be read")
	}
	if _, err := srv.conversationUsage(plugin.WithCallerToken(t.Context(), ""), []byte(`{"ticket_id":"tk-1"}`)); err == nil {
		t.Error("usage without a caller")
	}
	srv.cfg.Default.InputPricePerMillion, srv.cfg.Default.OutputPricePerMillion = 0, 0
	say(t, srv, "one")
	if u := usageOf(t, srv); u.Turn.Calls != 1 || u.Turn.CostUSD != nil {
		t.Errorf("a model without a price: %+v", u.Turn)
	}
}

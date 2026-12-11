package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

// ---- fakes -------------------------------------------------------------------

type spendRow struct {
	userID  string
	groupID string
	amount  int
}

type fakeStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
	messages map[string]*ChatMessage
	next     int
	spend    []spendRow

	sessionModel    map[string]string // session id → model the last turn used
	sessionModelErr error

	requests       map[string]TurnRequest // request row id → row
	findRequests   int
	turnRequestErr error // fails FindTurnRequest and CreateTurnRequest

	progress int
	finished map[string]bool
	failed   map[string]bool
	stopped  map[string]bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		sessions: map[string]*Session{},
		messages: map[string]*ChatMessage{},
		finished: map[string]bool{},
		failed:   map[string]bool{},
		stopped:  map[string]bool{},
	}
}

func (f *fakeStore) GetSession(_ context.Context, id string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}

func (f *fakeStore) SetSessionModel(_ context.Context, id, model string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionModelErr != nil {
		return f.sessionModelErr
	}
	if f.sessionModel == nil {
		f.sessionModel = map[string]string{}
	}
	f.sessionModel[id] = model
	return nil
}

func (f *fakeStore) GetMessage(_ context.Context, id string) (*ChatMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.messages[id]
	if !ok {
		return nil, nil
	}
	cp := *m
	return &cp, nil
}

func (f *fakeStore) SessionState(_ context.Context, sessionID string) (bool, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var busy bool
	max := -1
	for _, m := range f.messages {
		if m.SessionID != sessionID {
			continue
		}
		if m.Status == "streaming" {
			busy = true
		}
		if m.Seq > max {
			max = m.Seq
		}
	}
	return busy, max, nil
}

func (f *fakeStore) ListSessionMessages(_ context.Context, sessionID string) ([]ChatMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ChatMessage
	for _, m := range f.messages {
		if m.SessionID == sessionID {
			out = append(out, *m)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Seq < out[j-1].Seq; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

func (f *fakeStore) CreateMessage(_ context.Context, m NewMessage) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprintf("m-%d", f.next)
	f.messages[id] = &ChatMessage{
		ID: id, SessionID: m.SessionID, UserID: m.UserID, Seq: m.Seq,
		Role: m.Role, Status: m.Status, Content: m.Content, Thinking: m.Thinking,
		Model: m.Model, Tier: m.Tier, RequestID: m.RequestID,
	}
	return id, nil
}

func (f *fakeStore) FindTurnRequest(_ context.Context, userID, digest string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findRequests++
	if f.turnRequestErr != nil {
		return "", f.turnRequestErr
	}
	for id, r := range f.requests {
		if r.UserID == userID && r.Digest == digest {
			return id, nil
		}
	}
	return "", nil
}

func (f *fakeStore) CreateTurnRequest(_ context.Context, r TurnRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.turnRequestErr != nil {
		return "", f.turnRequestErr
	}
	if f.requests == nil {
		f.requests = map[string]TurnRequest{}
	}
	f.next++
	id := fmt.Sprintf("r-%d", f.next)
	f.requests[id] = r
	return id, nil
}

func (f *fakeStore) UpdateProgress(_ context.Context, id, content, thinking string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.progress++
	if m, ok := f.messages[id]; ok {
		m.Content, m.Thinking = content, thinking
	}
	return nil
}

func (f *fakeStore) FinishMessage(_ context.Context, id, content, thinking, toolCallsJSON string, in, cached, out, cost int, finishReason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished[id] = true
	if m, ok := f.messages[id]; ok {
		m.Content, m.Thinking, m.ToolCalls = content, thinking, toolCallsJSON
		m.InputTokens, m.CachedInputTokens, m.OutputTokens, m.CostCents = in, cached, out, cost
		m.FinishReason = finishReason
		m.Status = "done"
	}
	return nil
}

func (f *fakeStore) FailMessage(_ context.Context, id, errMsg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed[id] = true
	if m, ok := f.messages[id]; ok {
		m.Status, m.Error = "error", errMsg
	}
	return nil
}

func (f *fakeStore) StopMessage(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped[id] = true
	if m, ok := f.messages[id]; ok {
		m.Status = "stopped"
	}
	return nil
}

func (f *fakeStore) InterruptStreaming(_ context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.messages {
		if m.Status == "streaming" {
			m.Status, m.Error = "error", interruptedByRestart
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) RecordAISpend(_ context.Context, userID, groupID string, amount int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spend = append(f.spend, spendRow{userID: userID, groupID: groupID, amount: amount})
	return nil
}

func (f *fakeStore) get(id string) *ChatMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.messages[id]
	return &cp
}

func (f *fakeStore) progressCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.progress
}

type fakeProvider struct {
	mu      sync.Mutex
	result  provider.Result
	err     error
	release chan struct{}
	// script stages one turn as sequential (text, reasoning) updates,
	// pausing gap between them so each lands past the worker's
	// throttle; then the turn returns result/err.
	script [][2]string
	gap    time.Duration
	calls  int

	cancelled bool

	lastModel    string
	lastMessages []provider.Message
	lastTools    []provider.Tool
	lastSession  string
}

func (f *fakeProvider) Chat(ctx context.Context, model string, messages []provider.Message, tools []provider.Tool, sessionID string, onUpdate func(text, reasoning string)) (provider.Result, error) {
	f.mu.Lock()
	f.calls++
	f.lastModel, f.lastMessages, f.lastTools, f.lastSession = model, messages, tools, sessionID
	rel := f.release
	script := f.script
	gap := f.gap
	f.mu.Unlock()
	for _, u := range script {
		if onUpdate != nil {
			onUpdate(u[0], u[1])
		}
		if gap > 0 {
			select {
			case <-time.After(gap):
			case <-ctx.Done():
				f.mu.Lock()
				f.cancelled = true
				f.mu.Unlock()
				return provider.Result{}, ctx.Err()
			}
		}
	}
	if rel != nil {
		if onUpdate != nil {
			onUpdate("partial", "th")
		}
		select {
		case <-rel:
		case <-ctx.Done():
			f.mu.Lock()
			f.cancelled = true
			f.mu.Unlock()
			return provider.Result{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result, f.err
}

// ---- publish fake -------------------------------------------------------------

// publishedEvent is one publish-mutation call the worker made.
type publishedEvent struct {
	channel   string
	recipient string
	env       chunkEnvelope
}

// fakePublisher records the worker's stream deltas in place of the
// plugin connection's mutate.
type fakePublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (f *fakePublisher) publish(_ context.Context, _ string, vars map[string]any, _ any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := publishedEvent{}
	ev.channel, _ = vars["type"].(string)
	ev.recipient, _ = vars["recipientID"].(string)
	ev.env, _ = vars["payload"].(chunkEnvelope)
	f.events = append(f.events, ev)
	return nil
}

func (f *fakePublisher) snapshot() []publishedEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]publishedEvent(nil), f.events...)
}

func (f *fakePublisher) chunks() []publishedEvent {
	var out []publishedEvent
	for _, ev := range f.snapshot() {
		if !ev.env.Done {
			out = append(out, ev)
		}
	}
	return out
}

func (f *fakePublisher) terminals() []publishedEvent {
	var out []publishedEvent
	for _, ev := range f.snapshot() {
		if ev.env.Done {
			out = append(out, ev)
		}
	}
	return out
}

// waitPublished polls until the recorder holds want events, so the
// terminal envelope (published after the terminal row write) is not
// missed by a test that already sees the row done.
func waitPublished(t *testing.T, pub *fakePublisher, want int) []publishedEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := pub.snapshot(); len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d published events, want %d", len(pub.snapshot()), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- helpers -------------------------------------------------------------------

var unlimited = plugin.Quota{MaxStorageBytes: -1, MaxAISpendCents: -1}

// fakeImages is a stub imageSource: data maps file id to bytes, err fails
// every fetch when set.
type fakeImages struct {
	mu       sync.Mutex
	data     map[string][]byte
	err      error
	calls    int
	lastUser string
	lastFile string
}

func (f *fakeImages) Fetch(_ context.Context, userID, fileID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastUser, f.lastFile = userID, fileID
	if f.err != nil {
		return nil, f.err
	}
	return f.data[fileID], nil
}

func (f *fakeImages) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func humanCtx(userID, billingGroup string, uq, gq *plugin.Quota) context.Context {
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		Kind: "human", UserID: userID, Email: userID + "@example.com", BillingGroupID: billingGroup,
	})
	if uq != nil {
		ctx = plugin.WithQuota(ctx, *uq)
	}
	if gq != nil {
		ctx = plugin.WithGroupQuota(ctx, *gq)
	}
	return ctx
}

func testConfig() Config {
	return Config{
		Default: Seat{
			Model: "cfg-model", SessionHeader: "x-opencode-session",
			InputPricePerMillion: 2, OutputPricePerMillion: 4,
		},
		SystemPrompt: "cfg-sys", TurnTimeoutSecs: 600,
	}
}

func newTestServer(store *fakeStore, prov *fakeProvider, cfg Config) *server {
	return &server{store: store, provider: prov, cfg: cfg, rootCtx: context.Background()}
}

func waitStatus(t *testing.T, store *fakeStore, id, want string) *ChatMessage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m := store.get(id)
		if m.Status == want {
			return m
		}
		if m.Status == "error" && want == "done" {
			t.Fatalf("turn failed: %s", m.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("message %s still %q, want %q", id, m.Status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func codedCode(err error) string {
	var ce *plugin.CodedError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// ---- chat.models ------------------------------------------------------------------

func TestModels_ReturnsDefaultAndList(t *testing.T) {
	cfg := testConfig()
	cfg.Models = "a=Alpha,b"
	srv := newTestServer(newFakeStore(), &fakeProvider{}, cfg)
	raw, err := srv.models(context.Background(), nil)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	var out struct {
		Default string       `json:"default"`
		Models  []modelEntry `json:"models"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Default != "cfg-model" {
		t.Errorf("default = %q", out.Default)
	}
	if len(out.Models) != 2 || out.Models[0] != (modelEntry{ID: "a", Label: "Alpha"}) || out.Models[1] != (modelEntry{ID: "b", Label: "b"}) {
		t.Errorf("models = %+v", out.Models)
	}
}

// ---- turn.start refusals ----------------------------------------------------------------

func TestTurnStart_RefusesOtherPersonsSession(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u2"}
	prov := &fakeProvider{}
	srv := newTestServer(store, prov, testConfig())

	_, err := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"session_id":"s1"}`))
	if codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want NOT_ALLOWED", err)
	}
	if prov.calls != 0 {
		t.Error("provider must not be called on refusal")
	}
}

func TestTurnStart_RefusesMissingSession(t *testing.T) {
	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	_, err := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"session_id":"nope"}`))
	if codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want NOT_ALLOWED", err)
	}
}

func TestTurnStart_RefusesNonHuman(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	srv := newTestServer(store, &fakeProvider{}, testConfig())

	pluginCtx := plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "plugin", UserID: "u1"})
	if _, err := srv.turnStart(pluginCtx, []byte(`{"session_id":"s1"}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Errorf("plugin caller err = %v, want NOT_ALLOWED", err)
	}
	if _, err := srv.turnStart(context.Background(), []byte(`{"session_id":"s1"}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Errorf("anonymous err = %v, want NOT_ALLOWED", err)
	}
}

func TestTurnStart_RefusesOverQuota(t *testing.T) {
	over := plugin.Quota{MaxStorageBytes: -1, MaxAISpendCents: 100, AISpendCentsMonth: 100}
	for _, tc := range []struct {
		name string
		uq   *plugin.Quota
		gq   *plugin.Quota
	}{
		{"user", &over, &unlimited},
		{"group", &unlimited, &over},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
			prov := &fakeProvider{}
			srv := newTestServer(store, prov, testConfig())
			_, err := srv.turnStart(humanCtx("u1", "g1", tc.uq, tc.gq), []byte(`{"session_id":"s1"}`))
			if codedCode(err) != plugin.CodeRateLimited {
				t.Fatalf("err = %v, want RATE_LIMITED", err)
			}
			if prov.calls != 0 {
				t.Error("provider must not be called on refusal")
			}
		})
	}
}

func TestTurnStart_RefusesBusySession(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{release: make(chan struct{})}
	srv := newTestServer(store, prov, testConfig())
	ctx := humanCtx("u1", "g1", &unlimited, &unlimited)

	raw, err := srv.turnStart(ctx, []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	var first struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &first); err != nil || first.MessageID == "" {
		t.Fatalf("first start response = %s, err %v", raw, err)
	}
	if _, err := srv.turnStart(ctx, []byte(`{"session_id":"s1"}`)); codedCode(err) != "BUSY" {
		t.Fatalf("second start err = %v, want BUSY", err)
	}
	close(prov.release)
	waitStatus(t, store, first.MessageID, "done")
}

// ---- the finished turn ---------------------------------------------------------------------

func TestTurnStart_FinishesDoneWithToolCallsAndSpend(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	// A user row plus a prior assistant turn with tool calls and its
	// tool answer: they must reach the provider in the OpenAI shape.
	store.messages["seed-user"] = &ChatMessage{ID: "seed-user", SessionID: "s1", UserID: "u1", Seq: 0, Role: "user", Status: "done", Content: "what time?"}
	store.messages["seed-asst"] = &ChatMessage{ID: "seed-asst", SessionID: "s1", UserID: "u1", Seq: 1, Role: "assistant", Status: "done", Content: "one sec",
		ToolCalls: `[{"id":"c1","type":"function","function":{"name":"get_n","arguments":"{}"}}]`}
	store.messages["seed-tool"] = &ChatMessage{ID: "seed-tool", SessionID: "s1", UserID: "u1", Seq: 2, Role: "tool", Status: "done", Content: "12", ToolCallID: "c1"}

	prov := &fakeProvider{result: provider.Result{
		Content: "twelve", Reasoning: "r",
		ToolCalls:    []provider.ToolCall{{ID: "c2", Type: "function", Function: provider.FunctionCall{Name: "get_n", Arguments: `{"n":1}`}}},
		InputTokens:  1000000,
		OutputTokens: 500000,
		FinishReason: "stop",
	}}
	srv := newTestServer(store, prov, testConfig())
	ctx := humanCtx("u1", "g1", &unlimited, &unlimited)

	raw, err := srv.turnStart(ctx, []byte(`{"session_id":"s1","system":"turn-sys"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatalf("decode: %v", err)
	}

	done := waitStatus(t, store, started.MessageID, "done")
	if done.Seq != 3 {
		t.Errorf("seq = %d, want one past the highest seeded seq", done.Seq)
	}
	if done.UserID != "u1" {
		t.Errorf("user_id = %q, want the caller", done.UserID)
	}
	if done.Content != "twelve" || done.Thinking != "r" {
		t.Errorf("content/thinking = %q/%q", done.Content, done.Thinking)
	}
	var calls []provider.ToolCall
	if err := json.Unmarshal([]byte(done.ToolCalls), &calls); err != nil || len(calls) != 1 || calls[0].ID != "c2" {
		t.Errorf("tool_calls = %q", done.ToolCalls)
	}
	if done.InputTokens != 1000000 || done.OutputTokens != 500000 {
		t.Errorf("tokens = %d/%d", done.InputTokens, done.OutputTokens)
	}
	// 1M * $2/M + 0.5M * $4/M = $4 = 400 cents.
	if done.CostCents != 400 {
		t.Errorf("cost = %d, want 400", done.CostCents)
	}
	if len(store.spend) != 1 || store.spend[0] != (spendRow{userID: "u1", groupID: "g1", amount: 400}) {
		t.Errorf("spend = %+v, want one 400-cent row for u1/g1", store.spend)
	}

	// The provider saw the configured system prompt, the turn system,
	// the transcript rows in the OpenAI shape, and the session id.
	if prov.lastModel != "cfg-model" {
		t.Errorf("model = %q, want the configured default", prov.lastModel)
	}
	if prov.lastSession != "s1" {
		t.Errorf("session = %q", prov.lastSession)
	}
	if len(prov.lastMessages) != 2+3 {
		t.Fatalf("messages = %+v, want 2 system + 3 rows", prov.lastMessages)
	}
	if got := prov.lastMessages[0]; got.Role != "system" || got.Content != "cfg-sys" || len(got.ToolCalls) != 0 {
		t.Errorf("first message = %+v", prov.lastMessages[0])
	}
	if got := prov.lastMessages[1]; got.Role != "system" || got.Content != "turn-sys" {
		t.Errorf("second message = %+v", prov.lastMessages[1])
	}
	asst := prov.lastMessages[3]
	if asst.Role != "assistant" || len(asst.ToolCalls) != 1 || asst.ToolCalls[0].ID != "c1" {
		t.Errorf("assistant row = %+v", asst)
	}
	tool := prov.lastMessages[4]
	if tool.Role != "tool" || tool.ToolCallID != "c1" || tool.Content != "12" {
		t.Errorf("tool row = %+v", tool)
	}
}

func TestTurnStart_NoSpendWhenUnpriced(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{result: provider.Result{Content: "hi", InputTokens: 10, OutputTokens: 5}}
	cfg := testConfig()
	cfg.Default.InputPricePerMillion, cfg.Default.OutputPricePerMillion = 0, 0
	srv := newTestServer(store, prov, cfg)

	raw, err := srv.turnStart(humanCtx("u1", "", &unlimited, &unlimited), []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(raw, &started)
	done := waitStatus(t, store, started.MessageID, "done")
	if done.CostCents != 0 {
		t.Errorf("cost = %d, want 0", done.CostCents)
	}
	if len(store.spend) != 0 {
		t.Errorf("spend = %+v, want none", store.spend)
	}
}

func TestTurnStart_ReturnsWithoutWaiting(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{release: make(chan struct{}), result: provider.Result{Content: "late"}}
	srv := newTestServer(store, prov, testConfig())

	started := make(chan string, 1)
	go func() {
		raw, err := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"session_id":"s1"}`))
		if err != nil {
			t.Errorf("start: %v", err)
			started <- ""
			return
		}
		var out struct {
			MessageID string `json:"message_id"`
		}
		_ = json.Unmarshal(raw, &out)
		started <- out.MessageID
	}()

	select {
	case id := <-started:
		if id == "" {
			t.Fatal("start failed")
		}
		if got := store.get(id); got.Status != "streaming" {
			t.Fatalf("row = %q while blocked, want streaming", got.Status)
		}
		close(prov.release)
		waitStatus(t, store, id, "done")
	case <-time.After(5 * time.Second):
		t.Fatal("start did not return while the model was blocked")
	}
}

func TestTurnStart_UsesRequestedModel(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{result: provider.Result{Content: "x"}}
	cfg := testConfig()
	cfg.Models = "other=Other"
	srv := newTestServer(store, prov, cfg)

	raw, err := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"session_id":"s1","model":"other"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(raw, &started)
	waitStatus(t, store, started.MessageID, "done")
	if prov.lastModel != "other" {
		t.Errorf("model = %q, want the requested one", prov.lastModel)
	}
}

func TestTurnStart_ProviderFailureMarksError(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{err: errors.New("boom")}
	srv := newTestServer(store, prov, testConfig())

	raw, _ := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"session_id":"s1"}`))
	var started struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(raw, &started)
	failed := waitStatus(t, store, started.MessageID, "error")
	if !strings.Contains(failed.Error, "boom") {
		t.Errorf("error = %q, want the cause", failed.Error)
	}
	if len(store.spend) != 0 {
		t.Errorf("spend = %+v, want none on failure", store.spend)
	}
}

// ---- chat.turn.stop ------------------------------------------------------------------------

func TestTurnStop_LeavesStopped(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{release: make(chan struct{}), result: provider.Result{Content: "late"}}
	srv := newTestServer(store, prov, testConfig())
	ctx := humanCtx("u1", "g1", &unlimited, &unlimited)

	raw, err := srv.turnStart(ctx, []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(raw, &started)

	// Let the worker reach the blocked provider and write its partial
	// progress first.
	deadline := time.Now().Add(5 * time.Second)
	for store.progressCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	stopRaw, err := srv.turnStop(ctx, []byte(fmt.Sprintf(`{"message_id":%q}`, started.MessageID)))
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	var stopped struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(stopRaw, &stopped); err != nil || !stopped.OK {
		t.Fatalf("stop response = %s", stopRaw)
	}
	if got := store.get(started.MessageID); got.Status != "stopped" {
		t.Fatalf("row = %q, want stopped", got.Status)
	}
	if got := store.get(started.MessageID); got.Content != "partial" {
		t.Errorf("content = %q, want the text so far", got.Content)
	}

	close(prov.release)
	time.Sleep(100 * time.Millisecond)
	prov.mu.Lock()
	cancelled := prov.cancelled
	prov.mu.Unlock()
	if !cancelled {
		t.Error("the worker's provider call was not cancelled")
	}
	if got := store.get(started.MessageID); got.Status != "stopped" {
		t.Errorf("row = %q after release, want stopped still", got.Status)
	}
}

func TestTurnStop_RefusesOtherPersonsMessage(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u2"}
	store.messages["m-1"] = &ChatMessage{ID: "m-1", SessionID: "s1", UserID: "u2", Status: "streaming"}
	srv := newTestServer(store, &fakeProvider{}, testConfig())

	_, err := srv.turnStop(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(`{"message_id":"m-1"}`))
	if codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want NOT_ALLOWED", err)
	}
}

// ---- restart sweep ----------------------------------------------------------------------------

func TestInterruptStreaming_MarksError(t *testing.T) {
	store := newFakeStore()
	store.messages["a"] = &ChatMessage{ID: "a", SessionID: "s1", UserID: "u1", Status: "streaming", Content: "half"}
	store.messages["b"] = &ChatMessage{ID: "b", SessionID: "s1", UserID: "u1", Status: "streaming"}
	store.messages["c"] = &ChatMessage{ID: "c", SessionID: "s1", UserID: "u1", Status: "done", Content: "whole"}
	srv := newTestServer(store, &fakeProvider{}, testConfig())

	srv.interruptStreaming(context.Background())

	if got := store.get("a"); got.Status != "error" || got.Error != interruptedByRestart {
		t.Errorf("a = %+v", got)
	}
	if got := store.get("b"); got.Status != "error" {
		t.Errorf("b = %+v", got)
	}
	if got := store.get("c"); got.Status != "done" || got.Content != "whole" {
		t.Errorf("c = %+v, want untouched", got)
	}
}

// ---- pricing ----------------------------------------------------------------------------------

// TestPriceCents pins the cached-token pricing rule: cached tokens at the
// cached price make a turn cheaper, a zero cached price gives exactly the
// pre-cache number, zero input and output prices record nothing, and a
// cached count above the input count is clamped.
func TestPriceCents(t *testing.T) {
	seat := Seat{InputPricePerMillion: 2, CachedInputPricePerMillion: 0.5, OutputPricePerMillion: 4}
	// 1M input, 0.5M output, no cache: $2 + $2 = 400 cents.
	without := priceCents(1_000_000, 0, 500_000, seat)
	if without != 400 {
		t.Errorf("uncached = %d, want 400", without)
	}
	// 0.8M of the 1M cached: 0.2M x $2 + 0.8M x $0.5 + 0.5M x $4 = $2.80.
	with := priceCents(1_000_000, 800_000, 500_000, seat)
	if with != 280 || with >= without {
		t.Errorf("cached = %d, want 280 (less than %d)", with, without)
	}

	noCachedPrice := seat
	noCachedPrice.CachedInputPricePerMillion = 0
	if got := priceCents(1_000_000, 800_000, 500_000, noCachedPrice); got != without {
		t.Errorf("zero cached price = %d, want today's %d", got, without)
	}

	if got := priceCents(1_000_000, 800_000, 500_000, Seat{CachedInputPricePerMillion: 1}); got != 0 {
		t.Errorf("unpriced = %d, want 0", got)
	}

	// 5M cached of 1M input clamps to 1M, all at the cached price: $0.50 + $2.
	if got := priceCents(1_000_000, 5_000_000, 500_000, seat); got != 250 {
		t.Errorf("over-cached = %d, want 250", got)
	}
}

// ---- seats and tiers ----------------------------------------------------------------------------

// strongConfig is testConfig with a strong seat on its own endpoint,
// model, header and prices.
func strongConfig() Config {
	cfg := testConfig()
	cfg.Models = "listed=Listed"
	cfg.Strong = Seat{
		Endpoint: "https://strong.example/v1", Model: "strong-model", SessionHeader: "x-strong-session",
		InputPricePerMillion: 10, CachedInputPricePerMillion: 1, OutputPricePerMillion: 20,
	}
	return cfg
}

// startTurn runs chat.turn.start for u1 on session s1 and returns the
// message id.
func startTurn(t *testing.T, srv *server, body string) (string, error) {
	t.Helper()
	raw, err := srv.turnStart(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(body))
	if err != nil {
		return "", err
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out.MessageID, nil
}

func seatStore() *fakeStore {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	return store
}

func TestTurnStart_StrongTierRunsOnStrongSeat(t *testing.T) {
	store := seatStore()
	def := &fakeProvider{result: provider.Result{Content: "small"}}
	strong := &fakeProvider{result: provider.Result{Content: "big", InputTokens: 1_000_000, CachedInputTokens: 900_000, OutputTokens: 100_000}}
	srv := newTestServer(store, def, strongConfig())
	srv.strong = strong

	id, err := startTurn(t, srv, `{"session_id":"s1","tier":"strong"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := waitStatus(t, store, id, "done")
	if strong.calls != 1 || def.calls != 0 {
		t.Fatalf("calls strong/default = %d/%d, want 1/0", strong.calls, def.calls)
	}
	if strong.lastModel != "strong-model" {
		t.Errorf("model = %q, want the strong seat's", strong.lastModel)
	}
	if done.Content != "big" {
		t.Errorf("content = %q", done.Content)
	}
	if done.CachedInputTokens != 900_000 || done.InputTokens != 1_000_000 {
		t.Errorf("tokens input/cached = %d/%d, want 1000000/900000", done.InputTokens, done.CachedInputTokens)
	}
	// Strong prices: 0.1M x $10 + 0.9M x $1 + 0.1M x $20 = $3.90.
	if done.CostCents != 390 {
		t.Errorf("cost = %d, want 390 at the strong seat's prices", done.CostCents)
	}
	if got := store.sessionModel["s1"]; got != "strong-model" {
		t.Errorf("session model = %q, want strong-model", got)
	}
}

func TestTurnStart_NoTierRunsOnDefaultSeat(t *testing.T) {
	store := seatStore()
	def := &fakeProvider{result: provider.Result{Content: "small", InputTokens: 100, CachedInputTokens: 40, OutputTokens: 10}}
	strong := &fakeProvider{}
	srv := newTestServer(store, def, strongConfig())
	srv.strong = strong

	id, err := startTurn(t, srv, `{"session_id":"s1"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := waitStatus(t, store, id, "done")
	if def.calls != 1 || strong.calls != 0 {
		t.Fatalf("calls default/strong = %d/%d, want 1/0", def.calls, strong.calls)
	}
	if def.lastModel != "cfg-model" {
		t.Errorf("model = %q, want the default", def.lastModel)
	}
	if done.CachedInputTokens != 40 {
		t.Errorf("cached_input_tokens = %d, want 40", done.CachedInputTokens)
	}
	if got := store.sessionModel["s1"]; got != "cfg-model" {
		t.Errorf("session model = %q, want cfg-model", got)
	}
}

func TestTurnStart_ListedModelStillWorks(t *testing.T) {
	store := seatStore()
	def := &fakeProvider{result: provider.Result{Content: "x"}}
	srv := newTestServer(store, def, strongConfig())
	srv.strong = &fakeProvider{}

	id, err := startTurn(t, srv, `{"session_id":"s1","model":"listed"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitStatus(t, store, id, "done")
	if def.lastModel != "listed" {
		t.Errorf("model = %q, want listed", def.lastModel)
	}
	if got := store.sessionModel["s1"]; got != "listed" {
		t.Errorf("session model = %q, want listed", got)
	}
}

func TestTurnStart_SeatRefusals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withStrong bool
		body       string
		want       string
	}{
		{"strong tier without a strong seat", false, `{"session_id":"s1","tier":"strong"}`, codeTierUnavailable},
		{"unknown tier", true, `{"session_id":"s1","tier":"huge"}`, codeTierUnavailable},
		{"model not offered", true, `{"session_id":"s1","model":"elsewhere"}`, codeModelNotOffered},
		{"model with a tier", true, `{"session_id":"s1","tier":"strong","model":"strong-model"}`, codeModelNotOffered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := seatStore()
			def := &fakeProvider{}
			cfg := strongConfig()
			srv := newTestServer(store, def, cfg)
			var strong *fakeProvider
			if tc.withStrong {
				strong = &fakeProvider{}
				srv.strong = strong
			} else {
				srv.cfg.Strong = Seat{}
			}
			_, err := startTurn(t, srv, tc.body)
			if codedCode(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if def.calls != 0 || (strong != nil && strong.calls != 0) {
				t.Error("provider must not be called on refusal")
			}
			if len(store.messages) != 0 {
				t.Errorf("refusal wrote %d row(s)", len(store.messages))
			}
		})
	}
}

func TestTurnStart_SessionModelWriteFailureDoesNotFailTurn(t *testing.T) {
	store := seatStore()
	store.sessionModelErr = errors.New("schema not approved")
	def := &fakeProvider{result: provider.Result{Content: "ok"}}
	srv := newTestServer(store, def, testConfig())

	id, err := startTurn(t, srv, `{"session_id":"s1"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitStatus(t, store, id, "done")
}

func TestModels_ReportsTiers(t *testing.T) {
	decode := func(t *testing.T, srv *server) (map[string]json.RawMessage, []string) {
		t.Helper()
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatalf("models: %v", err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var tiers []string
		if err := json.Unmarshal(out["tiers"], &tiers); err != nil {
			t.Fatalf("tiers: %v", err)
		}
		return out, tiers
	}

	t.Run("configured", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, strongConfig())
		srv.strong = &fakeProvider{}
		_, tiers := decode(t, srv)
		if len(tiers) != 1 || tiers[0] != "strong" {
			t.Errorf("tiers = %v, want [strong]", tiers)
		}
	})
	t.Run("not configured", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
		out, tiers := decode(t, srv)
		if string(out["tiers"]) != "[]" {
			t.Errorf("tiers = %s, want []", out["tiers"])
		}
		if len(tiers) != 0 {
			t.Errorf("tiers = %v", tiers)
		}
	})
}

func visionTurnSetup(vision []string, imgs *fakeImages) (*fakeStore, *fakeProvider, *server) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	store.messages["user-1"] = &ChatMessage{
		ID: "user-1", SessionID: "s1", UserID: "u1", Seq: 0,
		Role: "user", Status: "done", Content: "hello",
		Attachments: []Attachment{{FileID: "f1", Name: "a.png", MIME: "image/png"}},
	}
	cfg := testConfig()
	cfg.VisionModels = vision
	prov := &fakeProvider{result: provider.Result{Content: "done"}}
	srv := newTestServer(store, prov, cfg)
	srv.images = imgs
	return store, prov, srv
}

func visionCtx() context.Context {
	return plugin.WithCallerToken(humanCtx("u1", "g1", &unlimited, &unlimited), "tok")
}

func TestTurnStartSendsImagesToVisionModel(t *testing.T) {
	imgs := &fakeImages{data: map[string][]byte{"f1": []byte("img-bytes")}}
	store, prov, srv := visionTurnSetup([]string{"cfg-model"}, imgs)
	raw, err := srv.turnStart(visionCtx(), []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, store, out.MessageID, "done")
	if imgs.count() != 1 || imgs.lastUser != "u1" || imgs.lastFile != "f1" {
		t.Errorf("image fetch = %d/%s/%s, want 1/u1/f1", imgs.count(), imgs.lastUser, imgs.lastFile)
	}
	var user *provider.Message
	for i := range prov.lastMessages {
		if prov.lastMessages[i].Role == "user" {
			user = &prov.lastMessages[i]
		}
	}
	if user == nil {
		t.Fatal("no user message sent to provider")
	}
	if len(user.Images) != 1 || user.Images[0].MIME != "image/png" || string(user.Images[0].Data) != "img-bytes" {
		t.Errorf("images = %+v, want one image/png with the fetched bytes", user.Images)
	}
	if strings.Contains(user.Content, "[image") {
		t.Errorf("content = %q, want no note", user.Content)
	}
}

func TestTurnStartNotesImageForTextOnlyModel(t *testing.T) {
	imgs := &fakeImages{data: map[string][]byte{"f1": []byte("img-bytes")}}
	store, prov, srv := visionTurnSetup(nil, imgs)
	raw, err := srv.turnStart(visionCtx(), []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, store, out.MessageID, "done")
	if imgs.count() != 0 {
		t.Errorf("image source asked %d times, want 0", imgs.count())
	}
	var user *provider.Message
	for i := range prov.lastMessages {
		if prov.lastMessages[i].Role == "user" {
			user = &prov.lastMessages[i]
		}
	}
	if user == nil {
		t.Fatal("no user message sent to provider")
	}
	if len(user.Images) != 0 {
		t.Errorf("images = %+v, want none", user.Images)
	}
	if want := "[image a.png not sent: model cfg-model does not take images]"; !strings.HasSuffix(user.Content, want) {
		t.Errorf("content = %q, want suffix %q", user.Content, want)
	}
}

func TestTurnStartNotesUnreadableImage(t *testing.T) {
	imgs := &fakeImages{err: fmt.Errorf("boom")}
	store, prov, srv := visionTurnSetup([]string{"cfg-model"}, imgs)
	raw, err := srv.turnStart(visionCtx(), []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	done := waitStatus(t, store, out.MessageID, "done")
	if done.Status != "done" {
		t.Fatalf("status = %q, want done", done.Status)
	}
	var user *provider.Message
	for i := range prov.lastMessages {
		if prov.lastMessages[i].Role == "user" {
			user = &prov.lastMessages[i]
		}
	}
	if user == nil {
		t.Fatal("no user message sent to provider")
	}
	if len(user.Images) != 0 {
		t.Errorf("images = %+v, want none", user.Images)
	}
	if want := "[image a.png could not be read]"; !strings.HasSuffix(user.Content, want) {
		t.Errorf("content = %q, want suffix %q", user.Content, want)
	}
}

func TestModelsListsVision(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if string(out["vision"]) != "[]" {
			t.Errorf("vision = %s, want []", out["vision"])
		}
		if string(out["vision_tiers"]) != "[]" {
			t.Errorf("vision_tiers = %s, want []", out["vision_tiers"])
		}
	})
	t.Run("configured", func(t *testing.T) {
		cfg := strongConfig()
		cfg.VisionModels = []string{"strong-model"}
		srv := newTestServer(newFakeStore(), &fakeProvider{}, cfg)
		srv.strong = &fakeProvider{}
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Vision      []string `json:"vision"`
			VisionTiers []string `json:"vision_tiers"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Vision) != 1 || out.Vision[0] != "strong-model" {
			t.Errorf("vision = %v, want [strong-model]", out.Vision)
		}
		if len(out.VisionTiers) != 1 || out.VisionTiers[0] != "strong" {
			t.Errorf("vision_tiers = %v, want [strong]", out.VisionTiers)
		}
	})
}

// ---- stream deltas ------------------------------------------------------------

// TestTurnStart_PublishesOrderedDeltasAndTerminal pins the live channel
// beside the row: one chunk envelope per throttled tick on
// chat.<session_id> addressed to the session owner, then a terminal
// envelope, while the row still lands done with the full text.
func TestTurnStart_PublishesOrderedDeltasAndTerminal(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{
		script: [][2]string{{"hel", "h"}, {"hello wo", "h"}, {"hello world", "h thought"}},
		gap:    progressWriteInterval + 200*time.Millisecond,
		result: provider.Result{Content: "hello world", Reasoning: "h thought", InputTokens: 10, OutputTokens: 5, FinishReason: "stop"},
	}
	srv := newTestServer(store, prov, testConfig())
	pub := &fakePublisher{}
	srv.publish = pub.publish

	id, err := startTurn(t, srv, `{"session_id":"s1"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := waitStatus(t, store, id, "done")
	if done.Content != "hello world" || done.Thinking != "h thought" {
		t.Errorf("row = %q/%q, want the full streamed text", done.Content, done.Thinking)
	}

	// The terminal envelope is published after the terminal row write,
	// so poll for the full set: three chunks plus the terminal.
	all := waitPublished(t, pub, 4)
	for _, ev := range all {
		if ev.channel != "chat.s1" {
			t.Errorf("channel = %q, want chat.s1", ev.channel)
		}
		if ev.recipient != "u1" {
			t.Errorf("recipient = %q, want the session owner", ev.recipient)
		}
		if ev.env.StreamID != id {
			t.Errorf("stream_id = %q, want the message id", ev.env.StreamID)
		}
	}

	chunks := pub.chunks()
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3", len(chunks))
	}
	for i, want := range []struct {
		seq   int
		delta string
	}{{1, "hel"}, {2, "lo wo"}, {3, "rld"}} {
		if chunks[i].env.Seq != want.seq || chunks[i].env.Delta != want.delta || chunks[i].env.Done {
			t.Errorf("chunk %d = %+v, want seq %d delta %q done=false", i, chunks[i].env, want.seq, want.delta)
		}
	}

	terminals := pub.terminals()
	if len(terminals) != 1 {
		t.Fatalf("terminal envelopes = %d, want 1", len(terminals))
	}
	if terminals[0].env.Seq != 4 || !terminals[0].env.Done || terminals[0].env.Delta != "" {
		t.Errorf("terminal = %+v, want seq 4 done=true with no delta", terminals[0].env)
	}
}

// TestTurnStart_PublishesTerminalOnError pins that a failed turn still
// closes the stream: the row lands error and one terminal envelope goes
// out, so a subscriber does not wait on a dead turn.
func TestTurnStart_PublishesTerminalOnError(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	srv := newTestServer(store, &fakeProvider{err: errors.New("boom")}, testConfig())
	pub := &fakePublisher{}
	srv.publish = pub.publish

	id, err := startTurn(t, srv, `{"session_id":"s1"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := waitStatus(t, store, id, "error"); got.Error != "boom" {
		t.Errorf("row error = %q, want boom", got.Error)
	}

	all := waitPublished(t, pub, 1)
	if len(all) != 1 {
		t.Fatalf("published = %d, want only the terminal envelope", len(all))
	}
	if all[0].channel != "chat.s1" || all[0].recipient != "u1" {
		t.Errorf("terminal addressed %+v, want chat.s1 to u1", all[0])
	}
	if all[0].env.StreamID != id || !all[0].env.Done {
		t.Errorf("terminal = %+v, want stream_id with done=true", all[0].env)
	}
}

// TestTurnStop_PublishesNoTerminal pins that stopping a turn leaves the
// stream without a worker terminal: the stop handler marks the row
// stopped itself, and the cancelled worker writes nothing more — no row
// write and no envelope.
func TestTurnStop_PublishesNoTerminal(t *testing.T) {
	store := newFakeStore()
	store.sessions["s1"] = &Session{ID: "s1", UserID: "u1"}
	prov := &fakeProvider{release: make(chan struct{}), result: provider.Result{Content: "late"}}
	srv := newTestServer(store, prov, testConfig())
	pub := &fakePublisher{}
	srv.publish = pub.publish
	ctx := humanCtx("u1", "g1", &unlimited, &unlimited)

	raw, err := srv.turnStart(ctx, []byte(`{"session_id":"s1"}`))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(raw, &started)

	// Let the worker write its partial progress (and its chunk) first.
	deadline := time.Now().Add(5 * time.Second)
	for (store.progressCount() == 0 || len(pub.chunks()) == 0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := srv.turnStop(ctx, []byte(fmt.Sprintf(`{"message_id":%q}`, started.MessageID))); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := store.get(started.MessageID); got.Status != "stopped" {
		t.Fatalf("row = %q, want stopped", got.Status)
	}

	close(prov.release)
	time.Sleep(300 * time.Millisecond)
	if n := len(pub.terminals()); n != 0 {
		t.Errorf("terminal envelopes = %d, want none after a stop", n)
	}
	if got := store.get(started.MessageID); got.Status != "stopped" {
		t.Errorf("row = %q after release, want stopped still", got.Status)
	}
}

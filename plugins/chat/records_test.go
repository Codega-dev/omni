package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// ---- what a turn records ----------------------------------------------------------

const toolsAB = `[{"name":"a","description":"A","parameters":{"type":"object"}},{"name":"b","description":"B"}]`

func requestRows(store *fakeStore) map[string]TurnRequest {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := map[string]TurnRequest{}
	for id, r := range store.requests {
		out[id] = r
	}
	return out
}

func TestTurnRecord_FirstTurnCreatesRequestRow(t *testing.T) {
	store := seatStore()
	srv := newTestServer(store, &fakeProvider{result: provider.Result{Content: "x"}}, testConfig())

	id, err := startTurn(t, srv, `{"session_id":"s1","system":"turn-sys","tools":`+toolsAB+`}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := waitStatus(t, store, id, "done")
	rows := requestRows(store)
	if len(rows) != 1 {
		t.Fatalf("request rows = %d, want 1", len(rows))
	}
	r, ok := rows[done.RequestID]
	if !ok {
		t.Fatalf("assistant row request_id = %q, not the created row", done.RequestID)
	}
	if r.UserID != "u1" || r.SystemPrompt != "cfg-sys" || r.TurnSystem != "turn-sys" || r.ReasoningEffort != "" {
		t.Errorf("request row = %+v", r)
	}
	if r.Digest == "" || r.ToolsDigest == "" {
		t.Errorf("digests = %q / %q, want both", r.Digest, r.ToolsDigest)
	}
	if done.Model != "cfg-model" || done.Tier != "" {
		t.Errorf("model/tier = %q/%q, want cfg-model and the default seat", done.Model, done.Tier)
	}
}

func TestTurnRecord_SameRequestReusesRow(t *testing.T) {
	store := seatStore()
	cfg := testConfig()
	cfg.Models = "other=Other"
	srv := newTestServer(store, &fakeProvider{result: provider.Result{Content: "x"}}, cfg)
	body := `{"session_id":"s1","system":"turn-sys","tools":` + toolsAB + `}`

	first, err := startTurn(t, srv, body)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	a := waitStatus(t, store, first, "done")

	// The second turn has a longer transcript and a different model:
	// neither enters the digest, so the row is reused, from the cache.
	second, err := startTurn(t, srv, `{"session_id":"s1","model":"other","system":"turn-sys","tools":`+toolsAB+`}`)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	b := waitStatus(t, store, second, "done")
	if len(requestRows(store)) != 1 {
		t.Fatalf("request rows = %d, want 1", len(requestRows(store)))
	}
	if a.RequestID == "" || b.RequestID != a.RequestID {
		t.Errorf("request ids = %q, %q, want one shared id", a.RequestID, b.RequestID)
	}
	if store.findRequests != 1 {
		t.Errorf("FindTurnRequest calls = %d, want 1 (the second turn hits the cache)", store.findRequests)
	}

	// A fresh process has no cache: it finds the stored row by digest.
	fresh := newTestServer(store, &fakeProvider{result: provider.Result{Content: "y"}}, cfg)
	third, err := startTurn(t, fresh, body)
	if err != nil {
		t.Fatalf("third: %v", err)
	}
	if c := waitStatus(t, store, third, "done"); c.RequestID != a.RequestID {
		t.Errorf("fresh process request id = %q, want %q", c.RequestID, a.RequestID)
	}
	if len(requestRows(store)) != 1 {
		t.Errorf("request rows = %d after a fresh process, want 1", len(requestRows(store)))
	}
}

func TestTurnRecord_ChangedToolsCreatesSecondRow(t *testing.T) {
	store := seatStore()
	srv := newTestServer(store, &fakeProvider{result: provider.Result{Content: "x"}}, testConfig())

	first, err := startTurn(t, srv, `{"session_id":"s1","tools":`+toolsAB+`}`)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	a := waitStatus(t, store, first, "done")
	second, err := startTurn(t, srv, `{"session_id":"s1","tools":[{"name":"a","description":"A","parameters":{"type":"object"}}]}`)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	b := waitStatus(t, store, second, "done")

	rows := requestRows(store)
	if len(rows) != 2 {
		t.Fatalf("request rows = %d, want 2", len(rows))
	}
	if a.RequestID == b.RequestID {
		t.Fatal("a changed tool list reused the request row")
	}
	if rows[a.RequestID].ToolsDigest == rows[b.RequestID].ToolsDigest {
		t.Error("tools_digest did not change with the tool list")
	}
}

func TestTurnRecord_StrongSeat(t *testing.T) {
	store := seatStore()
	cfg := strongConfig()
	cfg.Default.ReasoningEffort = "default"
	cfg.Strong.ReasoningEffort = "high"
	srv := newTestServer(store, &fakeProvider{}, cfg)
	srv.strong = &fakeProvider{result: provider.Result{Content: "big"}}

	id, err := startTurn(t, srv, `{"session_id":"s1","tier":"strong"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := waitStatus(t, store, id, "done")
	if done.Model != "strong-model" || done.Tier != "strong" {
		t.Errorf("model/tier = %q/%q, want strong-model/strong", done.Model, done.Tier)
	}
	if r := requestRows(store)[done.RequestID]; r.ReasoningEffort != "high" {
		t.Errorf("reasoning_effort = %q, want the strong seat's high", r.ReasoningEffort)
	}
}

func TestTurnRecord_FailingStoreStillRunsTurn(t *testing.T) {
	store := seatStore()
	store.turnRequestErr = errors.New("no such table")
	prov := &fakeProvider{result: provider.Result{Content: "fine"}}
	srv := newTestServer(store, prov, testConfig())

	id, err := startTurn(t, srv, `{"session_id":"s1","tools":`+toolsAB+`}`)
	if err != nil {
		t.Fatalf("start: %v, want the turn to run", err)
	}
	done := waitStatus(t, store, id, "done")
	if done.RequestID != "" {
		t.Errorf("request_id = %q, want empty", done.RequestID)
	}
	if done.Content != "fine" || prov.calls != 1 {
		t.Errorf("content = %q calls = %d, want the turn run", done.Content, prov.calls)
	}
	if done.Model != "cfg-model" {
		t.Errorf("model = %q", done.Model)
	}
}

func TestTurnRecord_FinishReason(t *testing.T) {
	store := seatStore()
	srv := newTestServer(store, &fakeProvider{result: provider.Result{Content: "x", FinishReason: "length"}}, testConfig())
	id, err := startTurn(t, srv, `{"session_id":"s1"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if done := waitStatus(t, store, id, "done"); done.FinishReason != "length" {
		t.Errorf("finish_reason = %q, want length", done.FinishReason)
	}
}

func TestTurnRecord_FailedRowKeepsModelAndTier(t *testing.T) {
	store := seatStore()
	srv := newTestServer(store, &fakeProvider{}, strongConfig())
	srv.strong = &fakeProvider{err: errors.New("boom")}
	id, err := startTurn(t, srv, `{"session_id":"s1","tier":"strong"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if m := waitStatus(t, store, id, "error"); m.Model != "strong-model" || m.Tier != "strong" {
		t.Errorf("failed row model/tier = %q/%q, want strong-model/strong", m.Model, m.Tier)
	}
}

func TestTurnRecord_StoppedAndInterruptedRowsKeepModelAndTier(t *testing.T) {
	store := seatStore()
	strong := &fakeProvider{release: make(chan struct{})}
	srv := newTestServer(store, &fakeProvider{}, strongConfig())
	srv.strong = strong
	defer close(strong.release)

	id, err := startTurn(t, srv, `{"session_id":"s1","tier":"strong"}`)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	// Interrupted: the restart sweep marks the streaming row error.
	store.mu.Lock()
	store.messages["m-orphan"] = &ChatMessage{ID: "m-orphan", SessionID: "s0", UserID: "u1", Role: "assistant", Status: "streaming", Model: "cfg-model"}
	store.mu.Unlock()
	if _, err := srv.turnStop(humanCtx("u1", "g1", &unlimited, &unlimited), []byte(fmt.Sprintf(`{"message_id":%q}`, id))); err != nil {
		t.Fatalf("stop: %v", err)
	}
	srv.interruptStreaming(srv.rootCtx)
	time.Sleep(20 * time.Millisecond)

	if m := store.get(id); m.Status != "stopped" || m.Model != "strong-model" || m.Tier != "strong" {
		t.Errorf("stopped row = %s %q/%q, want stopped strong-model/strong", m.Status, m.Model, m.Tier)
	}
	if m := store.get("m-orphan"); m.Status != "error" || m.Model != "cfg-model" {
		t.Errorf("interrupted row = %s %q, want error with its model kept", m.Status, m.Model)
	}
}

// ---- the shipped fragment ----------------------------------------------------------

// TestVocabulary_DeclaresTurnRecords parses the embedded fragment (with a
// stub Users table for its owner keys) and checks the columns and table
// this plugin writes are declared, every new column nullable.
func TestVocabulary_DeclaresTurnRecords(t *testing.T) {
	src := "table Users {\n  id uuid pk\n}\n" + vocabulary
	schema, err := parser.Parse("chat.dsl", []byte(src))
	if err != nil {
		t.Fatalf("parse chat.dsl: %v", err)
	}
	field := func(table, name string) *ir.FieldDef {
		t.Helper()
		tbl, ok := schema.Tables[table]
		if !ok {
			t.Fatalf("table %s not declared", table)
		}
		f, ok := tbl.FieldsByName[name]
		if !ok {
			t.Fatalf("%s.%s not declared", table, name)
		}
		if f.Description == "" {
			t.Errorf("%s.%s has no description", table, name)
		}
		return f
	}

	for _, name := range []string{"model", "tier", "request_id", "finish_reason", "outcome"} {
		if f := field("ChatMessages", name); !f.Nullable || f.Default != "" {
			t.Errorf("ChatMessages.%s nullable=%v default=%q, want nullable with no default", name, f.Nullable, f.Default)
		}
	}
	if ref := field("ChatMessages", "request_id").References; ref == nil || ref.Table != "ChatTurnRequests" || ref.Field != "id" {
		t.Errorf("request_id references %+v, want ChatTurnRequests.id", ref)
	}
	if got := field("ChatMessages", "outcome").Type.EnumValues; fmt.Sprint(got) != "[ok error declined]" {
		t.Errorf("outcome values = %v, want ok, error, declined", got)
	}

	for _, name := range []string{"id", "user_id", "digest", "system_prompt", "turn_system", "tools", "tools_digest", "reasoning_effort"} {
		field("ChatTurnRequests", name)
	}
	if f := field("ChatTurnRequests", "tools"); f.Type.Base != "jsonb" {
		t.Errorf("tools type = %v, want jsonb", f.Type.Base)
	}
	for _, name := range []string{"user_id", "digest", "tools_digest"} {
		if !field("ChatTurnRequests", name).Filterable {
			t.Errorf("ChatTurnRequests.%s is not filterable", name)
		}
	}
	d := schema.Tables["ChatTurnRequests"].Directives
	if !d.Timestamps || d.Personal != "user_id" {
		t.Errorf("ChatTurnRequests directives = %+v, want @timestamps and @personal(user_id)", d)
	}
}

func TestFragmentHasAttachmentAndTabColumns(t *testing.T) {
	src := "table Users {\n  id uuid pk\n}\n" + vocabulary
	schema, err := parser.Parse("chat.dsl", []byte(src))
	if err != nil {
		t.Fatalf("parse chat.dsl: %v", err)
	}
	get := func(table, name string) *ir.FieldDef {
		t.Helper()
		f, ok := schema.Tables[table].FieldsByName[name]
		if !ok {
			t.Fatalf("%s.%s not declared", table, name)
		}
		if !f.Nullable {
			t.Errorf("%s.%s is not nullable", table, name)
		}
		return f
	}
	if f := get("ChatMessages", "attachments"); f.Type.Base != "jsonb" {
		t.Errorf("attachments type = %v, want jsonb", f.Type.Base)
	}
	if f := get("ChatSessions", "open_scope"); f.Type.Base != "text" || !f.Filterable {
		t.Errorf("open_scope type=%v filterable=%v, want filterable text", f.Type.Base, f.Filterable)
	}
	if f := get("ChatSessions", "tab_order"); f.Type.Base != "int" || !f.Sortable {
		t.Errorf("tab_order type=%v sortable=%v, want sortable int", f.Type.Base, f.Sortable)
	}
}

// TestVocabulary_DeclaresChatChannel pins the stream-delta channel
// family: chat.* with granted access, so the worker's addressed chunk
// publishes and the chat_user subscribes authorize under the channel
// grants.
func TestVocabulary_DeclaresChatChannel(t *testing.T) {
	src := "table Users {\n  id uuid pk\n}\n" + vocabulary
	schema, err := parser.Parse("chat.dsl", []byte(src))
	if err != nil {
		t.Fatalf("parse chat.dsl: %v", err)
	}
	for _, c := range schema.Channels {
		if c.Name != "chat.*" {
			t.Errorf("channel %q declared, want only the chat.* family", c.Name)
			continue
		}
		if c.Access != ir.ChannelGranted {
			t.Errorf("chat.* access = %q, want granted", c.Access)
		}
		if c.Description == "" {
			t.Error("chat.* has no description")
		}
		return
	}
	t.Error("chat.* not declared")
}

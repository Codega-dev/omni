package main

import (
	"fmt"
	"testing"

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

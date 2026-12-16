package schema_test

import (
	"testing"

	"example.com/omni/gen/parser"
)

// TestConversationsDeclared pins the core Conversations vocabulary: the
// chat ticket kind with its six columns, the turn table beside every
// model-written comment (@scoped, not audited, one row per comment), and
// the absence of the plugin's own block names — the chat plugin's
// fragment declares Chats and CommentDetails, and a fragment that
// declares a block takes it from its owner, so core must not declare
// either.
func TestConversationsDeclared(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}

	kind, ok := s.Tables["Conversations"]
	if !ok {
		t.Fatal("no Conversations table in the schema")
	}
	if kind.Ticket == nil {
		t.Error("Conversations is declared but not as a ticket kind")
	}
	wantCols := map[string]string{
		"model":             "text",
		"open_scope":        "text",
		"tab_order":         "int",
		"summary":           "text",
		"source_session_id": "uuid",
		"source_created_at": "timestamptz",
	}
	// The parser seeds every ticket block with its anchor id; the six
	// declared columns are the rest.
	declared := 0
	for _, f := range kind.Fields {
		if f.Name != "id" {
			declared++
		}
	}
	if declared != len(wantCols) {
		t.Errorf("Conversations declares %d columns besides id, want %d", declared, len(wantCols))
	}
	for name, wantType := range wantCols {
		f, ok := kind.FieldsByName[name]
		if !ok {
			t.Errorf("Conversations is missing column %s", name)
			continue
		}
		if f.Type.Base != wantType {
			t.Errorf("Conversations.%s is %s, want %s", name, f.Type.Base, wantType)
		}
		if !f.Nullable {
			t.Errorf("Conversations.%s must be nullable", name)
		}
		if f.Description == "" {
			t.Errorf("Conversations.%s has no description", name)
		}
	}
	src, ok := kind.FieldsByName["source_session_id"]
	if ok {
		if !src.Unique {
			t.Error("Conversations.source_session_id must be unique — a session is copied at most once")
		}
		if src.References != nil {
			t.Errorf("Conversations.source_session_id references %s.%s — it is a plain column with no reference, core must not point at plugin tables",
				src.References.Table, src.References.Field)
		}
	}

	tt, ok := s.Tables["TicketCommentTurns"]
	if !ok {
		t.Fatal("no TicketCommentTurns table in the schema")
	}
	if !tt.Directives.Scoped {
		t.Error("TicketCommentTurns must be @scoped")
	}
	if !tt.Directives.Timestamps {
		t.Error("TicketCommentTurns must be @timestamps")
	}
	if tt.Directives.Audited {
		t.Error("TicketCommentTurns must not be audited — the streaming turn rewrites draft_body about every 300 ms")
	}
	cid, ok := tt.FieldsByName["comment_id"]
	if !ok {
		t.Fatal("TicketCommentTurns is missing comment_id")
	}
	if !cid.Unique {
		t.Error("TicketCommentTurns.comment_id must be unique — at most one turn row per comment")
	}
	if cid.References == nil || cid.References.Table != "TicketComments" || cid.References.Field != "id" {
		t.Errorf("TicketCommentTurns.comment_id must reference TicketComments.id, got %+v", cid.References)
	}

	owners := blockOwners(t)
	for _, name := range []string{"Chats", "CommentDetails"} {
		if file, dup := owners[name]; dup {
			t.Errorf("%s is declared in %s — the chat plugin's fragment owns that block; core must not declare it", name, file)
		}
	}
}
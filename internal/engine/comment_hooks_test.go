package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

// commentFixture is the shipped schema plus a stub source holding one
// ticket in group P with a child group A and a sibling-of-A group B, and
// a second ticket, so each hook's refusal is driven through the real
// column set.
type commentFixture struct {
	s  ir.Schema
	ds *stubSource
	h  *Hooks
}

func newCommentFixture(t *testing.T) *commentFixture {
	t.Helper()
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	ds := &stubSource{rows: map[string][]map[string]any{
		"Groups": {
			{"id": "g-p", "path": "p"},
			{"id": "g-a", "path": "p.a"},
			{"id": "g-b", "path": "p.b"},
			{"id": "g-x", "path": "x"},
		},
		"Tickets": {
			{"id": "t-1", "group_id": "g-p"},
			{"id": "t-2", "group_id": "g-p"},
		},
		"TicketComments": {
			{"id": "c-1", "ticket_id": "t-1", "group_id": "g-p", "audience": "group", "audience_group_id": "g-p", "body": "note"},
			{"id": "c-2", "ticket_id": "t-2", "group_id": "g-p", "audience": "group", "audience_group_id": "g-p", "body": "other"},
			{"id": "c-ext", "ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "hello", "author_id": "u-1"},
		},
	}}
	h := NewHooks()
	RegisterBuiltinHooks(s, ds, h)
	return &commentFixture{s: s, ds: ds, h: h}
}

func (f *commentFixture) create(ctx context.Context, table string, in map[string]any) error {
	return f.h.RunBeforeCreate(ctx, f.s.Tables[table], in)
}

func (f *commentFixture) update(ctx context.Context, table string, id any, in map[string]any) error {
	return f.h.RunBeforeUpdate(ctx, f.s.Tables[table], id, in)
}

func humanCtx() context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: "u-1", Kind: "human"})
}

func wantErr(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("error = %v, want one containing %q", err, sub)
	}
}

func TestCommentHooks_GroupStampedFromTicket(t *testing.T) {
	f := newCommentFixture(t)
	in := map[string]any{"ticket_id": "t-1", "body": "x", "author_id": "u-1", "group_id": "g-p"}
	if err := f.create(humanCtx(), "TicketComments", in); err != nil {
		t.Fatal(err)
	}
	if in["audience"] != "group" || in["audience_group_id"] != "g-p" {
		t.Fatalf("stamped audience=%v group=%v, want group/g-p", in["audience"], in["audience_group_id"])
	}
}

func TestCommentHooks_GroupInsideSubtreeAllowed(t *testing.T) {
	f := newCommentFixture(t)
	in := map[string]any{"ticket_id": "t-1", "audience_group_id": "g-a", "group_id": "g-p"}
	if err := f.create(humanCtx(), "TicketComments", in); err != nil {
		t.Fatalf("descendant group refused: %v", err)
	}
}

func TestCommentHooks_ExternalWithGroupRefused(t *testing.T) {
	f := newCommentFixture(t)
	in := map[string]any{"ticket_id": "t-1", "audience": "external", "audience_group_id": "g-p", "group_id": "g-p"}
	wantErr(t, f.create(humanCtx(), "TicketComments", in), "external comment carries no audience_group_id")
}

func TestCommentHooks_GroupOutsideSubtreeRefused(t *testing.T) {
	f := newCommentFixture(t)
	for _, g := range []string{"g-x"} {
		in := map[string]any{"ticket_id": "t-1", "audience_group_id": g, "group_id": "g-p"}
		wantErr(t, f.create(humanCtx(), "TicketComments", in), "neither the ticket's group nor beneath it")
	}
	// A subtree ticket: the ticket's group is A, so its parent P and sibling B are outside.
	f.ds.rows["Tickets"] = append(f.ds.rows["Tickets"], map[string]any{"id": "t-a", "group_id": "g-a"})
	for _, g := range []string{"g-p", "g-b"} {
		in := map[string]any{"ticket_id": "t-a", "audience_group_id": g, "group_id": "g-a"}
		wantErr(t, f.create(humanCtx(), "TicketComments", in), "neither the ticket's group nor beneath it")
	}
}

func TestCommentHooks_ParentOnOtherTicketRefused(t *testing.T) {
	f := newCommentFixture(t)
	wantErr(t, f.create(humanCtx(), "TicketComments", map[string]any{"ticket_id": "t-1", "parent_id": "c-2", "group_id": "g-p"}), "belongs to another ticket")
	if err := f.create(humanCtx(), "TicketComments", map[string]any{"ticket_id": "t-1", "parent_id": "c-1", "group_id": "g-p"}); err != nil {
		t.Fatalf("same-ticket parent refused: %v", err)
	}
	wantErr(t, f.update(humanCtx(), "TicketComments", "c-1", map[string]any{"parent_id": "c-2"}), "belongs to another ticket")
}

func TestCommentHooks_AttachmentOnOtherTicketRefused(t *testing.T) {
	f := newCommentFixture(t)
	wantErr(t, f.create(humanCtx(), "TicketAttachments", map[string]any{"ticket_id": "t-1", "comment_id": "c-2", "group_id": "g-p"}), "belongs to another ticket")
	if err := f.create(humanCtx(), "TicketAttachments", map[string]any{"ticket_id": "t-1", "comment_id": "c-1", "group_id": "g-p"}); err != nil {
		t.Fatalf("same-ticket attachment refused: %v", err)
	}
	if err := f.create(humanCtx(), "TicketAttachments", map[string]any{"ticket_id": "t-1", "group_id": "g-p"}); err != nil {
		t.Fatalf("attachment without comment refused: %v", err)
	}
}

func TestCommentHooks_ResolutionStampsAndClears(t *testing.T) {
	f := newCommentFixture(t)
	in := map[string]any{"resolution": "resolved", "resolved_by": "someone-else"}
	if err := f.update(humanCtx(), "TicketComments", "c-1", in); err != nil {
		t.Fatal(err)
	}
	if in["resolved_by"] != "u-1" || in["resolved_at"] == nil {
		t.Fatalf("resolution not stamped from caller: %v", in)
	}
	clear := map[string]any{"resolution": nil}
	if err := f.update(humanCtx(), "TicketComments", "c-1", clear); err != nil {
		t.Fatal(err)
	}
	if v, ok := clear["resolved_by"]; !ok || v != nil {
		t.Fatalf("resolved_by not cleared: %v", clear)
	}
	if v, ok := clear["resolved_at"]; !ok || v != nil {
		t.Fatalf("resolved_at not cleared: %v", clear)
	}
	created := map[string]any{"ticket_id": "t-1", "resolution": "accepted", "group_id": "g-p"}
	if err := f.create(humanCtx(), "TicketComments", created); err != nil {
		t.Fatal(err)
	}
	if created["resolved_by"] != "u-1" || created["resolved_at"] == nil {
		t.Fatalf("create did not stamp resolution: %v", created)
	}
}

func TestCommentHooks_ExternalImmutable(t *testing.T) {
	f := newCommentFixture(t)
	for _, col := range externalImmutableColumns {
		err := f.update(humanCtx(), "TicketComments", "c-ext", map[string]any{col: "changed"})
		wantErr(t, err, "cannot change once sent")
	}
	// The same value is not a change; resolution columns remain editable.
	if err := f.update(humanCtx(), "TicketComments", "c-ext", map[string]any{"body": "hello"}); err != nil {
		t.Fatalf("unchanged body refused: %v", err)
	}
	if err := f.update(humanCtx(), "TicketComments", "c-ext", map[string]any{"resolution": "resolved"}); err != nil {
		t.Fatalf("resolution on external refused: %v", err)
	}
}

func TestCommentHooks_PluginPostsNotesOnly(t *testing.T) {
	f := newCommentFixture(t)
	plug := auth.WithUser(context.Background(), auth.User{ID: "p-1", Kind: "plugin"})
	wantErr(t, f.create(plug, "TicketComments", map[string]any{"ticket_id": "t-1", "audience": "external", "group_id": "g-p"}), "plugins post notes only")
	wantErr(t, f.update(plug, "TicketComments", "c-1", map[string]any{"audience": "external"}), "plugins post notes only")
	wantErr(t, f.update(plug, "TicketComments", "c-ext", map[string]any{"resolution": "resolved"}), "plugins post notes only")
	if err := f.create(plug, "TicketComments", map[string]any{"ticket_id": "t-1", "body": "note", "group_id": "g-p"}); err != nil {
		t.Fatalf("plugin note refused: %v", err)
	}
}

func TestCommentHooks_PluginFilesOutsidePartyComment(t *testing.T) {
	f := newCommentFixture(t)
	plug := auth.WithUser(context.Background(), auth.User{ID: "p-1", Kind: "plugin"})

	// (a) Create with author_id absent, author_address set → allowed, author_id absent after
	in := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": "ada@client.test"}
	if err := f.create(plug, "TicketComments", in); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !isNilValue(in["author_id"]) {
		t.Fatalf("author_id should be absent/nil after create, got %v", in["author_id"])
	}

	// (b) Same input with author_id p-1 → refused
	in2 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": "ada@client.test", "author_id": "p-1"}
	err := f.create(plug, "TicketComments", in2)
	wantErr(t, err, "plugins post notes only")

	// (c) Same input with another user's id u-1 → refused
	in3 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": "ada@client.test", "author_id": "u-1"}
	err = f.create(plug, "TicketComments", in3)
	wantErr(t, err, "plugins post notes only")

	// (d) Same input with neither author_id nor author_address → refused
	in4 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply"}
	err = f.create(plug, "TicketComments", in4)
	wantErr(t, err, "plugins post notes only")

	// (e) An explicit nil author_address does not qualify (fmt.Sprint(nil) is "<nil>").
	in5 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": nil}
	err = f.create(plug, "TicketComments", in5)
	wantErr(t, err, "plugins post notes only")

	// (f) A whitespace-only author_address does not qualify.
	in6 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": "   "}
	err = f.create(plug, "TicketComments", in6)
	wantErr(t, err, "plugins post notes only")

	// (g) A non-string author_address does not qualify.
	in7 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": 42}
	err = f.create(plug, "TicketComments", in7)
	wantErr(t, err, "plugins post notes only")

	// (h) An explicit nil author_id with a valid author_address qualifies.
	in8 := map[string]any{"ticket_id": "t-1", "group_id": "g-p", "audience": "external", "body": "customer reply", "author_name": "Ada Lovelace", "author_address": "ada@client.test", "author_id": nil}
	if err := f.create(plug, "TicketComments", in8); err != nil {
		t.Fatalf("explicit nil author_id with author_address refused: %v", err)
	}
	if !isNilValue(in8["author_id"]) {
		t.Fatalf("author_id should be nil after create, got %v", in8["author_id"])
	}
}

package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/internal/eventbus"
)

const (
	uidA = "11111111-1111-1111-1111-111111111111"
	uidB = "22222222-2222-2222-2222-222222222222"
	uidC = "33333333-3333-3333-3333-333333333333"
)

func TestParseMentions(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"none", "just a note", nil},
		{"one", "ping [@Ann](user:" + uidA + ") please", []string{uidA}},
		{"repeated", "[@Ann](user:" + uidA + ") and again [@Ann Lee](user:" + uidA + ")", []string{uidA}},
		{"two in order", "[@B](user:" + uidB + ") [@A](user:" + uidA + ")", []string{uidB, uidA}},
		{"upper-case uuid is canonicalised", "[@A](user:" + strings.ToUpper(uidA) + ")", []string{uidA}},
		{"no at sign", "[Ann](user:" + uidA + ")", nil},
		{"bad uuid", "[@Ann](user:not-a-uuid)", nil},
		{"short uuid", "[@Ann](user:1111)", nil},
		{"unclosed", "[@Ann](user:" + uidA, nil},
		{"other scheme", "[@Ann](https://x/" + uidA + ")", nil},
		{"malformed then good", "[@Ann(user:" + uidA + ") [@B](user:" + uidB + ")", []string{uidB}},
		{"label across newline", "[@An\nn](user:" + uidA + ")", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ParseMentions(c.body); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("ParseMentions(%q) = %v, want %v", c.body, got, c.want)
			}
		})
	}
}

func mentionFixture(t *testing.T) *commentFixture {
	f := newCommentFixture(t)
	f.ds.rows["Users"] = []map[string]any{
		{"id": uidA, "kind": "human", "disabled": false, "name": "Ann"},   // eligible
		{"id": uidB, "kind": "human", "disabled": false, "name": "Bob"},   // not a member
		{"id": uidC, "kind": "plugin", "disabled": false, "name": "Bot"},  // plugin
		{"id": "u-off", "kind": "human", "disabled": true, "name": "Off"}, // disabled
		{"id": "u-1", "kind": "human", "disabled": false, "name": "Author"},
	}
	f.ds.rows["Memberships"] = []map[string]any{
		{"id": "m1", "user_id": uidA, "group_id": "g-p"},
		{"id": "m2", "user_id": uidC, "group_id": "g-p"},
		{"id": "m3", "user_id": "u-off", "group_id": "g-p"},
		{"id": "m4", "user_id": "u-1", "group_id": "g-p"},
	}
	f.ds.rows["Tickets"][0]["title"] = "Broken login"
	f.ds.rows["TicketCommentMentions"] = nil
	f.ds.rows["Notifications"] = nil
	return f
}

func (f *commentFixture) afterCreate(ctx context.Context, row map[string]any) error {
	return f.h.RunAfterCreate(ctx, f.s.Tables["TicketComments"], row)
}

func TestMentions_FanOutToEligibleUsersOnly(t *testing.T) {
	f := mentionFixture(t)
	body := "see [@Ann](user:" + uidA + ") [@Bob](user:" + uidB + ") [@Bot](user:" + uidC + ") [@Off](user:u-off) [@Me](user:u-1)"
	body += " " + strings.Repeat("x", 200)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1", "body": body}
	f.ds.rows["Users"][4]["id"] = "u-1"
	if err := f.afterCreate(humanCtx(), row); err != nil {
		t.Fatal(err)
	}
	// Mention rows exist for every valid uuid link (u-off / u-1 are not uuids).
	if got := len(f.ds.rows["TicketCommentMentions"]); got != 3 {
		t.Fatalf("mention rows = %d, want 3 (A, B, C)", got)
	}
	notes := f.ds.rows["Notifications"]
	if len(notes) != 1 {
		t.Fatalf("notifications = %d, want 1 (only the eligible member): %v", len(notes), notes)
	}
	n := notes[0]
	checks := map[string]string{
		"recipient_id": uidA, "scope": "user", "severity": "info", "source": "tickets",
		"resource_type": "ticketcomments", "resource_id": "c-new",
		"title":      "Author mentioned you on Broken login",
		"action_url": "#/tickets/t-1/comments/c-new",
	}
	for k, want := range checks {
		if got := n[k]; got != want {
			t.Errorf("%s = %v, want %q", k, got, want)
		}
	}
	if got := len([]rune(n["body"].(string))); got != 140 {
		t.Errorf("body length = %d, want 140", got)
	}
}

func TestMentions_AuthorAndDisabledGetNothing(t *testing.T) {
	f := mentionFixture(t)
	// Make the author, a disabled user and a plugin all valid uuids.
	const uidAuthor = "44444444-4444-4444-4444-444444444444"
	const uidOff = "55555555-5555-5555-5555-555555555555"
	f.ds.rows["Users"] = append(f.ds.rows["Users"],
		map[string]any{"id": uidAuthor, "kind": "human", "disabled": false, "name": "Auth"},
		map[string]any{"id": uidOff, "kind": "human", "disabled": true})
	f.ds.rows["Memberships"] = append(f.ds.rows["Memberships"],
		map[string]any{"id": "m9", "user_id": uidAuthor, "group_id": "g-p"},
		map[string]any{"id": "m10", "user_id": uidOff, "group_id": "g-p"})
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": uidAuthor,
		"body": "[@Me](user:" + uidAuthor + ") [@Off](user:" + uidOff + ") [@Bot](user:" + uidC + ")"}
	if err := f.afterCreate(humanCtx(), row); err != nil {
		t.Fatal(err)
	}
	if n := len(f.ds.rows["Notifications"]); n != 0 {
		t.Fatalf("notifications = %d, want 0", n)
	}
}

func TestMentions_UnchangedBodyIsIdempotentAndRemovalDeletes(t *testing.T) {
	f := mentionFixture(t)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1",
		"body": "hi [@Ann](user:" + uidA + ")"}
	upd := func() error { return f.h.RunAfterUpdate(humanCtx(), f.s.Tables["TicketComments"], row) }
	if err := f.afterCreate(humanCtx(), row); err != nil {
		t.Fatal(err)
	}
	if err := upd(); err != nil {
		t.Fatal(err)
	}
	if err := upd(); err != nil {
		t.Fatal(err)
	}
	if m, n := len(f.ds.rows["TicketCommentMentions"]), len(f.ds.rows["Notifications"]); m != 1 || n != 1 {
		t.Fatalf("after re-saves mentions=%d notifications=%d, want 1 and 1", m, n)
	}
	row["body"] = "hi nobody"
	if err := upd(); err != nil {
		t.Fatal(err)
	}
	if m := len(f.ds.rows["TicketCommentMentions"]); m != 0 {
		t.Fatalf("mention row not removed: %d left", m)
	}
}

// mentionEventSource wraps the stub and records the events mention sync
// publishes, standing in for a data source that implements EventPublisher.
type mentionEventSource struct {
	*stubSource
	events []eventbus.Event
}

func (c *mentionEventSource) Publish(_ context.Context, e eventbus.Event) error {
	c.events = append(c.events, e)
	return nil
}

// mentionEventFixture is mentionFixture with the built-in hooks registered
// against a publishing source: the fixture's own hooks hold the plain
// stub, which publishes nothing.
func mentionEventFixture(t *testing.T) (*commentFixture, *mentionEventSource, *Hooks) {
	t.Helper()
	f := mentionFixture(t)
	src := &mentionEventSource{stubSource: f.ds}
	h := NewHooks()
	RegisterBuiltinHooks(f.s, src, h)
	return f, src, h
}

// mentionTableEvents keeps only the events of the mentions table.
func mentionTableEvents(src *mentionEventSource) []eventbus.Event {
	var out []eventbus.Event
	for _, e := range src.events {
		if e.ResourceType == "ticketcommentmentions" {
			out = append(out, e)
		}
	}
	return out
}

func TestMentions_PluginMentionPublishesInserted(t *testing.T) {
	f, src, h := mentionEventFixture(t)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1",
		"body": "hi [@Bot](user:" + uidC + ")"}
	if err := h.RunAfterCreate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	rows := f.ds.rows["TicketCommentMentions"]
	if len(rows) != 1 {
		t.Fatalf("mention rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if r["comment_id"] != "c-new" {
		t.Errorf("comment_id = %v, want c-new", r["comment_id"])
	}
	if r["user_id"] != uidC {
		t.Errorf("user_id = %v, want %s", r["user_id"], uidC)
	}
	evs := mentionTableEvents(src)
	if len(evs) != 1 {
		t.Fatalf("ticketcommentmentions events = %d, want 1: %+v", len(evs), evs)
	}
	e := evs[0]
	if e.EventType != "ticketcommentmentions.inserted" {
		t.Errorf("EventType = %q, want ticketcommentmentions.inserted", e.EventType)
	}
	if e.ResourceType != "ticketcommentmentions" {
		t.Errorf("ResourceType = %q, want ticketcommentmentions", e.ResourceType)
	}
	if e.GroupID != "g-p" {
		t.Errorf("GroupID = %q, want g-p", e.GroupID)
	}
	if e.ResourceID != r["id"] {
		t.Errorf("ResourceID = %q, want the row id %v", e.ResourceID, r["id"])
	}
}

func TestMentions_UnchangedMentionsPublishNothing(t *testing.T) {
	f, src, h := mentionEventFixture(t)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1",
		"body": "hi [@Bot](user:" + uidC + ")"}
	if err := h.RunAfterCreate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	if n := len(mentionTableEvents(src)); n != 1 {
		t.Fatalf("events after create = %d, want 1", n)
	}
	row["body"] = "still one note for [@Bot](user:" + uidC + ")"
	if err := h.RunAfterUpdate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	if n := len(mentionTableEvents(src)); n != 1 {
		t.Fatalf("events after unchanged re-save = %d, want 1 (no new event)", n)
	}
}

func TestMentions_AddedMentionPublishesInsertedForNewUserOnly(t *testing.T) {
	f, src, h := mentionEventFixture(t)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1",
		"body": "hi [@Bot](user:" + uidC + ")"}
	if err := h.RunAfterCreate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	before := len(mentionTableEvents(src))
	row["body"] = "hi [@Bot](user:" + uidC + ") and [@Ann](user:" + uidA + ")"
	if err := h.RunAfterUpdate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	evs := mentionTableEvents(src)
	if len(evs) != before+1 {
		t.Fatalf("events after adding a mention = %d, want %d (exactly one new)", len(evs), before+1)
	}
	e := evs[len(evs)-1]
	if e.EventType != "ticketcommentmentions.inserted" {
		t.Errorf("EventType = %q, want ticketcommentmentions.inserted", e.EventType)
	}
	wantID := ""
	for _, r := range f.ds.rows["TicketCommentMentions"] {
		if r["user_id"] == uidA {
			wantID, _ = r["id"].(string)
		}
	}
	if wantID == "" {
		t.Fatalf("no mention row for %s", uidA)
	}
	if e.ResourceID != wantID {
		t.Errorf("ResourceID = %q, want the uidA row id %q", e.ResourceID, wantID)
	}
}

func TestMentions_RemovedMentionPublishesDeleted(t *testing.T) {
	f, src, h := mentionEventFixture(t)
	row := map[string]any{"id": "c-new", "ticket_id": "t-1", "group_id": "g-p", "author_id": "u-1",
		"body": "hi [@Bot](user:" + uidC + ") and [@Ann](user:" + uidA + ")"}
	if err := h.RunAfterCreate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	removedID := ""
	for _, r := range f.ds.rows["TicketCommentMentions"] {
		if r["user_id"] == uidC {
			removedID, _ = r["id"].(string)
		}
	}
	if removedID == "" {
		t.Fatalf("no mention row for %s", uidC)
	}
	before := len(mentionTableEvents(src))
	row["body"] = "hi [@Ann](user:" + uidA + ")"
	if err := h.RunAfterUpdate(humanCtx(), f.s.Tables["TicketComments"], row); err != nil {
		t.Fatal(err)
	}
	evs := mentionTableEvents(src)
	if len(evs) != before+1 {
		t.Fatalf("events after removing a mention = %d, want %d (exactly one new)", len(evs), before+1)
	}
	e := evs[len(evs)-1]
	if e.EventType != "ticketcommentmentions.deleted" {
		t.Errorf("EventType = %q, want ticketcommentmentions.deleted", e.EventType)
	}
	if e.ResourceID != removedID {
		t.Errorf("ResourceID = %q, want the removed uidC row id %q", e.ResourceID, removedID)
	}
}

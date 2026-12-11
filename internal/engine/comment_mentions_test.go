package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"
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

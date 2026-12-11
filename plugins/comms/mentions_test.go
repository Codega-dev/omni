package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

func mentionFixture() (*mentionMailer, *captureSender, *fakeGQL) {
	g := newFakeGQL()
	g.notifications["N1"] = map[string]any{"id": "N1", "recipientId": "U2", "title": "Ada mentioned you", "body": "Look at this", "actionUrl": "#/tickets/T1", "resourceType": "ticketcomments"}
	g.notifications["N2"] = map[string]any{"id": "N2", "recipientId": "U2", "title": "other", "resourceType": "tickets"}
	g.users["U2"] = map[string]any{"id": "U2", "name": "Grace", "email": "grace@acme.test", "kind": "human", "disabled": false}
	snd := &captureSender{}
	srv := newServer(snd, "noreply@acme.test", "Acme", 50)
	return newMentionMailer(srv, g, "https://app.acme.test"), snd, g
}

func notifEvent(id string) plugin.Event {
	return plugin.Event{EventType: mentionEventType, ResourceType: "notifications", ResourceID: id}
}

func TestMentionMailSendsOncePerNotification(t *testing.T) {
	m, snd, g := mentionFixture()
	ctx := context.Background()
	for i := 0; i < 3; i++ { // the same event, redelivered
		if err := m.handle(ctx, notifEvent("N1")); err != nil {
			t.Fatal(err)
		}
	}
	if len(snd.sent) != 1 {
		t.Fatalf("sent %d mails, want 1", len(snd.sent))
	}
	got := snd.sent[0]
	if got.Subject != "Ada mentioned you" || got.To[0] != "grace@acme.test" ||
		!strings.Contains(got.Text, "Look at this") || !strings.Contains(got.Text, "https://app.acme.test/#/tickets/T1") {
		t.Fatalf("mail = %+v", got)
	}
	var rows int
	for _, r := range g.messages {
		if r["notificationId"] == "N1" {
			rows++
			if r["status"] != "sent" || r["direction"] != "out" {
				t.Fatalf("row = %v", r)
			}
		}
	}
	if rows != 1 {
		t.Fatalf("rows = %d", rows)
	}
	if rs := g.inputs("createCommRecipients"); len(rs) != 1 || rs[0]["address"] != "grace@acme.test" {
		t.Fatalf("recipients = %v", rs)
	}
}

func TestMentionMailSkipsOtherNoticesAndIneligibleUsers(t *testing.T) {
	m, snd, g := mentionFixture()
	ctx := context.Background()
	_ = m.handle(ctx, notifEvent("N2"))
	g.users["U2"]["disabled"] = true
	_ = m.handle(ctx, notifEvent("N1"))
	g.users["U2"]["disabled"] = false
	g.users["U2"]["kind"] = "plugin"
	_ = m.handle(ctx, notifEvent("N1"))
	g.users["U2"]["kind"] = "human"
	g.users["U2"]["email"] = ""
	_ = m.handle(ctx, notifEvent("N1"))
	if len(snd.sent) != 0 {
		t.Fatalf("sent = %v", snd.sent)
	}
}

func TestMentionMailRetriesOnlyAfterFailure(t *testing.T) {
	m, snd, _ := mentionFixture()
	ctx := context.Background()
	snd.err = errors.New("relay down")
	if err := m.handle(ctx, notifEvent("N1")); err == nil {
		t.Fatal("want the send error")
	}
	snd.err = nil
	if err := m.handle(ctx, notifEvent("N1")); err != nil {
		t.Fatal(err)
	}
	if err := m.handle(ctx, notifEvent("N1")); err != nil {
		t.Fatal(err)
	}
	if len(snd.sent) != 1 {
		t.Fatalf("sent %d, want exactly 1 after the retry", len(snd.sent))
	}
}

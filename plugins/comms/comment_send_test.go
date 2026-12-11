package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

type captureSender struct {
	sent []outgoingMail
	err  error
}

func (c *captureSender) Send(_ context.Context, m outgoingMail) error {
	if c.err != nil {
		return c.err
	}
	c.sent = append(c.sent, m)
	return nil
}

func callerCtx(groups ...string) context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "staff-1", Email: "staff@acme.test", GroupIDs: groups, Kind: "human"})
}

// commentFixture seeds a ticket T1 (group G1, owner U1) with an inbound
// message from a contact, an external comment CX and an internal one CI.
func commentFixture() (*server, *captureSender, *fakeGQL) {
	g := newFakeGQL()
	g.tickets["T1"] = map[string]any{"groupId": "G1", "title": "VPN down", "ownerUserId": "U1"}
	g.users["U1"] = map[string]any{"id": "U1", "name": "Olive Owner", "email": "olive@acme.test", "kind": "human", "disabled": false}
	g.users["U2"] = map[string]any{"id": "U2", "name": "Grace Hopper", "email": "grace@acme.test"}
	g.comments["CX"] = map[string]any{"id": "CX", "ticketId": "T1", "groupId": "G1", "audience": "external",
		"body": "Hi Ada, [@gh](user:U2) is on it.\n\n```omni-table\ntable: secrets\n```\n\n{{chart:x}}\n\nThanks"}
	g.comments["CI"] = map[string]any{"id": "CI", "ticketId": "T1", "groupId": "G1", "audience": "group", "body": "internal"}
	g.messages["<in-1@c>"] = map[string]string{"id": "m1", "ticketId": "T1", "mailbox": "support@acme.test",
		"direction": "in", "contactId": "K1", "createdAt": "2026-11-09T10:00:00Z"}
	g.messages["<out-1@x>"] = map[string]string{"id": "m2", "ticketId": "T1", "mailbox": "support@acme.test",
		"direction": "out", "createdAt": "2026-11-09T11:00:00Z"}
	g.contactRows["K1"] = map[string]string{"id": "K1", "address": "ada@client.test", "displayName": "Ada"}
	snd := &captureSender{}
	srv := newServer(snd, "default@acme.test", "Acme Support", 50)
	srv.threadLog = g
	return srv, snd, g
}

func callJSON(t *testing.T, fn func(context.Context, []byte) ([]byte, error), ctx context.Context, in any) ([]byte, error) {
	t.Helper()
	b, _ := json.Marshal(in)
	return fn(ctx, b)
}

func TestCommentSendThreadsRendersAndRecords(t *testing.T) {
	srv, snd, g := commentFixture()
	out, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{
		"commentId": "CX", "to": []string{"ada@client.test"}, "cc": []string{"boss@client.test"}})
	if err != nil {
		t.Fatal(err)
	}
	var resp commentSendResponse
	_ = json.Unmarshal(out, &resp)
	if resp.Status != "sent" || resp.MessageID == "" || len(snd.sent) != 1 {
		t.Fatalf("resp = %+v sent = %d", resp, len(snd.sent))
	}
	m := snd.sent[0]
	if m.FromAddr != "support@acme.test" || m.Subject != "Re: VPN down" {
		t.Fatalf("from/subject = %q / %q", m.FromAddr, m.Subject)
	}
	if m.InReplyTo != "<out-1@x>" || strings.Join(m.References, " ") != "<in-1@c> <out-1@x>" {
		t.Fatalf("threading = %q %v", m.InReplyTo, m.References)
	}
	for _, bad := range []string{"omni-table", "secrets", "{{", "user:", "chart"} {
		if strings.Contains(m.Text, bad) || strings.Contains(m.HTML, bad) {
			t.Errorf("rendered mail leaks %q:\n%s\n%s", bad, m.Text, m.HTML)
		}
	}
	if !strings.Contains(m.Text, "@Grace Hopper is on it") || !strings.Contains(m.Text, "Thanks") {
		t.Errorf("text = %q", m.Text)
	}
	if strings.Count(m.Text, "\n") > 6 || strings.Contains(m.Text, "internal") {
		t.Errorf("text carries more than the body: %q", m.Text)
	}
	row := g.messages[resp.MessageID]
	if row["commentId"] != "CX" || row["status"] != "sent" || row["direction"] != "out" || row["ticketId"] != "T1" {
		t.Fatalf("message row = %v", row)
	}
	rs := g.inputs("createCommRecipients")
	if len(rs) != 2 || rs[0]["kind"] != "to" || rs[0]["address"] != "ada@client.test" || rs[1]["kind"] != "cc" {
		t.Fatalf("recipients = %v", rs)
	}
}

func TestCommentSendRefusals(t *testing.T) {
	srv, snd, g := commentFixture()
	to := []string{"ada@client.test"}

	if _, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{"commentId": "CI", "to": to}); err == nil ||
		!strings.Contains(err.Error(), "external") {
		t.Fatalf("group-audience comment: err = %v", err)
	}
	// A caller outside the comment's group cannot even see it.
	if _, err := callJSON(t, srv.commentSend, callerCtx("OTHER"), map[string]any{"commentId": "CX", "to": to}); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("foreign caller: err = %v", err)
	}
	// No thread mailbox and no group mailbox.
	delete(g.messages, "<in-1@c>")
	delete(g.messages, "<out-1@x>")
	if _, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{"commentId": "CX", "to": to}); err == nil ||
		!strings.Contains(err.Error(), "no mailbox to send from") {
		t.Fatalf("no mailbox: err = %v", err)
	}
	// The group's mailbox is the fallback.
	g.mailboxes = []map[string]any{{"address": "group@acme.test"}}
	if _, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{"commentId": "CX", "to": to}); err != nil {
		t.Fatal(err)
	}
	if len(snd.sent) != 1 || snd.sent[0].FromAddr != "group@acme.test" || snd.sent[0].InReplyTo != "" {
		t.Fatalf("fallback send = %+v", snd.sent)
	}
	if _, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{"commentId": "CX", "to": []string{}}); err == nil {
		t.Fatal("no recipient must refuse")
	}
}

func TestCommentSendFailureRecordedAndReturned(t *testing.T) {
	srv, snd, g := commentFixture()
	snd.err = errors.New("relay down")
	_, err := callJSON(t, srv.commentSend, callerCtx("G1"), map[string]any{"commentId": "CX", "to": []string{"ada@client.test"}})
	if err == nil {
		t.Fatal("want the relay error")
	}
	var failed int
	for _, r := range g.messages {
		if r["status"] == "failed" && r["error"] == "relay down" {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("failed rows = %d", failed)
	}
}

func TestPartiesUnionDeduplicated(t *testing.T) {
	srv, _, g := commentFixture()
	// The owner also wrote in as a contact: one entry, not two.
	g.contactRows["K2"] = map[string]string{"id": "K2", "address": "Olive@acme.test", "displayName": "Olive"}
	g.messages["<in-2@c>"] = map[string]string{"id": "m3", "ticketId": "T1", "direction": "in", "contactId": "K2", "createdAt": "2026-11-09T12:00:00Z"}
	g.messages["<in-3@c>"] = map[string]string{"id": "m4", "ticketId": "T1", "direction": "in", "contactId": "K1", "createdAt": "2026-11-09T13:00:00Z"}
	out, err := callJSON(t, srv.parties, callerCtx("G1"), map[string]any{"ticketId": "T1"})
	if err != nil {
		t.Fatal(err)
	}
	var resp partiesResponse
	_ = json.Unmarshal(out, &resp)
	if resp.Mailbox != "support@acme.test" || len(resp.Parties) != 2 ||
		resp.Parties[0].Address != "olive@acme.test" || resp.Parties[1].Address != "ada@client.test" {
		t.Fatalf("resp = %+v", resp)
	}
	// A plugin-kind owner is not a party.
	g.users["U1"]["kind"] = "plugin"
	out, _ = callJSON(t, srv.parties, callerCtx("G1"), map[string]any{"ticketId": "T1"})
	_ = json.Unmarshal(out, &resp)
	if len(resp.Parties) != 2 || resp.Parties[0].Address == "olive@acme.test" && resp.Parties[0].Name == "Olive Owner" {
		t.Fatalf("plugin owner leaked: %+v", resp)
	}
}

func TestMessageRawReturnsFile(t *testing.T) {
	srv, _, g := commentFixture()
	g.messages["<in-1@c>"]["rawFileId"] = "F9"
	out, err := callJSON(t, srv.messageRaw, callerCtx("G1"), map[string]any{"messageId": "m1"})
	if err != nil || !strings.Contains(string(out), `"F9"`) {
		t.Fatalf("out = %s err = %v", out, err)
	}
	if _, err := callJSON(t, srv.messageRaw, callerCtx("G1"), map[string]any{"messageId": "<in-1@c>"}); err != nil {
		t.Fatalf("by Message-ID: %v", err)
	}
	if _, err := callJSON(t, srv.messageRaw, callerCtx("OTHER"), map[string]any{"messageId": "m1"}); err == nil {
		t.Fatal("foreign caller must not read the original")
	}
}

func TestSendCarriesThreadingHeaders(t *testing.T) {
	snd := &captureSender{}
	srv := newServer(snd, "from@acme.test", "", 50)
	_, err := callJSON(t, srv.send, context.Background(), map[string]any{
		"to": []string{"a@b.test"}, "subject": "s", "text": "t",
		"inReplyTo": "<p@x>", "references": []string{"<o@x>", "<p@x>"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := buildMessage(snd.sent[0])
	for _, want := range []string{"In-Reply-To: <p@x>\r\n", "References: <o@x> <p@x>\r\n"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("message lacks %q:\n%s", want, raw)
		}
	}
}

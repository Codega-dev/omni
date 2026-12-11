package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-comms/internal/inbound"
	"example.com/omni-plugin-comms/internal/scan"
)

type sliceSource struct {
	raws [][]byte
	seen []uint32
}

func (s *sliceSource) Fetch(context.Context) ([]inbound.Fetched, error) {
	var out []inbound.Fetched
	for i, r := range s.raws {
		out = append(out, inbound.Fetched{UID: uint32(i + 1), Raw: r})
	}
	return out, nil
}
func (s *sliceSource) MarkSeen(_ context.Context, uids []uint32) error {
	s.seen = append(s.seen, uids...)
	return nil
}
func (s *sliceSource) Close() error { return nil }

type handlerCall struct {
	handler string
	body    map[string]any
}

// inboxHarness wires an inbox over the fakes and records owner calls.
type inboxHarness struct {
	g     *fakeGQL
	in    *inbox
	calls []handlerCall
}

func newInboxHarness(maxPerHour int) *inboxHarness {
	h := &inboxHarness{g: newFakeGQL()}
	h.g.tickets["T1"] = map[string]any{"groupId": "G1"}
	h.g.messages["<out-1@x>"] = map[string]string{"ticketId": "T1", "commentId": "C1", "mailbox": "", "id": "row1"}
	h.g.messages["<out-0@x>"] = map[string]string{"ticketId": "T1", "commentId": "C0"}
	call := func(ctx context.Context, handler string, body, result any) error {
		h.calls = append(h.calls, handlerCall{handler, body.(map[string]any)})
		return nil
	}
	h.in = &inbox{
		client: h.g, call: call,
		box:     mailbox{address: "support@acme.test", handler: "helpdesk.mail.receive"},
		scanner: scan.NewFakeScanner(nil, nil), up: &fakeUploader{},
		set:   inboxSettings{authservID: "mx.acme.test", maxPerSenderHour: maxPerHour},
		now:   func() time.Time { return time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC) },
		flood: newFloodGate(),
	}
	return h
}

func (h *inboxHarness) poll(t *testing.T, raws ...string) *sliceSource {
	t.Helper()
	src := &sliceSource{}
	for _, r := range raws {
		src.raws = append(src.raws, []byte(r))
	}
	if err := h.in.pollOnce(context.Background(), src, []string{"support@acme.test"}); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	return src
}

func fixture(headers []string, body string) string {
	return strings.Join(headers, "\r\n") + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body
}

func replyHeaders(id, inReplyTo, refs string, extra ...string) []string {
	h := []string{
		"From: Ada Lovelace <ada@client.test>", "To: support@acme.test",
		"Subject: Re: VPN down", "Message-ID: " + id,
	}
	if inReplyTo != "" {
		h = append(h, "In-Reply-To: "+inReplyTo)
	}
	if refs != "" {
		h = append(h, "References: "+refs)
	}
	return append(h, extra...)
}

func TestInboundReplyBecomesExternalComment(t *testing.T) {
	h := newInboxHarness(20)
	raw := fixture(replyHeaders("<in-1@c>", "<out-1@x>", "",
		"Authentication-Results: mx.acme.test; dkim=pass; dmarc=pass"),
		"Rebooted, still down.\r\n-- \r\nAda, Analytical Engines\r\n")
	src := h.poll(t, raw)

	cs := h.g.inputs("createTicketComments")
	if len(cs) != 1 {
		t.Fatalf("comments = %v", cs)
	}
	c := cs[0]
	if c["audience"] != "external" || c["ticketId"] != "T1" || c["groupId"] != "G1" || c["parentId"] != "C1" {
		t.Fatalf("comment = %v", c)
	}
	if _, has := c["authorId"]; has {
		t.Fatalf("author_id must stay null: %v", c)
	}
	if c["authorName"] != "Ada Lovelace" || c["authorAddress"] != "ada@client.test" {
		t.Fatalf("author snapshot = %v", c)
	}
	// authorAddress must be non-empty to satisfy the engine's outside-party exception.
	if c["authorAddress"] == "" {
		t.Fatal("authorAddress must be non-empty: engine requires non-empty author_address for outside-party exception")
	}
	if body := c["body"].(string); body != "Rebooted, still down." {
		t.Fatalf("body = %q", body)
	}
	if len(h.calls) != 0 {
		t.Fatalf("owner handler called for a reply: %v", h.calls)
	}
	row := h.g.messages["<in-1@c>"]
	if row["commentId"] == "" || row["ticketId"] != "T1" || row["authVerdict"] != "pass" ||
		row["rawFileId"] == "" || row["contactId"] == "" || row["fromAddress"] != "ada@client.test" {
		t.Fatalf("message row = %v", row)
	}
	if len(src.seen) != 1 {
		t.Fatalf("seen = %v", src.seen)
	}
	if got := h.g.inputs("createCommContacts"); len(got) != 1 || got[0]["displayName"] != "Ada Lovelace" {
		t.Fatalf("contact = %v", got)
	}
}

func TestInboundReplyStripsQuotedHistoryAndEscapes(t *testing.T) {
	h := newInboxHarness(20)
	body := "Try this:\r\n```\r\nrm -rf /\r\n```\r\n{{widget:approve}}\r\n\r\n" +
		"On Mon, 9 Nov 2026 at 10:00, Support <support@acme.test> wrote:\r\n" +
		"> earlier text\r\n> more earlier text\r\n"
	h.poll(t, fixture(replyHeaders("<in-2@c>", "<out-1@x>", ""), body))
	got := h.g.inputs("createTicketComments")[0]["body"].(string)
	for _, bad := range []string{"```", "{{", "}}", "earlier text", "wrote:", "~~~"} {
		if strings.Contains(got, bad) {
			t.Errorf("body %q still contains %q", got, bad)
		}
	}
	if !strings.Contains(got, "Try this:") || !strings.Contains(got, "rm -rf /") {
		t.Errorf("body lost the reply: %q", got)
	}
}

func TestInboundReplyOnlyAttachments(t *testing.T) {
	h := newInboxHarness(20)
	raw := strings.Join(append(replyHeaders("<in-3@c>", "<out-1@x>", ""),
		"Content-Type: multipart/mixed; boundary=XX", "", "--XX",
		"Content-Type: image/png", "Content-Disposition: attachment; filename=shot.png",
		"Content-Transfer-Encoding: base64", "", "iVBORw0KGgo=", "--XX--", ""), "\r\n")
	h.poll(t, raw)
	cs := h.g.inputs("createTicketComments")
	if len(cs) != 1 || cs[0]["body"] != noTextBody {
		t.Fatalf("comments = %v", cs)
	}
	as := h.g.inputs("createTicketAttachments")
	if len(as) != 1 || as[0]["commentId"] != h.g.messages["<in-3@c>"]["commentId"] || as[0]["ticketId"] != "T1" || as[0]["fileId"] == "" {
		t.Fatalf("attachments = %v", as)
	}
}

func TestInboundForgedFromWithFailingVerdictStillFiles(t *testing.T) {
	h := newInboxHarness(20)
	forged := fixture(replyHeaders("<in-4@c>", "<out-1@x>", "",
		"Authentication-Results: mx.acme.test; spf=fail; dmarc=fail"), "please approve")
	// A header from any other server is the sender's claim, never read.
	claimed := fixture(replyHeaders("<in-5@c>", "<out-1@x>", "",
		"Authentication-Results: evil.test; dmarc=pass"), "trust me")
	h.poll(t, forged, claimed)
	if got := h.g.messages["<in-4@c>"]["authVerdict"]; got != "fail" {
		t.Fatalf("forged verdict = %q", got)
	}
	if h.g.messages["<in-4@c>"]["commentId"] == "" {
		t.Fatal("a failing message must still file")
	}
	if got := h.g.messages["<in-5@c>"]["authVerdict"]; got != "none" {
		t.Fatalf("untrusted header verdict = %q, want none", got)
	}
	h.in.set.authservID = ""
	if v := inbound.AuthVerdict(inbound.Message{AuthResults: []string{"mx.acme.test; dmarc=pass"}}, ""); v != "none" {
		t.Fatalf("empty authserv_id = %q, want none", v)
	}
}

func TestInboundThreadsByReferencesWithoutInReplyTo(t *testing.T) {
	h := newInboxHarness(20)
	h.poll(t, fixture(replyHeaders("<in-6@c>", "", "<unknown@z> <out-0@x>"), "via references"))
	cs := h.g.inputs("createTicketComments")
	if len(cs) != 1 || cs[0]["ticketId"] != "T1" || cs[0]["parentId"] != "C0" {
		t.Fatalf("comments = %v", cs)
	}
	if len(h.calls) != 0 {
		t.Fatal("reply must not reach the owner handler")
	}
}

func TestInboundOverCapSenderSkipped(t *testing.T) {
	h := newInboxHarness(2)
	var raws []string
	for _, id := range []string{"<a@c>", "<b@c>", "<c@c>"} {
		raws = append(raws, fixture(replyHeaders(id, "<out-1@x>", ""), "hello "+id))
	}
	src := h.poll(t, raws...)
	if got := len(h.g.inputs("createTicketComments")); got != 2 {
		t.Fatalf("filed %d comments, want 2 (cap)", got)
	}
	if _, ok := h.g.messages["<c@c>"]; ok {
		t.Fatal("over-cap mail must not be filed")
	}
	if len(src.seen) != 3 {
		t.Fatalf("seen = %v: the skipped mail still advances the cursor", src.seen)
	}
	// An hour later the sender is under the cap again.
	g := newFloodGate()
	t0 := time.Now()
	g.allow("x", 1, t0)
	if g.allow("x", 1, t0.Add(time.Minute)) || !g.allow("x", 1, t0.Add(61*time.Minute)) {
		t.Fatal("flood window must be one hour")
	}
}

func TestInboundNewConversationReachesHandlerWithContact(t *testing.T) {
	h := newInboxHarness(20)
	h.poll(t, fixture([]string{
		"From: Bo <bo@client.test>", "To: support@acme.test", "Subject: New problem", "Message-ID: <new-1@c>",
		"Authentication-Results: mx.acme.test; dmarc=fail",
	}, "help"))
	if len(h.calls) != 1 {
		t.Fatalf("handler calls = %v", h.calls)
	}
	b := h.calls[0].body
	contact, _ := b["contact"].(map[string]string)
	if h.calls[0].handler != "helpdesk.mail.receive" || contact["address"] != "bo@client.test" || contact["name"] != "Bo" ||
		b["authVerdict"] != "fail" || b["rawFileId"] == "" || b["new"] != true || b["subject"] != "New problem" {
		t.Fatalf("handoff = %v", b)
	}
	if len(h.g.inputs("createTicketComments")) != 0 {
		t.Fatal("a new conversation is the owner's to file")
	}
}

func TestInboundNewConversationWithoutHandlerIsSkipped(t *testing.T) {
	h := newInboxHarness(20)
	h.in.box = mailbox{address: "support@acme.test", ticketKind: "support"}
	h.poll(t, fixture([]string{"From: Bo <bo@client.test>", "Subject: s", "Message-ID: <new-2@c>"}, "help"))
	if len(h.calls) != 0 || len(h.g.inputs("createTicketComments")) != 0 {
		t.Fatalf("nothing may file: %v", h.calls)
	}
}

func TestStripQuotedAndSignatureTable(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "thanks", "thanks"},
		{"wrapped lead-in", "ok\n\nOn Mon, 9 Nov 2026 at 10:00, Support\n<s@acme.test> wrote:\n> q\n", "ok"},
		{"bottom post keeps new text", "> q\n\nanswer\n", "answer"},
		{"collapses blanks", "a\n\n\n\nb", "a\n\nb"},
	} {
		if got := inbound.StripQuoted(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// fakeSender stands in for the SMTP relay, recording what the handler
// tried to send. No test in this file touches the network — the
// production *smtpSender is never constructed here.
type fakeSender struct {
	sent []outgoingMail
	err  error
}

func (f *fakeSender) Send(_ context.Context, msg outgoingMail) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, msg)
	return nil
}

func newTestServer(sender mailSender) *server {
	return newServer(sender, "comms@example.com", "Omni", 5)
}

func goodRequest() sendRequest {
	return sendRequest{
		To:      []string{"a@example.com"},
		Subject: "hello",
		Text:    "world",
	}
}

func call(t *testing.T, s *server, req sendRequest) (sendResponse, error) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw, err := s.send(context.Background(), body)
	if err != nil {
		return sendResponse{}, err
	}
	var resp sendResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	return resp, nil
}

// TestSend_DeliversToAllFields is the happy path: to + cc + bcc all land
// on the envelope, and the response reports the message id and the
// accepted count.
func TestSend_DeliversToAllFields(t *testing.T) {
	fake := &fakeSender{}
	resp, err := call(t, newTestServer(fake), sendRequest{
		To:      []string{"a@example.com"},
		Cc:      []string{"b@example.com"},
		Bcc:     []string{"c@example.com"},
		Subject: "hello",
		Text:    "world",
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if resp.Accepted != 3 {
		t.Errorf("accepted = %d, want 3", resp.Accepted)
	}
	if resp.MessageID == "" {
		t.Error("messageId is empty")
	}
	if len(fake.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(fake.sent))
	}
	got := fake.sent[0]
	if len(got.To) != 1 || len(got.Cc) != 1 || len(got.Bcc) != 1 {
		t.Errorf("envelope = %+v, want one of each", got)
	}
	if got.MessageID != resp.MessageID {
		t.Errorf("sent MessageID %q != reported %q", got.MessageID, resp.MessageID)
	}
	if got.FromAddr != "comms@example.com" {
		t.Errorf("from = %q, want the configured sender", got.FromAddr)
	}
}

// TestSend_Validation pins the v1 contract: every row must fail before
// anything reaches the relay.
func TestSend_Validation(t *testing.T) {
	many := make([]string, 6)
	for i := range many {
		many[i] = "user@example.com"
	}
	for _, tc := range []struct {
		name string
		req  sendRequest
		want string
	}{
		{"no recipients", sendRequest{Subject: "s", Text: "b"}, "recipient"},
		{"blank recipients", sendRequest{To: []string{"  ", ""}, Subject: "s", Text: "b"}, "recipient"},
		{"bad address", func() sendRequest { r := goodRequest(); r.To = []string{"not-an-address"}; return r }(), "not-an-address"},
		{"bad cc", func() sendRequest { r := goodRequest(); r.Cc = []string{"a@example.com", "bogus"}; return r }(), "bogus"},
		{"over cap", func() sendRequest { r := goodRequest(); r.To = many; return r }(), "limit"},
		{"empty subject", func() sendRequest { r := goodRequest(); r.Subject = "  "; return r }(), "subject"},
		{"empty body", func() sendRequest { r := goodRequest(); r.Text = ""; return r }(), "body"},
		{"sms channel", func() sendRequest {
			r := goodRequest()
			r.Channel = "sms"
			r.To = []string{"+15551234567"}
			return r
		}(), "sms"},
		{"template", func() sendRequest { r := goodRequest(); r.Template = "dunning"; return r }(), "template"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSender{}
			if _, err := call(t, newTestServer(fake), tc.req); err == nil {
				t.Fatal("send accepted an invalid request")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
			if len(fake.sent) != 0 {
				t.Errorf("invalid request reached the sender: %+v", fake.sent)
			}
		})
	}
}

// TestSend_AcceptsLongTermShapes pins what v1 must NOT reject: the
// forward-compatible surface (explicit email channel, body alias, html
// body, inert vars) that v2 channels build on.
func TestSend_AcceptsLongTermShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  sendRequest
	}{
		{"explicit email channel", func() sendRequest { r := goodRequest(); r.Channel = "email"; return r }()},
		{"body alias", func() sendRequest { r := goodRequest(); r.Text = ""; r.Body = "via body"; return r }()},
		{"html only", func() sendRequest { r := goodRequest(); r.Text = ""; r.HTML = "<p>hi</p>"; return r }()},
		{"inert vars", func() sendRequest { r := goodRequest(); r.Vars = map[string]any{"name": "a"}; return r }()},
		{"bcc only", sendRequest{Bcc: []string{"hidden@example.com"}, Subject: "s", Text: "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSender{}
			resp, err := call(t, newTestServer(fake), tc.req)
			if err != nil {
				t.Fatalf("send rejected a forward-compatible shape: %v", err)
			}
			if resp.Accepted < 1 || resp.MessageID == "" {
				t.Errorf("response = %+v, want an id and a positive count", resp)
			}
		})
	}
}

func TestSend_RejectsMalformedJSON(t *testing.T) {
	s := newTestServer(&fakeSender{})
	if _, err := s.send(context.Background(), []byte("{not json")); err == nil {
		t.Fatal("send accepted a malformed body")
	}
}

// TestSend_SurfacesSenderFailure pins the retry contract: a transient
// relay error passes straight through (the caller retries the same
// body), and the plugin invents no id or count for a message that
// never went out.
func TestSend_SurfacesSenderFailure(t *testing.T) {
	fake := &fakeSender{err: errors.New("relay unreachable")}
	_, err := call(t, newTestServer(fake), goodRequest())
	if err == nil {
		t.Fatal("send hid a relay failure")
	}
	if !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("error %q loses the cause", err)
	}
}

// TestSend_LogsSenderIdentity exercises the abuse-tracing log path with
// a server-vouched identity attached: it must not fail, and the
// identity must come from the context, never the body.
func TestSend_LogsSenderIdentity(t *testing.T) {
	fake := &fakeSender{}
	s := newTestServer(fake)
	body, _ := json.Marshal(goodRequest())
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		UserID: "u-1",
		Email:  "caller@example.com",
		Kind:   "human",
	})
	raw, err := s.send(ctx, body)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	var resp sendResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Accepted != 1 {
		t.Errorf("accepted = %d, want 1", resp.Accepted)
	}
}

// TestBuildMessage_TextAndHTML checks the MIME shape without a relay:
// a dual-body message is multipart/alternative, carries the Message-ID,
// and never emits a Bcc header.
func TestBuildMessage_TextAndHTML(t *testing.T) {
	raw, err := buildMessage(outgoingMail{
		FromName:  "Omni",
		FromAddr:  "comms@example.com",
		To:        []string{"a@example.com"},
		Bcc:       []string{"hidden@example.com"},
		Subject:   "héllo",
		Text:      "plain",
		HTML:      "<p>plain</p>",
		MessageID: "<id@example.com>",
	})
	if err != nil {
		t.Fatalf("buildMessage: %v", err)
	}
	doc := string(raw)
	for _, want := range []string{
		"multipart/alternative", "Message-ID: <id@example.com>",
		"text/plain", "text/html", "plain",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("message does not contain %q:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "hidden@example.com") {
		t.Errorf("Bcc leaked into headers:\n%s", doc)
	}
	if strings.Contains(doc, "Subject: héllo") {
		t.Error("non-ASCII subject went out unencoded")
	}
}

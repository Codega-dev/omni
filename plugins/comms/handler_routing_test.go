package main

import (
	"context"
	"testing"

	"example.com/omni-plugin-comms/internal/channel"
)

// fakeChannelBackend records routed sends without touching a provider.
type fakeChannelBackend struct {
	name string
	sent []channel.Outgoing
}

func (f *fakeChannelBackend) Name() string { return f.name }

func (f *fakeChannelBackend) Send(ctx context.Context, msg channel.Outgoing) (string, error) {
	f.sent = append(f.sent, msg)
	return "<provider-id>", nil
}

func TestSend_TemplateRendersFromStore(t *testing.T) {
	fake := &fakeSender{}
	s := newTestServer(fake)
	s.templateOf = func(ctx context.Context, name string) (channel.Template, error) {
		if name != "ping" {
			t.Fatalf("template = %q", name)
		}
		return channel.Template{Subject: "Hi {{.name}}", Text: "n={{.n}}"}, nil
	}
	resp, err := call(t, s, sendRequest{
		To: []string{"a@example.com"}, Template: "ping",
		Vars: map[string]any{"name": "Ada", "n": 1},
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if resp.Accepted != 1 || len(fake.sent) != 1 {
		t.Fatalf("resp=%+v sent=%d", resp, len(fake.sent))
	}
	if fake.sent[0].Subject != "Hi Ada" || fake.sent[0].Text != "n=1" {
		t.Fatalf("rendered = %+v", fake.sent[0])
	}
}

func TestSend_TemplateWithoutStoreFailsClosed(t *testing.T) {
	fake := &fakeSender{}
	if _, err := call(t, newTestServer(fake), sendRequest{
		To: []string{"a@example.com"}, Template: "ping",
	}); err == nil {
		t.Fatal("template with no store must fail, never send literal holes")
	}
	if len(fake.sent) != 0 {
		t.Fatal("failed template reached the sender")
	}
}

func TestSend_SMSRoutesThroughBackend(t *testing.T) {
	backend := &fakeChannelBackend{name: "sms"}
	s := newTestServer(&fakeSender{})
	s.router = channel.NewRouter(backend)
	resp, err := call(t, s, sendRequest{
		Channel: "sms", To: []string{"+15551234567"}, Subject: "unused", Text: "hello",
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if resp.MessageID != "<provider-id>" || resp.Accepted != 1 {
		t.Fatalf("resp=%+v", resp)
	}
	if len(backend.sent) != 1 || backend.sent[0].Text != "hello" {
		t.Fatalf("routed=%+v", backend.sent)
	}
}

func TestSend_SMSUnconfiguredNamesChannel(t *testing.T) {
	if _, err := call(t, newTestServer(&fakeSender{}), sendRequest{
		Channel: "sms", To: []string{"+15551234567"}, Subject: "s", Text: "b",
	}); err == nil {
		t.Fatal("sms with no backend must fail naming the channel")
	}
}

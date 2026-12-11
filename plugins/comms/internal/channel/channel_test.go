package channel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRenderFillsVars(t *testing.T) {
	store := map[string]Template{"ping": {Subject: "Hi {{.name}}", Text: "n={{.n}}"}}
	s, txt, err := Render(store, "ping", map[string]any{"name": "Ada", "n": 1})
	if err != nil || s != "Hi Ada" || txt != "n=1" {
		t.Fatalf("s=%q txt=%q err=%v", s, txt, err)
	}
}

func TestRenderFailsClosed(t *testing.T) {
	store := map[string]Template{"ping": {Subject: "Hi {{.name}}", Text: "x"}}
	if _, _, err := Render(store, "missing", nil); err == nil {
		t.Fatal("unknown template must fail")
	}
	if _, _, err := Render(store, "ping", map[string]any{}); err == nil {
		t.Fatal("missing var must fail, never half-render")
	}
}

func TestRouterRejectsUnconfiguredAndMultiRecipient(t *testing.T) {
	r := NewRouter()
	if _, err := r.Send(context.Background(), "sms", Outgoing{To: []string{"+1"}}, nil); err == nil {
		t.Fatal("unconfigured channel must fail")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"sid":"SM1"}`))
	}))
	defer srv.Close()
	r = NewRouter(NewSMSBackend(TwilioConfig{AccountSID: "AC", AuthToken: "t", From: "+9", BaseURL: srv.URL, HTTP: srv.Client()}))
	if _, err := r.Send(context.Background(), "sms", Outgoing{To: []string{"+1", "+2"}, Text: "hi"}, nil); err == nil {
		t.Fatal("two recipients on sms must fail")
	}
}

func TestSMSBackendShape(t *testing.T) {
	var gotAuth, gotForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		gotForm = string(buf)
		if !strings.HasSuffix(r.URL.Path, "/Accounts/AC1/Messages.json") {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"sid":"SM42"}`))
	}))
	defer srv.Close()
	b := NewSMSBackend(TwilioConfig{AccountSID: "AC1", AuthToken: "tok", From: "+99", BaseURL: srv.URL, HTTP: srv.Client()})
	id, err := b.Send(context.Background(), Outgoing{To: []string{"+1555"}, Text: "hello"})
	if err != nil || id != "SM42" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("auth = %q, want basic", gotAuth)
	}
	for _, want := range []string{"To=%2B1555", "From=%2B99", "Body=hello"} {
		if !strings.Contains(gotForm, want) {
			t.Fatalf("form %q missing %q", gotForm, want)
		}
	}
}

func TestWhatsAppBackendShape(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		gotBody = string(buf)
		w.Write([]byte(`{"messages":[{"id":"wamid.1"}]}`))
	}))
	defer srv.Close()
	b := NewWhatsAppBackend(WhatsAppConfig{PhoneID: "P1", Token: "tok", BaseURL: srv.URL, HTTP: srv.Client()})
	id, err := b.Send(context.Background(), Outgoing{To: []string{"+1555"}, Text: "hello"})
	if err != nil || id != "wamid.1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if gotAuth != "Bearer tok" {
		t.Fatalf("auth = %q", gotAuth)
	}
	for _, want := range []string{`"to":"+1555"`, `"type":"text"`, `"body":"hello"`} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("body %s missing %s", gotBody, want)
		}
	}
}

func TestBackendsAbsentWithoutCreds(t *testing.T) {
	if NewSMSBackend(TwilioConfig{}) != nil || NewWhatsAppBackend(WhatsAppConfig{}) != nil {
		t.Fatal("cred-less backends must stay unconfigured, never failing")
	}
}

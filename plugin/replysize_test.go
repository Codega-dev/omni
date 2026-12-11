package plugin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func replyOfSize(size int) string {
	prefix := `{"data":{"pad":"`
	suffix := `"}}`
	padLen := size - len(prefix) - len(suffix)
	if padLen < 0 {
		panic("reply size too small")
	}
	return prefix + strings.Repeat("a", padLen) + suffix
}

func TestClient_Execute_ReplyAtLimitDecodes(t *testing.T) {
	body := replyOfSize(maxResponseSize)
	if len(body) != maxResponseSize {
		t.Fatalf("test body is %d bytes, want %d", len(body), maxResponseSize)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	raw, err := c.Execute(context.Background(), "x", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(raw) == 0 {
		t.Error("Execute returned empty data, want non-empty")
	}
}

func TestClient_Execute_ReplyOverLimitRefused(t *testing.T) {
	body := replyOfSize(maxResponseSize + 1)
	if len(body) != maxResponseSize+1 {
		t.Fatalf("test body is %d bytes, want %d", len(body), maxResponseSize+1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.Execute(context.Background(), "x", nil)
	if err == nil {
		t.Fatal("Execute succeeded, want over-limit refusal")
	}
	var te *TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err is %T, want *TransportError", err)
	}
	if !strings.Contains(err.Error(), "larger than the 8388608 byte limit") {
		t.Errorf("err = %q, want it to contain %q", err.Error(), "larger than the 8388608 byte limit")
	}
}

func TestClient_Execute_ServerReplyTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"reply is larger than the 1000 byte limit: select fewer fields, add a filter, or read in pages with limit and offset","extensions":{"code":"REPLY_TOO_LARGE","limit":1000}}]}`))
	}))
	defer srv.Close()

	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.Execute(context.Background(), "x", nil)
	if err == nil {
		t.Fatal("Execute succeeded, want REPLY_TOO_LARGE error")
	}
	var ge *GraphQLError
	if !errors.As(err, &ge) {
		t.Fatalf("err is %T, want *GraphQLError", err)
	}
	if code, _ := ge.Extensions["code"].(string); code != "REPLY_TOO_LARGE" {
		t.Errorf("Extensions[code] = %q, want REPLY_TOO_LARGE", code)
	}
	if !strings.Contains(err.Error(), "reply is larger than the 1000 byte limit") {
		t.Errorf("err = %q, want it to contain %q", err.Error(), "reply is larger than the 1000 byte limit")
	}
}

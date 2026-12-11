package plugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExecute_SendsIdempotencyKey(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()
	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Execute(WithIdempotencyKey(context.Background(), "abc-123"), `{ x }`, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got != "abc-123" {
		t.Errorf("header = %q, want abc-123", got)
	}
	got = "unset-check"
	if _, err := c.Execute(context.Background(), `{ x }`, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got != "" {
		t.Errorf("header without key = %q, want empty", got)
	}
}

func TestIdempotencyKeyFromContext(t *testing.T) {
	if _, ok := idempotencyKeyFromContext(WithIdempotencyKey(context.Background(), " x ")); !ok {
		t.Error("trimmed key rejected")
	}
	if _, ok := idempotencyKeyFromContext(WithIdempotencyKey(context.Background(), strings.Repeat("k", 129))); ok {
		t.Error("overlong key accepted")
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// newPluginCaller over the wire, against an in-process fake server — no
// live omni anywhere. Pins the contract the real server must honor:
// POST /plugin/<handler> with the relay key, and the 502-message
// unwrapping the proxy performs for downstream plugin errors.
func TestPluginCallerShim(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		gotBody = raw
		switch r.URL.Path {
		case "/plugin/echo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/plugin/down":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`temporarily down`))
		case "/plugin/refused":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`unknown arg`))
		case "/plugin/wrapped":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"downstream boom"}`))
		}
	}))
	defer srv.Close()

	omni, err := plugin.NewClient(plugin.Credentials{Endpoint: srv.URL + "/query", APIKey: "relay-key"})
	if err != nil {
		t.Fatal(err)
	}
	call, err := newPluginCaller(omni)
	if err != nil {
		t.Fatalf("newPluginCaller: %v", err)
	}

	t.Run("posts to the handler path with the relay key", func(t *testing.T) {
		var result map[string]any
		if err := call(context.Background(), "echo", map[string]any{"a": 1}, &result); err != nil {
			t.Fatalf("call: %v", err)
		}
		if gotPath != "/plugin/echo" {
			t.Errorf("path = %s, want /plugin/echo", gotPath)
		}
		if gotAuth != "Bearer relay-key" {
			t.Errorf("auth = %q, want the relay key", gotAuth)
		}
		if !strings.Contains(string(gotBody), `"a":1`) {
			t.Errorf("body = %s; want the payload passed through", gotBody)
		}
	})

	t.Run("503 surfaces retryable", func(t *testing.T) {
		err := call(context.Background(), "down", nil, nil)
		var cerr *CallError
		if !errors.As(err, &cerr) {
			t.Fatalf("err = %v; want *CallError", err)
		}
		if cerr.Status != 503 || !cerr.Retryable {
			t.Errorf("status=%d retryable=%v; want 503 true", cerr.Status, cerr.Retryable)
		}
	})

	t.Run("400 surfaces dead-letter", func(t *testing.T) {
		err := call(context.Background(), "refused", nil, nil)
		var cerr *CallError
		if !errors.As(err, &cerr) {
			t.Fatalf("err = %v; want *CallError", err)
		}
		if cerr.Retryable {
			t.Error("400 must never retry")
		}
	})

	t.Run("502 unwraps the downstream message", func(t *testing.T) {
		err := call(context.Background(), "wrapped", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "downstream boom") {
			t.Errorf("err = %v; want the downstream message, not the status line", err)
		}
	})

	t.Run("endpoint without a host fails fast", func(t *testing.T) {
		if _, err := plugin.NewClient(plugin.Credentials{Endpoint: "not-a-url", APIKey: "k"}); err == nil {
			t.Error("host-less endpoint accepted")
		}
	})
}

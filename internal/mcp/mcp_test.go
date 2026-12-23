package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer() *Server {
	return &Server{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Name:   "omni", Version: "t", Instructions: "read the docs",
		Tools: []Tool{
			{Name: "echo", Description: "e", Call: func(ctx context.Context, a json.RawMessage) (string, error) {
				return "hi " + ClientName(ctx), nil
			}},
			{Name: "bad", Call: func(context.Context, json.RawMessage) (string, error) { return "", errors.New("nope") }},
			{Name: "boom", Call: func(context.Context, json.RawMessage) (string, error) { panic("x") }},
		},
		Resources: []Resource{{URI: "omni://docs/a", Name: "a", MIMEType: "text/markdown", Text: "AAA"}},
	}
}

func post(t *testing.T, h http.Handler, body string, hdr map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "http://omni.test/mcp", strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	b, _ := io.ReadAll(w.Body)
	if len(b) > 0 && w.Code == http.StatusOK {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("decode %q: %v", b, err)
		}
	}
	return w, out
}

func TestInitialize(t *testing.T) {
	s := testServer()
	w, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude-code"}}}`, nil)
	res := out["result"].(map[string]any)
	if res["protocolVersion"] != ProtocolVersion || res["instructions"] != "read the docs" {
		t.Fatalf("bad initialize: %v", res)
	}
	caps := res["capabilities"].(map[string]any)
	if caps["tools"] == nil || caps["resources"] == nil {
		t.Fatalf("capabilities: %v", caps)
	}
	sid := w.Header().Get(SessionHeader)
	if sid == "" {
		t.Fatal("no session id")
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo"}}`, map[string]string{SessionHeader: sid})
	txt := out["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if txt != "hi claude-code" {
		t.Fatalf("session client not attached: %v", txt)
	}
	// Unknown session: not an error, empty name.
	_, out = post(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo"}}`, map[string]string{SessionHeader: "gone"})
	if out["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "hi " {
		t.Fatal("unknown session should yield empty name")
	}
}

func TestPingAndLists(t *testing.T) {
	s := testServer()
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
	if out["id"].(float64) != 1 || out["error"] != nil {
		t.Fatalf("ping: %v", out)
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	if n := len(out["result"].(map[string]any)["tools"].([]any)); n != 3 {
		t.Fatalf("tools: %d", n)
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, nil)
	if n := len(out["result"].(map[string]any)["resources"].([]any)); n != 1 {
		t.Fatalf("resources: %d", n)
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"omni://docs/a"}}`, nil)
	if out["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"] != "AAA" {
		t.Fatalf("read: %v", out)
	}
}

func TestToolsListOwnerMeta(t *testing.T) {
	s := &Server{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tools: []Tool{
			{Name: "own", Owner: "omni"},
			{Name: "other", Owner: "wiki"},
			{Name: "anonymous"},
		},
	}
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	byName := map[string]map[string]any{}
	for _, x := range out["result"].(map[string]any)["tools"].([]any) {
		m := x.(map[string]any)
		byName[m["name"].(string)] = m
	}
	for name, want := range map[string]string{"own": "omni", "other": "wiki"} {
		meta, _ := byName[name]["_meta"].(map[string]any)
		if meta == nil || meta["omni/owner"] != want {
			t.Errorf("%s _meta = %v, want omni/owner %q", name, meta, want)
		}
	}
	if meta, ok := byName["anonymous"]["_meta"]; ok {
		t.Errorf("anonymous tool carries _meta = %v, want none", meta)
	}
}

func TestToolsFor(t *testing.T) {
	s := testServer()
	s.ToolsFor = func(context.Context) []Tool { return s.Tools[:1] }
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	if n := len(out["result"].(map[string]any)["tools"].([]any)); n != 1 {
		t.Fatalf("ToolsFor ignored: %d", n)
	}
}

func TestToolErrorAndPanic(t *testing.T) {
	s := testServer()
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bad"}}`, nil)
	res := out["result"].(map[string]any)
	if res["isError"] != true || out["error"] != nil {
		t.Fatalf("want isError content: %v", out)
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"boom"}}`, nil)
	if out["error"].(map[string]any)["code"].(float64) != codeInternal || out["id"].(float64) != 2 {
		t.Fatalf("panic: %v", out)
	}
	_, out = post(t, s, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, nil)
	if out["error"] != nil {
		t.Fatal("server not alive after panic")
	}
}

func TestNotificationAndUnknown(t *testing.T) {
	s := testServer()
	for _, m := range []string{"notifications/initialized", "notifications/cancelled", "whatever"} {
		w, _ := post(t, s, `{"jsonrpc":"2.0","method":"`+m+`"}`, nil)
		if w.Body.Len() != 0 {
			t.Fatalf("%s got a body: %s", m, w.Body.String())
		}
	}
	_, out := post(t, s, `{"jsonrpc":"2.0","id":9,"method":"nope"}`, nil)
	if out["error"].(map[string]any)["code"].(float64) != codeMethodNotFound {
		t.Fatalf("unknown: %v", out)
	}
}

func TestOriginAndMethods(t *testing.T) {
	s := testServer()
	w, _ := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Origin": "http://evil.example"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("bad origin: %d", w.Code)
	}
	w, _ = post(t, s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Origin": "http://omni.test"})
	if w.Code != http.StatusOK {
		t.Fatalf("own origin: %d", w.Code)
	}
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		r := httptest.NewRequest(m, "http://omni.test/mcp", nil)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d", m, w.Code)
		}
	}
}

// padded returns a tools/call of "count" padded with trailing spaces to n bytes.
func padded(n int) string {
	base := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"count"}}`
	return base + strings.Repeat(" ", n-len(base))
}

func TestBodyLimit(t *testing.T) {
	calls := 0
	s := &Server{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tools: []Tool{{Name: "count", Call: func(context.Context, json.RawMessage) (string, error) {
			calls++
			return "ok", nil
		}}},
	}
	_, out := post(t, s, padded(MaxBody+1), nil)
	e, _ := out["error"].(map[string]any)
	if e == nil || e["message"] != "request body exceeds 4194304 bytes" || out["id"] != nil || calls != 0 {
		t.Fatalf("over limit: out=%v calls=%d", out, calls)
	}
	_, out = post(t, s, padded(MaxBody), nil)
	if out["error"] != nil || calls != 1 {
		t.Fatalf("at limit: out=%v calls=%d", out, calls)
	}
}

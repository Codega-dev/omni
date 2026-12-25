package omnichat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mcpServer(t *testing.T, tools []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"omni","version":"1"}}}`))
		case "tools/list":
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": map[string]any{"tools": tools}})
			_, _ = w.Write(b)
		case "tools/call":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"ok"}],"isError":true}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":4,"error":{"code":-32601,"message":"unknown"}}`))
		}
	}))
}

func TestToolSourceNeedsApproval(t *testing.T) {
	tools := []map[string]any{
		{"name": "query", "description": "read", "inputSchema": map[string]any{"type": "object"},
			"annotations": map[string]any{"readOnlyHint": true}, "_meta": map[string]any{"omni/owner": "omni"}},
		{"name": "other_read", "description": "read", "inputSchema": map[string]any{"type": "object"},
			"annotations": map[string]any{"readOnlyHint": true}, "_meta": map[string]any{"omni/owner": "wiki"}},
		{"name": "mutate", "description": "write", "inputSchema": map[string]any{"type": "object"}},
	}
	srv := mcpServer(t, tools)
	defer srv.Close()
	src := NewToolSource(Config{Origin: srv.URL, Bearer: "k"})
	got, err := src.Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("Tools = %+v, want 3", got)
	}
	if got[0].NeedsApproval {
		t.Error("read-only omni-owned tool needs approval, want false")
	}
	if !got[1].NeedsApproval {
		t.Error("read-only tool with other owner does not need approval, want true")
	}
	if !got[2].NeedsApproval {
		t.Error("tool with no read-only hint does not need approval, want true")
	}
	// Second Tools call must not re-list.
	got2, err := src.Tools(context.Background())
	if err != nil || len(got2) != 3 {
		t.Fatalf("second Tools = %v, %v", got2, err)
	}
}

func TestToolSourceCallIsErrorAndFiled(t *testing.T) {
	tools := []map[string]any{
		{"name": "mutate", "description": "write", "inputSchema": map[string]any{"type": "object"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"omni","version":"1"}}}`))
		case "tools/list":
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": map[string]any{"tools": tools}})
			_, _ = w.Write(b)
		case "tools/call":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"{\"data\":{\"createTicket\":{\"id\":\"t-9\"}}}"}]}}`))
		}
	}))
	defer srv.Close()
	src := NewToolSource(Config{Origin: srv.URL})
	res, err := src.Call(context.Background(), "mutate", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if res.Meta[MetaFiled] != "t-9" {
		t.Fatalf("Call Meta[filed] = %q, want t-9", res.Meta[MetaFiled])
	}
	if !strings.Contains(res.Text, "t-9") {
		t.Fatalf("Call Text = %q, want the created id", res.Text)
	}
}

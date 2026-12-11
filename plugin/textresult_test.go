package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// A text tool (search.find and friends return plain text) used to reach the
// server as an rpc.response with an EMPTY payload: the non-JSON bytes made
// json.Marshal fail and the error was discarded. Every handler result now
// travels as JSON — text as one JSON string, JSON untouched, nothing as null.
func TestHandleRequest_ResultIsAlwaysJSON(t *testing.T) {
	cases := []struct {
		name string
		out  []byte
		want string // the frame's "result", as JSON
	}{
		{"plain text", []byte("Found 2 hits.\nRead more with search_read."), `"Found 2 hits.\nRead more with search_read."`},
		{"json object", []byte(`{"ok":true}`), `{"ok":true}`},
		{"json string", []byte(`"already a string"`), `"already a string"`},
		{"empty", nil, `null`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hc := &HandlerConn{}
			hc.SetHandlers(map[string]HandleFunc{
				"t.tool": func(context.Context, []byte) ([]byte, error) { return c.out, nil },
			})
			payload, _ := json.Marshal(map[string]any{"handler": "t.tool", "body": json.RawMessage(`{}`)})
			clientEnd, serverEnd := net.Pipe()
			defer clientEnd.Close()
			defer serverEnd.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				hc.handleRequest(context.Background(), &wsConn{conn: serverEnd}, wsMessage{Type: "rpc.request", ID: "rpc-1", Payload: payload})
			}()
			_ = clientEnd.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, resp, err := readFrame(bufio.NewReader(clientEnd))
			if err != nil {
				t.Fatalf("read response frame: %v", err)
			}
			<-done
			var msg wsMessage
			if err := json.Unmarshal(resp, &msg); err != nil {
				t.Fatalf("decode response frame: %v", err)
			}
			if msg.Type != "rpc.response" {
				t.Fatalf("frame type = %q, want rpc.response", msg.Type)
			}
			if len(msg.Payload) == 0 {
				t.Fatal("rpc.response carried an empty payload")
			}
			var rp struct {
				Result json.RawMessage `json:"result"`
			}
			if err := json.Unmarshal(msg.Payload, &rp); err != nil {
				t.Fatalf("payload is not JSON: %v (%q)", err, msg.Payload)
			}
			if string(rp.Result) != c.want {
				t.Errorf("result = %s, want %s", rp.Result, c.want)
			}
		})
	}
}

package plugin

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWSAcceptKey(t *testing.T) {
	// RFC 6455 §1.3 worked example.
	got := wsAcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	if got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Errorf("wsAcceptKey = %q", got)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		mask    bool
	}{
		{"small-masked", []byte("hello"), true},
		{"small-unmasked", []byte("hello"), false},
		{"empty-masked", nil, true},
		{"medium-masked", bytes.Repeat([]byte("x"), 200), true},
		{"large-unmasked", bytes.Repeat([]byte("y"), 70000), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeFrame(&buf, opText, c.payload, c.mask); err != nil {
				t.Fatalf("writeFrame: %v", err)
			}
			fin, opcode, got, err := readFrame(bufio.NewReader(&buf))
			if err != nil {
				t.Fatalf("readFrame: %v", err)
			}
			if !fin || opcode != opText {
				t.Errorf("fin=%v opcode=%#x", fin, opcode)
			}
			if !bytes.Equal(got, c.payload) {
				t.Errorf("payload round-trip mismatch: got %d bytes, want %d", len(got), len(c.payload))
			}
		})
	}
}

func TestReadMessageAutoPong(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	ws := &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}

	pongCh := make(chan byte, 1)
	go func() {
		defer serverEnd.Close()
		srvR := bufio.NewReader(serverEnd)
		_ = writeFrame(serverEnd, opPing, []byte("pd"), false)
		_, op, _, _ := readFrame(srvR)
		pongCh <- op
		_ = writeFrame(serverEnd, opText, []byte("hello"), false)
	}()

	msg, err := ws.readMessage()
	if err != nil {
		t.Fatalf("readMessage: %v", err)
	}
	if string(msg) != "hello" {
		t.Errorf("message = %q, want hello", msg)
	}
	if op := <-pongCh; op != opPong {
		t.Errorf("client replied to ping with opcode %#x, want pong", op)
	}
}

func TestReadMessageServerClose(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	ws := &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}

	go func() {
		_ = writeFrame(serverEnd, opClose, nil, false)
		serverEnd.Close()
	}()
	if _, err := ws.readMessage(); err == nil {
		t.Fatal("expected an error when the server sends a close frame")
	}
}

func TestDialWebSocket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			t.Errorf("missing Upgrade: websocket header")
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("ResponseWriter is not a Hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, err := dialWebSocket(context.Background(), wsURL, nil, "")
	if err != nil {
		t.Fatalf("dialWebSocket: %v", err)
	}
	ws.close()
}

func TestDialWebSocketBadAccept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: wrong-value\r\n\r\n"))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	if _, err := dialWebSocket(context.Background(), wsURL, nil, ""); err == nil {
		t.Fatal("expected an error for a bad Sec-WebSocket-Accept")
	}
}

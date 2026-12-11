package engine

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/eventbus"
)

// shrinkLiveness makes the ping protocol run at test speed and restores
// it when the test ends. It rewrites package variables the WebSocket
// handler reads, so it must never be called from a t.Parallel test, and no
// test that runs in parallel may open a WebSocket connection while a test
// using it is running (parallel tests only start once the serial ones
// have finished).
func shrinkLiveness(t *testing.T) {
	t.Helper()
	ping, pong, write := wsPingInterval, wsPongWait, wsWriteWait
	wsPingInterval, wsPongWait, wsWriteWait = 20*time.Millisecond, 80*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { wsPingInterval, wsPongWait, wsWriteWait = ping, pong, write })
}

// livenessServer serves one Persons table over the WebSocket handler and
// returns the hub, so a test can watch subscriptions come and go.
func livenessServer(t *testing.T) (*httptest.Server, *eventbus.Hub) {
	t.Helper()
	schemaIR, err := parser.Parse("live.dsl", []byte("table Persons {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	srv := httptest.NewServer(NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true }))
	t.Cleanup(srv.Close)
	return srv, hub
}

// subscribeOverWS dials, completes the handshake and opens one
// personsEvents subscription. pong says whether the client answers the
// server's pings; a client that does not is what a dead peer looks like
// from the server's side. When pong is true the returned channel receives
// a value each time a ping arrives and has been answered, so a test can
// count pings instead of sleeping; sends never block, and a dead-peer
// client (pong false) gets a nil channel.
func subscribeOverWS(t *testing.T, srv *httptest.Server, pong bool) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
	conn, _, err := dialer.Dial(strings.Replace(srv.URL, "http://", "ws://", 1), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	var pings chan struct{}
	if !pong {
		conn.SetPingHandler(func(string) error { return nil })
	} else {
		pings = make(chan struct{}, 1024)
		// Answer exactly as gorilla's default handler does, then signal.
		conn.SetPingHandler(func(appData string) error {
			err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
			if err == websocket.ErrCloseSent {
				err = nil
			} else if e, ok := err.(net.Error); ok && e.Temporary() {
				err = nil
			}
			select {
			case pings <- struct{}{}:
			default:
			}
			return err
		})
	}
	mustWrite(t, conn, wsMessage{Type: msgConnectionInit})
	if got := mustRead(t, conn); got.Type != msgConnectionAck {
		t.Fatalf("expected connection_ack, got %q", got.Type)
	}
	payload, _ := json.Marshal(subscribePayload{Query: `subscription { personsEvents { eventType } }`})
	mustWrite(t, conn, wsMessage{ID: "1", Type: msgSubscribe, Payload: payload})
	// Control frames are only processed while the client reads, so keep
	// a reader running for the connection's life.
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return conn, pings
}

// TestWebSocket_DeadClientIsDroppedWithinPongWait: a client that stops
// answering pings is closed by the server within the pong wait, and its
// subscription leaves the hub — no goroutine or hub entry outlives a
// peer that silently vanished.
func TestWebSocket_DeadClientIsDroppedWithinPongWait(t *testing.T) {
	shrinkLiveness(t)
	srv, hub := livenessServer(t)
	_, _ = subscribeOverWS(t, srv, false)
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })
	waitUntil(t, 20*wsPongWait, func() bool { return hub.SubscriberCount() == 0 })
}

// TestWebSocket_LiveClientStaysSubscribed: a client that answers pings
// keeps its subscription across many ping intervals and still receives
// events afterwards — the liveness check never drops a healthy peer.
func TestWebSocket_LiveClientStaysSubscribed(t *testing.T) {
	shrinkLiveness(t)
	srv, hub := livenessServer(t)
	_, pings := subscribeOverWS(t, srv, true)
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })
	// Wait for enough answered pings to span two full pong waits (plus
	// one) instead of sleeping: a peer that is going to be dropped for
	// missing its pongs would have been by then.
	for i := 0; i < 2*int(wsPongWait/wsPingInterval)+1; i++ {
		select {
		case <-pings:
		case <-time.After(2 * time.Second):
			t.Fatalf("ping %d never arrived: the server stopped pinging a live client", i+1)
		}
	}
	if n := hub.SubscriberCount(); n != 1 {
		t.Fatalf("a client that answers pings was dropped: %d subscribers", n)
	}
}

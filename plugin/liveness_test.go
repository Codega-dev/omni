package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func shrinkSDKLiveness(t *testing.T) {
	t.Helper()
	ping, pong, write, lo, hi := wsPingInterval, wsPongWait, wsWriteWait, reconnectMin, reconnectMax
	wsPingInterval, wsPongWait, wsWriteWait = 20*time.Millisecond, 80*time.Millisecond, 50*time.Millisecond
	reconnectMin, reconnectMax = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		wsPingInterval, wsPongWait, wsWriteWait, reconnectMin, reconnectMax = ping, pong, write, lo, hi
	})
}

// TestSubscriber_DeadServerIsDetected: a server silent after the
// handshake is a dead link; pump returns within the pong wait so Run
// re-dials.
func TestSubscriber_DeadServerIsDetected(t *testing.T) {
	shrinkSDKLiveness(t)
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	defer serverEnd.Close()
	go func() {
		r := bufio.NewReader(serverEnd)
		readFrame(r)
		b, _ := json.Marshal(wsMessage{Type: "connection_ack"})
		_ = writeFrame(serverEnd, opText, b, false)
		readFrame(r)
	}()
	s := &Subscriber{Field: "ticketsEvents"}
	done := make(chan error, 1)
	go func() {
		done <- s.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)},
			func(context.Context, Event) error { return nil }, nil)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pump returned nil on a dead link")
		}
	case <-time.After(20 * wsPongWait):
		t.Fatal("pump never noticed the server went silent")
	}
}

// TestPlugin_OnReconnectFiresOnEveryResubscribeButTheFirst drives the
// real Run loop against a server that accepts the subscription and hangs
// up repeatedly. The catch-up hook must not fire on the first connect and
// must fire, with the field name, on each one after.
func TestPlugin_OnReconnectFiresOnEveryResubscribeButTheFirst(t *testing.T) {
	shrinkSDKLiveness(t)
	var connections, subscribes, catchUps, catchUpsDuringFirst atomic.Int32
	catchUpsDuringFirst.Store(-1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"))
		br := bufio.NewReader(conn)
		readFrame(br)
		b, _ := json.Marshal(wsMessage{Type: "connection_ack"})
		_ = writeFrame(conn, opText, b, false)
		readFrame(br)
		if connections.Add(1) == 1 {
			time.Sleep(50 * time.Millisecond)
			catchUpsDuringFirst.Store(catchUps.Load())
		}
	}))
	defer srv.Close()

	c, err := NewClient(Credentials{Endpoint: srv.URL + "/query", APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	s := NewSubscriber(c)
	s.Field = "ticketsEvents"
	var gotField atomic.Value
	s.OnReconnect = func(context.Context) { catchUps.Add(1); gotField.Store(s.Field) }
	s.OnSubscribe = func(context.Context) { subscribes.Add(1) }

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ctx, func(context.Context, Event) error { return nil }) }()

	deadline := time.Now().Add(5 * time.Second)
	for connections.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if connections.Load() < 4 {
		cancel()
		<-runDone
		t.Fatalf("only %d connections; Run did not keep re-dialing", connections.Load())
	}
	if got := catchUpsDuringFirst.Load(); got != 0 {
		t.Errorf("OnReconnect fired %d times during the first connection; want 0", got)
	}
	if catchUps.Load() < 2 {
		t.Errorf("OnReconnect fired %d times over %d connections; want once per reconnect", catchUps.Load(), connections.Load())
	}
	// Stop the subscriber and wait for it before returning: the shrunk
	// timing globals are restored by test cleanup, so a still-ticking
	// keepalive would race the restore under -race.
	cancel()
	<-runDone
	if s, c := subscribes.Load(), catchUps.Load(); s != c+1 {
		t.Errorf("OnSubscribe fired %d times and OnReconnect %d; want one more, for the first connection", s, c)
	}
}

// TestPlugin_OnReconnectReachesEverySubscriber: the plugin-level hook is
// installed on every registered subscription with its field name.
func TestPlugin_OnReconnectReachesEverySubscriber(t *testing.T) {
	p, err := New(Credentials{Endpoint: "http://127.0.0.1:1/query", APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.OnEvent("ticketsEvents", nil, func(context.Context, Event) error { return nil })
	p.OnEventTypes([]string{"git.changed"}, func(context.Context, Event) error { return nil })
	var fields []string
	p.OnReconnect(func(_ context.Context, field string) { fields = append(fields, field) })
	p.OnSubscribe(func(_ context.Context, field string) { fields = append(fields, "every "+field) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run installs the hooks, then returns at once.
	_ = p.Run(ctx)
	for _, rh := range p.handlers {
		if rh.subscriber.OnReconnect == nil {
			t.Fatalf("subscriber %q has no reconnect hook", rh.subscriber.Field)
		}
		rh.subscriber.OnReconnect(context.Background())
		rh.subscriber.OnSubscribe(context.Background())
	}
	if got := strings.Join(fields, ", "); got != "ticketsEvents, every ticketsEvents, events, every events" {
		t.Errorf("the hooks saw %s", got)
	}
}

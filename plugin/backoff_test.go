package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// growingBackoff has the waits between connections go from 5ms to 640ms in eight drops.
func growingBackoff(t *testing.T) {
	t.Helper()
	lo, hi, settled := reconnectMin, reconnectMax, subscriptionSettled
	reconnectMin, reconnectMax = 5*time.Millisecond, 640*time.Millisecond
	t.Cleanup(func() { reconnectMin, reconnectMax, subscriptionSettled = lo, hi, settled })
}

// lastWait runs run against a server that takes eight connections, has serve answer on
// each and hangs up, and returns how long the ninth took to come.
func lastWait(t *testing.T, serve func(send func(wsMessage)), run func(ctx context.Context, url string)) time.Duration {
	t.Helper()
	const drops = 8
	dials := make(chan time.Time, 100)
	hungUp := make(chan time.Time, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials <- time.Now()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { conn.Close(); hungUp <- time.Now() }()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"))
		send := func(m wsMessage) {
			b, _ := json.Marshal(m)
			_ = writeFrame(conn, opText, b, false)
		}
		_, _, _, _ = readFrame(rw.Reader) // connection_init
		send(wsMessage{Type: "connection_ack"})
		_, _, _, _ = readFrame(rw.Reader) // register_handlers, or subscribe
		serve(send)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); run(ctx, srv.URL) }()
	defer func() { cancel(); <-done }()
	var gone time.Time
	for n := 0; ; n++ {
		select {
		case at := <-dials:
			if n == drops {
				return at.Sub(gone)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("connection %d never came", n+1)
		}
		gone = <-hungUp
	}
}

// A plugin that was registered is back soon after its server restarts, however often the
// server has restarted since the plugin started.
func TestHandlerConn_ARegisteredSessionStartsTheBackoffAgain(t *testing.T) {
	growingBackoff(t)
	run := func(ctx context.Context, url string) { _ = (&HandlerConn{endpoint: url}).Run(ctx) }
	registers := func(send func(wsMessage)) { send(wsMessage{Type: "registered"}) }
	if got := lastWait(t, registers, run); got > 300*time.Millisecond {
		t.Errorf("after eight sessions that were registered the plugin waited %v, want about %v", got, reconnectMin)
	}
	if got := lastWait(t, func(func(wsMessage)) {}, run); got < 300*time.Millisecond {
		t.Errorf("a server that drops the registration eight times was dialed again after %v, want about %v", got, reconnectMax)
	}
}

// The same for a subscription, which counts as good once it has held for a while.
func TestSubscriber_ASubscriptionThatHeldStartsTheBackoffAgain(t *testing.T) {
	growingBackoff(t)
	run := func(ctx context.Context, url string) {
		_ = (&Subscriber{endpoint: url, Field: "ticketsEvents"}).Run(ctx, func(context.Context, Event) error { return nil })
	}
	subscriptionSettled = time.Millisecond
	if got := lastWait(t, func(func(wsMessage)) { time.Sleep(10 * time.Millisecond) }, run); got > 300*time.Millisecond {
		t.Errorf("after eight subscriptions that held it waited %v, want about %v", got, reconnectMin)
	}
	subscriptionSettled = time.Hour
	if got := lastWait(t, func(func(wsMessage)) {}, run); got < 300*time.Millisecond {
		t.Errorf("a server that refuses eight times was dialed again after %v, want about %v", got, reconnectMax)
	}
}

package eventbus

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// fakeExec records the statement and arguments Notify issues.
type fakeExec struct {
	sql  string
	args []any
}

func (f *fakeExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.sql, f.args = sql, args
	return pgconn.CommandTag{}, nil
}

func TestNotify(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "user-1"})
	fe := &fakeExec{}
	err := Notify(ctx, fe, Event{
		EventType:    "invoices.created",
		ResourceType: "invoices",
		ResourceID:   "inv-1",
	})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if !strings.Contains(fe.sql, "pg_notify") {
		t.Errorf("sql = %q, want a pg_notify call", fe.sql)
	}
	if len(fe.args) != 2 || fe.args[0] != Channel {
		t.Fatalf("args = %v, want [%q, payload]", fe.args, Channel)
	}
	payload, _ := fe.args[1].(string)
	for _, want := range []string{
		`"event_type":"invoices.created"`,
		`"resource_type":"invoices"`,
		`"actor_user_id":"user-1"`,
		`"occurred_at"`,
	} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload %q missing %q", payload, want)
		}
	}
}

func TestHub_FanOutByResourceType(t *testing.T) {
	h := NewHub()
	inv, cancelInv := h.Subscribe("invoices")
	defer cancelInv()
	usr, cancelUsr := h.Subscribe("users")
	defer cancelUsr()

	h.Publish(Event{ResourceType: "invoices", ResourceID: "a"})
	select {
	case e := <-inv:
		if e.ResourceID != "a" {
			t.Errorf("invoices subscriber got %q", e.ResourceID)
		}
	default:
		t.Fatal("invoices subscriber received nothing")
	}
	select {
	case <-usr:
		t.Fatal("users subscriber received an invoices event")
	default:
	}
}

func TestHub_Unsubscribe(t *testing.T) {
	h := NewHub()
	ch, cancel := h.Subscribe("invoices")
	cancel()
	if _, ok := <-ch; ok {
		t.Error("channel should be closed after unsubscribe")
	}
	h.Publish(Event{ResourceType: "invoices"}) // must not panic on a closed sub
}

func TestHub_DropsSlowSubscriber(t *testing.T) {
	h := NewHub()
	ch, cancel := h.Subscribe("invoices")
	defer cancel()
	// Overrun the buffer without ever draining.
	for i := 0; i < subscriberBuffer+5; i++ {
		h.Publish(Event{ResourceType: "invoices"})
	}
	// The slow subscriber must have been dropped: draining ends at a closed
	// channel rather than blocking forever.
	for range ch {
	}
}

// fakeConn delivers a fixed list of notification payloads, then blocks until
// its context is cancelled.
type fakeConn struct {
	notifs []string
	i      int
}

func (c *fakeConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (c *fakeConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	if c.i < len(c.notifs) {
		n := &pgconn.Notification{Channel: Channel, Payload: c.notifs[c.i]}
		c.i++
		return n, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c *fakeConn) Close(context.Context) error { return nil }

func TestListener_RepublishesNotifications(t *testing.T) {
	hub := NewHub()
	ch, cancel := hub.Subscribe("invoices")
	defer cancel()
	conn := &fakeConn{notifs: []string{
		`{"event_type":"invoices.created","resource_type":"invoices","resource_id":"x"}`,
		`not json`, // malformed — skipped, not fatal
	}}
	l := NewListener(hub, func(context.Context) (NotifyConn, error) { return conn, nil }, slog.New(slog.DiscardHandler))

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go l.Run(ctx)

	select {
	case e := <-ch:
		if e.ResourceID != "x" {
			t.Errorf("got resource id %q, want x", e.ResourceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener delivered no event")
	}
}

// TestListener_LogsAnOutageOnce: a connection that keeps failing is reported
// once, not once per retry, and its recovery is reported too.
func TestListener_LogsAnOutageOnce(t *testing.T) {
	hub := NewHub()
	ch, cancel := hub.Subscribe("invoices")
	defer cancel()
	var out bytes.Buffer
	opens := 0
	conn := &fakeConn{notifs: []string{`{"event_type":"invoices.created","resource_type":"invoices","resource_id":"x"}`}}
	l := NewListener(hub, func(context.Context) (NotifyConn, error) {
		if opens++; opens <= 3 {
			return nil, errors.New("connection refused by server")
		}
		return conn, nil
	}, slog.New(slog.NewTextHandler(&out, nil)))
	l.retry = time.Millisecond

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Error("no event after the listener recovered")
	}
	stop()
	<-done
	if n := strings.Count(out.String(), "connection refused by server"); n != 1 {
		t.Errorf("outage logged %d times, want 1:\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "reconnected") {
		t.Errorf("recovery not logged:\n%s", out.String())
	}
}

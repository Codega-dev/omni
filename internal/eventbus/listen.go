package eventbus

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// NotifyConn is the database connection a Listener consumes — a dedicated
// connection that issues LISTEN and then blocks for notifications. A
// *pgx.Conn satisfies it.
type NotifyConn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// Listener LISTENs on the events channel and republishes every notification
// through a Hub.
//
// **invariant:** Run returns only when its context is cancelled; a dropped
// database connection is reconnected, not surfaced.
type Listener struct {
	hub   *Hub
	open  func(context.Context) (NotifyConn, error)
	retry time.Duration
}

// NewListener returns a Listener that publishes to hub and obtains its
// dedicated connection from open.
func NewListener(hub *Hub, open func(context.Context) (NotifyConn, error)) *Listener {
	return &Listener{hub: hub, open: open, retry: time.Second}
}

// Run consumes notifications until ctx is cancelled. A connection error is not
// fatal — Run waits briefly and reconnects.
func (l *Listener) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := l.consume(ctx); err != nil && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(l.retry):
			}
		}
	}
}

// consume opens one connection, LISTENs, and republishes notifications until
// the connection fails or ctx is cancelled.
func (l *Listener) consume(ctx context.Context) error {
	conn, err := l.open(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "listen "+Channel); err != nil {
		return err
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var e Event
		if err := json.Unmarshal([]byte(n.Payload), &e); err != nil {
			continue // a malformed payload is skipped, not fatal
		}
		l.hub.Publish(e)
	}
}

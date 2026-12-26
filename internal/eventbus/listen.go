package eventbus

import (
	"context"
	"encoding/json"
	"log/slog"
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
// **invariant:** an outage is logged once when it starts and once when LISTEN
// works again. While the listener is down no subscriber receives a table
// event, and nothing else reports it.
type Listener struct {
	hub   *Hub
	open  func(context.Context) (NotifyConn, error)
	log   *slog.Logger
	retry time.Duration
	down  bool // an outage has been logged; only Run's goroutine touches it
}

// NewListener returns a Listener that publishes to hub and obtains its
// dedicated connection from open. Outages are reported to log.
func NewListener(hub *Hub, open func(context.Context) (NotifyConn, error), log *slog.Logger) *Listener {
	return &Listener{hub: hub, open: open, log: log, retry: time.Second}
}

// Run consumes notifications until ctx is cancelled. A connection error is not
// fatal — Run waits briefly and reconnects.
func (l *Listener) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := l.consume(ctx); err != nil && ctx.Err() == nil {
			if !l.down {
				l.down = true
				l.log.Error("event listener down: subscriptions receive no table events until it reconnects", "err", err)
			}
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
	if l.down {
		l.down = false
		l.log.Info("event listener reconnected")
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

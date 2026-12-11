package eventbus

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// Channel is the Postgres NOTIFY channel every mutation event travels on.
const Channel = "events"

// Event is one event a subscriber receives. Two flavours share the bus: a
// table mutation event carries metadata only (Payload nil — the subscriber
// refetches the row), while an ephemeral event published via the `publish`
// mutation carries its data inline in Payload (there is no row to refetch).
type Event struct {
	EventType    string `json:"event_type"`    // e.g. "invoices.created" or "chat.room42"
	ResourceType string `json:"resource_type"` // table name, or an ephemeral channel
	ResourceID   string `json:"resource_id"`
	ActorUserID  string `json:"actor_user_id,omitempty"`
	GroupID      string `json:"group_id,omitempty"`
	// OwnerID carries the recipient of a @personal table row (e.g.
	// Notifications.recipient_id) so a subscriber can be filtered
	// without refetching. Empty for non-personal tables. An ephemeral
	// channel event published with a recipientID carries that recipient
	// here too, so the delivery gate can address it to one user.
	OwnerID string `json:"owner_id,omitempty"`
	// PrevOwnerID and PrevGroupID carry a saved row's author and shared
	// group before an update that changed either. Both are empty on every
	// other event, and neither is exposed on the GraphQL Event type.
	PrevOwnerID string          `json:"prev_owner_id,omitempty"`
	PrevGroupID string          `json:"prev_group_id,omitempty"`
	OccurredAt  time.Time       `json:"occurred_at"`
	Payload     json.RawMessage `json:"payload,omitempty"` // ephemeral events only; nil for table events
}

// Exec runs a parameterized statement — the subset of pgx.Tx that Notify
// needs. A pgx.Tx satisfies it; a resolver hands Notify the mutation's own
// transaction, so the event and the mutation commit together.
type Exec interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Notify emits e on the events channel through exec. Called with a mutation's
// transaction, the NOTIFY is delivered only if that transaction commits. The
// actor defaults to the authenticated user from ctx, the timestamp to now.
func Notify(ctx context.Context, exec Exec, e Event) error {
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	if e.ActorUserID == "" {
		if u, ok := auth.UserFromContext(ctx); ok {
			e.ActorUserID = u.ID
		}
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = exec.Exec(ctx, "select pg_notify($1, $2)", Channel, string(payload))
	return err
}

// LocalPublisher delivers an event to in-process subscribers immediately,
// with no database round-trip. *Hub satisfies it.
type LocalPublisher interface {
	Publish(Event)
}

// PublishLocal stamps the actor (from ctx) and OccurredAt — exactly like
// Notify — then hands the event straight to an in-process publisher (the
// Hub). It preserves a preset OwnerID, so a publish mutation addressing an
// event to one user flows through into the delivery gate. Use it for
// ephemeral events that have no row to persist: there's no pg_notify and
// no listener hop, so it reaches only subscribers on this process (which is
// the whole deployment in the single-instance appliance).
func PublishLocal(ctx context.Context, pub LocalPublisher, e Event) {
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	if e.ActorUserID == "" {
		if u, ok := auth.UserFromContext(ctx); ok {
			e.ActorUserID = u.ID
		}
	}
	pub.Publish(e)
}

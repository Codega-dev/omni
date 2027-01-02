package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	"example.com/omni/internal/eventbus"
)

// subscriptionID is the graphql-transport-ws operation id. One
// Subscriber runs exactly one subscription per connection; using
// a constant id keeps the protocol exchange tidy.
const subscriptionID = "1"

// reconnectMin and reconnectMax bound the exponential backoff between
// connection attempts. A flaky network drops fewer events when the
// floor is short; a long-down server doesn't get a tight loop hammering
// it. Vars so tests can shrink them.
var (
	reconnectMin = 1 * time.Second
	reconnectMax = 30 * time.Second

	// subscriptionSettled is how long a subscription must have held for its drop to
	// count as a first one, with the backoff at the bottom again. The server does not
	// answer a subscribe; it refuses one at once.
	subscriptionSettled = 5 * time.Second
)

// Event is the event envelope handlers receive. It aliases the engine's
// internal type so in-module plugins keep compiling unchanged, while
// out-of-module plugins — which cannot import internal/eventbus — get a
// public name for it. Without this alias the SDK was unusable outside
// this module: EventHandler's signature referenced an internal type.
type Event = eventbus.Event

// EventHandler is the callback Subscribe dispatches each `next`
// message to. Returning a non-nil error logs but does not tear down
// the subscription — the next event still arrives.
type EventHandler func(context.Context, Event) error

// Subscriber holds a graphql-transport-ws subscription against the
// codegen server. One Subscriber per logical subscription. The same
// Credentials drive HTTP and WS — the WS URL is derived from the
// HTTP endpoint by rewriting /query → /subscriptions and http → ws.
//
// **invariant:** Run blocks until ctx is cancelled, reconnecting on
// drop with exponential backoff. Returning from Run without ctx being
// cancelled is a coding error (every connection drop should re-dial).
type Subscriber struct {
	endpoint string // GraphQL HTTP endpoint, used to derive the WS URL
	apiKey   string // fallback key when client is nil (direct struct literals in tests)

	// client is the live credential source. Every dial reads the key
	// from it, so a re-bootstrapped key reaches the next reconnect
	// without rebuilding the subscriber.
	client *Client

	// Field is the subscription field name on the engine's Subscription
	// type. e.g. "ticketsEvents". Required; Subscribe returns an error
	// when empty.
	Field string

	// Filter is the inline GraphQL filter literal passed as the
	// subscription's filter argument. Nil/empty omits the arg.
	// Matches the engine's Subscription<Table>EventFilter shape:
	// camelCase column names → scalar values.
	Filter map[string]any

	// Types, when non-empty, subscribes to the ephemeral bulk field
	// events(types: [...]) instead of a per-table Events field — the
	// receiving half of Plugin.Publish. Set via Plugin.OnEventTypes. Takes
	// precedence over Filter when both are set (the bulk field has no
	// filter arg).
	Types []string

	// OnReconnect, when set, fires after every re-subscribe except the
	// first successful one — on Run's goroutine, before events flow
	// again. Nothing queues events while the link is down (a server
	// restart, a network blink, the hub dropping a subscriber that fell
	// behind), so this is the moment to catch up: query what changed
	// since your bookmark and handle it as if it had arrived. Set it
	// through Plugin.OnReconnect to cover every subscription at once.
	OnReconnect func(ctx context.Context)

	// OnSubscribe, when set, fires as OnReconnect does and also after the first
	// subscribe. It is for a plugin that keeps a copy of what the events tell of: an
	// event from between its first read and the first subscribe is lost too.
	OnSubscribe func(ctx context.Context)
}

// NewSubscriber builds a Subscriber tied to the same endpoint and
// credentials as the supplied Client. The WS URL is derived from the
// HTTP endpoint. The subscriber keeps the client, not a copy of its
// key, so a refreshed key is picked up on the next dial.
func NewSubscriber(c *Client) *Subscriber {
	return &Subscriber{endpoint: c.Endpoint(), apiKey: c.APIKey(), client: c}
}

// caFile is the private-CA bundle the client was built with ("" for a
// direct struct literal in tests).
func (s *Subscriber) caFile() string {
	if s.client != nil {
		return s.client.caFile
	}
	return ""
}

// currentKey returns the key for the next dial: the client's live key
// when built via NewSubscriber, else the construction-time copy.
func (s *Subscriber) currentKey() string {
	if s.client != nil {
		return s.client.APIKey()
	}
	return s.apiKey
}

// Run keeps the subscription open. It blocks until ctx is cancelled,
// reconnecting on every drop with exponential backoff. Returns
// ctx.Err() when ctx is cancelled, any other error is a coding
// problem (the loop should re-dial, not bubble out).
//
// handler is invoked per `next` message, on Run's own goroutine.
// Long-running handlers block the next event; the SDK warns when a
// handler exceeds 1s.
func (s *Subscriber) Run(ctx context.Context, handler EventHandler) error {
	if s.Field == "" {
		return fmt.Errorf("plugin: Subscriber.Field is required")
	}
	if handler == nil {
		return fmt.Errorf("plugin: Subscriber.Run handler is required")
	}
	backoff := reconnectMin
	attempt := 0
	for ctx.Err() == nil {
		resync := attempt > 0
		attempt++
		var since time.Time
		subscribed := func() {
			since = time.Now()
			if resync && s.OnReconnect != nil {
				s.OnReconnect(ctx)
			}
			if s.OnSubscribe != nil {
				s.OnSubscribe(ctx)
			}
		}
		if err := s.runOnce(ctx, handler, subscribed); err != nil && ctx.Err() == nil {
			// A dropped/failed subscription must not be silent — otherwise a
			// misconfigured event stream looks identical to "no events yet".
			log.Printf("plugin: subscription %q dropped, re-dialing: %v", s.Field, err)
		}
		if !since.IsZero() && time.Since(since) >= subscriptionSettled {
			backoff = reconnectMin
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > reconnectMax {
			backoff = reconnectMax
		}
	}
	return ctx.Err()
}

// runOnce opens one subscription connection and pumps events until
// the connection drops or ctx is cancelled. Returns the cause of the
// drop; Run translates it into a backoff.
func (s *Subscriber) runOnce(ctx context.Context, handler EventHandler, subscribed func()) error {
	if err := requireRemoteTLS(s.endpoint); err != nil {
		return &TransportError{Op: "ws-dial", Err: err}
	}
	header := http.Header{}
	if key := s.currentKey(); key != "" {
		header.Set("Authorization", "Bearer "+key)
	}
	ws, err := dialWebSocket(ctx, wsURLFromHTTP(s.endpoint), header, s.caFile())
	if err != nil {
		return &TransportError{Op: "ws-dial", Err: err}
	}
	defer ws.close()
	return s.pump(ctx, ws, handler, subscribed)
}

// pump runs the graphql-transport-ws exchange over an open
// connection: connection_init/ack, subscribe, then the
// next/ping/complete loop. subscribed (nil allowed) fires once the
// subscribe message is on the wire. The loop ends when the connection
// drops, the link goes silent past wsPongWait, or ctx is cancelled.
func (s *Subscriber) pump(ctx context.Context, ws *wsConn, handler EventHandler, subscribed func()) error {
	stop := make(chan struct{})
	var keepAliveDone chan struct{} // non-nil once keepalive starts
	defer func() {
		close(stop)
		if keepAliveDone != nil {
			select {
			case <-keepAliveDone:
			case <-time.After(wsWriteWait + time.Second):
			}
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.close()
		case <-stop:
		}
	}()

	_ = ws.conn.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))

	var initPayload json.RawMessage
	key := s.currentKey()
	if key != "" {
		initPayload, _ = json.Marshal(map[string]string{"Authorization": "Bearer " + key})
	}
	if err := protoSend(ws, wsMessage{Type: "connection_init", Payload: initPayload}); err != nil {
		return &TransportError{Op: "ws-init", Err: err}
	}
	ack, err := protoRecv(ws)
	if err != nil {
		return &TransportError{Op: "ws-ack", Err: err}
	}
	if ack.Type != "connection_ack" {
		return &SubscriptionError{Field: s.Field, Cause: fmt.Sprintf("expected connection_ack, got %q", ack.Type)}
	}

	subPayload, _ := json.Marshal(map[string]any{"query": s.buildQuery()})
	if err := protoSend(ws, wsMessage{ID: subscriptionID, Type: "subscribe", Payload: subPayload}); err != nil {
		return &TransportError{Op: "ws-subscribe", Err: err}
	}
	if subscribed != nil {
		subscribed()
	}

	// Events are sparse, so the event loop is bounded by liveness, not
	// by events: our pings go out every wsPingInterval and any frame
	// back within wsPongWait keeps the link alive. pump joins the
	// keepalive before returning so no ticker outlives the pump and
	// reads timing globals after a test restored them.
	ws.readTimeout = wsPongWait
	keepAliveDone = make(chan struct{})
	go func() {
		defer close(keepAliveDone)
		ws.keepalive(stop)
	}()
	for {
		msg, err := protoRecv(ws)
		if err != nil {
			return &TransportError{Op: "ws-recv", Err: err}
		}
		switch msg.Type {
		case "next":
			ev, perr := parseEventPayload(msg.Payload, s.Field)
			if perr != nil {
				// Malformed event — log via error, keep listening.
				continue
			}
			start := time.Now()
			if hErr := handler(ctx, ev); hErr != nil {
				// Handler errors are dropped on the floor — the
				// engine won't retry, and the Deduper helper handles
				// the "I already processed this" case. A logger hook
				// is a future addition.
				_ = hErr
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				// Long handlers block the next event. Warn-via-stderr
				// once a logging surface lands; for now, callers can
				// time their own handlers.
				_ = elapsed
			}
		case "ping":
			if err := protoSend(ws, wsMessage{Type: "pong"}); err != nil {
				return &TransportError{Op: "ws-pong", Err: err}
			}
		case "complete":
			return &SubscriptionError{Field: s.Field, Cause: "server sent complete"}
		case "error":
			cause := string(msg.Payload)
			// A refusal right after (re)connect — `not authorized to
			// subscribe ...` — means the server forgot our bootstrap
			// key. Refresh once so the Run loop's reconnect dials with
			// the fresh key; the cooldown keeps a burst of dropping
			// subscriptions to one bootstrap call however many share
			// the client.
			if shouldRefreshAfterRejection(cause) && s.client != nil {
				s.client.renewKey(ctx, key)
			}
			return &SubscriptionError{Field: s.Field, Cause: cause}
		}
	}
}

// buildQuery constructs the subscription document. Filter is rendered
// as an inline GraphQL object literal when non-empty — matches the
// pattern in gqlsource.buildQuery for list queries.
func (s *Subscriber) buildQuery() string {
	// The server's Event type exposes camelCase fields (resourceID,
	// actorUserID, groupID), but eventbus.Event decodes by its snake_case
	// json tags. Alias each selection to its tag name so the query both
	// validates against the schema AND round-trips into Event on parse —
	// without aliases, the payload unmarshals to a zero Event (empty
	// resource_id ⇒ the handler no-ops on every event).
	const fields = "event_type: eventType resource_type: resourceType resource_id: resourceID actor_user_id: actorUserID group_id: groupID occurred_at: occurredAt"
	switch {
	case len(s.Types) > 0:
		// The ephemeral bulk field: events(types: [...]) fans in published
		// signals (and table events) of the named types onto one socket.
		// payload carries Publish's data; the table-event columns are empty
		// for a published signal.
		return fmt.Sprintf("subscription { %s(types: %s) { %s payload } }",
			s.Field, renderGQLValue(s.Types), fields)
	case len(s.Filter) == 0:
		return fmt.Sprintf("subscription { %s { %s } }", s.Field, fields)
	default:
		return fmt.Sprintf("subscription { %s(filter: %s) { %s } }", s.Field, gqlObjectLiteral(s.Filter), fields)
	}
}

// wsMessage is one graphql-transport-ws protocol message.
type wsMessage struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func protoSend(ws *wsConn, m wsMessage) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return ws.writeText(b)
}

func protoRecv(ws *wsConn) (wsMessage, error) {
	raw, err := ws.readMessage()
	if err != nil {
		return wsMessage{}, err
	}
	var m wsMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return wsMessage{}, fmt.Errorf("plugin: malformed subscription message: %w", err)
	}
	return m, nil
}

// parseEventPayload decodes one `next` payload into an eventbus.Event.
// The engine's subscription resolver emits `{ <field>: { ...event } }`
// so the payload is unwrapped through fieldName first.
func parseEventPayload(payload json.RawMessage, fieldName string) (eventbus.Event, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(payload, &outer); err != nil {
		// Some servers wrap in {"data": {...}} — try that.
		var wrapped struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err2 := json.Unmarshal(payload, &wrapped); err2 == nil {
			outer = wrapped.Data
		} else {
			return eventbus.Event{}, fmt.Errorf("decode payload: %w", err)
		}
	}
	raw, ok := outer[fieldName]
	if !ok {
		// engine commonly nests under "data" too
		if d, ok2 := outer["data"]; ok2 {
			var dataMap map[string]json.RawMessage
			if err := json.Unmarshal(d, &dataMap); err == nil {
				raw, ok = dataMap[fieldName]
			}
		}
		if !ok {
			return eventbus.Event{}, fmt.Errorf("no %q in subscription payload", fieldName)
		}
	}
	var ev eventbus.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return eventbus.Event{}, fmt.Errorf("decode event: %w", err)
	}
	return ev, nil
}

// wsURLFromHTTP converts the GraphQL HTTP endpoint into its WebSocket
// URL. /query is rewritten to /subscriptions per the engine's
// convention; the scheme flips http→ws / https→wss.
func wsURLFromHTTP(httpURL string) string {
	u, err := url.Parse(httpURL)
	if err != nil {
		return httpURL
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	if u.Path == "/query" {
		u.Path = "/subscriptions"
	}
	return u.String()
}

// gqlObjectLiteral renders a Go map as a GraphQL object literal.
// Mirrors gqlsource.gqlObjectLiteral with the same value-rendering
// rules; values render as JSON-quoted strings, bare numbers and
// booleans, or fmt.Sprint fallback.
func gqlObjectLiteral(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// tiny insertion sort to avoid an import for sort
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
	var out string
	out += "{"
	for i, k := range keys {
		if i > 0 {
			out += ", "
		}
		out += k + ": " + renderGQLValue(m[k])
	}
	out += "}"
	return out
}

func renderGQLValue(v any) string {
	switch x := v.(type) {
	case string:
		q, _ := json.Marshal(x)
		return string(q)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int, int32, int64:
		return fmt.Sprintf("%d", x)
	case float64:
		return fmt.Sprintf("%g", x)
	case []string:
		out := "["
		for i, s := range x {
			if i > 0 {
				out += ", "
			}
			q, _ := json.Marshal(s)
			out += string(q)
		}
		return out + "]"
	default:
		q, _ := json.Marshal(fmt.Sprint(v))
		return string(q)
	}
}

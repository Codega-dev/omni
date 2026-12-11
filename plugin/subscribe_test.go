package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/eventbus"
)

func TestBuildQuery_NoFilter(t *testing.T) {
	s := &Subscriber{Field: "ticketsEvents"}
	q := s.buildQuery()
	for _, want := range []string{"subscription {", "ticketsEvents", "event_type: eventType", "resource_id: resourceID", "actor_user_id: actorUserID"} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q: %s", want, q)
		}
	}
	if strings.Contains(q, "filter:") {
		t.Errorf("query should not carry filter arg when Filter is nil: %s", q)
	}
}

// TestSubscription_RoundTrips guards the field-alias contract end to end: the
// query selects the server's camelCase Event fields but aliases each to its
// eventbus.Event json tag, so a `next` payload keyed by those aliases decodes
// into a fully-populated Event. Without the aliases the query either fails
// schema validation (resourceId vs resourceID) or decodes to a zero Event with
// an empty ResourceID — which makes every downstream handler silently no-op.
func TestSubscription_RoundTrips(t *testing.T) {
	s := &Subscriber{Field: "events", Types: []string{"bugs"}}
	q := s.buildQuery()
	for _, want := range []string{"resource_id: resourceID", "actor_user_id: actorUserID", "group_id: groupID", "event_type: eventType"} {
		if !strings.Contains(q, want) {
			t.Fatalf("query missing alias %q: %s", want, q)
		}
	}

	// A server response, keyed exactly as the aliases request.
	payload := json.RawMessage(`{"data":{"events":{` +
		`"event_type":"bugs.updated","resource_type":"bugs",` +
		`"resource_id":"b1-uuid","actor_user_id":"u1","group_id":"g1",` +
		`"occurred_at":"2026-08-07T17:00:00Z"}}}`)
	ev, err := parseEventPayload(payload, "events")
	if err != nil {
		t.Fatalf("parseEventPayload: %v", err)
	}
	if ev.ResourceID != "b1-uuid" {
		t.Errorf("ResourceID = %q, want b1-uuid (the id HandleBug keys on)", ev.ResourceID)
	}
	if ev.EventType != "bugs.updated" || ev.ResourceType != "bugs" || ev.GroupID != "g1" {
		t.Errorf("event did not round-trip: %+v", ev)
	}
}

func TestBuildQuery_Types(t *testing.T) {
	s := &Subscriber{Field: "events", Types: []string{"git.changed", "chat.room42"}}
	q := s.buildQuery()
	if !strings.Contains(q, `events(types: ["git.changed", "chat.room42"])`) {
		t.Errorf("query missing typed events arg: %s", q)
	}
	if !strings.Contains(q, "payload") {
		t.Errorf("ephemeral query should select payload: %s", q)
	}
	if strings.Contains(q, "filter:") {
		t.Errorf("types query should not carry a filter arg: %s", q)
	}
}

func TestBuildQuery_WithFilter(t *testing.T) {
	s := &Subscriber{
		Field: "ticketsEvents",
		Filter: map[string]any{
			"eventType": "tickets.updated",
			"groupId":   "abc-123",
		},
	}
	q := s.buildQuery()
	if !strings.Contains(q, "filter:") {
		t.Errorf("query missing filter arg: %s", q)
	}
	if !strings.Contains(q, `eventType: "tickets.updated"`) {
		t.Errorf("query missing typed eventType: %s", q)
	}
	if !strings.Contains(q, `groupId: "abc-123"`) {
		t.Errorf("query missing typed groupId: %s", q)
	}
}

func TestWSURLFromHTTP(t *testing.T) {
	cases := map[string]string{
		"http://host/query":        "ws://host/subscriptions",
		"https://host/query":       "wss://host/subscriptions",
		"http://host:8080/query":   "ws://host:8080/subscriptions",
		"http://host/other":        "ws://host/other",
		"ws://host/subscriptions":  "ws://host/subscriptions",
		"wss://host/subscriptions": "wss://host/subscriptions",
	}
	for in, want := range cases {
		if got := wsURLFromHTTP(in); got != want {
			t.Errorf("wsURLFromHTTP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseEventPayload_DirectShape(t *testing.T) {
	payload := []byte(`{"ticketsEvents": {"event_type":"tickets.updated","resource_type":"Tickets","resource_id":"t1","occurred_at":"2026-05-27T10:00:00Z"}}`)
	ev, err := parseEventPayload(payload, "ticketsEvents")
	if err != nil {
		t.Fatalf("parseEventPayload: %v", err)
	}
	if ev.EventType != "tickets.updated" {
		t.Errorf("EventType = %q", ev.EventType)
	}
	if ev.ResourceID != "t1" {
		t.Errorf("ResourceID = %q", ev.ResourceID)
	}
}

func TestParseEventPayload_DataWrapped(t *testing.T) {
	payload := []byte(`{"data": {"ticketsEvents": {"event_type":"tickets.created","resource_type":"Tickets","resource_id":"t2","occurred_at":"2026-05-27T10:00:00Z"}}}`)
	ev, err := parseEventPayload(payload, "ticketsEvents")
	if err != nil {
		t.Fatalf("parseEventPayload (data-wrapped): %v", err)
	}
	if ev.ResourceID != "t2" {
		t.Errorf("ResourceID = %q", ev.ResourceID)
	}
}

func TestParseEventPayload_MissingField(t *testing.T) {
	payload := []byte(`{"otherEvents": {}}`)
	if _, err := parseEventPayload(payload, "ticketsEvents"); err == nil {
		t.Error("expected error when subscription field absent")
	}
}

func TestGqlObjectLiteral_StableOrder(t *testing.T) {
	m := map[string]any{"b": 1, "a": "x", "c": true}
	got := gqlObjectLiteral(m)
	want := `{a: "x", b: 1, c: true}`
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestSubscriber_Run_RequiresField(t *testing.T) {
	c, _ := NewClient(Credentials{Endpoint: "http://127.0.0.1", APIKey: "k"})
	s := NewSubscriber(c) // Field unset
	err := s.Run(context.Background(), func(context.Context, eventbus.Event) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "Field") {
		t.Errorf("Run with empty Field should error; got %v", err)
	}
}

func TestSubscriber_Run_RequiresHandler(t *testing.T) {
	c, _ := NewClient(Credentials{Endpoint: "http://127.0.0.1", APIKey: "k"})
	s := NewSubscriber(c)
	s.Field = "x"
	err := s.Run(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "handler") {
		t.Errorf("Run with nil handler should error; got %v", err)
	}
}

// fakeSubServer plays the server side of graphql-transport-ws over conn:
// accept connection_init, send connection_ack, accept subscribe, then send
// one `next` carrying a ticket event, then `complete`.
func fakeSubServer(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	r := bufio.NewReader(conn)
	send := func(m wsMessage) {
		b, _ := json.Marshal(m)
		_ = writeFrame(conn, opText, b, false)
	}
	recv := func() (wsMessage, bool) {
		_, _, payload, err := readFrame(r)
		if err != nil {
			return wsMessage{}, false
		}
		var m wsMessage
		_ = json.Unmarshal(payload, &m)
		return m, true
	}
	if m, ok := recv(); !ok || m.Type != "connection_init" {
		t.Errorf("server: expected connection_init, got %q (ok=%v)", m.Type, ok)
		return
	}
	send(wsMessage{Type: "connection_ack"})
	if m, ok := recv(); !ok || m.Type != "subscribe" {
		t.Errorf("server: expected subscribe, got %q (ok=%v)", m.Type, ok)
		return
	}
	send(wsMessage{
		ID:      subscriptionID,
		Type:    "next",
		Payload: json.RawMessage(`{"ticketsEvents": {"event_type":"tickets.created","resource_type":"Tickets","resource_id":"t1","occurred_at":"2026-05-27T10:00:00Z"}}`),
	})
	send(wsMessage{ID: subscriptionID, Type: "complete"})
}

func TestSubscriber_Pump_DeliversEventsToHandler(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()

	got := make(chan eventbus.Event, 1)
	handler := func(_ context.Context, ev eventbus.Event) error {
		got <- ev
		return nil
	}

	s := &Subscriber{Field: "ticketsEvents"}
	go fakeSubServer(t, serverEnd)
	ws := &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}
	err := s.pump(context.Background(), ws, handler, nil)
	if err == nil {
		t.Fatal("expected pump to end with the complete frame")
	}
	select {
	case ev := <-got:
		if ev.ResourceID != "t1" {
			t.Errorf("ResourceID = %q, want t1", ev.ResourceID)
		}
	case <-time.After(time.Second):
		t.Fatal("handler never received the event")
	}
}

func TestSubscriber_Pump_RespondsToProtocolPing(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()

	pongType := make(chan string, 1)
	go func() {
		defer serverEnd.Close()
		r := bufio.NewReader(serverEnd)
		send := func(m wsMessage) {
			b, _ := json.Marshal(m)
			_ = writeFrame(serverEnd, opText, b, false)
		}
		recv := func() wsMessage {
			_, _, p, _ := readFrame(r)
			var m wsMessage
			_ = json.Unmarshal(p, &m)
			return m
		}
		recv() // connection_init
		send(wsMessage{Type: "connection_ack"})
		recv() // subscribe
		send(wsMessage{Type: "ping"})
		pongType <- recv().Type
		send(wsMessage{Type: "complete"})
	}()

	s := &Subscriber{Field: "ticketsEvents"}
	ws := &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}
	_ = s.pump(context.Background(), ws, func(context.Context, eventbus.Event) error { return nil }, nil)

	select {
	case typ := <-pongType:
		if typ != "pong" {
			t.Errorf("client replied to ping with %q, want pong", typ)
		}
	case <-time.After(2 * time.Second):
		t.Error("server never received a reply to its ping")
	}
}

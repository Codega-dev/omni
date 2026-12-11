package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/pluginproto"
)

// TestSpike_WebSocket exercises the full Landing C transport: build
// schema → start an httptest WS server → connect a client speaking
// graphql-transport-ws → subscribe → publish via the hub → assert
// the client receives a `next` frame with the right payload. If this
// passes, the engine has no remaining transport-layer unknowns.
func TestSpike_WebSocket(t *testing.T) {
	const dsl = `
table Persons {
  id uuid pk
  name text
}
`
	schemaIR, err := parser.Parse("spike.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}

	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	handler := NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true })
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
	dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Handshake.
	mustWrite(t, conn, wsMessage{Type: msgConnectionInit})
	if got := mustRead(t, conn); got.Type != msgConnectionAck {
		t.Fatalf("expected connection_ack, got %q", got.Type)
	}

	// Subscribe.
	payload, _ := json.Marshal(subscribePayload{
		Query: `subscription { personsEvents { eventType resourceID resourceType } }`,
	})
	mustWrite(t, conn, wsMessage{ID: "1", Type: msgSubscribe, Payload: payload})

	// Wait for the server-side subscription goroutine to register
	// with the hub before publishing (otherwise the event drops on
	// the floor — Hub.Publish is fire-and-forget).
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })

	hub.Publish(eventbus.Event{
		EventType:    "Persons.created",
		ResourceType: "Persons",
		ResourceID:   "p1",
		OccurredAt:   time.Now().UTC(),
	})

	// Expect a `next` message with the GraphQL result.
	got := mustRead(t, conn)
	if got.Type != msgNext {
		t.Fatalf("expected %q, got %q (payload: %s)", msgNext, got.Type, got.Payload)
	}
	if got.ID != "1" {
		t.Errorf("expected id=1, got %q", got.ID)
	}
	var result struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(got.Payload, &result); err != nil {
		t.Fatalf("decode payload: %v (raw: %s)", err, got.Payload)
	}
	evt, ok := result.Data["personsEvents"].(map[string]any)
	if !ok {
		t.Fatalf("data.personsEvents = %T, want map; full data: %+v", result.Data["personsEvents"], result.Data)
	}
	if evt["eventType"] != "Persons.created" || evt["resourceID"] != "p1" {
		t.Errorf("unexpected event payload: %+v", evt)
	}

	// Cancel the subscription cleanly.
	mustWrite(t, conn, wsMessage{ID: "1", Type: msgComplete})
}

func mustWrite(t *testing.T, conn *websocket.Conn, msg wsMessage) {
	t.Helper()
	if err := conn.WriteJSON(msg); err != nil {
		t.Fatalf("write %q: %v", msg.Type, err)
	}
}

func mustRead(t *testing.T, conn *websocket.Conn) wsMessage {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var msg wsMessage
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("read: %v", err)
	}
	return msg
}

// TestWebSocket_DisabledApprovedRegistersDark pins the disabled-dark
// path: a disabled approved name registers with no router handlers
// and attached:false, reason:"disabled", while the row keeps the full
// announcement.
func TestWebSocket_DisabledApprovedRegistersDark(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	reg.verdicts["dark-plug"] = ApprovalApproved
	reg.disabled["dark-plug"] = true

	conn := dial(pluginInit("dark-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "dark-plug", Handlers: []string{"dark.op"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != FrameRegistered {
		t.Fatalf("disabled registration not acked: %q (%s)", got.Type, got.Payload)
	}
	var ack RegisteredPayload
	if err := json.Unmarshal(got.Payload, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.Attached || ack.Reason != "disabled" {
		t.Errorf("ack = %+v, want {attached:false, reason:disabled}", ack)
	}
	select {
	case r := <-reg.registered:
		if len(r.Handlers) != 1 || r.Handlers[0] != "dark.op" {
			t.Errorf("dark row lost the announcement: %v", r.Handlers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disabled registration never reached the registry")
	}
	if n := handler.Router.HandlerStats()["dark.op"]; n != 0 {
		t.Errorf("router learned %d entries for a disabled plugin, want none", n)
	}
}

// TestWebSocket_PendingEnabledRegistersDarkWithReason pins the
// pending-dark ack alongside the disabled one.
func TestWebSocket_PendingEnabledRegistersDarkWithReason(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	reg.verdicts["pending-plug"] = ApprovalPending

	conn := dial(pluginInit("pending-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "pending-plug", Handlers: []string{"pending.op"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != FrameRegistered {
		t.Fatalf("pending registration not acked: %q (%s)", got.Type, got.Payload)
	}
	var ack RegisteredPayload
	if err := json.Unmarshal(got.Payload, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.Attached || ack.Reason != "pending" {
		t.Errorf("ack = %+v, want {attached:false, reason:pending}", ack)
	}
	select {
	case <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("pending registration never reached the registry")
	}
	if n := handler.Router.HandlerStats()["pending.op"]; n != 0 {
		t.Errorf("router learned %d entries for a pending plugin, want none", n)
	}
}

// TestWebSocket_EnabledApprovedAttaches pins the attached ack.
func TestWebSocket_EnabledApprovedAttaches(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)

	conn := dial(pluginInit("live-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "live-plug", Handlers: []string{"live.op"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != FrameRegistered {
		t.Fatalf("approved registration not acked: %q (%s)", got.Type, got.Payload)
	}
	var ack RegisteredPayload
	if err := json.Unmarshal(got.Payload, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if !ack.Attached || ack.Reason != "" {
		t.Errorf("ack = %+v, want {attached:true, reason:empty}", ack)
	}
	select {
	case <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("approved registration never reached the registry")
	}
	if n := handler.Router.HandlerStats()["live.op"]; n != 1 {
		t.Errorf("router entries = %d, want 1 for an attached plugin", n)
	}
}

// TestWebSocket_ReattachPlugin pins the non-terminal reattach path:
// after ReattachPlugin the router holds no entry for the session and
// the connection received a reattach frame before the close; an
// unknown id reports false.
func TestWebSocket_ReattachPlugin(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)

	conn := dial(pluginInit("live-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "live-plug", Handlers: []string{"live.op"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != FrameRegistered {
		t.Fatalf("register failed: %q", got.Type)
	}
	var announced PluginRegistration
	select {
	case announced = <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("registration never reported")
	}
	if n := handler.Router.HandlerStats()["live.op"]; n != 1 {
		t.Fatalf("router entries = %d, want 1 before reattach", n)
	}

	if handler.ReattachPlugin("no-such-conn", "x") {
		t.Error("ReattachPlugin on unknown pluginID returned true")
	}
	if !handler.ReattachPlugin(announced.PluginID, "verdict changed") {
		t.Fatal("ReattachPlugin returned false for a live session")
	}
	if got := mustRead(t, conn); got.Type != FrameReattach {
		t.Fatalf("expected reattach frame, got %q (%s)", got.Type, got.Payload)
	} else {
		var rp ReattachPayload
		_ = json.Unmarshal(got.Payload, &rp)
		if rp.Reason != "verdict changed" {
			t.Errorf("reattach reason = %q", rp.Reason)
		}
	}
	if n := handler.Router.HandlerStats()["live.op"]; n != 0 {
		t.Errorf("router still holds %d entries after reattach, want none", n)
	}
	select {
	case id := <-reg.disconnected:
		if id != announced.PluginID {
			t.Errorf("Disconnected(%q) after reattach, want %q", id, announced.PluginID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnected never fired after reattach")
	}
	if handler.ReattachPlugin(announced.PluginID, "again") {
		t.Error("ReattachPlugin succeeded twice for the same session")
	}
}

// TestWebSocket_DisabledSubscriptionRefused pins the subscription
// gate for disabled identities: an approved but disabled plugin
// principal's subscribe is refused with a message naming the switch.
func TestWebSocket_DisabledSubscriptionRefused(t *testing.T) {
	schemaIR, err := parser.Parse("sub.dsl", []byte("table Persons {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	handler := NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true })
	handler.Router = NewPluginRouter()
	reg := newRecordingRegistry()
	reg.identityVerdicts["dark-sub"] = ApprovalApproved
	reg.identityDisabled["dark-sub"] = true
	handler.Registry = reg
	handler.IdentifyPlugin = testIdentifyPlugin
	// Authenticate vouches the plugin user into the connection context
	// so the gate keys on Kind == "plugin".
	handler.Authenticate = func(_ context.Context, tok string) (auth.User, error) {
		if tok == "plugin:dark-sub" {
			return auth.User{ID: "dark-sub", Kind: "plugin"}, nil
		}
		return auth.User{}, errors.New("unknown token")
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
	dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	mustWrite(t, conn, wsMessage{Type: msgConnectionInit, Payload: pluginInit("dark-sub")})
	if got := mustRead(t, conn); got.Type != msgConnectionAck {
		t.Fatalf("expected connection_ack, got %q", got.Type)
	}
	payload, _ := json.Marshal(subscribePayload{Query: `subscription { personsEvents { eventType } }`})
	mustWrite(t, conn, wsMessage{ID: "1", Type: msgSubscribe, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != msgError {
		t.Fatalf("disabled subscription not refused: %q (%s)", got.Type, got.Payload)
	}
	if !strings.Contains(string(got.Payload), "plugin is disabled") {
		t.Errorf("refusal does not say disabled: %s", got.Payload)
	}
	if strings.Contains(string(got.Payload), "not approved") {
		t.Errorf("disabled refusal blames approval: %s", got.Payload)
	}
}

// TestWebSocket_PendingSubscriptionRefused pins the subscription
// gate for pending identities: a pending plugin principal's subscribe
// is refused with the not-approved message.
func TestWebSocket_PendingSubscriptionRefused(t *testing.T) {
	schemaIR, err := parser.Parse("sub.dsl", []byte("table Persons {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	handler := NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true })
	handler.Router = NewPluginRouter()
	reg := newRecordingRegistry()
	reg.identityVerdicts["dark-sub"] = ApprovalPending
	handler.Registry = reg
	handler.IdentifyPlugin = testIdentifyPlugin
	// Authenticate vouches the plugin user into the connection context
	// so the gate keys on Kind == "plugin".
	handler.Authenticate = func(_ context.Context, tok string) (auth.User, error) {
		if tok == "plugin:dark-sub" {
			return auth.User{ID: "dark-sub", Kind: "plugin"}, nil
		}
		return auth.User{}, errors.New("unknown token")
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
	dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	mustWrite(t, conn, wsMessage{Type: msgConnectionInit, Payload: pluginInit("dark-sub")})
	if got := mustRead(t, conn); got.Type != msgConnectionAck {
		t.Fatalf("expected connection_ack, got %q", got.Type)
	}
	payload, _ := json.Marshal(subscribePayload{Query: `subscription { personsEvents { eventType } }`})
	mustWrite(t, conn, wsMessage{ID: "1", Type: msgSubscribe, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != msgError {
		t.Fatalf("pending subscription not refused: %q (%s)", got.Type, got.Payload)
	}
	if !strings.Contains(string(got.Payload), "not approved") {
		t.Errorf("refusal does not say not approved: %s", got.Payload)
	}
	if strings.Contains(string(got.Payload), "disabled") {
		t.Errorf("pending refusal blames the switch: %s", got.Payload)
	}
}

var darkReasonRows = []struct {
	name string
	att  Attachment
	want string
}{
	{"approved+enabled", Attachment{ApprovalApproved, true}, ""},
	{"pending+enabled", Attachment{ApprovalPending, true}, "pending"},
	{"rejected+enabled", Attachment{ApprovalRejected, true}, "rejected"},
	{"approved+disabled", Attachment{ApprovalApproved, false}, "disabled"},
	{"pending+disabled", Attachment{ApprovalPending, false}, "pending"},
	{"zero value", Attachment{}, "pending"},
}

func TestAttachment_DarkReason(t *testing.T) {
	for _, r := range darkReasonRows {
		t.Run(r.name, func(t *testing.T) {
			if got := r.att.darkReason(); got != r.want {
				t.Errorf("darkReason() = %q, want %q", got, r.want)
			}
		})
	}
}

// checkRefusal pins a refusal helper's wording per dark reason.
func checkRefusal(t *testing.T, refusal func(Attachment) error, disabledParts []string, notApprovedParts []string) {
	t.Helper()
	for _, r := range darkReasonRows {
		t.Run(r.name, func(t *testing.T) {
			err := refusal(r.att)
			if r.want == "" {
				if err != nil {
					t.Fatalf("attached identity refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("dark identity not refused")
			}
			msg := err.Error()
			if r.want == "disabled" {
				for _, p := range disabledParts {
					if !strings.Contains(msg, p) {
						t.Errorf("%q lacks %q", msg, p)
					}
				}
				if strings.Contains(msg, "not approved") {
					t.Errorf("disabled message blames approval: %q", msg)
				}
				return
			}
			for _, p := range notApprovedParts {
				if !strings.Contains(msg, p) {
					t.Errorf("%q lacks %q", msg, p)
				}
			}
			if strings.Contains(msg, "disabled") {
				t.Errorf("verdict message blames the switch: %q", msg)
			}
		})
	}
}

func TestSubscriptionRefusal_NamesTheSwitch(t *testing.T) {
	checkRefusal(t, subscriptionRefusal, []string{"disabled", "enables it"}, []string{"not approved"})
}

func TestUnnamedRegistrationRefusal_NamesTheSwitch(t *testing.T) {
	checkRefusal(t, unnamedRegistrationRefusal,
		[]string{"approved but disabled", "enable it"}, []string{"approved plugin identity", "announce a name"})
}

// stubRotator is a KeyRotator with a fixed expiry and a rotation
// counter, so the socket tests pin the renewal without a database.
type stubRotator struct {
	expiry  time.Time
	hasKey  bool
	rotated int
}

func (s *stubRotator) KeyExpiry(_ context.Context, _ string) (time.Time, bool) {
	return s.expiry, s.hasKey
}

func (s *stubRotator) RotateKey(_ context.Context, _ string) (string, time.Time, error) {
	s.rotated++
	return "rotated-key", time.Now().Add(90 * 24 * time.Hour), nil
}

// TestNeedsRotation_SevenDayWindow pins the pure renewal decision: a
// key expiring within seven days earns a credentials frame, a fresh
// one does not, a key that never expires never rotates, and an
// already-past expiry still renews (the session is owed a live key).
func TestNeedsRotation_SevenDayWindow(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"three days", now.Add(72 * time.Hour), true},
		{"seven days exactly", now.Add(7 * 24 * time.Hour), true},
		{"eight days", now.Add(8 * 24 * time.Hour), false},
		{"ninety days", now.Add(90 * 24 * time.Hour), false},
		{"never expires", time.Time{}, false},
		{"already past", now.Add(-time.Hour), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsRotation(tc.expires, now); got != tc.want {
				t.Errorf("needsRotation(%v) = %v, want %v", tc.expires, got, tc.want)
			}
		})
	}
}

// TestWebSocket_KeyRotationOnSocket pins the renewal on the wire: a
// session whose key expires in three days receives one credentials
// frame after registration, and none on the next heartbeat the same
// day (the check runs at most daily per session).
func TestWebSocket_KeyRotationOnSocket(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	rot := &stubRotator{expiry: time.Now().Add(72 * time.Hour), hasKey: true}
	handler.KeyRotation = rot

	conn := dial(pluginInit("rot-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "rot-plug", Handlers: []string{"rot.op"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != FrameRegistered {
		t.Fatalf("register failed: %q (%s)", got.Type, got.Payload)
	}
	select {
	case <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("registration never reported")
	}
	got := mustRead(t, conn)
	if got.Type != FrameCredentials {
		t.Fatalf("expected one credentials frame after registration, got %q (%s)", got.Type, got.Payload)
	}
	var creds CredentialsPayload
	if err := json.Unmarshal(got.Payload, &creds); err != nil || creds.APIKey != "rotated-key" {
		t.Fatalf("credentials payload = %s, err = %v", got.Payload, err)
	}
	if d := time.Until(creds.ExpiresAt); d < 89*24*time.Hour || d > 91*24*time.Hour {
		t.Errorf("rotated key expires in %v, want ~90 days", d)
	}
	if rot.rotated != 1 {
		t.Fatalf("rotations = %d, want 1 after registration", rot.rotated)
	}

	// The next heartbeat the same day re-stamps liveness but sends no
	// second frame.
	mustWrite(t, conn, wsMessage{Type: FrameHeartbeat})
	select {
	case <-reg.heartbeat:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat never reported")
	}
	// The fence proves the heartbeat was fully handled: a second
	// credentials frame would arrive before the pong and fail it.
	wsFence(t, conn)
	if rot.rotated != 1 {
		t.Errorf("rotations = %d after same-day heartbeat, want still 1", rot.rotated)
	}
}

// TestWebSocket_RefusedToolSpecRegistersDark pins that a tool spec the
// router refuses leaves the plugin dark, not dead: the ack is
// attached:false with the reason, nothing routes or lists, and the
// connection stays open for a corrected frame.
func TestWebSocket_RefusedToolSpecRegistersDark(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)

	conn := dial(pluginInit("badtool-id"))
	payload, _ := json.Marshal(RegisterPayload{
		Name:     "badtool-plug",
		Handlers: []string{"bad.op"},
		Tools:    []pluginproto.ToolSpec{{Name: "bad.op", Description: ""}},
	})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != FrameRegistered {
		t.Fatalf("refused tool not acked as registered: %q (%s)", got.Type, got.Payload)
	}
	var ack RegisteredPayload
	if err := json.Unmarshal(got.Payload, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.Attached || !strings.Contains(ack.Reason, "tool bad.op") {
		t.Errorf("ack = %+v, want attached:false with a tool reason", ack)
	}
	select {
	case <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("refused registration never reached the registry")
	}
	if n := handler.Router.HandlerStats()["bad.op"]; n != 0 {
		t.Errorf("router learned %d entries for a refused tool, want none", n)
	}
	if tools := handler.Router.Tools(); len(tools) != 0 {
		t.Errorf("refused plugin lists %+v", tools)
	}
	// The connection is still open: a corrected frame attaches.
	payload, _ = json.Marshal(RegisterPayload{
		Name:     "badtool-plug",
		Handlers: []string{"bad.op"},
		Tools:    []pluginproto.ToolSpec{{Name: "bad.op", Description: "fixed"}},
	})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got = mustRead(t, conn)
	if got.Type != FrameRegistered {
		t.Fatalf("corrected frame not acked: %q (%s)", got.Type, got.Payload)
	}
}

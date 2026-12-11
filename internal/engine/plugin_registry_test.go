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

// recordingRegistry captures PluginRegistry callbacks on channels so the
// test can wait for the async disconnect cleanup.
type recordedBeat struct {
	pluginID string
	health   *pluginproto.Heartbeat
}

type recordingRegistry struct {
	registered   chan PluginRegistration
	heartbeat    chan recordedBeat
	disconnected chan string
	// verdicts overrides the trust verdict per name; empty reads approved.
	verdicts map[string]Approval
	// disabled marks names whose enabled switch reads false; empty reads true.
	disabled map[string]bool
	// refusals counts CountRejectedAttempt calls per name.
	refusals map[string]int
	// identityVerdicts overrides AttachmentForIdentity's verdict; empty reads approved.
	identityVerdicts map[string]Approval
	// identityDisabled marks identities whose enabled switch reads false.
	identityDisabled map[string]bool
	// bound pins names to identities for IdentityMayRegister.
	bound map[string]string
	// reserved is NameMayRegister's refusal per name; absent names may register.
	reserved map[string]error
}

func newRecordingRegistry() *recordingRegistry {
	return &recordingRegistry{
		registered:   make(chan PluginRegistration, 4),
		heartbeat:    make(chan recordedBeat, 4),
		disconnected: make(chan string, 4),
		verdicts:     map[string]Approval{},
		disabled:     map[string]bool{},

		refusals:         map[string]int{},
		identityVerdicts: map[string]Approval{},
		identityDisabled: map[string]bool{},
		bound:            map[string]string{},
		reserved:         map[string]error{},
	}
}

func (r *recordingRegistry) Registered(reg PluginRegistration) { r.registered <- reg }
func (r *recordingRegistry) Heartbeat(pluginID string, health *pluginproto.Heartbeat) {
	r.heartbeat <- recordedBeat{pluginID: pluginID, health: health}
}
func (r *recordingRegistry) Disconnected(pluginID string) { r.disconnected <- pluginID }
func (r *recordingRegistry) AttachmentForName(name string) Attachment {
	v, ok := r.verdicts[name]
	if !ok {
		v = ApprovalApproved
	}
	return Attachment{Approval: v, Enabled: !r.disabled[name]}
}
func (r *recordingRegistry) AttachmentForIdentity(identity string) Attachment {
	v, ok := r.identityVerdicts[identity]
	if !ok {
		v = ApprovalApproved
	}
	return Attachment{Approval: v, Enabled: !r.identityDisabled[identity]}
}
func (r *recordingRegistry) IdentityMayRegister(name, identity string) bool {
	if bound, ok := r.bound[name]; ok {
		return bound == identity
	}
	return true
}
func (r *recordingRegistry) NameMayRegister(name string) error { return r.reserved[name] }
func (r *recordingRegistry) CountRejectedAttempt(name string)  { r.refusals[name]++ }

// testIdentifyPlugin treats "plugin:<id>" tokens as plugin credentials.
func testIdentifyPlugin(_ context.Context, tok string) (string, error) {
	if id, ok := strings.CutPrefix(tok, "plugin:"); ok && id != "" {
		return id, nil
	}
	return "", errors.New("not a plugin credential")
}

// pluginInit is a connection_init payload carrying id's plugin credential.
func pluginInit(id string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"Authorization": "Bearer plugin:" + id})
	return raw
}

// newRegistryTestServer serves a WS handler with a router, a recording
// registry, and the test plugin identifier.
func newRegistryTestServer(t *testing.T) (*WebSocketHandler, *recordingRegistry, func(init json.RawMessage) *websocket.Conn) {
	t.Helper()
	schemaIR, err := parser.Parse("gate.dsl", []byte("table Persons {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{eventbus.NewHub()}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	handler := NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true })
	handler.Router = NewPluginRouter()
	reg := newRecordingRegistry()
	handler.Registry = reg
	handler.IdentifyPlugin = testIdentifyPlugin
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dial := func(init json.RawMessage) *websocket.Conn {
		wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
		dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
		conn, _, err := dialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		mustWrite(t, conn, wsMessage{Type: msgConnectionInit, Payload: init})
		if got := mustRead(t, conn); got.Type != msgConnectionAck {
			t.Fatalf("expected connection_ack, got %q", got.Type)
		}
		return conn
	}
	return handler, reg, dial
}

// registerExpectingError sends a register frame and requires a refusal
// that installs nothing and reaches no registry row.
func registerExpectingError(t *testing.T, handler *WebSocketHandler, reg *recordingRegistry, conn *websocket.Conn, p RegisterPayload, why string) {
	t.Helper()
	payload, _ := json.Marshal(p)
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != msgError {
		t.Fatalf("%s: got %q (%s), want an error frame", why, got.Type, got.Payload)
	}
	wsFence(t, conn)
	mustNotHaveFired(t, reg.registered, why+": refused registration reached the registry")
	for _, h := range p.Handlers {
		if n := handler.Router.HandlerStats()[h]; n != 0 {
			t.Errorf("%s: router learned %d entries for %s", why, n, h)
		}
	}
}

// Regression: register frames used to need no credential at all, so an
// anonymous socket could register as the approved "auth" plugin and
// answer auth.resolve with any user id.
func TestWebSocket_RegistrationRequiresPluginCredential(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	handler.Authenticate = func(_ context.Context, tok string) (auth.User, error) {
		if tok == "human-token" {
			return auth.User{ID: "u-human", Kind: "human"}, nil
		}
		return auth.User{}, errors.New("unknown token")
	}
	hijack := RegisterPayload{Name: "auth", Handlers: []string{"auth.resolve"}}

	registerExpectingError(t, handler, reg, dial(nil), hijack, "no credential")
	human, _ := json.Marshal(map[string]string{"Authorization": "Bearer human-token"})
	registerExpectingError(t, handler, reg, dial(human), hijack, "human credential")
}

// TestWebSocket_ReservedNameIsRefused: a name the registry reports as
// reserved (a core table, a group handle, another fragment) is refused
// with that reason before any row or route exists; an unreserved name
// registers.
func TestWebSocket_ReservedNameIsRefused(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	reg.reserved["acme"] = errors.New(`plugin name: "acme" is reserved by group handle acme`)
	conn := dial(pluginInit("acme-plugin"))
	payload, _ := json.Marshal(RegisterPayload{Name: "acme", Handlers: []string{"acme.run"}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	if got.Type != msgError || !strings.Contains(string(got.Payload), "group handle acme") {
		t.Fatalf("got %q (%s), want an error naming the reserver", got.Type, got.Payload)
	}
	wsFence(t, conn)
	mustNotHaveFired(t, reg.registered, "refused registration reached the registry")
	if n := handler.Router.HandlerStats()["acme.run"]; n != 0 {
		t.Errorf("router learned %d entries for acme.run", n)
	}

	ok := dial(pluginInit("gadgets-plugin"))
	payload, _ = json.Marshal(RegisterPayload{Name: "gadgets", Handlers: []string{"gadgets.run"}})
	mustWrite(t, ok, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, ok); got.Type != FrameRegistered {
		t.Fatalf("unreserved name: %q (%s), want registered", got.Type, got.Payload)
	}
}

func TestWebSocket_NameBoundToAnotherIdentityIsRefused(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	reg.bound["auth"] = "auth-plugin"
	registerExpectingError(t, handler, reg, dial(pluginInit("wiki-plugin")),
		RegisterPayload{Name: "auth", Handlers: []string{"auth.resolve"}}, "another identity")

	conn := dial(pluginInit("auth-plugin"))
	payload, _ := json.Marshal(RegisterPayload{Name: "auth", Handlers: []string{"auth.resolve"}, Mode: ModeExclusive})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != FrameRegistered {
		t.Fatalf("the bound identity must register: %q (%s)", got.Type, got.Payload)
	}
	if r := <-reg.registered; r.Identity != "auth-plugin" {
		t.Errorf("registration identity = %q, want auth-plugin", r.Identity)
	}
}

func TestWebSocket_UnnamedRegistrationNeedsApprovedIdentity(t *testing.T) {
	handler, reg, dial := newRegistryTestServer(t)
	reg.identityVerdicts["new-plugin"] = ApprovalPending
	registerExpectingError(t, handler, reg, dial(pluginInit("new-plugin")),
		RegisterPayload{Handlers: []string{"auth.resolve"}}, "unnamed, pending identity")
}

// TestWebSocket_NamedRegistrationReachesRegistry proves the contract
// behind the plugin_registrations table: a register_handlers frame
// carrying name/version reports to the registry on register and again
// (with the same pluginID) on disconnect, while an anonymous frame
// routes without being reported.
func TestWebSocket_NamedRegistrationReachesRegistry(t *testing.T) {
	const dsl = `
table Persons {
  id uuid pk
  name text
}
`
	schemaIR, err := parser.Parse("reg.dsl", []byte(dsl))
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
	handler.Registry = reg
	handler.IdentifyPlugin = testIdentifyPlugin
	srv := httptest.NewServer(handler)
	defer srv.Close()

	dial := func() *websocket.Conn {
		wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
		dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
		conn, _, err := dialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		mustWrite(t, conn, wsMessage{Type: msgConnectionInit, Payload: pluginInit("test-plugin")})
		if got := mustRead(t, conn); got.Type != msgConnectionAck {
			t.Fatalf("expected connection_ack, got %q", got.Type)
		}
		return conn
	}

	// Named registration → Registered fires with the announced facts.
	conn := dial()
	payload, _ := json.Marshal(RegisterPayload{
		Name: "git", Version: "1.2.3", Handlers: []string{"git.read"}, Mode: ModeExclusive,
	})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != FrameRegistered {
		t.Fatalf("expected registered ack, got %q (%s)", got.Type, got.Payload)
	}
	var got PluginRegistration
	select {
	case got = <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("Registered never fired")
	}
	if got.Name != "git" || got.Version != "1.2.3" || got.Mode != ModeExclusive {
		t.Errorf("registration facts wrong: %+v", got)
	}
	if len(got.Handlers) != 1 || got.Handlers[0] != "git.read" {
		t.Errorf("handlers not carried: %v", got.Handlers)
	}
	if got.PluginID == "" {
		t.Error("pluginID empty")
	}
	if got.Status != StatusReady {
		t.Errorf("status = %q, want %q for a frame that claimed none", got.Status, StatusReady)
	}

	// A plugin that came up unconfigured registers with NO handlers and
	// says why. The reason has to survive to the registry, or the operator
	// GUI has nothing to show but an absent card.
	unconf := dial()
	unconfPayload, _ := json.Marshal(RegisterPayload{
		Name:          "wiki",
		Handlers:      []string{},
		Status:        "needs-configuration",
		StatusMessage: "unknown WIKI_BACKEND \"gti\" (expected server or git)",
	})
	mustWrite(t, unconf, wsMessage{Type: FrameRegisterHandlers, Payload: unconfPayload})
	if got := mustRead(t, unconf); got.Type != FrameRegistered {
		t.Fatalf("unconfigured plugin was not registered: %q (%s)", got.Type, got.Payload)
	}
	select {
	case u := <-reg.registered:
		if u.Status != "needs-configuration" {
			t.Errorf("status = %q, want needs-configuration", u.Status)
		}
		if !strings.Contains(u.Message, "WIKI_BACKEND") {
			t.Errorf("reason not carried: %q", u.Message)
		}
		if len(u.Handlers) != 0 {
			t.Errorf("unconfigured plugin claimed handlers %v", u.Handlers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unconfigured registration never reached the registry")
	}
	unconf.Close()
	select {
	case <-reg.disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("unconfigured plugin's disconnect never fired")
	}

	// Bare heartbeat on the registered connection → Heartbeat fires with
	// the same pluginID and a nil health payload.
	mustWrite(t, conn, wsMessage{Type: FrameHeartbeat})
	select {
	case b := <-reg.heartbeat:
		if b.pluginID != got.PluginID {
			t.Errorf("Heartbeat(%q), want %q", b.pluginID, got.PluginID)
		}
		if b.health != nil {
			t.Errorf("bare heartbeat carried health %+v, want nil", b.health)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Heartbeat never fired")
	}

	// Heartbeat with a state-of-health payload → decoded values arrive.
	mustWrite(t, conn, wsMessage{Type: FrameHeartbeat,
		Payload: json.RawMessage(`{"cpu_percent":12.5,"rss_bytes":42000000}`)})
	select {
	case b := <-reg.heartbeat:
		if b.health == nil || b.health.CPUPercent == nil || b.health.RSSBytes == nil {
			t.Fatalf("health payload not decoded: %+v", b.health)
		}
		if *b.health.CPUPercent != 12.5 || *b.health.RSSBytes != 42000000 {
			t.Errorf("health = cpu %v rss %v", *b.health.CPUPercent, *b.health.RSSBytes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("payload heartbeat never fired")
	}

	// Malformed payload → nil health, but the beat still fires.
	mustWrite(t, conn, wsMessage{Type: FrameHeartbeat, Payload: json.RawMessage(`"not an object"`)})
	select {
	case b := <-reg.heartbeat:
		if b.health != nil {
			t.Errorf("malformed payload decoded to %+v, want nil", b.health)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("malformed-payload heartbeat never fired")
	}

	// Disconnect → Disconnected fires with the same pluginID.
	conn.Close()
	select {
	case id := <-reg.disconnected:
		if id != got.PluginID {
			t.Errorf("Disconnected(%q), want %q", id, got.PluginID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnected never fired")
	}

	// Kill an unknown session → false, nothing happens.
	if handler.KillPlugin("no-such-conn", "x") {
		t.Error("KillPlugin on unknown pluginID returned true")
	}

	// Register again, then kill through the handler: the client must
	// receive a shutdown frame with the reason, the socket must close,
	// and the registry must see the disconnect.
	conn3 := dial()
	mustWrite(t, conn3, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn3); got.Type != FrameRegistered {
		t.Fatalf("re-register failed: %q", got.Type)
	}
	var reg3 PluginRegistration
	select {
	case reg3 = <-reg.registered:
	case <-time.After(2 * time.Second):
		t.Fatal("re-registration never reported")
	}
	if !handler.KillPlugin(reg3.PluginID, "operator kill") {
		t.Fatal("KillPlugin returned false for a live session")
	}
	if got := mustRead(t, conn3); got.Type != FrameShutdown {
		t.Fatalf("expected shutdown frame, got %q (%s)", got.Type, got.Payload)
	} else {
		var sp ShutdownPayload
		_ = json.Unmarshal(got.Payload, &sp)
		if sp.Reason != "operator kill" {
			t.Errorf("shutdown reason = %q", sp.Reason)
		}
	}
	select {
	case id := <-reg.disconnected:
		if id != reg3.PluginID {
			t.Errorf("Disconnected(%q) after kill, want %q", id, reg3.PluginID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnected never fired after kill")
	}
	// The session table must forget the killed connection.
	if handler.KillPlugin(reg3.PluginID, "again") {
		t.Error("KillPlugin succeeded twice for the same session")
	}
	conn3.Close()

	// Unnamed registration by an approved identity → routes, but the registry never hears of it.
	conn2 := dial()
	defer conn2.Close()
	// A heartbeat before any registration has no pluginID — dropped.
	mustWrite(t, conn2, wsMessage{Type: FrameHeartbeat})
	wsFence(t, conn2)
	mustNotHaveFired(t, reg.heartbeat, "pre-registration heartbeat reported")
	anon, _ := json.Marshal(RegisterPayload{Handlers: []string{"anon.op"}})
	mustWrite(t, conn2, wsMessage{Type: FrameRegisterHandlers, Payload: anon})
	if got := mustRead(t, conn2); got.Type != FrameRegistered {
		t.Fatalf("anonymous register rejected: %q (%s)", got.Type, got.Payload)
	}
	wsFence(t, conn2)
	mustNotHaveFired(t, reg.registered, "anonymous registration reported to registry")
}

// TestWebSocket_ApprovalVerdictGatesAttachment pins the trust gate at
// the register frame: a pending name registers dark (acked, recorded
// with its FULL announcement, but the router learns no handlers), and
// a rejected name is refused with a message (error frame, quiet
// counter, no row touch beyond it).
func TestWebSocket_ApprovalVerdictGatesAttachment(t *testing.T) {
	const dsl = `
table Persons {
  id uuid pk
  name text
}
`
	schemaIR, err := parser.Parse("verdict.dsl", []byte(dsl))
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
	reg.verdicts["pending-plug"] = ApprovalPending
	reg.verdicts["bad-plug"] = ApprovalRejected
	handler.Registry = reg
	handler.IdentifyPlugin = testIdentifyPlugin
	srv := httptest.NewServer(handler)
	defer srv.Close()

	dial := func() *websocket.Conn {
		wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)
		dialer := websocket.Dialer{Subprotocols: []string{subprotocol}}
		conn, _, err := dialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		mustWrite(t, conn, wsMessage{Type: msgConnectionInit, Payload: pluginInit("test-plugin")})
		if got := mustRead(t, conn); got.Type != msgConnectionAck {
			t.Fatalf("expected connection_ack, got %q", got.Type)
		}
		return conn
	}

	// Pending: acked, row keeps the full announcement, router dark.
	pending := dial()
	defer pending.Close()
	pendingPayload, _ := json.Marshal(RegisterPayload{
		Name: "pending-plug", Version: "0.0.1", Handlers: []string{"pending.op"},
	})
	mustWrite(t, pending, wsMessage{Type: FrameRegisterHandlers, Payload: pendingPayload})
	if got := mustRead(t, pending); got.Type != FrameRegistered {
		t.Fatalf("pending registration not acked: %q (%s)", got.Type, got.Payload)
	}
	select {
	case got := <-reg.registered:
		if len(got.Handlers) != 1 || got.Handlers[0] != "pending.op" {
			t.Errorf("dark row lost the announcement: handlers=%v, admin cannot see what is asked", got.Handlers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending registration never reached the registry")
	}
	if n := handler.Router.HandlerStats()["pending.op"]; n != 0 {
		t.Errorf("router learned %d entries for a pending plugin, want none", n)
	}

	// Rejected: error frame carrying the verdict, counter bumped, no row.
	bad := dial()
	defer bad.Close()
	badPayload, _ := json.Marshal(RegisterPayload{
		Name: "bad-plug", Handlers: []string{"bad.op"},
	})
	mustWrite(t, bad, wsMessage{Type: FrameRegisterHandlers, Payload: badPayload})
	if got := mustRead(t, bad); got.Type != msgError {
		t.Fatalf("rejected registration not refused: %q (%s)", got.Type, got.Payload)
	} else if !strings.Contains(string(got.Payload), "rejected") {
		t.Errorf("refusal carries no verdict: %s", got.Payload)
	}
	if reg.refusals["bad-plug"] != 1 {
		t.Errorf("refusals = %d, want the quiet counter bumped once", reg.refusals["bad-plug"])
	}
	wsFence(t, bad)
	mustNotHaveFired(t, reg.registered, "refused registration reached the registry")
	if n := handler.Router.HandlerStats()["bad.op"]; n != 0 {
		t.Errorf("router learned %d entries for a rejected plugin, want none", n)
	}

	// A second attempt bumps only the counter — still no row, still an error.
	mustWrite(t, bad, wsMessage{Type: FrameRegisterHandlers, Payload: badPayload})
	if got := mustRead(t, bad); got.Type != msgError {
		t.Fatalf("re-registration not refused: %q", got.Type)
	}
	if reg.refusals["bad-plug"] != 2 {
		t.Errorf("refusals = %d, want 2 with no other side effects", reg.refusals["bad-plug"])
	}
	wsFence(t, bad)
	mustNotHaveFired(t, reg.registered, "refused re-registration reached the registry")
}

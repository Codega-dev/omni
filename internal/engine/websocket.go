package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/pluginproto"
)

// graphql-transport-ws message types. The protocol is documented at
// https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md —
// the engine implements the subset every modern GraphQL client speaks
// (no legacy graphql-ws "start"/"data" aliases).
const (
	msgConnectionInit = "connection_init"
	msgConnectionAck  = "connection_ack"
	msgSubscribe      = "subscribe"
	msgNext           = "next"
	msgError          = "error"
	msgComplete       = "complete"
	msgPing           = "ping"
	msgPong           = "pong"
)

// subprotocol is the WebSocket subprotocol identifier modern clients
// negotiate. The handler advertises it via Sec-WebSocket-Protocol.
const subprotocol = "graphql-transport-ws"

// Liveness. The handler pings every connection every wsPingInterval and
// expects some frame back — the pong, or anything else — within
// wsPongWait; a connection silent for longer is dead (a client that lost
// power, a NAT that forgot the mapping) and is closed, which cancels its
// subscriptions and drops it from the hub. A write that cannot finish
// within wsWriteWait means the peer stopped reading and is treated the
// same way. Both clients (garnish's gqlsource and the plugin SDK) run the
// mirror protocol, so a link that is up is never silent for long on
// either side. Vars, not consts, so tests can shrink them.
var (
	wsPingInterval = 30 * time.Second
	wsPongWait     = 60 * time.Second
	wsWriteWait    = 10 * time.Second
)

// wsMaxMessageBytes caps one inbound message. A subscribe document is a
// few hundred bytes; a plugin's RPC response rides the same socket and
// may carry a file, so the cap is generous — a guard against a hostile
// peer, not a design limit. A larger message closes the connection, except
// a registered plugin's answer, which only its own call pays for (see
// wsConn.readMessage).
const wsMaxMessageBytes = pluginproto.MaxReplyBytes

// wsMessage is the wire envelope for every direction on the socket.
// Payload is left as raw JSON so the same struct serialises both
// subscribe requests and next/error responses.
type wsMessage struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// subscribePayload is the body of a "subscribe" message.
type subscribePayload struct {
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables,omitempty"`
	OperationName string         `json:"operationName,omitempty"`
	Extensions    map[string]any `json:"extensions,omitempty"`
}

// WebSocketHandler serves the graphql-transport-ws protocol over a
// gorilla/websocket connection. One handler instance serves every
// client; per-connection state lives in conn.
//
// **invariant:** every Subscribe message accepted by the handler is
// eventually answered with either an Error or a Complete message,
// even if the underlying subscription channel closes silently.
// **invariant:** schema is non-nil for the handler's whole lifetime;
// SetSchema swaps it atomically so a hot reload never races a connecting
// client (each connection copies the current schema at upgrade time).
type WebSocketHandler struct {
	schema   atomic.Pointer[graphql.Schema]
	upgrader websocket.Upgrader
	// Router, when non-nil, enables reverse-RPC handler registration
	// on connections that send a "register_handlers" frame. Plugins
	// register against this router; the HTTP /plugin/<handler>
	// endpoint dispatches through it.
	Router *PluginRouter
	// Registry, when non-nil, is told about every named plugin
	// registration and disconnect so the server can persist an
	// observed-plugins table. Anonymous registrations (no name in the
	// frame) route fine but are not reported.
	Registry PluginRegistry
	// sessions maps pluginID → *wsConn for every connection that has
	// sent a register_handlers frame, so KillPlugin can reach the
	// socket behind a registration.
	sessions sync.Map
	// BoundRootFieldGate, when non-nil, refuses a subscription document
	// that selects a root field a bound caller may not use.
	BoundRootFieldGate func(ctx context.Context, query string, operationName string) error

	// Authenticate, when non-nil, resolves the Bearer token carried in a
	// connection_init payload to a user, which is then attached to the
	// connection's context. /subscriptions is not behind the HTTP auth
	// middleware (that middleware wraps the ResponseWriter and would break
	// the WebSocket upgrade), and browser clients cannot set an
	// Authorization header on a WS handshake — so the token must travel in
	// the graphql-transport-ws connection_init payload. Without this, every
	// connection is anonymous: per-table subscriptions fail their permission
	// check (empty user id ⇒ a "" uuid cast), and exclusive-handler takeover
	// can never match identities.
	Authenticate func(context.Context, string) (auth.User, error)
	// IdentifyPlugin resolves a plugin credential to its service-account
	// id WITHOUT the trust gate. Authenticate refuses a plugin whose
	// identity is not approved yet, but a pending plugin still has to
	// register so its announcement (and identity) lands on its row for the
	// operator to approve. The id it returns gates registration only; it
	// never reaches the connection's context, so a pending plugin gains no
	// query or subscription rights. Nil means only Authenticate can
	// identify a plugin.
	IdentifyPlugin func(context.Context, string) (string, error)
	// KeyRotation, when non-nil, mints replacement API keys for
	// sessions whose key expires soon (see needsRotation): checked at
	// registration and once a day per session on the heartbeat, and on
	// demand by the /plugins/rotate endpoint via RotatePlugin. Nil
	// disables automatic rotation. Implemented by the server's plugin
	// store; tests stub it.
	KeyRotation KeyRotator
}

// KeyRotator mints replacement API keys for sessions whose stored key
// expires soon. KeyExpiry reports the latest live expiry for an
// identity (false when there is nothing to rotate — a bootstrap
// identity with in-memory keys, or a key that never expires).
// RotateKey inserts the fresh key and moves the old keys' expiry ten
// minutes out.
type KeyRotator interface {
	KeyExpiry(ctx context.Context, identity string) (time.Time, bool)
	RotateKey(ctx context.Context, identity string) (string, time.Time, error)
}

// SetKeyRotation enables automatic API-key rotation on registration
// sessions. Nil disables it.
func (h *WebSocketHandler) SetKeyRotation(r KeyRotator) { h.KeyRotation = r }

// rotationCheckInterval is how often a live registration session
// re-checks its key's expiry on the heartbeat. A var, not a const, so
// tests can shrink it.
var rotationCheckInterval = 24 * time.Hour

// rotationWindow is how close to expiry a key must be to earn a
// renewal: seven days. A session whose key expires within the window
// gets one credentials frame; the SDK swaps the key and persists it,
// and the old key stops working ten minutes later.
const rotationWindow = 7 * 24 * time.Hour

// needsRotation reports whether a key expiring at expires should be
// renewed now: inside the seven-day window. Pure for tests. A zero
// expiry (a key that never expires) never rotates; an already-past
// expiry does — the session is owed a live key.
func needsRotation(expires time.Time, now time.Time) bool {
	if expires.IsZero() {
		return false
	}
	return expires.Sub(now) <= rotationWindow
}

// KillPlugin terminates the registration session with the given
// pluginID: a shutdown frame goes out best-effort (the SDK treats it as
// terminal — the process exits and its supervisor restarts it), then
// the socket closes, which runs the normal disconnect cleanup
// (handlers unregistered, registry told). Returns false when no such
// session exists — already gone, or never registered.
func (h *WebSocketHandler) KillPlugin(pluginID, reason string) bool {
	v, ok := h.sessions.Load(pluginID)
	if !ok {
		return false
	}
	c := v.(*wsConn)
	payload, _ := json.Marshal(ShutdownPayload{Reason: reason})
	c.writeJSON(wsMessage{Type: FrameShutdown, Payload: payload})
	c.conn.Close()
	return true
}

// RotatePlugin pushes a rotated API key down the registration session
// with the given pluginID: a credentials frame carrying the replacement
// key and its expiry (the SDK swaps it in and persists it). The old
// key's ten-minute grace is handled table-side by the rotation itself.
// Returns false when no such session exists — the key is still rotated
// in the table, but the plugin learns it only on its next registration.
// Bootstrap sessions (in-memory keys) are never rotated; the endpoint
// refuses them before reaching here.
func (h *WebSocketHandler) RotatePlugin(pluginID, apiKey string, expires time.Time) bool {
	v, ok := h.sessions.Load(pluginID)
	if !ok {
		return false
	}
	c := v.(*wsConn)
	payload, _ := json.Marshal(CredentialsPayload{APIKey: apiKey, ExpiresAt: expires})
	c.writeJSON(wsMessage{Type: FrameCredentials, Payload: payload})
	return true
}

// ReattachPlugin asks the registration session with the given
// pluginID to re-register: the session's router entries go first (so
// no call routes during the gap), a reattach frame goes out
// best-effort (the SDK treats it as non-terminal — it re-dials
// immediately and lands attached or dark according to the row), then
// the socket closes, which runs the normal disconnect cleanup.
// Returns false when no such session exists.
func (h *WebSocketHandler) ReattachPlugin(pluginID, reason string) bool {
	v, ok := h.sessions.Load(pluginID)
	if !ok {
		return false
	}
	c := v.(*wsConn)
	if h.Router != nil {
		h.Router.Unregister(wsPluginConn{c})
	}
	payload, _ := json.Marshal(ReattachPayload{Reason: reason})
	c.writeJSON(wsMessage{Type: FrameReattach, Payload: payload})
	c.conn.Close()
	return true
}

// PluginRegistration is the announcement a named register_handlers
// frame carries, plus the connection facts the server vouches for.
type PluginRegistration struct {
	PluginID string
	Name     string
	Version  string
	Identity string // authenticated user id; empty if unauthenticated
	Handlers []string
	Mode     HandlerMode
	// Status is what the plugin says about itself: StatusReady, or
	// "needs-configuration" with Message explaining what is missing.
	// Never empty by the time a registry sees it — handleRegister
	// defaults it, the same way it defaults Mode.
	Status  string
	Message string
	// Schema is the DSL vocabulary the plugin proposes to own. Recorded as
	// a proposal; never applied by the server.
	Schema string
	// Permissions is the declared manifest announced alongside the schema.
	// Recorded as declared_permissions; never granted automatically.
	Permissions []pluginproto.Grant
	// Roles is the role-template manifest announced alongside the
	// permissions. Recorded as declared_roles; instantiated per group
	// by the module-enable endpoint, never instantiated at root.
	Roles []pluginproto.RoleTemplate
	// ConfigSchema / Config / ConfigSecretsSet are the plugin's owned
	// configuration announcement (schema, redacted values, secrets-set
	// map). Cached verbatim; the plugin is the authority, so the latest
	// announcement overwrites.
	ConfigSchema     json.RawMessage
	Config           json.RawMessage
	ConfigSecretsSet json.RawMessage
}

// StatusReady is the status recorded for a plugin whose register frame
// claimed none — the ordinary case. Mirrors plugin.StatusReady in the
// public SDK; the two are one vocabulary across the wire.
const StatusReady = "ready"

// StatusNeedsSchema is recorded for a plugin whose proposed vocabulary is not
// the vocabulary currently applied under its name. Unlike the other statuses
// this one is the SERVER's finding, not the plugin's claim: the plugin cannot
// know whether an operator approved its fragment, and the server can compare
// them exactly. It overrides what the register frame said.
const StatusNeedsSchema = "needs-schema"

// StatusNeedsPermissions is recorded for a plugin whose declared manifest
// (permissions.txt) is not a subset of what its per-plugin role holds.
// Like needs-schema it is the SERVER's finding, overriding the plugin's own
// claim. Nothing is granted automatically; an operator materialises the
// manifest via /plugins/permissions/approve.
const StatusNeedsPermissions = "needs-permissions"

// PluginRegistry receives plugin session lifecycle events from the WS
// handler. Registered may fire more than once per connection (register
// frames are additive); Disconnected fires once when the socket drops.
// Implementations must tolerate a Disconnected for a pluginID that was
// displaced by a takeover AFTER its replacement's Registered — keying
// current-ness on PluginID, not just name. Heartbeat fires on each
// heartbeat frame from a connection that has registered; the same
// current-ness rule applies (a displaced session's late heartbeat must
// not refresh the row). health is the frame's decoded state-of-health
// payload; nil when the frame carried none (or it was malformed) — the
// beat still counts for liveness.
type PluginRegistry interface {
	Registered(reg PluginRegistration)
	Heartbeat(pluginID string, health *pluginproto.Heartbeat)
	Disconnected(pluginID string)
	// AttachmentForName reports the one attachment answer for a plugin
	// name: the operator's trust verdict plus the enabled switch.
	// handleRegister consults it before routing anything — a rejected
	// name is refused outright, a pending or disabled one registers dark
	// (recorded, never routed). Unknown names report the deployment's
	// default for first registrations ({Pending, true}).
	AttachmentForName(name string) Attachment
	// AttachmentForIdentity reports the attachment answer for an
	// authenticated principal id (plugin service-account users row).
	// Subscription starts from plugin principals consult it: unattached
	// code must not receive event payloads. Human and anonymous callers
	// never consult it — the gate keys on Kind == "plugin", not on this
	// method.
	AttachmentForIdentity(identity string) Attachment
	// IdentityMayRegister reports whether identity may register under
	// name: true when the name's row is bound to that identity, or is not
	// bound yet and the identity is eligible to bind it (the first
	// registration binds). A name bound to another identity answers false
	// until an operator rebinds it.
	IdentityMayRegister(name, identity string) bool
	// NameMayRegister refuses a plugin name a first registration may not
	// take (nil when it may): a name that has no row yet must not be one
	// the reserved-name list holds — a core table, a group's handle,
	// another fragment. A name that already has a row keeps it.
	NameMayRegister(name string) error
	// CountRejectedAttempt bumps the quiet refusal counter for a name
	// whose register frame was refused. No event: a malicious plugin
	// hammering re-registration must not churn subscribed cards.
	CountRejectedAttempt(name string)
}

// Attachment is the one attachment answer: the operator's trust
// verdict plus the enabled switch. The server decides who is attached;
// a supervisor only keeps processes alive. {Approved, true} is
// attached; pending or disabled registers dark (recorded, never
// routed); rejected is refused outright.
type Attachment struct {
	Approval Approval
	Enabled  bool
}

// darkReason names why an identity is not attached: "" when it is
// approved and enabled, the verdict ("pending" or "rejected") when the
// verdict is not approved, else "disabled". The verdict wins over the
// switch, because approval is the first switch an operator has to flip:
// a pending-and-disabled plugin is told about approval first and about
// the switch on its next attempt after approval. An empty or unknown
// verdict is "pending" (deny by default).
func (a Attachment) darkReason() string {
	switch a.Approval {
	case ApprovalApproved:
		if a.Enabled {
			return ""
		}
		return "disabled"
	case ApprovalRejected:
		return string(ApprovalRejected)
	default:
		return string(ApprovalPending)
	}
}

// subscriptionRefusal is the error a dark plugin principal's subscribe
// gets, naming the switch to flip; nil when the identity is attached.
func subscriptionRefusal(att Attachment) error {
	switch att.darkReason() {
	case "":
		return nil
	case "disabled":
		return errors.New("plugin is disabled; subscriptions are refused until an administrator enables it")
	default:
		return errors.New("plugin is not approved; subscriptions are refused until an administrator approves it")
	}
}

// unnamedRegistrationRefusal is subscriptionRefusal for an unnamed
// register frame; nil when the identity is attached.
func unnamedRegistrationRefusal(att Attachment) error {
	switch att.darkReason() {
	case "":
		return nil
	case "disabled":
		return errors.New("unnamed registration requires an enabled plugin identity; the identity is approved but disabled, so an administrator must enable it")
	default:
		return errors.New("unnamed registration requires an approved plugin identity; announce a name to be approved")
	}
}

// Approval is a plugin's trust verdict: the operator-owned half of
// attachment, distinct from the enabled lifecycle switch. Approved may
// exist; pending is recorded but routed nothing; rejected is refused
// with a message and hidden from standard lists.
type Approval string

const (
	// ApprovalApproved is a trusted plugin: registers, routes, shows.
	ApprovalApproved Approval = "approved"
	// ApprovalPending is a new registration awaiting a verdict:
	// recorded on its row, dark otherwise.
	ApprovalPending Approval = "pending"
	// ApprovalRejected is a refused plugin: register frames are
	// rejected with a message, re-attempts bump a quiet counter.
	ApprovalRejected Approval = "rejected"
)

// NewWebSocketHandler returns a handler that upgrades incoming
// requests to graphql-transport-ws WebSockets and runs subscriptions
// against schema. allowOrigin is delegated to the caller — the spike
// returns true unconditionally; production code should match the
// request's Origin against the configured frontend list.
func NewWebSocketHandler(schema graphql.Schema, allowOrigin func(r *http.Request) bool) *WebSocketHandler {
	h := &WebSocketHandler{
		upgrader: websocket.Upgrader{
			Subprotocols: []string{subprotocol},
			CheckOrigin:  allowOrigin,
		},
	}
	h.schema.Store(&schema)
	return h
}

// SetSchema swaps the schema future connections run subscriptions against.
// Engine.Reload calls it after rebuilding; in-flight connections keep the
// schema they upgraded with, so a reload never disturbs a live subscription.
func (h *WebSocketHandler) SetSchema(schema graphql.Schema) {
	h.schema.Store(&schema)
}

func (h *WebSocketHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already wrote a 4xx; nothing more to do.
	}
	conn.SetReadLimit(wsMaxMessageBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	c := &wsConn{
		conn:     conn,
		schema:   *h.schema.Load(),
		ctx:      r.Context(),
		subs:     map[string]context.CancelFunc{},
		router:   h.Router,
		registry: h.Registry,
		handler:  h,
	}
	c.serve()
}

// pluginSessions numbers the registration sessions of this process. The
// registry and the operator actions hold a session's id after it may have
// closed, so no later session is given the same one.
var pluginSessions atomic.Uint64

// wsConn carries per-connection state: the socket, a write mutex
// (gorilla/websocket forbids concurrent writes), and the table of
// in-flight subscription IDs → cancel funcs.
type wsConn struct {
	conn    *websocket.Conn
	schema  graphql.Schema
	ctx     context.Context
	writeMu sync.Mutex
	subs    map[string]context.CancelFunc
	subsMu  sync.Mutex
	// router, when non-nil, is the reverse-RPC routing layer. Frame
	// types FrameRegisterHandlers and FrameRPCResponse / FrameRPCError
	// flow through here.
	router *PluginRouter
	// registry, when non-nil, is notified of named registrations and
	// of the disconnect, so observed-plugin state can be persisted.
	registry PluginRegistry
	// handler backlinks to the owning WebSocketHandler so registration
	// sessions can enrol in (and retire from) its kill table.
	handler *WebSocketHandler
	// pluginID identifies this connection in the router's tables.
	// Generated lazily on first register_handlers frame.
	pluginID string
	// principal is the plugin service-account id the connection_init
	// credential identified, approved or not; empty for humans and
	// anonymous connections. Only a principal may register handlers.
	principal string
	// identity is the principal captured at the first register_handlers
	// frame; the router's ownership rule and the row binding key on it.
	identity string
	// lastRotationCheck is when this session last checked its key's
	// expiry (at registration, then at most once a day on the
	// heartbeat). Zero until the first named registration.
	lastRotationCheck time.Time
}

func (c *wsConn) serve() {
	defer c.conn.Close()
	defer c.cancelAll()
	defer c.unregisterPlugin()
	stopPing := make(chan struct{})
	defer close(stopPing)
	go c.keepalive(stopPing)

	for {
		msg, err := c.readMessage()
		if err != nil {
			return
		}
		// Any frame proves the peer alive, not only the pong.
		_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		switch msg.Type {
		case msgConnectionInit:
			c.authenticateFromInit(msg.Payload)
			c.writeJSON(wsMessage{Type: msgConnectionAck})
		case msgPing:
			c.writeJSON(wsMessage{Type: msgPong})
		case msgSubscribe:
			c.startSubscription(msg)
		case msgComplete:
			c.cancelSubscription(msg.ID)
		case FrameRegisterHandlers:
			c.handleRegister(msg)
		case FrameHeartbeat:
			// Meaningful only after a named registration; the registry's
			// current-ness check drops anything else. No ack. A malformed
			// payload degrades to nil — the beat still counts for liveness.
			if c.registry != nil && c.pluginID != "" {
				var hb *pluginproto.Heartbeat
				if len(msg.Payload) > 0 {
					var h pluginproto.Heartbeat
					if json.Unmarshal(msg.Payload, &h) == nil {
						hb = &h
					}
				}
				c.registry.Heartbeat(c.pluginID, hb)
			}
			// The key's expiry is re-checked at most once a day per
			// session; a rotation sends one credentials frame, like at
			// registration.
			if c.pluginID != "" && c.identity != "" && time.Since(c.lastRotationCheck) >= rotationCheckInterval {
				c.maybeRotateCredentials()
			}
		case FrameRPCResponse, FrameRPCError:
			c.handleRPCDelivery(msg)
		}
	}
}

// readMessage returns the next message. An answer over wsMaxMessageBytes from
// a registered plugin is not returned: its call ends with CodeReplyTooLarge,
// the rest of it is skipped unread, and the connection, which carries every
// other call to that plugin, goes on. An SDK that checks before it sends never
// gets here; plugins built with an older one do.
//
// **On error:** the connection is unusable, or the peer sent something too
// large that is not an answer.
func (c *wsConn) readMessage() (wsMessage, error) {
	for {
		_, r, err := c.conn.NextReader() // skips what is left of the last message
		if err != nil {
			return wsMessage{}, err
		}
		raw, err := io.ReadAll(io.LimitReader(r, wsMaxMessageBytes+1))
		if err != nil {
			return wsMessage{}, err
		}
		if len(raw) <= wsMaxMessageBytes {
			var msg wsMessage
			err := json.Unmarshal(raw, &msg)
			return msg, err
		}
		id, ok := answerID(raw)
		if !ok || c.router == nil {
			return wsMessage{}, websocket.ErrReadLimit
		}
		c.router.DeliverResponse(wsPluginConn{c}, errorFrame(id, pluginproto.CodeReplyTooLarge,
			pluginproto.TooLargeMessage("answer", wsMaxMessageBytes)))
	}
}

// answerID is the call id of the rpc.response or rpc.error frame that head
// begins, and whether it is one. It reads the fields before the payload, where
// the SDK writes them, because the end of the frame is missing.
func answerID(head []byte) (id string, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(head))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	var typ string
	for id == "" || typ == "" {
		var key, val string
		if dec.Decode(&key) != nil || dec.Decode(&val) != nil {
			return "", false
		}
		switch key {
		case "id":
			id = val
		case "type":
			typ = val
		}
	}
	return id, typ == FrameRPCResponse || typ == FrameRPCError
}

// authenticateFromInit resolves the Bearer token carried in a connection_init
// payload and attaches the user to the connection context. A missing or invalid
// token leaves the connection anonymous — a subscription that needs a user then
// fails its own permission check, which is the intended outcome.
func (c *wsConn) authenticateFromInit(payload json.RawMessage) {
	if c.handler == nil || len(payload) == 0 {
		return
	}
	var p map[string]string
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	tok := p["Authorization"]
	if tok == "" {
		tok = p["authorization"]
	}
	const prefix = "Bearer "
	if len(tok) > len(prefix) && strings.EqualFold(tok[:len(prefix)], prefix) {
		tok = strings.TrimSpace(tok[len(prefix):])
	}
	if tok == "" {
		return
	}
	if c.handler.Authenticate != nil {
		if u, err := c.handler.Authenticate(c.ctx, tok); err == nil {
			c.ctx = auth.WithUser(c.ctx, u)
			if u.Kind == "plugin" {
				c.principal = u.ID
			}
			return
		}
	}
	// Not an approved credential: it may still be a pending plugin's,
	// which may register (dark) but gets nothing else.
	if c.handler.IdentifyPlugin != nil {
		if id, err := c.handler.IdentifyPlugin(c.ctx, tok); err == nil {
			c.principal = id
		}
	}
}

// handleRegister processes a register_handlers frame: parses the
// payload, checks the attachment answer, registers with the router,
// and acks with a "registered" frame containing the pluginId plus the
// attachment answer.
//
// The attachment answer gates attachment, not just routing. A rejected
// name is refused before anything is installed: no router entries, no
// registry row touch beyond the quiet refusal counter, an error frame
// carrying the verdict so the SDK exits terminally instead of
// reconnecting. A pending or disabled name registers dark — the full
// announcement (handlers, proposed schema) still reaches the registry
// so the admin sees what is being asked, but the router learns no
// handlers, so Dispatch can never deliver work to it. Enabled approved
// names take the historical path.
func (c *wsConn) handleRegister(msg wsMessage) {
	if c.router == nil {
		c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(errors.New("server has no plugin router"))})
		return
	}
	var p RegisterPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(err)})
		return
	}
	// Role templates ride the same frame under "roles" but are decoded
	// here, not in RegisterPayload: the router (which owns that struct)
	// routes handlers only, while the registry records the templates.
	roles := decodeRegisterRoles(msg.Payload)
	// Only a plugin credential may install handlers. Without this check an
	// anonymous socket could register under any approved name and answer
	// that plugin's calls (auth.resolve included).
	if c.principal == "" {
		c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(
			errors.New("registration requires a plugin credential in connection_init"))})
		return
	}
	if c.pluginID == "" {
		c.pluginID = fmt.Sprintf("plugin-%d", pluginSessions.Add(1))
		c.conn.SetReadLimit(0) // readMessage limits it from here on
		if c.handler != nil {
			c.handler.sessions.Store(c.pluginID, c)
		}
	}
	if c.identity == "" {
		c.identity = c.principal
	}
	adapter := wsPluginConn{c}
	if c.registry != nil && p.Name == "" {
		// An unnamed frame has no row to carry a verdict, so its identity
		// must already be attached.
		if att := c.registry.AttachmentForIdentity(c.identity); att.darkReason() != "" {
			c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(unnamedRegistrationRefusal(att))})
			return
		}
	}
	if c.registry != nil && p.Name != "" {
		// The verdict belongs to the pair of name and identity. A name
		// already bound to another identity is refused before its row is
		// touched, so a stranger can neither ride the approval nor rewrite
		// the identity the approval was granted to.
		if !c.registry.IdentityMayRegister(p.Name, c.identity) {
			slog.Warn("plugin registration: name bound to another identity",
				"plugin", p.Name, "claimIdentity", c.identity)
			c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(
				fmt.Errorf("plugin %q is bound to a different identity; an administrator must rebind it before this registration is accepted", p.Name))})
			return
		}
		// A plugin name shares one namespace with core tables, group
		// handles and fragment names; a new name that collides is refused
		// before any row is written.
		if err := c.registry.NameMayRegister(p.Name); err != nil {
			slog.Warn("plugin registration: reserved name", "plugin", p.Name, "err", err)
			c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(err)})
			return
		}
		att := c.registry.AttachmentForName(p.Name)
		switch att.Approval {
		case ApprovalRejected:
			c.registry.CountRejectedAttempt(p.Name)
			c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(
				fmt.Errorf("plugin %q was rejected by the administrator; contact your administrator to appeal", p.Name))})
			return
		}
		if att.Approval == ApprovalPending || !att.Enabled {
			// Dark registration: the router learns no handlers, so
			// Dispatch can never deliver work — but the row keeps the
			// full announcement, so the admin sees exactly what is
			// being asked (handlers + schema proposal). The session is
			// enrolled normally: heartbeats keep last_seen fresh and
			// disconnect clears connected, like any live plugin. Both
			// pending and disabled land here.
			dark := p
			dark.Handlers = nil
			if err := c.router.Register(adapter, dark); err != nil {
				c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(err)})
				return
			}
			c.recordRegistration(p, roles, att)
			return
		}
	}
	if err := c.router.Register(adapter, p); err != nil {
		var refusal *ToolRefusal
		if errors.As(err, &refusal) {
			// A refused tool spec leaves the plugin dark, not dead: no
			// handlers or tools route, the session stays enrolled, the
			// full announcement is recorded, and the ack carries the
			// reason so the SDK logs it like a pending registration.
			dark := p
			dark.Handlers = nil
			dark.Tools = nil
			if err := c.router.Register(adapter, dark); err != nil {
				c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(err)})
				return
			}
			att := Attachment{Approval: ApprovalApproved, Enabled: true}
			if c.registry != nil && p.Name != "" {
				att = c.registry.AttachmentForName(p.Name)
			}
			c.recordRegistrationReason(p, roles, att, refusal.Reason)
			return
		}
		c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(err)})
		return
	}
	var att Attachment
	if c.registry != nil && p.Name != "" {
		att = c.registry.AttachmentForName(p.Name)
	} else {
		att = Attachment{Approval: ApprovalApproved, Enabled: true}
	}
	c.recordRegistration(p, roles, att)
}

// decodeRegisterRoles extracts the role-template manifest ("roles") from
// a register_handlers frame. A missing or malformed section announces no
// templates — never an error, mirroring the manifest loaders.
func decodeRegisterRoles(raw json.RawMessage) []pluginproto.RoleTemplate {
	var env struct {
		Roles []pluginproto.RoleTemplate `json:"roles"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil
	}
	return env.Roles
}

// recordRegistration persists a named announcement and acks with a
// "registered" frame containing the pluginId plus the attachment
// answer (attached bool, reason "pending"/"disabled" or empty). Shared
// by the attached and dark paths — both record the FULL payload, so a
// dark row still shows the handlers and schema the admin is being
// asked to trust.
func (c *wsConn) recordRegistration(p RegisterPayload, roles []pluginproto.RoleTemplate, att Attachment) {
	c.recordRegistrationReason(p, roles, att, "")
}

// recordRegistrationReason is recordRegistration with a refusal reason:
// a non-empty one forces attached:false and is acked verbatim.
func (c *wsConn) recordRegistrationReason(p RegisterPayload, roles []pluginproto.RoleTemplate, att Attachment, refused string) {
	if c.registry != nil && p.Name != "" {
		mode := p.Mode
		if mode == "" {
			mode = ModeLoadBalance
		}
		status := p.Status
		if status == "" {
			status = StatusReady
		}
		c.registry.Registered(PluginRegistration{
			PluginID:         c.pluginID,
			Name:             p.Name,
			Version:          p.Version,
			Identity:         c.identity,
			Handlers:         p.Handlers,
			Mode:             mode,
			Status:           status,
			Message:          p.StatusMessage,
			Schema:           p.Schema,
			Permissions:      p.Permissions,
			Roles:            roles,
			ConfigSchema:     p.ConfigSchema,
			Config:           p.Config,
			ConfigSecretsSet: p.ConfigSecretsSet,
		})
	}
	reason := att.darkReason()
	attached := reason == ""
	if refused != "" {
		attached, reason = false, refused
	}
	payload, _ := json.Marshal(RegisteredPayload{PluginID: c.pluginID, Attached: attached, Reason: reason})
	c.writeJSON(wsMessage{Type: FrameRegistered, Payload: payload})
	// A session whose key expires soon is renewed now, down the
	// connection it authenticated with. No-op without a rotator, for
	// unnamed sessions, or when the key is fresh.
	c.maybeRotateCredentials()
}

// maybeRotateCredentials renews the session's API key when it expires
// within the rotation window: the rotator mints the replacement and
// the new key goes out as one credentials frame. It stamps
// lastRotationCheck whenever a rotator is present, so a failed or
// unneeded check is not retried until the next daily beat.
func (c *wsConn) maybeRotateCredentials() {
	h := c.handler
	if h == nil || h.KeyRotation == nil || c.identity == "" {
		return
	}
	c.lastRotationCheck = time.Now()
	exp, ok := h.KeyRotation.KeyExpiry(c.ctx, c.identity)
	if !ok || !needsRotation(exp, time.Now()) {
		return
	}
	raw, expires, err := h.KeyRotation.RotateKey(c.ctx, c.identity)
	if err != nil {
		return
	}
	payload, _ := json.Marshal(CredentialsPayload{APIKey: raw, ExpiresAt: expires})
	c.writeJSON(wsMessage{Type: FrameCredentials, Payload: payload})
}

// handleRPCDelivery hands a response / error frame back to the
// router's Dispatch waiter, if the call it names was sent to c.
func (c *wsConn) handleRPCDelivery(msg wsMessage) {
	if c.router == nil {
		return
	}
	c.router.DeliverResponse(wsPluginConn{c}, PluginFrame{Type: msg.Type, ID: msg.ID, Payload: msg.Payload})
}

// unregisterPlugin drops every handler this connection owned. Called
// on disconnect.
func (c *wsConn) unregisterPlugin() {
	if c.pluginID == "" {
		return
	}
	if c.handler != nil {
		c.handler.sessions.Delete(c.pluginID)
	}
	if c.router != nil {
		c.router.Unregister(wsPluginConn{c})
	}
	if c.registry != nil {
		c.registry.Disconnected(c.pluginID)
	}
}

// wsPluginConn adapts wsConn to the PluginConn interface the router
// expects. Send goes through wsConn.writeJSON to keep the write
// mutex honoured.
//
// **invariant:** a value, not a pointer, so that every adapter of one wsConn
// is == to the others (see PluginConn).
type wsPluginConn struct {
	c *wsConn
}

func (a wsPluginConn) PluginID() string { return a.c.pluginID }

func (a wsPluginConn) Identity() string { return a.c.identity }

// Send writes frame, unless the plugin's SDK could not read it: that one
// message would cost the connection and every call on it.
//
// **On error:** nothing was sent; a frame that is too large is a
// *PluginRPCError with CodeRequestTooLarge.
func (a wsPluginConn) Send(frame PluginFrame) error {
	raw, err := json.Marshal(wsMessage{Type: frame.Type, ID: frame.ID, Payload: frame.Payload})
	if err != nil {
		return err
	}
	if len(raw) > pluginproto.MaxRequestBytes {
		return &PluginRPCError{Code: pluginproto.CodeRequestTooLarge,
			Message: pluginproto.TooLargeMessage("request", pluginproto.MaxRequestBytes)}
	}
	a.c.writeText(raw)
	return nil
}

// Close terminates the session after a takeover: the reason goes out
// best-effort as a FrameReplaced frame (which the SDK treats as terminal
// — no reconnect), then the socket drops, which runs the normal
// disconnect cleanup (subscriptions cancelled, handlers unregistered)
// in serve's defers.
func (a wsPluginConn) Close(reason string) {
	payload, _ := json.Marshal(ReplacedPayload{Reason: reason})
	a.c.writeJSON(wsMessage{Type: FrameReplaced, Payload: payload})
	a.c.conn.Close()
}

func (c *wsConn) startSubscription(msg wsMessage) {
	if msg.ID == "" {
		c.writeJSON(wsMessage{Type: msgError, Payload: jsonErrors(errors.New("missing subscription id"))})
		return
	}
	var p subscribePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.writeJSON(wsMessage{ID: msg.ID, Type: msgError, Payload: jsonErrors(err)})
		return
	}
	// Unattached plugin code must not receive event payloads: a pending,
	// disabled, or rejected plugin principal subscribes to nothing. The
	// refusal names the switch to flip: approve, or enable.
	// Humans and anonymous connections are unaffected — the gate keys on
	// Kind.
	if c.registry != nil {
		if u, ok := auth.UserFromContext(c.ctx); ok && u.Kind == "plugin" && u.ID != "" {
			if att := c.registry.AttachmentForIdentity(u.ID); att.darkReason() != "" {
				c.writeJSON(wsMessage{ID: msg.ID, Type: msgError, Payload: jsonErrors(subscriptionRefusal(att))})
				return
			}
		}
	}

	if c.handler != nil && c.handler.BoundRootFieldGate != nil {
		if err := c.handler.BoundRootFieldGate(c.ctx, p.Query, p.OperationName); err != nil {
			c.writeJSON(wsMessage{ID: msg.ID, Type: msgError, Payload: jsonErrors(err)})
			return
		}
	}
	if subscriptionSelectsAccess(p.Query, p.OperationName) {
		c.writeJSON(wsMessage{ID: msg.ID, Type: msgError, Payload: jsonErrors(errAccessInSubscription)})
		return
	}

	ctx, cancel := context.WithCancel(c.ctx)
	c.subsMu.Lock()
	c.subs[msg.ID] = cancel
	c.subsMu.Unlock()

	results := graphql.Subscribe(graphql.Params{
		Schema:         c.schema,
		RequestString:  p.Query,
		VariableValues: p.Variables,
		OperationName:  p.OperationName,
		Context:        ctx,
	})

	go func() {
		defer c.cancelSubscription(msg.ID)
		for res := range results {
			if len(res.Errors) > 0 {
				payload, _ := json.Marshal(res.Errors)
				c.writeJSON(wsMessage{ID: msg.ID, Type: msgError, Payload: payload})
				return
			}
			payload, _ := json.Marshal(res)
			c.writeJSON(wsMessage{ID: msg.ID, Type: msgNext, Payload: payload})
		}
		c.writeJSON(wsMessage{ID: msg.ID, Type: msgComplete})
	}()
}

func (c *wsConn) cancelSubscription(id string) {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	if cancel, ok := c.subs[id]; ok {
		cancel()
		delete(c.subs, id)
	}
}

func (c *wsConn) cancelAll() {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	for id, cancel := range c.subs {
		cancel()
		delete(c.subs, id)
	}
}

// keepalive pings the peer every wsPingInterval until stop closes. A
// ping that cannot be written closes the socket, which returns serve's
// read loop and runs the connection's cleanup. WriteControl is safe
// beside the data writes writeJSON serialises.
func (c *wsConn) keepalive(stop <-chan struct{}) {
	t := time.NewTicker(wsPingInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
				c.conn.Close()
				return
			}
		}
	}
}

// writeJSON sends one message (see writeText).
func (c *wsConn) writeJSON(msg wsMessage) {
	raw, err := json.Marshal(msg)
	if err != nil {
		c.conn.Close()
		return
	}
	c.writeText(raw)
}

// writeText sends one encoded message under the write mutex, bounded by
// wsWriteWait. A write that fails or times out means the peer has
// stopped reading: the socket is closed so the read loop returns and
// the connection's subscriptions are cancelled, instead of a goroutine
// per subscription blocking on a dead link forever.
func (c *wsConn) writeText(raw []byte) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	if err := c.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		c.conn.Close()
	}
}

func jsonErrors(errs ...error) json.RawMessage {
	out := make([]map[string]any, 0, len(errs))
	for _, e := range errs {
		item := map[string]any{"message": e.Error()}
		if ext, ok := e.(interface{ Extensions() map[string]any }); ok {
			item["extensions"] = ext.Extensions()
		}
		out = append(out, item)
	}
	b, _ := json.Marshal(out)
	return b
}

// Package engine — plugin_router.go is the reverse-RPC routing layer
// for the codegen server. Plugins connect over the existing WS
// subscription endpoint and emit a "register_handlers" frame with the
// handler names they serve. The server tracks the connection-handler
// mapping and proxies incoming /plugin/<handler> HTTP calls back to
// whichever plugin claimed the handler.
//
// **invariant:** every pending RPC request resolves through its
// response channel exactly once — via rpc.response, via rpc.error,
// or via context cancellation. A plugin disconnect drains the
// pending table and surfaces "plugin disconnected" to every waiter.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"example.com/omni/internal/pluginproto"
)

// PluginConn is the abstraction a plugin connection must satisfy to
// participate in reverse RPC. The WS handler implements this; tests
// stub it.
//
// **invariant:** two PluginConn values are == exactly when they are the same
// connection. The router decides by it whose answer a call may take.
type PluginConn interface {
	// PluginID is a stable identifier for the connection, never given to
	// a later one. Used in router diagnostics and in registration
	// confirmation frames.
	PluginID() string

	// Identity is the authenticated principal behind the connection
	// (the plugin user's id). Exclusive-handler takeover is decided by
	// identity: same identity replaces, different identity is rejected.
	// Empty means unauthenticated — such connections can never take
	// over and can never be taken over by identity match.
	Identity() string

	// Send delivers a frame to the plugin. The implementation is
	// responsible for serialisation. Errors typically mean the
	// connection has closed; the router treats this as a hard signal
	// to drop the connection's handler entries.
	Send(frame PluginFrame) error

	// Close terminates the connection after a takeover. reason is
	// delivered best-effort before the socket drops, so a displaced
	// plugin learns it lost to a newer registration instead of
	// starving silently.
	Close(reason string)
}

// PluginFrame is one wire-level message. The router uses Type to
// switch on intent. Payload carries the type-specific JSON body; the
// router never inspects it beyond the type+id envelope.
type PluginFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Frame type constants. Sibling protocol to graphql-transport-ws on
// the same WebSocket.
const (
	FrameRegisterHandlers = "register_handlers"
	FrameRegistered       = "registered"
	FrameRPCRequest       = "rpc.request"
	FrameRPCResponse      = "rpc.response"
	FrameRPCError         = "rpc.error"
	// FrameReplaced tells a displaced plugin its session was taken over
	// by a newer registration from the same identity. The SDK treats it
	// as TERMINAL (no reconnect) — otherwise a supervised zombie and its
	// replacement would take the handlers back from each other forever.
	FrameReplaced = "replaced"
	// FrameHeartbeat is the plugin's periodic "still alive" signal on the
	// registration connection. The server stamps last_seen_at on receipt;
	// there is no ack. The optional payload is a pluginproto.Heartbeat
	// with the plugin's self-sampled state of health (CPU/RSS); an empty
	// or malformed payload still counts as a liveness beat.
	FrameHeartbeat = "heartbeat"
	// FrameShutdown is the server-initiated kill: an operator asked for
	// this plugin to exit (typically so systemd restarts it). Like
	// FrameReplaced the SDK treats it as TERMINAL — Run returns
	// ErrShutdown instead of reconnecting, the process exits non-zero,
	// and the supervisor brings up a fresh one.
	FrameShutdown = "shutdown"
	// FrameReattach is the server-initiated re-registration: the
	// operator changed the verdict or the enabled switch, so the plugin
	// must re-register and land on the right side (attached or dark)
	// without exiting. The SDK treats it as NON-terminal — it re-dials
	// immediately with the backoff reset. Unregistered first, so no call
	// routes during the gap.
	FrameReattach = "reattach"
	// FrameCredentials carries a rotated API key down the registration
	// connection the session authenticated with: the server mints the
	// replacement (see pluginStore.RotateKey), expires the old key ten
	// minutes out, and the SDK swaps it through the Client and persists
	// it. Never sent to bootstrap identities (in-memory keys, no
	// apikeys row) — there is nothing to rotate.
	FrameCredentials = "credentials"
)

// ShutdownPayload is the body of a FrameShutdown frame.
type ShutdownPayload struct {
	Reason string `json:"reason"`
}

// ReplacedPayload is the body of a FrameReplaced frame.
type ReplacedPayload struct {
	Reason string `json:"reason"`
}

// ReattachPayload is the body of a FrameReattach frame.
type ReattachPayload struct {
	Reason string `json:"reason"`
}

// CredentialsPayload is the body of a FrameCredentials frame: the
// replacement API key for the session plus when it expires. The old
// key keeps working for ten minutes so an in-flight call never fails
// mid-rotation.
type CredentialsPayload struct {
	APIKey    string    `json:"api_key"`
	ExpiresAt time.Time `json:"expires_at"`
}

// HandlerMode controls dispatch when multiple plugins register the
// same handler.
type HandlerMode string

const (
	// ModeLoadBalance picks the registered plugin with the fewest
	// in-flight requests. Default.
	ModeLoadBalance HandlerMode = "load_balance"

	// ModeExclusive rejects a registration if another plugin already
	// owns the handler.
	ModeExclusive HandlerMode = "exclusive"

	// ModeBroadcast sends the request to every registered plugin and
	// concatenates their responses. Reserved for v2; unsupported in
	// v1 — registration succeeds but the router downgrades to
	// load-balance.
	ModeBroadcast HandlerMode = "broadcast"
)

// RegisterPayload is the body of a `register_handlers` frame. Name and
// Version identify the plugin process itself (the roster short id, e.g.
// "git", and its build version); they feed the plugin_registrations
// table so operators can see what is attached to the server. Handlers
// may be empty — a subscription-only plugin still registers so it shows
// up as alive, and so does one that came up unconfigured.
//
// Status is the plugin's own account of whether it can do its job
// ("ready" when empty, "needs-configuration" when it started but is
// missing required configuration), with StatusMessage carrying the
// reason. The server records both and never interprets them: a plugin
// that cannot work registers with no handlers, so routing already
// avoids it.
type RegisterPayload struct {
	Name          string      `json:"name,omitempty"`
	Version       string      `json:"version,omitempty"`
	Handlers      []string    `json:"handlers"`
	Mode          HandlerMode `json:"mode,omitempty"`
	Status        string      `json:"status,omitempty"`
	StatusMessage string      `json:"statusMessage,omitempty"`
	// Schema is the plugin's proposed DSL vocabulary. The server records
	// it and never applies it — approving a plugin's schema is an operator
	// action through /schema/apply, the same gate core changes go through.
	Schema string `json:"schema,omitempty"`
	// Permissions is the plugin's declared manifest: the grants it needs
	// beyond its own fragment tables. Recorded on the Plugins row as
	// declared_permissions; when declared is not a subset of what the
	// plugin's role holds, the server reports needs-permissions and files
	// an AccessRequests ticket, and an operator materialises the manifest
	// by approving that ticket.
	Permissions []pluginproto.Grant `json:"permissions,omitempty"`
	// ConfigSchema is the plugin's owned-configuration schema: the field
	// list the operator UI renders as a form. Config carries the redacted
	// current values and ConfigSecretsSet names the secret fields holding
	// a value. The server caches all three verbatim and never interprets
	// them — the plugin is the authority, so on a mismatch the latest
	// announcement wins (normally a plugin update).
	ConfigSchema     json.RawMessage `json:"configSchema,omitempty"`
	Config           json.RawMessage `json:"config,omitempty"`
	ConfigSecretsSet json.RawMessage `json:"configSecretsSet,omitempty"`
	// Tools are the handlers the plugin advertises as model-facing tools
	// (see pluginproto.ToolSpec). Every name must be one of Handlers and
	// every description non-empty, or the whole frame is refused. A frame
	// with no Handlers (a dark registration) lists nothing.
	Tools []pluginproto.ToolSpec `json:"tools,omitempty"`
}

// RegisteredPayload acknowledges a registration. Attached reports
// whether the server routed the handlers; Reason names the dark state
// ("pending", "disabled") or is empty when attached.
type RegisteredPayload struct {
	PluginID string `json:"pluginId"`
	Attached bool   `json:"attached"`
	Reason   string `json:"reason,omitempty"`
}

// RPCRequestPayload is the body of an `rpc.request` frame the server
// sends to a plugin. Identity is the server-vouched principal; the
// plugin reads it instead of trusting any identity in Body. Quota
// carries the caller's own billing limits and current-period usage and
// GroupQuota carries their billing group's, so plugins can enforce
// limits without a second round-trip to omni. Quota stays under its
// historic name for compat and means the user quota.
type RPCRequestPayload struct {
	Handler    string               `json:"handler"`
	Identity   pluginproto.Identity `json:"identity"`
	Quota      pluginproto.Quota    `json:"quota"`
	GroupQuota pluginproto.Quota    `json:"group_quota"`
	Body       json.RawMessage      `json:"body"`
	// CallerToken is a delegated token for Identity, minted for this one
	// request; empty when the caller cannot be delegated.
	CallerToken string `json:"caller_token,omitempty"`
}

// delegationKey carries the minter withDelegation attached.
type delegationKey struct{}

// withDelegation returns a copy of ctx carrying mint, which Dispatch calls
// with the identity of the plugin it chose to mint that request's caller
// token. The minter is called after the plugin is picked because only then
// is the acting plugin known.
func withDelegation(ctx context.Context, mint func(pluginIdentity string) (string, error)) context.Context {
	return context.WithValue(ctx, delegationKey{}, mint)
}

// delegationFrom returns the minter withDelegation attached, or nil.
func delegationFrom(ctx context.Context) func(pluginIdentity string) (string, error) {
	mint, _ := ctx.Value(delegationKey{}).(func(pluginIdentity string) (string, error))
	return mint
}

// RPCResponsePayload is the body of an `rpc.response` frame the plugin
// returns. Body is opaque to the router — the HTTP shim forwards it
// to the client unchanged.
type RPCResponsePayload struct {
	Result json.RawMessage `json:"result"`
}

// RPCErrorPayload is the body of an `rpc.error` frame. Code is an
// optional plugin-defined identifier; Message is a human-readable
// description.
type RPCErrorPayload struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// PluginRouter tracks connected plugins and routes inbound HTTP RPC
// calls to whichever plugin serves the requested handler.
//
// Zero value is usable: register handlers via Register, dispatch via
// Dispatch, deliver plugin responses via DeliverResponse / DeliverError.
type PluginRouter struct {
	mu       sync.RWMutex
	handlers map[string][]*handlerEntry // handler name → registered entries
	pending  map[string]pendingCall     // RPC id → waiting call
	connID   atomic.Uint64              // unique RPC id source

	regSeq       uint64          // registration counter, guarded by mu
	reservedTool map[string]bool // MCP names no plugin tool may take
	disagreed    map[string]bool // handlers whose instances' specs differ (logged once)
}

type handlerEntry struct {
	conn     PluginConn
	identity string // conn.Identity() at registration time
	mode     HandlerMode
	pending  atomic.Int32          // in-flight count for load balancing
	tool     *pluginproto.ToolSpec // advertised spec, nil for a plain handler
	seq      uint64                // registration order, for latest-wins
}

// MCPToolName is the MCP tool name for a handler: every "." becomes "_",
// because the Claude API refuses dots in tool names.
func MCPToolName(handler string) string { return strings.ReplaceAll(handler, ".", "_") }

// SetReservedToolNames declares MCP tool names (the engine's own tools)
// that no plugin tool may take. Call before plugins register.
func (r *PluginRouter) SetReservedToolNames(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reservedTool = make(map[string]bool, len(names))
	for _, n := range names {
		r.reservedTool[n] = true
	}
}

// checkTools validates the frame's tool specs. Called with r.mu held.
func (r *PluginRouter) checkTools(p RegisterPayload) error {
	if len(p.Tools) == 0 || len(p.Handlers) == 0 {
		return nil
	}
	own := make(map[string]bool, len(p.Handlers))
	for _, h := range p.Handlers {
		own[h] = true
	}
	claimed := map[string]string{} // MCP name → handler, within this frame's tools
	for _, t := range p.Tools {
		if !own[t.Name] {
			return fmt.Errorf("tool %s: not one of the registered handlers", t.Name)
		}
		if strings.TrimSpace(t.Description) == "" {
			return fmt.Errorf("tool %s: description is empty", t.Name)
		}
		m := MCPToolName(t.Name)
		if r.reservedTool[m] {
			return fmt.Errorf("tool %s: MCP name %q collides with the engine tool %q", t.Name, m, m)
		}
		if other, ok := claimed[m]; ok && other != t.Name {
			return fmt.Errorf("tool %s: MCP name %q collides with tool %s", t.Name, m, other)
		}
		claimed[m] = t.Name
	}
	for m, name := range claimed {
		for _, h := range p.Handlers {
			if h != name && MCPToolName(h) == m {
				return fmt.Errorf("tool %s: MCP name %q collides with handler %s", name, m, h)
			}
		}
		for h := range r.handlers {
			if h != name && MCPToolName(h) == m {
				return fmt.Errorf("tool %s: MCP name %q collides with handler %s", name, m, h)
			}
		}
	}
	// An already-listed tool of another name may not own the MCP name
	// either; the handler scan above covers it since tools are handlers.
	return nil
}

// ListedTool is one advertised plugin tool paired with the authenticated
// identity of the connection that holds its handler. Identity is set by
// the router from PluginConn.Identity() at registration, never from the
// register frame, so a plugin cannot choose the identity it is listed under.
type ListedTool struct {
	pluginproto.ToolSpec
	Identity string
}

// Tools returns one listing per handler name that has an attached entry with
// a spec, sorted by name. When instances disagree the most recent
// registration's spec wins. Each listing carries the authenticated identity
// of the connection holding that winning entry.
func (r *PluginRouter) Tools() []ListedTool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []ListedTool
	for name, entries := range r.handlers {
		var best *handlerEntry
		for _, e := range entries {
			if e.tool != nil && (best == nil || e.seq > best.seq) {
				best = e
			}
		}
		if best != nil {
			t := *best.tool
			t.Name = name
			out = append(out, ListedTool{ToolSpec: t, Identity: best.identity})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ToolRefusal is the error Register returns when a frame's tool specs
// fail validation. Unlike every other Register error it is not fatal to
// the plugin: the server registers the frame dark and acks the reason.
type ToolRefusal struct {
	// Reason names the tool and the cause, e.g. "tool a.b: description is empty".
	Reason string
}

func (e *ToolRefusal) Error() string { return e.Reason }

type rpcResult struct {
	resp PluginFrame
}

// pendingCall is one Dispatch waiting for its answer.
type pendingCall struct {
	conn PluginConn // the connection the request went to
	ch   chan rpcResult
}

// errorFrame is an rpc.error answer the server makes on a plugin's behalf.
func errorFrame(id, code, message string) PluginFrame {
	payload, _ := json.Marshal(RPCErrorPayload{Code: code, Message: message})
	return PluginFrame{Type: FrameRPCError, ID: id, Payload: payload}
}

// NewPluginRouter returns an empty router. One per server instance.
func NewPluginRouter() *PluginRouter {
	return &PluginRouter{
		handlers: map[string][]*handlerEntry{},
		pending:  map[string]pendingCall{},
	}
}

// Register installs handler entries for a connection. Multiple Register
// calls per connection are additive.
//
// A handler belongs to one identity. An unauthenticated connection
// registers nothing, and a newcomer whose identity differs from any
// incumbent's is rejected in every mode: otherwise any credential could
// join a handler's load-balance pool and receive a share of its traffic,
// or hold a name so the rightful plugin's exclusive claim fails. Instances
// of one plugin share its identity, so load balancing still works.
//
// Among same-identity connections, exclusivity applies from either side:
// if the newcomer or an incumbent is exclusive, the newcomer takes over and
// the incumbents' sessions are terminated outright (all their handlers,
// not just the contested ones — a half-displaced plugin would keep its
// event subscriptions and split-brain). Registration is atomic per frame:
// a rejected handler rejects the whole payload, registering nothing.
func (r *PluginRouter) Register(conn PluginConn, p RegisterPayload) error {
	mode := p.Mode
	if mode == "" {
		mode = ModeLoadBalance
	}
	if conn.Identity() == "" {
		return fmt.Errorf("plugin router: registration requires an authenticated identity")
	}
	for _, h := range p.Handlers {
		if isOwn(h) {
			return fmt.Errorf("plugin router: handler %q: names with %q are the server's own", h, OwnPrefix)
		}
	}

	r.mu.Lock()
	if err := r.checkTools(p); err != nil {
		r.mu.Unlock()
		slog.Warn("plugin router: tool refused", "plugin", p.Name, "err", err)
		return &ToolRefusal{Reason: err.Error()}
	}
	specs := map[string]*pluginproto.ToolSpec{}
	for i := range p.Tools {
		specs[p.Tools[i].Name] = &p.Tools[i]
	}
	r.regSeq++
	seq := r.regSeq
	// Pass 1: validate every handler and collect the connections a
	// legitimate takeover displaces.
	displaced := map[string]PluginConn{}
	for _, h := range p.Handlers {
		for _, e := range r.handlers[h] {
			if e.conn.PluginID() == conn.PluginID() {
				continue // self re-registration is a no-op, not a conflict
			}
			if e.identity != conn.Identity() {
				r.mu.Unlock()
				slog.Warn("plugin router: handler claim by another identity rejected",
					"handler", h,
					"incumbentIdentity", e.identity,
					"claimIdentity", conn.Identity(),
					"claimConn", conn.PluginID())
				return fmt.Errorf("plugin router: handler %q already registered by another identity", h)
			}
			if mode == ModeExclusive || e.mode == ModeExclusive {
				displaced[e.conn.PluginID()] = e.conn
			}
		}
	}
	// Pass 2: drop every entry belonging to a displaced connection —
	// session-level displacement, then install the newcomer.
	if len(displaced) > 0 {
		for name, entries := range r.handlers {
			kept := entries[:0]
			for _, e := range entries {
				if _, gone := displaced[e.conn.PluginID()]; !gone {
					kept = append(kept, e)
				}
			}
			if len(kept) == 0 {
				delete(r.handlers, name)
			} else {
				r.handlers[name] = kept
			}
		}
	}
	for _, h := range p.Handlers {
		spec := specs[h]
		var mine *handlerEntry
		for _, e := range r.handlers[h] {
			if e.conn.PluginID() == conn.PluginID() {
				mine = e
			} else if spec != nil && e.tool != nil && !specEqual(*spec, *e.tool) && !r.disagreed[h] {
				if r.disagreed == nil {
					r.disagreed = map[string]bool{}
				}
				r.disagreed[h] = true
				slog.Warn("plugin router: instances advertise different specs for one tool; latest wins", "handler", h)
			}
		}
		if mine != nil {
			mine.tool, mine.seq = spec, seq
			continue
		}
		r.handlers[h] = append(r.handlers[h], &handlerEntry{conn: conn, identity: conn.Identity(), mode: mode, tool: spec, seq: seq})
	}
	r.mu.Unlock()

	// Close displaced sessions outside the lock. Closing triggers the
	// connection's normal disconnect cleanup (subscriptions cancelled,
	// any leftover entries unregistered), so routing state stays
	// consistent even if Close is slow.
	for id, dc := range displaced {
		slog.Info("plugin router: exclusive takeover",
			"identity", conn.Identity(),
			"newConn", conn.PluginID(),
			"displacedConn", id)
		dc.Close("replaced by a newer registration from the same plugin identity")
	}
	return nil
}

// Unregister drops every handler entry for the given connection and ends
// every call still waiting on it with CodeDisconnected: no answer can come.
// Called on plugin disconnect.
func (r *PluginRouter) Unregister(conn PluginConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, entries := range r.handlers {
		kept := entries[:0]
		for _, e := range entries {
			if e.conn.PluginID() != conn.PluginID() {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(r.handlers, name)
		} else {
			r.handlers[name] = kept
		}
	}
	for id, call := range r.pending {
		if call.conn != conn {
			continue
		}
		select {
		case call.ch <- rpcResult{resp: errorFrame(id, pluginproto.CodeDisconnected,
			"the plugin disconnected before it answered; the call may have run")}:
		default: // answered already
		}
	}
}

// Dispatch routes a request to a registered plugin. Returns the
// response body once the plugin replies or an error on timeout /
// disconnect.
//
// Returns ErrNoHandler when no plugin has registered the handler —
// callers can map this to a 503 in the HTTP shim. A request or an answer
// too large for the connection, and a plugin that disconnects before it
// answers, are each a *PluginRPCError with the code pluginproto names.
//
// identity is the server-vouched principal, quota the caller's own
// billing state and groupQuota their billing group's; all three are
// embedded in the rpc.request so the plugin can trust them. Pass
// UnlimitedQuota values for unauthenticated or unmetered dispatches.
func (r *PluginRouter) Dispatch(ctx context.Context, handler string, identity pluginproto.Identity, quota, groupQuota pluginproto.Quota, body json.RawMessage) (json.RawMessage, error) {
	id := fmt.Sprintf("rpc-%d", r.connID.Add(1))
	ch := make(chan rpcResult, 1)
	// Picked and recorded under one lock, so an Unregister between the two
	// cannot miss the call.
	r.mu.Lock()
	entry := r.pickEntryLocked(handler)
	if entry == nil {
		r.mu.Unlock()
		return nil, ErrNoHandler
	}
	r.pending[id] = pendingCall{conn: entry.conn, ch: ch}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
	}()

	req := RPCRequestPayload{Handler: handler, Identity: identity, Quota: quota, GroupQuota: groupQuota, Body: body}
	if mint := delegationFrom(ctx); mint != nil {
		// A failed mint costs the handler its caller token, not the call.
		if tok, err := mint(entry.identity); err != nil {
			slog.Warn("plugin router: caller token not minted", "handler", handler, "err", err)
		} else {
			req.CallerToken = tok
		}
	}
	payload, _ := json.Marshal(req)
	frame := PluginFrame{Type: FrameRPCRequest, ID: id, Payload: payload}
	entry.pending.Add(1)
	defer entry.pending.Add(-1)
	if err := entry.conn.Send(frame); err != nil {
		return nil, fmt.Errorf("plugin router: send: %w", err)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		switch res.resp.Type {
		case FrameRPCResponse:
			var rp RPCResponsePayload
			if err := json.Unmarshal(res.resp.Payload, &rp); err != nil {
				return nil, fmt.Errorf("plugin router: decode response: %w", err)
			}
			return rp.Result, nil
		case FrameRPCError:
			var ep RPCErrorPayload
			_ = json.Unmarshal(res.resp.Payload, &ep)
			return nil, &PluginRPCError{Code: ep.Code, Message: ep.Message}
		default:
			return nil, fmt.Errorf("plugin router: unexpected response frame %q", res.resp.Type)
		}
	}
}

// DeliverResponse routes an inbound rpc.response / rpc.error frame to
// the waiting Dispatch call. from is the connection the frame arrived
// on. Returns true when a waiter was matched. Frames that don't match a
// pending id are silently dropped — the waiter likely cancelled.
//
// **invariant:** a call takes its answer only from the connection its
// request went to. A frame from any other is dropped, and the call goes on
// waiting.
func (r *PluginRouter) DeliverResponse(from PluginConn, frame PluginFrame) bool {
	if frame.Type != FrameRPCResponse && frame.Type != FrameRPCError {
		return false
	}
	r.mu.RLock()
	call, ok := r.pending[frame.ID]
	r.mu.RUnlock()
	if !ok || call.conn != from {
		return false
	}
	select {
	case call.ch <- rpcResult{resp: frame}:
		return true
	default:
		return false
	}
}

// pickEntry chooses one handler entry by mode. ModeLoadBalance picks
// the lowest-pending entry; ModeExclusive should have at most one;
// ModeBroadcast is downgraded to LoadBalance in v1.
func (r *PluginRouter) pickEntry(handler string) *handlerEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.pickEntryLocked(handler)
}

// pickEntryLocked is pickEntry with r.mu held.
func (r *PluginRouter) pickEntryLocked(handler string) *handlerEntry {
	entries := r.handlers[handler]
	if len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		return entries[0]
	}
	best := entries[0]
	bestN := best.pending.Load()
	for _, e := range entries[1:] {
		if n := e.pending.Load(); n < bestN {
			best = e
			bestN = n
		}
	}
	return best
}

// Owner is the account of the plugin that serves handler, "" when none does or
// its connection has none.
func (r *PluginRouter) Owner(handler string) string {
	if e := r.pickEntry(handler); e != nil {
		return e.identity
	}
	return ""
}

// HandlerStats reports current registration state. Used by tests and
// (eventually) by a /admin/plugins endpoint.
func (r *PluginRouter) HandlerStats() map[string]int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]int, len(r.handlers))
	for name, entries := range r.handlers {
		out[name] = len(entries)
	}
	return out
}

// ErrNoHandler is returned by Dispatch when no plugin has registered
// the named handler. Callers should map this to HTTP 503.
var ErrNoHandler = errors.New("plugin router: no handler registered")

// PluginRPCError is the typed error a plugin's rpc.error frame
// translates to. Carries the optional Code + Message the plugin
// emitted; callers map Code to a domain-specific status if useful.
type PluginRPCError struct {
	Code    string
	Message string
}

func (e *PluginRPCError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("plugin error %s: %s", e.Code, e.Message)
	}
	return "plugin error: " + e.Message
}

// DispatchTimeout is the default per-request timeout. The HTTP shim
// applies it on top of any client-supplied deadline; the shim's per-handler
// Timeouts replace it for named long-running handlers.
const DispatchTimeout = 30 * time.Second

func specEqual(a, b pluginproto.ToolSpec) bool {
	return a.Description == b.Description && a.ReadOnly == b.ReadOnly && string(a.InputSchema) == string(b.InputSchema)
}

package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"example.com/omni/internal/pluginproto"
)

// HandleFunc is the signature for a reverse-RPC handler. The handler
// receives the opaque body the server proxies from the client and
// returns the body to send back. Errors are translated into rpc.error
// frames carrying the error message.
type HandleFunc func(ctx context.Context, body []byte) ([]byte, error)

// Handle registers a reverse-RPC handler. The plugin announces the
// handler to the server in a register_handlers frame on the same WS
// connection it uses for events; the server routes inbound
// /plugin/<name> HTTP calls back through the WS.
//
// **invariant:** Handle is safe to call before Run; the registration
// is replayed every time the connection re-dials.
func (p *Plugin) Handle(name string, fn HandleFunc) {
	if name == "" || fn == nil {
		return
	}
	p.mu.Lock()
	if p.handleFns == nil {
		p.handleFns = map[string]HandleFunc{}
	}
	p.handleFns[name] = fn
	p.mu.Unlock()
}

// ToolSpec is the advertised-tool metadata carried in the register
// frame; see Tool.
type ToolSpec = pluginproto.ToolSpec

// objectSchema is the input schema a tool gets when it declares none.
var objectSchema = json.RawMessage(`{"type":"object"}`)

// Tool registers a handler like Handle and also advertises it as a
// model-facing tool: the omni MCP endpoint lists it (to callers granted
// invoke on handler:<name>) and relays calls to it. A nil schema means
// {"type":"object"}. Tools are opt-in; a plain Handle is never listed.
//
// **invariant:** the spec is sent in every register_handlers frame and
// replayed on reconnect, like the handler itself.
func (p *Plugin) Tool(name, description string, inputSchema json.RawMessage, fn HandleFunc) {
	p.tool(name, description, inputSchema, false, fn)
}

// ToolReadOnly is Tool for a handler that changes nothing (a search).
func (p *Plugin) ToolReadOnly(name, description string, inputSchema json.RawMessage, fn HandleFunc) {
	p.tool(name, description, inputSchema, true, fn)
}

func (p *Plugin) tool(name, description string, inputSchema json.RawMessage, readOnly bool, fn HandleFunc) {
	if name == "" || fn == nil {
		return
	}
	if len(inputSchema) == 0 {
		inputSchema = objectSchema
	}
	p.Handle(name, fn)
	p.mu.Lock()
	if p.toolSpecs == nil {
		p.toolSpecs = map[string]ToolSpec{}
	}
	p.toolSpecs[name] = ToolSpec{Name: name, Description: description, InputSchema: inputSchema, ReadOnly: readOnly}
	p.mu.Unlock()
}

// ToolCount returns how many tools are advertised. Exposed for tests.
func (p *Plugin) ToolCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.toolSpecs)
}

// toolsSnapshot returns the advertised specs sorted by name.
func (p *Plugin) toolsSnapshot() []ToolSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ToolSpec, 0, len(p.toolSpecs))
	for _, t := range p.toolSpecs {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// HandlerCount returns how many handlers are currently registered.
// Exposed for tests and diagnostics.
func (p *Plugin) HandlerCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.handleFns)
}

// handlerNames returns a sorted-stable snapshot of registered handler
// names — used when sending the register_handlers frame so the
// server's allocation order is deterministic across reconnects.
func (p *Plugin) handlerNames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.handleFns))
	for name := range p.handleFns {
		out = append(out, name)
	}
	return out
}

// HandlerConn maintains the reverse-RPC connection. One per plugin
// process. Run blocks until ctx is cancelled, reconnecting on drops
// with exponential backoff (same shape as Subscriber).
type HandlerConn struct {
	endpoint string
	apiKey   string // fallback key when client is nil (direct struct literals in tests)
	// client is the live credential source. Every dial reads the key
	// from it, so a re-bootstrapped key reaches the next reconnect
	// without rebuilding the connection.
	client *Client
	// mode is the registration mode sent in register_handlers
	// ("exclusive" / "load_balance"). Empty lets the server default it.
	mode string
	// name / version identify the plugin process in the register frame;
	// the server records them in its plugin_registrations table. Empty
	// name registers anonymously (routes fine, not recorded).
	name    string
	version string
	// status / statusMessage report why a registered plugin cannot
	// work (see Plugin.RunUnconfigured). Empty status means ready.
	status        string
	statusMessage string
	// schema is the plugin's proposed DSL fragment (see Plugin.Schema).
	schema string
	// permissions is the declared manifest (see Plugin.Permissions).
	permissions []Grant
	// roles is the role-template manifest (see Plugin.Roles).
	roles []RoleTemplate
	// tools are the advertised tool specs (see Plugin.Tool).
	tools []ToolSpec
	// configSchema / configValues / configSecretsSet are the plugin's
	// owned configuration announcement (see DeclareConfig): the schema
	// the plugins page renders as a form, plus the redacted current
	// values. Marshalled JSON, carried verbatim in register_handlers.
	configSchema     json.RawMessage
	configValues     json.RawMessage
	configSecretsSet json.RawMessage

	// healthExtra supplies extra heartbeat payload (see HealthExtra).
	// Set before Run; the beat loop reads it without locking.
	healthExtra HealthExtra

	mu       sync.Mutex
	handlers map[string]HandleFunc

	// registered is true once the server has answered this session's registration.
	// Only Run's goroutine touches it.
	registered bool

	// attachMu guards the last acked attachment, so the transition
	// log fires once per change, not once per reconnect.
	attachMu sync.Mutex
	sawAck   bool
	wasDark  bool
}

// NewHandlerConn ties a HandlerConn to the endpoint and live
// credentials of the supplied Client: every dial reads the client's
// current key, so a refreshed key is picked up on the next reconnect.
func NewHandlerConn(c *Client) *HandlerConn {
	return &HandlerConn{
		endpoint: c.Endpoint(),
		apiKey:   c.APIKey(),
		client:   c,
		handlers: map[string]HandleFunc{},
	}
}

// caFile is the private-CA bundle the client was built with ("" for a
// direct struct literal in tests).
func (h *HandlerConn) caFile() string {
	if h.client != nil {
		return h.client.caFile
	}
	return ""
}

// currentKey returns the key for the next dial: the client's live key
// when built via NewHandlerConn, else the construction-time copy.
func (h *HandlerConn) currentKey() string {
	if h.client != nil {
		return h.client.APIKey()
	}
	return h.apiKey
}

// tryRefresh makes sure the next dial has another key than used, which the
// server refused: one the client got meanwhile, or a fresh one when it has a
// Refresh (a bootstrap-sourced credential). Reports whether it does.
func (h *HandlerConn) tryRefresh(ctx context.Context, used string) bool {
	if h.client == nil {
		return false
	}
	_, ok := h.client.renewKey(ctx, used)
	return ok
}

// SetMode sets the registration mode (e.g. ModeExclusive for a
// stateful plugin that must be the sole owner of its handlers).
func (h *HandlerConn) SetMode(mode string) { h.mode = mode }

// SetInfo sets the plugin name and version announced in the register
// frame. Called by Plugin.Run from Plugin.Name / Plugin.Version.
func (h *HandlerConn) SetInfo(name, version string) {
	h.name = name
	h.version = version
}

// SetStatus sets the health status announced in the register frame
// (StatusReady / StatusNeedsConfiguration) and the human-readable
// reason behind it. Called by Plugin.Run; empty status means ready.
func (h *HandlerConn) SetStatus(status, message string) {
	h.status = status
	h.statusMessage = message
}

// SetSchema sets the DSL vocabulary announced at registration. Called by
// Plugin.Run from Plugin.Schema; empty announces none.
func (h *HandlerConn) SetSchema(dsl string) { h.schema = dsl }

// SetPermissions sets the declared manifest announced at registration.
// Called by Plugin.Run from Plugin.Permissions; empty announces none.
func (h *HandlerConn) SetPermissions(grants []Grant) {
	h.permissions = append([]Grant(nil), grants...)
}

// SetRoles sets the role templates announced at registration. Called by
// Plugin.Run from Plugin.Roles; empty announces none.
func (h *HandlerConn) SetRoles(roles []RoleTemplate) {
	h.roles = append([]RoleTemplate(nil), roles...)
}

// SetConfig sets the owned-configuration announcement carried in the
// register frame (schema plus redacted values plus the secrets-set map).
// Called by Plugin.Run; nil announces none.
func (h *HandlerConn) SetConfig(schema, values, secretsSet []byte) {
	h.configSchema = schema
	h.configValues = values
	h.configSecretsSet = secretsSet
}

// SetTools sets the tool specs announced at registration. Called by
// Plugin.Run; empty announces none.
func (h *HandlerConn) SetTools(tools []ToolSpec) {
	h.tools = append([]ToolSpec(nil), tools...)
}

// SetHealthExtra sets the extra heartbeat payload provider (see
// HealthExtra). Called by Plugin.Run from Plugin.HealthExtra; direct
// HandlerConn users call it before Run.
func (h *HandlerConn) SetHealthExtra(fn HealthExtra) { h.healthExtra = fn }

// SetHandlers replaces the handler table. Called by Plugin.Run before
// each connection attempt so newly Handle'd functions take effect on
// the next dial.
func (h *HandlerConn) SetHandlers(m map[string]HandleFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handlers = make(map[string]HandleFunc, len(m))
	for k, v := range m {
		h.handlers[k] = v
	}
}

// heartbeatInterval is how often a named plugin reports liveness on the
// registration connection. A var, not a const, so tests can shrink it.
var heartbeatInterval = 30 * time.Second

// ErrReplaced is returned when the server terminates this session
// because a newer registration from the same plugin identity took over
// (restart, update, or a move to another host). It is TERMINAL: Run
// stops instead of reconnecting, because reconnecting would take the
// handlers back from our own replacement, forever.
var ErrReplaced = errors.New("plugin: replaced by a newer registration of the same identity")

// ErrRegistrationRejected is returned when the server refuses the
// register_handlers frame: an exclusive handler owned by a DIFFERENT
// identity, or a rejected trust verdict (the administrator refused this
// plugin — the frame's message names the verdict). Terminal — retrying
// cannot succeed until the operator changes something.
var ErrRegistrationRejected = errors.New("plugin: handler registration rejected")

// ErrShutdown is returned when an operator killed this plugin through
// the server (a `shutdown` frame on the registration connection).
// Terminal: Run stops instead of reconnecting; the expected reaction is
// to exit non-zero and let the supervisor (systemd) start a fresh
// process.
var ErrShutdown = errors.New("plugin: server requested shutdown")

// errReattach is the non-terminal re-registration signal: the server
// sent `reattach` because the operator changed the verdict or the
// enabled switch. Run re-dials immediately with the backoff reset and
// re-sends register_handlers, landing attached or dark according to
// the row. Unexported — callers only ever see the terminal errors.
var errReattach = errors.New("plugin: server requested reattach")

// Run blocks until ctx is cancelled or the session ends terminally
// (ErrReplaced / ErrRegistrationRejected / ErrShutdown). Each iteration
// opens a fresh WS, pushes register_handlers, and pumps inbound
// rpc.request frames; ordinary drops reconnect with exponential
// backoff, which starts from the bottom again after a session whose
// registration the server answered, while a reattach re-dials
// immediately. A dark (attached:false) ack never ends Run — the plugin stays
// up idle until the operator attaches it.
func (h *HandlerConn) Run(ctx context.Context) error {
	backoff := reconnectMin
	for ctx.Err() == nil {
		h.registered = false
		err := h.runOnce(ctx)
		if h.registered {
			// The waits are for a server that does not come up. This one was up, so
			// its drop is a first one, however many there were before.
			backoff = reconnectMin
		}
		if errors.Is(err, ErrReplaced) || errors.Is(err, ErrRegistrationRejected) || errors.Is(err, ErrShutdown) {
			return err
		}
		if errors.Is(err, errReattach) {
			backoff = reconnectMin
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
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

func (h *HandlerConn) runOnce(ctx context.Context) error {
	header := http.Header{}
	if key := h.currentKey(); key != "" {
		header.Set("Authorization", "Bearer "+key)
	}
	ws, err := dialWebSocket(ctx, wsURLFromHTTP(h.endpoint), header, h.caFile())
	if err != nil {
		return err
	}
	defer ws.close()
	return h.pump(ctx, ws)
}

func (h *HandlerConn) pump(ctx context.Context, ws *wsConn) error {
	// connection_init + ack — same dance the Subscriber does.
	var initPayload json.RawMessage
	key := h.currentKey()
	if key != "" {
		initPayload, _ = json.Marshal(map[string]string{"Authorization": "Bearer " + key})
	}
	_ = ws.conn.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))
	if err := protoSend(ws, wsMessage{Type: "connection_init", Payload: initPayload}); err != nil {
		return err
	}
	ack, err := protoRecv(ws)
	if err != nil {
		return err
	}
	if ack.Type != "connection_ack" {
		return fmt.Errorf("plugin: expected connection_ack, got %q", ack.Type)
	}

	// register_handlers.
	h.mu.Lock()
	names := make([]string, 0, len(h.handlers))
	for name := range h.handlers {
		names = append(names, name)
	}
	h.mu.Unlock()
	regPayload := h.registerPayload(names)
	if err := protoSend(ws, wsMessage{Type: "register_handlers", Payload: regPayload}); err != nil {
		return err
	}

	_ = ws.conn.SetReadDeadline(time.Time{})

	// Cancel-aware connection close so ctx kills the read loop.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.close()
		case <-stop:
		}
	}()

	// Named plugins report liveness: the server stamps last_seen_at per
	// beat. When the platform sampler can measure this process (Linux
	// /proc), the beat also carries a state-of-health payload the server
	// records as PluginHealth rows. Anonymous connections skip it — the
	// server would drop the frame anyway.
	if h.name != "" {
		go func() {
			sampler := newHealthSampler() // per-connection: reconnect re-primes the CPU delta
			extra := h.healthExtra        // read once: set before Run, never swapped mid-flight
			t := time.NewTicker(heartbeatInterval)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					m := wsMessage{Type: "heartbeat"}
					var hb pluginproto.Heartbeat
					if s, ok := sampler.Sample(); ok {
						hb = s
					}
					// Card rows ride the same beat: one probe per reporter
					// per interval, merged here so the platform sample and
					// the inventory agree on the timestamp.
					if extra != nil {
						hb.GPUs = append(hb.GPUs, extra()...)
					}
					if hb.CPUPercent != nil || hb.RSSBytes != nil || len(hb.GPUs) > 0 {
						m.Payload, _ = json.Marshal(hb)
					}
					_ = protoSend(ws, m)
				}
			}
		}()
	}

	for {
		msg, err := protoRecv(ws)
		if err != nil {
			return err
		}
		switch msg.Type {
		case "registered":
			h.registered = true
			// Server acknowledged registration. A dark ack
			// (attached:false) is idle, not terminal: stay up and
			// wait for the operator, logging the transition once.
			var rp struct {
				PluginID string `json:"pluginId"`
				Attached *bool  `json:"attached"`
				Reason   string `json:"reason"`
			}
			_ = json.Unmarshal(msg.Payload, &rp)
			h.noteAttachment(rp.Attached, rp.Reason)
		case "credentials":
			// The server rotated this session's API key: swap it in
			// so the next dial and every later request send the new
			// one, and persist it for the next process start. The
			// old key stops working ten minutes after the server
			// minted this frame.
			var cp struct {
				APIKey string `json:"api_key"`
			}
			_ = json.Unmarshal(msg.Payload, &cp)
			if cp.APIKey != "" {
				if h.client != nil {
					h.client.SetAPIKey(cp.APIKey)
				} else {
					h.mu.Lock()
					h.apiKey = cp.APIKey
					h.mu.Unlock()
				}
			}
		case "rpc.request":
			go h.handleRequest(ctx, ws, msg)
		case "reattach":
			var rp struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(msg.Payload, &rp)
			return fmt.Errorf("%w: %s", errReattach, rp.Reason)
		case "replaced":
			var rp struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(msg.Payload, &rp)
			return fmt.Errorf("%w: %s", ErrReplaced, rp.Reason)
		case "shutdown":
			var sp struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(msg.Payload, &sp)
			return fmt.Errorf("%w: %s", ErrShutdown, sp.Reason)
		case "error":
			// On this socket an error frame is a registration failure
			// (subscriptions live on their own connections). Terminal:
			// silently reconnect-retrying a rejection would just spin —
			// unless the server forgot our bootstrap key (it restarts
			// with an empty table). Then one refresh buys one reconnect
			// with the fresh key; a second credential failure in a row
			// finds the cooldown spent and stays terminal, so "retry
			// once" holds. The administrator's verdict never refreshes.
			cause := string(msg.Payload)
			if shouldRefreshAfterRejection(cause) && h.tryRefresh(ctx, key) {
				return fmt.Errorf("plugin: credential rejected, re-bootstrapped: %s", cause)
			}
			return fmt.Errorf("%w: %s", ErrRegistrationRejected, cause)
		default:
			// Ignore anything we don't recognise.
		}
	}
}

// registerPayload builds the register_handlers frame payload for the
// given handler names.
func (h *HandlerConn) registerPayload(names []string) json.RawMessage {
	reg := map[string]any{"handlers": names}
	if len(h.tools) > 0 {
		reg["tools"] = h.tools
	}
	if h.mode != "" {
		reg["mode"] = h.mode
	}
	if h.name != "" {
		reg["name"] = h.name
	}
	if h.version != "" {
		reg["version"] = h.version
	}
	if h.status != "" {
		reg["status"] = h.status
	}
	if h.statusMessage != "" {
		reg["statusMessage"] = h.statusMessage
	}
	if h.schema != "" {
		reg["schema"] = h.schema
	}
	if len(h.permissions) > 0 {
		reg["permissions"] = h.permissions
	}
	if len(h.roles) > 0 {
		reg["roles"] = h.roles
	}
	if len(h.configSchema) > 0 {
		reg["configSchema"] = json.RawMessage(h.configSchema)
	}
	if len(h.configValues) > 0 {
		reg["config"] = json.RawMessage(h.configValues)
	}
	if len(h.configSecretsSet) > 0 {
		reg["configSecretsSet"] = json.RawMessage(h.configSecretsSet)
	}
	b, _ := json.Marshal(reg)
	return b
}

// noteAttachment logs attachment transitions once per change: the
// first dark ack logs why the plugin is idle, and a later ack flipping
// to attached logs the resume. Repeat acks of the same state stay
// quiet, so a plugin sitting dark across reconnects does not spam.
// A missing attached field (a legacy server) logs nothing.
func (h *HandlerConn) noteAttachment(attached *bool, reason string) {
	if attached == nil {
		return
	}
	h.attachMu.Lock()
	defer h.attachMu.Unlock()
	dark := !*attached
	if !h.sawAck {
		h.sawAck = true
		h.wasDark = dark
		if dark {
			log.Printf("plugin: registered dark: %s; waiting for the operator", reason)
		}
		return
	}
	if h.wasDark == dark {
		return
	}
	h.wasDark = dark
	if dark {
		log.Printf("plugin: registered dark: %s; waiting for the operator", reason)
	} else {
		log.Printf("plugin: now attached; resuming")
	}
}

// handleRequest dispatches one rpc.request frame to the registered
// HandleFunc and writes the response back. Runs in its own goroutine
// so a slow handler doesn't block the receive loop.
func (h *HandlerConn) handleRequest(ctx context.Context, ws *wsConn, msg wsMessage) {
	var req struct {
		Handler    string               `json:"handler"`
		Identity   pluginproto.Identity `json:"identity"`
		Quota      *pluginproto.Quota   `json:"quota"`
		GroupQuota *pluginproto.Quota   `json:"group_quota"`
		Body       json.RawMessage      `json:"body"`
		// CallerToken is the delegated token omni minted for the
		// caller; AsCaller reads it. Empty when none was minted.
		CallerToken string `json:"caller_token"`
	}
	if err := json.Unmarshal(msg.Payload, &req); err != nil {
		h.sendError(ws, msg.ID, "BAD_REQUEST", err.Error())
		return
	}
	h.mu.Lock()
	fn := h.handlers[req.Handler]
	h.mu.Unlock()
	if fn == nil {
		h.sendError(ws, msg.ID, "NO_HANDLER", "handler "+req.Handler+" not registered")
		return
	}
	// Attach the server-vouched identity and both billing quotas so
	// handlers read them from the context, never from the
	// (client-controlled) body. A quota the envelope omits (a server
	// that predates group quotas, or no quota at all) is left
	// unattched: handlers see ok == false and treat the axis as
	// unlimited. A quota the envelope carries — including a zero one,
	// which now means deny-all — is attached verbatim.
	ctx = pluginproto.WithIdentity(ctx, req.Identity)
	if req.CallerToken != "" {
		ctx = pluginproto.WithCallerToken(ctx, req.CallerToken)
	}
	if req.Quota != nil {
		ctx = pluginproto.WithQuota(ctx, *req.Quota)
	}
	if req.GroupQuota != nil {
		ctx = pluginproto.WithGroupQuota(ctx, *req.GroupQuota)
	}
	out, err := fn(ctx, req.Body)
	if err != nil {
		h.sendError(ws, msg.ID, handlerErrorCode(err), err.Error())
		return
	}
	payload, err := json.Marshal(map[string]any{"result": resultJSON(out)})
	if err != nil {
		h.sendError(ws, msg.ID, "HANDLER_ERROR", "encode result: "+err.Error())
		return
	}
	h.sendAnswer(ws, wsMessage{Type: "rpc.response", ID: msg.ID, Payload: payload})
}

// sendAnswer writes one rpc.response or rpc.error frame. One larger than the
// server reads is replaced by a CodeReplyTooLarge error, so its caller hears
// at once and the connection stays up for the others.
func (h *HandlerConn) sendAnswer(ws *wsConn, m wsMessage) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	if len(raw) > pluginproto.MaxReplyBytes {
		h.sendError(ws, m.ID, pluginproto.CodeReplyTooLarge, pluginproto.TooLargeMessage("answer", pluginproto.MaxReplyBytes))
		return
	}
	_ = ws.writeText(raw)
}

// resultJSON is a handler's output as the JSON the response frame carries.
// A JSON handler's bytes pass through untouched; a text tool's bytes (a
// model-facing tool returns plain text) travel as one JSON string, and
// omni's MCP relay unwraps that string back to the text. An empty result is
// JSON null.
//
// **invariant:** the frame is never sent with an empty payload. Embedding
// non-JSON bytes as json.RawMessage makes json.Marshal fail, and a discarded
// error there reached the server as an empty frame ("plugin router: decode
// response: unexpected end of JSON input") for every call of a text tool.
func resultJSON(out []byte) json.RawMessage {
	if len(bytes.TrimSpace(out)) == 0 {
		return json.RawMessage("null")
	}
	if json.Valid(out) {
		return json.RawMessage(out)
	}
	s, _ := json.Marshal(string(out))
	return json.RawMessage(s)
}

// handlerErrorCode is the rpc.error code for a handler's error: the code of
// a CodedError anywhere in its chain, else HANDLER_ERROR.
func handlerErrorCode(err error) string {
	var coded *CodedError
	if errors.As(err, &coded) && coded.Code != "" {
		return coded.Code
	}
	return "HANDLER_ERROR"
}

func (h *HandlerConn) sendError(ws *wsConn, id, code, message string) {
	payload, _ := json.Marshal(map[string]string{"code": code, "message": message})
	h.sendAnswer(ws, wsMessage{Type: "rpc.error", ID: id, Payload: payload})
}

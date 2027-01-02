package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/pluginproto"
)

// Identity is the verified principal the server vouches for on a
// reverse-RPC request. Read it inside a Handle func via
// IdentityFromContext; never trust identity from the request body.
type Identity = pluginproto.Identity

// IdentityFromContext returns the server-vouched identity attached to a
// handler's context, and whether one was present.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	return pluginproto.IdentityFromContext(ctx)
}

// KindServer is the Identity.Kind of a request the server dispatched on
// its own behalf, never on behalf of a client. A handler that must answer
// only the server checks for it (see RequireServer).
const KindServer = pluginproto.KindServer

// RequireServer wraps fn so it refuses every request the server did not
// dispatch itself. Use it for handlers whose callers are server code paths
// only: the server's HTTP proxy relays any authenticated client to any
// handler by name, so a handler that trusts its body must not be reachable
// that way.
func RequireServer(fn HandleFunc) HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		if id, _ := IdentityFromContext(ctx); id.Kind != KindServer {
			return nil, errors.New("this handler answers only the server")
		}
		return fn(ctx, body)
	}
}

// WithIdentity returns a copy of ctx carrying id, exactly as the SDK does
// before dispatching a reverse-RPC request to a handler. It exists so
// out-of-module plugin tests can fabricate an authenticated context for a
// handler under test without reaching into internal/pluginproto (the same
// reason Event aliases eventbus.Event). Production plugin code needs it only
// for work it does later for the person who ordered it, once it has asked
// canPerform again; for a request the SDK attaches the identity itself.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return pluginproto.WithIdentity(ctx, id)
}

// Quota is the billing quota the server injects into each handler context.
// One Quota covers the calling user; a second covers their billing group
// (see GroupQuotaFromContext). On both, a negative limit means unlimited
// and zero means deny-all.
type Quota = pluginproto.Quota

// WithQuota returns a copy of ctx carrying q, exactly as the SDK does
// before dispatching a reverse-RPC request to a handler. It exists so
// out-of-module plugin tests can fabricate a quota for a handler under
// test. Production plugin code never needs it.
func WithQuota(ctx context.Context, q Quota) context.Context {
	return pluginproto.WithQuota(ctx, q)
}

// QuotaFromContext returns the billing quota the server attached to a
// handler's context. ok is false when no quota was injected (treat as
// unlimited — no plan configured for this user).
func QuotaFromContext(ctx context.Context) (Quota, bool) {
	return pluginproto.QuotaFromContext(ctx)
}

// WithGroupQuota returns a copy of ctx carrying the billing GROUP quota,
// exactly as the SDK does before dispatching. Test-only, like WithQuota.
func WithGroupQuota(ctx context.Context, q Quota) context.Context {
	return pluginproto.WithGroupQuota(ctx, q)
}

// GroupQuotaFromContext returns the billing-group quota the server
// attached to a handler's context. ok is false when no group quota was
// injected (treat as unlimited — no billing group resolved for this
// caller). Deny when EITHER the user quota or the group quota is over:
//
//	userOver := u.MaxAISpendCents >= 0 && u.AISpendCentsMonth >= u.MaxAISpendCents
//	groupOver := g.MaxAISpendCents >= 0 && g.AISpendCentsMonth >= g.MaxAISpendCents
//	if userOver || groupOver { /* deny */ }
//
// (and the same for the storage axis), or via pluginproto.Allow(user, group).
func GroupQuotaFromContext(ctx context.Context) (Quota, bool) {
	return pluginproto.GroupQuotaFromContext(ctx)
}

// Status values a plugin reports in its register frame. The server
// stores the value on the plugin's Plugins row, so the
// operator GUI can say why a plugin is attached but not working.
const (
	// StatusReady is the implicit status of a plugin that registered
	// its handlers normally. Sent as "" on the wire; the server
	// records it as ready.
	StatusReady = "ready"

	// StatusNeedsConfiguration marks a plugin that started, connected,
	// and registered — but cannot do its job because required
	// configuration is missing or invalid. See RunUnconfigured.
	StatusNeedsConfiguration = "needs-configuration"

	// StatusNeedsSchema marks a plugin whose declared vocabulary (see
	// Plugin.Schema) has not been approved by an operator yet, so the
	// tables it needs do not exist. The SERVER sets this — a plugin has
	// no way to know whether its fragment was applied — and it overrides
	// whatever the plugin reported.
	StatusNeedsSchema = "needs-schema"
)

// Registration modes for Plugin.HandlerMode.
const (
	// ModeLoadBalance (the server default) spreads requests across
	// every plugin registering the same handler.
	ModeLoadBalance = "load_balance"
	// ModeExclusive makes this plugin the sole owner of its handlers;
	// the server rejects a second plugin registering the same name.
	// Use it for stateful plugins (e.g. a git plugin owning a repo).
	ModeExclusive = "exclusive"
)

// Plugin is the top-level convenience type: it bundles a Client (for
// queries and mutations), one or more Subscribers (for events), and
// a Deduper (for idempotency). One Plugin per program.
//
// **invariant:** Run blocks until ctx is cancelled. Returning from
// Run with a non-context error indicates one Subscriber failed
// fatally (programmer error — wrong field name, etc.); transient
// network failures stay inside Subscriber.Run and reconnect.
type Plugin struct {
	Client *Client
	Dedup  *Deduper

	// Name is the plugin's stable short id (the roster name, e.g.
	// "git"). When set, Run announces it — with Version — in the
	// register_handlers frame even if no Handle funcs are registered,
	// so the server's plugin_registrations table records this process
	// as a registered, connected plugin. Empty stays anonymous.
	Name string
	// Version is the build version reported alongside Name. Optional.
	Version string

	// Schema is the plugin's own DSL vocabulary — the tables it owns,
	// typically go:embed-ed from a .dsl beside the source. It is announced
	// at registration and recorded as a PROPOSAL: the server never applies
	// it. An operator approves it through /schema/apply with the plugin's
	// name as the fragment, which keeps schema changes admin-gated exactly
	// as they are for core. Until then the server reports the plugin as
	// needs-schema.
	//
	// A fragment is never valid alone — a `ticket` kind extends the core
	// anchor — so it is always validated as part of the merged schema, never
	// on its own.
	Schema string

	// Permissions is the plugin's declared manifest — what it needs beyond
	// its own fragment tables. Set from permissions.txt by
	// AnnounceManifest and announced at registration;
	// the server records it and reports needs-permissions until an operator
	// approves it via /plugins/permissions/approve.
	Permissions []Grant

	// Roles is the plugin's role templates — what each tenant
	// instantiates when the operator enables the module for a group.
	// Set from roles.txt by AnnounceManifest and announced at
	// registration; the server records them as declared_roles.
	Roles []RoleTemplate

	// HandlerMode is the reverse-RPC registration mode for this
	// plugin's Handle funcs (ModeLoadBalance / ModeExclusive). Empty
	// lets the server default it (load-balance).
	HandlerMode string

	// HealthExtra supplies extra heartbeat payload beyond the platform
	// sampler — per-card GPU readings from the plugin's own inventory
	// probe (see HealthExtra). Copied to the handler connection in Run;
	// set it before Run. Nil sends the platform sample alone.
	HealthExtra HealthExtra

	mu sync.Mutex
	// status / statusMessage ride along in the register frame. Empty
	// status means ready; RunUnconfigured is the only way to set them
	// today, so a plugin cannot accidentally announce a state it is
	// not in.
	status        string
	statusMessage string
	handlers      []registeredHandler
	handleFns     map[string]HandleFunc
	toolSpecs     map[string]ToolSpec
	// configFields / config are the operator-editable values this plugin
	// owns (see DeclareConfig in configschema.go). Announced in the
	// register frame on every connection; the server caches them but the
	// plugin stays the authority — on a mismatch the announcement wins.
	configFields []ConfigField
	config       *configStore
	// onReconnect is the catch-up hook set by OnReconnect.
	onReconnect func(ctx context.Context, field string)
	// onSubscribe is the hook set by OnSubscribe.
	onSubscribe func(ctx context.Context, field string)
}

// OnReconnect registers fn to run after any subscription re-subscribes
// (never on the first connect), with the subscription field that
// reconnected. Events published while the link was down are gone — the
// server keeps no queue — so fn should query what changed since the
// plugin's own bookmark and process it. Set it before Run.
func (p *Plugin) OnReconnect(fn func(ctx context.Context, field string)) {
	p.mu.Lock()
	p.onReconnect = fn
	p.mu.Unlock()
}

// OnSubscribe registers fn to run after every subscribe of any subscription, the
// first included, on the subscription's goroutine: until fn returns no event is
// handled. A plugin that keeps a copy of what its events tell of reads it again here,
// for an event from between its first read and the first subscribe is lost as one from
// a cut connection is. Set it before Run.
func (p *Plugin) OnSubscribe(fn func(ctx context.Context, field string)) {
	p.mu.Lock()
	p.onSubscribe = fn
	p.mu.Unlock()
}

type registeredHandler struct {
	subscriber *Subscriber
	handler    EventHandler
}

// New builds a Plugin from credentials, ready to register handlers
// and call Run. Returns an error when credentials don't validate.
func New(creds Credentials, opts ...Option) (*Plugin, error) {
	client, err := NewClient(creds, opts...)
	if err != nil {
		return nil, err
	}
	tailLog()
	return &Plugin{
		Client: client,
		Dedup:  NewDeduper(),
	}, nil
}

// OnEvent registers a handler against a subscription field with an
// optional filter. The handler fires for every matching event the
// engine delivers. Handlers are not implicitly wrapped in Dedup —
// pass `p.Dedup.Seen(event)` at the top of the handler when
// idempotency matters.
//
// field is the subscription field name on the engine's Subscription
// type, e.g. "ticketsEvents". filter mirrors the engine's
// `<Table>EventFilter` input — camelCase column names → scalars.
// A nil/empty filter subscribes to every event on that field.
//
// OnEvent may be called multiple times for different fields. Calling
// it twice for the same field opens two connections — distinct
// subscriptions, not a single fan-out.
func (p *Plugin) OnEvent(field string, filter map[string]any, handler EventHandler) {
	sub := NewSubscriber(p.Client)
	sub.Field = field
	sub.Filter = filter
	p.mu.Lock()
	p.handlers = append(p.handlers, registeredHandler{subscriber: sub, handler: handler})
	p.mu.Unlock()
}

// OnEventTypes subscribes to the ephemeral bulk field events(types: [...]) —
// the receiving half of Publish. The handler fires for every published signal
// whose type is in types; the event's EventType names the type and Payload
// carries the data. Name the types you want — an empty slice would match every
// event on the bus. Each call opens its own connection, like OnEvent.
func (p *Plugin) OnEventTypes(types []string, handler EventHandler) {
	sub := NewSubscriber(p.Client)
	sub.Field = "events"
	sub.Types = types
	p.mu.Lock()
	p.handlers = append(p.handlers, registeredHandler{subscriber: sub, handler: handler})
	p.mu.Unlock()
}

// Run starts every registered Subscriber and blocks until ctx is
// cancelled. Each Subscriber runs in its own goroutine, reconnecting
// on drops with the SDK's default exponential backoff. Returns the
// first non-context error a Subscriber returns; ctx.Err() otherwise.
//
// Calling Run with no registered handlers returns an error
// immediately — likely a missing OnEvent.
func (p *Plugin) Run(ctx context.Context) error {
	p.mu.Lock()
	handlers := append([]registeredHandler(nil), p.handlers...)
	hfns := make(map[string]HandleFunc, len(p.handleFns))
	for k, v := range p.handleFns {
		hfns[k] = v
	}
	p.mu.Unlock()
	// A configured plugin serves its conventional "<name>.config.describe"
	// / "<name>.config.set" handlers (unless the author registered their
	// own under those names). An unconfigured plugin serves the same two
	// and nothing else: config is control-plane for bootstrapping (see
	// ensureConfigHandlers), while every work handler stays dropped so a
	// broken process never claims work it would fail.
	p.ensureConfigHandlers()
	p.ensureLogsHandler()
	p.mu.Lock()
	hfns = make(map[string]HandleFunc, len(p.handleFns))
	for k, v := range p.handleFns {
		hfns[k] = v
	}
	schemaJSON, valuesJSON, secretsJSON := p.configAnnouncementLocked()
	p.mu.Unlock()
	// A named plugin keeps a registration connection open even with no
	// Handle funcs — that connection is what marks it registered (and
	// alive) in the server's plugin_registrations table.
	runHandlerConn := len(hfns) > 0 || p.Name != ""
	if len(handlers) == 0 && !runHandlerConn {
		return fmt.Errorf("plugin: Run called with no handlers; call OnEvent or Handle first")
	}

	// Any component ending with a real error (not ctx cancellation) tears
	// the whole plugin down: a HandlerConn that was replaced or rejected
	// must also stop the event subscribers, or a displaced process would
	// keep consuming events forever — the split-brain the takeover
	// protocol exists to prevent.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	total := len(handlers)
	if runHandlerConn {
		total++
	}
	errCh := make(chan error, total)
	wg := &sync.WaitGroup{}
	finish := func(err error) {
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			cancel()
		}
		errCh <- err
	}
	p.mu.Lock()
	onReconnect, onSubscribe := p.onReconnect, p.onSubscribe
	p.mu.Unlock()
	for _, rh := range handlers {
		if rh.subscriber.OnReconnect == nil && onReconnect != nil {
			field := rh.subscriber.Field
			rh.subscriber.OnReconnect = func(ctx context.Context) { onReconnect(ctx, field) }
		}
		if rh.subscriber.OnSubscribe == nil && onSubscribe != nil {
			field := rh.subscriber.Field
			rh.subscriber.OnSubscribe = func(ctx context.Context) { onSubscribe(ctx, field) }
		}
		wg.Add(1)
		go func(rh registeredHandler) {
			defer wg.Done()
			finish(rh.subscriber.Run(runCtx, rh.handler))
		}(rh)
	}
	if runHandlerConn {
		hc := NewHandlerConn(p.Client)
		hc.SetHandlers(hfns)
		hc.SetMode(p.HandlerMode)
		hc.SetInfo(p.Name, p.Version)
		hc.SetHealthExtra(p.HealthExtra)
		hc.SetSchema(p.Schema)
		hc.SetPermissions(p.Permissions)
		p.mu.Lock()
		roles := append([]RoleTemplate(nil), p.Roles...)
		p.mu.Unlock()
		hc.SetRoles(roles)
		hc.SetTools(p.toolsSnapshot())
		hc.SetConfig(schemaJSON, valuesJSON, secretsJSON)
		p.mu.Lock()
		hc.SetStatus(p.status, p.statusMessage)
		p.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			finish(hc.Run(runCtx))
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err == nil || err == context.Canceled || err == context.DeadlineExceeded {
			continue
		}
		return err
	}
	return ctx.Err()
}

// RunUnconfigured registers the plugin as StatusNeedsConfiguration and
// blocks until ctx is cancelled, exactly as Run does - but it drops
// every work handler and subscription first, so a plugin that cannot work
// never claims work it would only fail (and never takes an
// exclusive handler away from a working replica). The conventional config
// handlers survive: an unconfigured plugin that takes no sets can never
// be configured into service, so describe/set stay up as the bootstrap
// path - set validates and persists to the ini file, and the UI restarts
// the plugin into its new configuration afterwards.
//
// Call it instead of exiting when required configuration is missing.
// The distinction that matters:
//
//   - Configuration faults (a required variable unset, a value the
//     plugin cannot interpret) will never fix themselves. Exiting turns
//     them into a silent systemd crash-loop with nothing in the GUI to
//     explain it; RunUnconfigured makes the plugin visible and says why.
//   - Operational faults (the database is not up yet, a clone failed,
//     the network is down) DO fix themselves on retry. Keep exiting
//     non-zero for those and let the supervisor restart the process.
//
// The plugin must have a Name — an anonymous registration is not
// recorded, so there would be nowhere for the reason to land.
// Credentials are the one thing that cannot be reported this way: with
// no key there is no connection to report over, so a credential failure
// stays fatal.
func (p *Plugin) RunUnconfigured(ctx context.Context, format string, a ...any) error {
	if p.Name == "" {
		return fmt.Errorf("plugin: RunUnconfigured requires Name — an anonymous registration is not recorded")
	}
	p.mu.Lock()
	p.handlers = nil
	p.handleFns = nil
	p.toolSpecs = nil
	p.status = StatusNeedsConfiguration
	p.statusMessage = fmt.Sprintf(format, a...)
	p.mu.Unlock()
	return p.Run(ctx)
}

// Mutate is a convenience wrapper around Client.Mutation for plugins
// that don't carry a typed Op layer yet. Once the client-architecture
// plan's Op-as-type framework lands (and is importable by codegen),
// this evolves into a typed Run[Res any](ctx, plugin, op) form.
func (p *Plugin) Mutate(ctx context.Context, query string, vars map[string]any, into any) error {
	return p.Client.Mutation(ctx, query, vars, into)
}

// Query is the analogue of Mutate for read operations. Same return
// shape — typed result via `into`.
func (p *Plugin) Query(ctx context.Context, query string, vars map[string]any, into any) error {
	return p.Client.Mutation(ctx, query, vars, into)
}

// Publish emits an ephemeral event on the server's bus — no table, no row,
// no persistence. Subscribers receive it via events(types:[eventType]) with
// the data in payload. It is the symmetric inverse of OnEvent: relay a
// signal without inventing a table to write to. payload is any
// JSON-marshalable value.
func (p *Plugin) Publish(ctx context.Context, eventType string, payload any) error {
	var out struct {
		Publish bool `json:"publish"`
	}
	return p.Mutate(ctx,
		"mutation($type: String!, $payload: JSON) { publish(type: $type, payload: $payload) }",
		map[string]any{"type": eventType, "payload": payload}, &out)
}

// PublishTo is Publish on a scoped channel: only subscribers whose grant on the
// channel reaches groupID hear it.
func (p *Plugin) PublishTo(ctx context.Context, groupID, eventType string, payload any) error {
	var out struct {
		Publish bool `json:"publish"`
	}
	return p.Mutate(ctx,
		"mutation($type: String!, $payload: JSON, $group: ID!) { publish(type: $type, payload: $payload, groupID: $group) }",
		map[string]any{"type": eventType, "payload": payload, "group": groupID}, &out)
}

// Ensure eventbus.Event is reachable so doc examples compile.
var _ = eventbus.Event{}

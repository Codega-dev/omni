package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/storage"
	"example.com/omni/internal/ticketmigrate"
)

// Engine is the runtime IR-driven GraphQL server. It owns the built
// schema, the data source, and the WebSocket handler — everything
// downstream of cmd/server's wiring routes through one Engine
// instance.
//
// **invariant:** schema, ws, router, and src are non-nil for the
// Engine's whole lifetime. Reload rebuilds the schema from a new IR and
// swaps it in atomically (build-before-swap), so every /query request and
// every new WebSocket connection observes a fully-built schema — never a
// partial one, and never a build that failed.
type Engine struct {
	schema atomic.Pointer[graphql.Schema]
	ws     *WebSocketHandler
	state  atomic.Pointer[engineState]
	router *PluginRouter

	// Retained so Reload can rebuild the schema against a new IR without
	// re-creating the data source or event hub. cfg.Permissions and
	// cfg.Groups drive which hooks a rebuild registers.
	cfg Config
	src DataSource
	hub hubAdapter
	mu  sync.Mutex // serialises Reload's swap

	// queryReplyLimit caps the bytes HTTPHandler sends for one reply. Zero
	// or negative means no limit. Set before serving via
	// SetQueryReplyLimit.
	queryReplyLimit int
	// boundRootFields is the set of GraphQL root field names a caller
	// bound to a group may select.
	boundRootFields atomic.Pointer[map[string]bool]
}

// engineState pairs the file storages with their browser origins so
// New and Reload can swap both together, atomically.
type engineState struct {
	storages FileStorages
	origins  []string
}

func storageOrigins(storages FileStorages) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, inner := range storages {
		for _, st := range inner {
			for _, o := range storage.BrowserOrigins(context.Background(), st) {
				if _, ok := seen[o]; ok {
					continue
				}
				seen[o] = struct{}{}
				out = append(out, o)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (e *Engine) currentState() *engineState {
	if s := e.state.Load(); s != nil {
		return s
	}
	return &engineState{}
}

// Config is the bundle of dependencies New needs.
type Config struct {
	IR          ir.Schema
	Pool        *pgxpool.Pool       // for the production DataSource
	Hub         *eventbus.Hub       // for subscriptions
	Permissions *permissions.Engine // optional; nil disables permission checks
	// Hooks is an optional pre-populated hook registry. If nil, New
	// constructs a fresh one. Permission hooks (when cfg.Permissions
	// is set) register onto this registry after any caller-supplied
	// hooks.
	Hooks *Hooks
	// Groups, when non-nil, returns the caller's GroupSet: the group
	// IDs the user in ctx holds a membership in (Direct) expanded
	// downward to the whole subtree beneath each (Visible). The
	// default-deny scoping hook calls it on every resolver against a
	// @scoped table; rows whose group_id is not in the Visible set
	// are invisible. Leave nil to disable scoped enforcement (the
	// table is then no different from an unscoped table at the
	// engine boundary).
	Groups      GroupResolver
	AllowOrigin func(r *http.Request) bool // optional; defaults to "anything"
	// ExtraQueries, when non-nil, are merged into the root Query type
	// alongside the auto-generated table resolvers. Use this for custom
	// hand-written resolvers that cannot be expressed in the DSL (e.g.
	// multi-table joins, permission checks, aggregates).
	ExtraQueries graphql.Fields
	// ExtraMutations, when non-nil, are merged into the root Mutation type
	// alongside the auto-generated table mutations. Use this for custom
	// hand-written resolvers that cannot be expressed in the DSL (e.g.
	// multi-table writes, permission checks, side effects).
	ExtraMutations graphql.Fields
	// Audit, when non-nil, enables the compliance-trail capture: the
	// central AfterCreate/AfterUpdate/AfterDelete hooks on every table
	// plus @audited-gated read capture, with the server as sole writer
	// through DB underneath GraphQL. Nil disables capture (most unit
	// tests). See audit.go.
	Audit *AuditConfig
	// WriteScope, when non-nil, refines write authorization by row: what a
	// plugin may write, and which group a human's grant must reach. Only
	// consulted when Permissions is set. See WriteScope.
	WriteScope WriteScope
	// RoleHolders, when non-nil, reports which named transition roles the
	// caller holds with reach to a ticket's group. The ticket-move hook
	// calls it to check a transition edge's roles list; nil means no
	// named role is ever held (unit tests without memberships). Wired by
	// the binary to one membership query beside resolvePermissionsSQL.
	RoleHolders RoleHolderFunc
	// RowAccessDeps, when non-nil, carries the write-scope anchor the
	// _access field consults so its decisions match the write path.
	// Nil leaves _access unanchored, like a nil WriteScope.
	RowAccessDeps *RowAccessDeps
}

// GroupSet is what the caller may see and where the caller directly
// stands. A membership in a group reaches the whole subtree beneath
// it, so Visible is Direct plus every descendant of each direct
// group, deduplicated. Expansion is downward only: a group in another
// tree is never a descendant, so the tenant boundary is untouched.
//
//   - Visible drives before_list (ListOptions.GroupScope), after_read,
//     the group_id rejection in before_create and the move rejection
//     in before_update.
//   - Direct drives the before_create auto-fill: when the request
//     carries no group_id and the caller has exactly one direct
//     membership, that group is filled in. Auto-fill keys on Direct,
//     not Visible, so a parent-group admin stays a single-group caller
//     instead of becoming a multi-group caller overnight.
//   - Ancestors holds every group strictly above each Direct group,
//     deduplicated: the caller's reach upward. It is used only where
//     something offered at a group reaches the groups beneath it (a
//     saved tree filter shared at acme reaches a member of acme.sales);
//     @scoped rows never use it, so a membership still never sees a
//     parent's or a sibling's rows.
//
// A nil scope still means "unscoped" inside the engine; a resolver
// that is not wired leaves @scoped tables inert exactly as before.
type GroupSet struct {
	// Direct holds the groups the caller holds a membership in.
	Direct []string
	// Visible holds Direct plus every descendant of each, deduplicated.
	Visible []string
	// Ancestors holds every group strictly above each Direct group,
	// deduplicated. It may overlap Visible (a member of both acme and
	// acme.sales has acme in both).
	Ancestors []string
}

// GroupResolver returns the caller's GroupSet: the groups the user in
// ctx belongs to (Direct) expanded downward to the whole subtree
// beneath each (Visible), and the groups strictly above each Direct
// group (Ancestors). An unauthenticated context yields empty sets (not
// nil): empty means no access. A plugin caller resolves
// to every group in all three sets.
type GroupResolver func(ctx context.Context) (GroupSet, error)

// New constructs an Engine from cfg. Returns an error if the GraphQL
// schema fails to validate against the IR.
func New(cfg Config) (*Engine, error) {
	src := NewPgxSource(cfg.Pool)
	// Boot-time data move: give legacy ticket comments their audience
	// group. The schema load has already added the columns by now.
	// Idempotent; a failure warns and the boot continues.
	if cfg.Pool != nil {
		if _, err := ticketmigrate.BackfillCommentAudience(context.Background(), cfg.Pool, ticketmigrate.Options{}); err != nil {
			slog.Warn("backfill comment audience", "err", err)
		}
	}
	hub := hubAdapter{hub: cfg.Hub}
	// New honours a caller-supplied hook registry (cfg.Hooks) for the
	// initial build; Reload always starts from a fresh registry.
	hooks := cfg.Hooks
	if hooks == nil {
		hooks = NewHooks()
	}
	cfg.Groups = memoGroups(cfg.Groups)
	schema, storages, allowed, err := cfg.buildSchema(src, hub, cfg.IR, hooks)
	if err != nil {
		return nil, fmt.Errorf("engine.New: %w", err)
	}
	allow := cfg.AllowOrigin
	if allow == nil {
		allow = func(*http.Request) bool { return true }
	}
	router := NewPluginRouter()
	ws := NewWebSocketHandler(schema, allow)
	// The same WS connection carries graphql-transport-ws subscriptions
	// and plugin reverse-RPC frames; wiring the router lets the handler
	// process register_handlers / rpc.response from connected plugins.
	ws.Router = router
	e := &Engine{
		ws:     ws,
		router: router,
		cfg:    cfg,
		src:    src,
		hub:    hub,
	}
	e.state.Store(&engineState{storages: storages, origins: storageOrigins(storages)})
	e.schema.Store(&schema)
	e.ws.BoundRootFieldGate = e.boundRootFieldError
	e.boundRootFields.Store(&allowed)
	if cfg.Permissions != nil {
		expanded, _, err2 := ExpandTicketKinds(cfg.IR)
		if err2 != nil {
			expanded = cfg.IR
		}
		cfg.Permissions.SetBoundSafeResources(BoundSafeResources(expanded))
	}
	return e, nil
}

// buildSchema assembles the hooks, file storages, and GraphQL schema for one
// IR. The hooks registry is supplied by the caller so New can honour a
// pre-populated one while Reload passes a fresh registry each time.
func (cfg Config) buildSchema(src DataSource, hub hubAdapter, irSchema ir.Schema, hooks *Hooks) (graphql.Schema, FileStorages, map[string]bool, error) {
	// Hooks are registered against the ticket-expanded schema: flattened
	// kind defs get their own validation/scoped/ltree chains under the
	// kind's name. The builder (newSchemaBuilder) performs the identical
	// expansion itself, so passing the original schema below is correct.
	expanded, _, err := ExpandTicketKinds(irSchema)
	if err != nil {
		return graphql.Schema{}, nil, nil, fmt.Errorf("expand ticket kinds: %w", err)
	}
	RegisterBuiltinHooks(expanded, src, hooks, WithGroupResolver(cfg.Groups), WithRoleHolders(cfg.RoleHolders))
	if cfg.Groups != nil {
		RegisterScopedHooks(expanded, hooks, cfg.Groups)
		RegisterCommentVisibility(expanded, hooks, cfg.Groups)
	}
	// Saved tree filters register with or without a resolver: without
	// one, every caller sees only their own filters (default-deny), and
	// without a permission engine nobody is a curator.
	RegisterSavedFilterHooks(expanded, hooks, src, cfg.Groups, cfg.Permissions)
	RegisterPersonalHooks(expanded, hooks, src)
	RegisterIdentityVisibility(expanded, hooks, src, cfg.Groups, cfg.Permissions)
	rec := newAuditRecorder(cfg.Audit)
	if cfg.Permissions != nil {
		RegisterPermissionHooks(hooks, cfg.Permissions, rec, cfg.WriteScope, src, expanded)
	}
	// Central capture registers after the permission hooks so the
	// before-image fetchers and after writers observe the final
	// request shape. Denials are recorded inside authorize itself
	// (a denied request short-circuits the hook chain, so no
	// after-hook would ever see it).
	RegisterAuditHooks(expanded, src, hooks, rec)
	storages, err := BuildFileStorages(irSchema)
	if err != nil {
		return graphql.Schema{}, nil, nil, fmt.Errorf("build file storages: %w", err)
	}
	schema, allowed2, err := buildGraphQLSchemaWithGroupsAccess(irSchema, src, hub, hooks, cfg.Groups, storages, cfg.ExtraQueries, cfg.ExtraMutations, cfg.Permissions, cfg.RowAccessDeps, cfg.RoleHolders)
	if err != nil {
		return graphql.Schema{}, nil, nil, fmt.Errorf("build schema: %w", err)
	}
	return schema, storages, allowed2, nil
}

// Reload rebuilds the GraphQL schema from newIR and swaps it in atomically —
// no process restart, no dropped connections. The rebuild runs to completion
// before the swap, so a newIR that fails to build leaves the live schema
// serving and returns the error. After a successful Reload every new /query
// request and every new WebSocket connection uses newIR; in-flight WebSocket
// connections keep the schema they connected with and pick up newIR when they
// reconnect. The plugin router and its registered plugins are untouched.
// Reload also swaps in the new file storages and their browser origins,
// together with the schema; a failed Reload leaves the old storages and
// origins in place.
//
// Newly-added LocalStorage file blocks still need a process restart to mount
// their dev serve handler (cmd/server mounts those once at boot from
// LocalFileHandlers); remote storage adapters (Backblaze, S3) need no restart.
func (e *Engine) Reload(newIR ir.Schema) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	schema, storages, allowed, err := e.cfg.buildSchema(e.src, e.hub, newIR, NewHooks())
	if err != nil {
		return fmt.Errorf("engine.Reload: %w", err)
	}
	e.cfg.IR = newIR
	e.schema.Store(&schema)
	e.state.Store(&engineState{storages: storages, origins: storageOrigins(storages)})
	e.ws.SetSchema(schema)
	e.boundRootFields.Store(&allowed)
	if e.cfg.Permissions != nil {
		expanded, _, err2 := ExpandTicketKinds(newIR)
		if err2 != nil {
			expanded = newIR
		}
		e.cfg.Permissions.SetBoundSafeResources(BoundSafeResources(expanded))
	}
	return nil
}

// PluginRouter returns the reverse-RPC router so cmd/server can mount
// the /plugin/<handler> HTTP shim against it.
func (e *Engine) PluginRouter() *PluginRouter { return e.router }

// SetPluginRegistry installs the observer that persists named plugin
// registrations (the Plugins table). Call before the HTTP
// server starts accepting connections — each WS connection captures the
// registry at upgrade time.
func (e *Engine) SetPluginRegistry(r PluginRegistry) { e.ws.Registry = r }

// KillPlugin terminates the registration session with the given
// pluginID (shutdown frame, then socket close). The operator kill
// endpoint resolves a plugin name to its current pluginID and calls
// this. Returns false when no such session exists.
func (e *Engine) KillPlugin(pluginID, reason string) bool { return e.ws.KillPlugin(pluginID, reason) }

// LocalFileHandlers returns the dev-only HTTP handlers for any
// LocalStorage-backed file blocks, keyed by the URL prefix each must be
// mounted at. cmd/server ranges over these and mounts them so presigned
// local URLs resolve. Remote adapters (Backblaze, S3) contribute
// nothing — their bytes go client↔storage directly.
func (e *Engine) LocalFileHandlers() map[string]http.Handler {
	return e.currentState().storages.LocalServeHandlers()
}

// StorageOrigins returns the sorted, de-duplicated browser origins of
// the current file storages' presigned URLs. It returns nil or empty
// when the schema has no byte-storage backend that hands out presigned
// URLs. Safe to call concurrently with Reload; the returned slice is a
// copy callers may keep.
func (e *Engine) StorageOrigins() []string {
	origins := e.currentState().origins
	if len(origins) == 0 {
		return nil
	}
	out := make([]string, len(origins))
	copy(out, origins)
	return out
}

// DriveFileHandlers returns the federated-download handlers for any
// Drive byte-mode file blocks. cmd/server mounts these BEHIND omni auth:
// the handlers spend the server-held service-account token, so unlike
// the self-verifying local handlers they must never sit outside the
// auth chain.
func (e *Engine) DriveFileHandlers() map[string]http.Handler {
	return e.currentState().storages.FederatedHandlers()
}

// FileStorage returns the storage backend one file block declared, keyed
// the way BuildFileStorages keys them: the DSL table name, then the
// adapter name from its @storage directive. cmd/omni's web app publish
// route reads version bytes through it; nil when the block or adapter is
// absent.
func (e *Engine) FileStorage(table, adapter string) storage.Storage {
	if inner, ok := e.currentState().storages[table]; ok {
		return inner[adapter]
	}
	return nil
}

// maxQueryBody is the largest POST /query body the server reads.
const maxQueryBody = 4 << 20

// ReadQueryBody reads a POST /query body. When it cannot, it answers the
// request and returns false: 413 naming the limit for a body over
// maxQueryBody, which cut short would read as malformed JSON, and 400 for
// one that could not be read.
func ReadQueryBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxQueryBody+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	if len(body) > maxQueryBody {
		http.Error(w, fmt.Sprintf("request body is over the %d byte limit", maxQueryBody), http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return body, true
}

// HTTPHandler returns the http.Handler that serves POST /query (or
// any other route the caller mounts it on). Requests must be POST
// with a JSON body shaped {"query": "...", "variables": {...}}.
func (e *Engine) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, ok := ReadQueryBody(w, r)
		if !ok {
			return
		}
		var req struct {
			Query         string         `json:"query"`
			Variables     map[string]any `json:"variables"`
			OperationName string         `json:"operationName"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
			return
		}
		// Stamp request provenance for the audit trail: the remote
		// IP and ingress source travel in ctx so the capture hooks
		// (which only see ctx) can attribute auth/admin-adjacent
		// writes without touching resolver signatures.
		ctx := WithAuditRequest(r.Context(), r.RemoteAddr, "graphql")
		result := e.execute(ctx, req.Query, req.Variables, req.OperationName)
		w.Header().Set("Content-Type", "application/json")
		if e.queryReplyLimit <= 0 {
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		var buf bytes.Buffer
		lw := &replyLimitWriter{buf: &buf, limit: e.queryReplyLimit}
		if err := json.NewEncoder(lw).Encode(result); err != nil {
			userID := ""
			if u, ok := auth.UserFromContext(r.Context()); ok {
				userID = u.ID
			}
			q := []rune(req.Query)
			if len(q) > 200 {
				q = q[:200]
			}
			slog.Default().Warn("query reply refused: too large",
				"user_id", userID,
				"limit", e.queryReplyLimit,
				"query", string(q),
			)
			body := fmt.Sprintf(`{"data":null,"errors":[{"message":"reply is larger than the %d byte limit: select fewer fields, add a filter, or read in pages with limit and offset","extensions":{"code":"%s","limit":%d}}]}`,
				e.queryReplyLimit, CodeReplyTooLarge, e.queryReplyLimit)
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write(buf.Bytes())
	})
}

// CodeReplyTooLarge is the GraphQL error code, carried in
// extensions.code, that HTTPHandler returns when a reply exceeds the
// limit set by SetQueryReplyLimit.
const CodeReplyTooLarge = "REPLY_TOO_LARGE"

// errReplyTooLarge is the sentinel replyLimitWriter returns once a write
// would take the buffered total past its limit.
var errReplyTooLarge = fmt.Errorf("reply is larger than the byte limit")

// replyLimitWriter buffers writes and refuses, without keeping anything
// more, the first write that would take the buffered total past limit.
type replyLimitWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *replyLimitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		return 0, errReplyTooLarge
	}
	return w.buf.Write(p)
}

// Execute runs one GraphQL document against the currently-served schema with
// the identity and audit provenance already in ctx — the call POST /query
// makes after stamping ctx. Transports other than /query (MCP) stamp their
// own source with WithAuditRequest first.
func (e *Engine) Execute(ctx context.Context, query string, vars map[string]any) *graphql.Result {
	return e.execute(ctx, query, vars, "")
}

func (e *Engine) execute(ctx context.Context, query string, vars map[string]any, operationName string) *graphql.Result {
	if err := e.boundRootFieldError(ctx, query, operationName); err != nil {
		return &graphql.Result{Errors: []gqlerrors.FormattedError{{
			Message:    err.Error(),
			Extensions: map[string]any{"code": "NOT_AVAILABLE_TO_APP"},
		}}}
	}
	return graphql.Do(graphql.Params{
		Schema:         *e.schema.Load(),
		RequestString:  query,
		VariableValues: vars,
		OperationName:  operationName,
		Context:        withAccessCache(withGroupMemo(ctx, query)),
	})
}

// SetQueryReplyLimit caps the size of a /query reply: HTTPHandler refuses
// a reply whose JSON encoding is larger than n bytes. n <= 0, or never
// calling it, applies no limit. Call it before serving.
func (e *Engine) SetQueryReplyLimit(n int) { e.queryReplyLimit = n }

// SetSubscriptionAuthenticator wires the token→user resolver the WebSocket
// handler uses to authenticate a connection from its connection_init payload.
// Without it, /subscriptions connections are anonymous (see WebSocketHandler.Authenticate).
func (e *Engine) SetSubscriptionAuthenticator(fn func(context.Context, string) (auth.User, error)) {
	e.ws.Authenticate = fn
}

// SetPluginIdentifier wires the resolver that names a plugin credential's
// service account even before the plugin is approved, so a pending plugin
// can register dark (see WebSocketHandler.IdentifyPlugin).
func (e *Engine) SetPluginIdentifier(fn func(context.Context, string) (string, error)) {
	e.ws.IdentifyPlugin = fn
}

// WebSocketHandler returns the http.Handler that serves
// graphql-transport-ws on the route the caller mounts it on
// (typically the same path as HTTP — clients pick by Upgrade header).
func (e *Engine) WebSocketHandler() http.Handler { return e.ws }

// Schema returns the currently-served schema, mainly for tests and
// introspection tooling. After Reload it reflects the new IR.
func (e *Engine) Schema() graphql.Schema { return *e.schema.Load() }

// boundRootFieldError reports whether a bound caller's operation selects a root
// field that is not available to an app. It returns nil for an unbound caller
// or when every selected root field is allowed.
func (e *Engine) boundRootFieldError(ctx context.Context, query string, operationName string) error {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.GroupBound == "" {
		return nil
	}
	allowedPtr := e.boundRootFields.Load()
	if allowedPtr == nil {
		return nil
	}
	allowed := *allowedPtr
	src := source.NewSource(&source.Source{Body: []byte(query), Name: "GraphQL request"})
	doc, err := parser.Parse(parser.ParseParams{Source: src})
	if err != nil {
		return nil
	}
	fragments := map[string]*ast.FragmentDefinition{}
	for _, def := range doc.Definitions {
		if fd, ok := def.(*ast.FragmentDefinition); ok {
			fragments[fd.Name.Value] = fd
		}
	}
	for _, def := range doc.Definitions {
		op, ok := def.(*ast.OperationDefinition)
		if !ok {
			continue
		}
		if operationName != "" && (op.Name == nil || op.Name.Value != operationName) {
			continue
		}
		fields := map[string]bool{}
		collectRootFields(op.SelectionSet, fragments, fields)
		for name := range fields {
			if strings.HasPrefix(name, "__") {
				continue
			}
			if !allowed[name] {
				return boundNotAvailableError{field: name}
			}
		}
	}
	return nil
}

func collectRootFields(selSet *ast.SelectionSet, fragments map[string]*ast.FragmentDefinition, out map[string]bool) {
	if selSet == nil {
		return
	}
	for _, sel := range selSet.Selections {
		switch s := sel.(type) {
		case *ast.Field:
			out[s.Name.Value] = true
		case *ast.InlineFragment:
			collectRootFields(s.SelectionSet, fragments, out)
		case *ast.FragmentSpread:
			if fd, ok := fragments[s.Name.Value]; ok {
				collectRootFields(fd.SelectionSet, fragments, out)
			}
		}
	}
}

// hubAdapter adapts *eventbus.Hub to the engine's EventSource
// interface so the eventbus package doesn't import engine.
type hubAdapter struct{ hub *eventbus.Hub }

func (h hubAdapter) Subscribe(resourceType string) (<-chan eventbus.Event, func()) {
	if h.hub == nil {
		ch := make(chan eventbus.Event)
		close(ch)
		return ch, func() {}
	}
	return h.hub.Subscribe(resourceType)
}

func (h hubAdapter) Publish(e eventbus.Event) {
	if h.hub != nil {
		h.hub.Publish(e)
	}
}

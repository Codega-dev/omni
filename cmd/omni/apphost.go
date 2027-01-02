package main

// The group app host plane (plan 1035.2, step 4): host routing and the
// app host handler. A published group app is served on its own host —
// <handle>.<OMNI_APPS_DOMAIN> — by a handler that answers only the app's
// files and a fixed short list of routes; every other host, the main host
// included, is served by the main mux exactly as before. The main app on
// the main host is not an app host, and nothing about it changes.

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

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/observability"
)

// appRoute is everything one published group app's host needs to serve:
// the group's identity (which /omni-app.json names and the audit message
// carries), the app's OAuth client id, the app origin, and the group whose
// live version directory serves the app's files. appRoute holds only
// comparable fields so the router can cache the built handler per host and
// rebuild it when the route changes.
type appRoute struct {
	groupID  string
	handle   string
	name     string
	clientID string
	origin   string
}

// appHosts knows the app host of every published group app: the host
// (<handle>.<domain>) of each route. A request whose host is one of them
// is served by that app's handler; every other host goes to the main mux.
// With the domain empty no route is ever registered — group apps are off —
// and every request goes to the main mux.
type appHosts struct {
	domain string
	mu     sync.RWMutex
	routes map[string]appRoute
}

func newAppHosts(domain string) *appHosts {
	return &appHosts{
		domain: strings.ToLower(strings.TrimSpace(domain)),
		routes: map[string]appRoute{},
	}
}

// Host is the app host of the group with this handle, "" when group apps
// are off.
func (h *appHosts) Host(handle string) string {
	if h == nil || h.domain == "" {
		return ""
	}
	return strings.ToLower(handle) + "." + h.domain
}

// Set registers the route under its app host. A route that cannot name a
// host — no domain, no handle, a handle that is not a valid DNS label —
// is not registered: the group's app simply is not served anywhere.
func (h *appHosts) Set(route appRoute) {
	if h == nil || h.domain == "" || !validDNSLabel(strings.ToLower(route.handle)) {
		return
	}
	host := strings.ToLower(route.handle) + "." + h.domain
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routes[host] = route
}

// Lookup finds the route for a request's Host header value: the port
// stripped (the app host carries the public origin's port when it has
// one), lowercased.
func (h *appHosts) Lookup(host string) (appRoute, bool) {
	if h == nil {
		return appRoute{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	route, ok := h.routes[appHostOf(host)]
	return route, ok
}

// ByOrigin finds the route whose app origin is origin — the audience an
// app's token carries. Origins are unique per route (one host per
// handle), so at most one matches.
func (h *appHosts) ByOrigin(origin string) (appRoute, bool) {
	if h == nil {
		return appRoute{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, route := range h.routes {
		if route.origin == origin {
			return route, true
		}
	}
	return appRoute{}, false
}

// appHostOf normalizes a Host header value for lookup: lowercase, port
// stripped. An IPv6 literal keeps its brackets (app hosts are DNS names
// built from a group handle, so this is belt and braces).
func appHostOf(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(host, ":"); i >= 0 && !strings.HasSuffix(host, "]") {
		host = host[:i]
	}
	return host
}

// appBoundDB is the slice of the pool the app bound lookup needs: one
// group row per app-host authentication.
type appBoundDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// appBoundLookup answers the authenticator's bound lookup for the app
// hosts (plan 1035.2, step 5): an audience that is the app origin of a
// published group app resolves to that app's group's ltree path, and
// anything else is not ok — an API key or an audience-less session never
// reaches the lookup, and a delegated or /mcp token's audience is not an
// app origin. A route whose group was deleted or lost its handle answers
// an error, so its tokens stop working: the error refuses the
// authentication instead of quietly leaving the token unbound.
func appBoundLookup(hosts *appHosts, db appBoundDB) auth.BoundLookup {
	return func(ctx context.Context, audience string) (string, bool, error) {
		route, ok := hosts.ByOrigin(audience)
		if !ok {
			return "", false, nil
		}
		var path, handle string
		err := db.QueryRow(ctx,
			`SELECT path::text, coalesce(handle, '') FROM groups WHERE id = $1::uuid`,
			route.groupID).Scan(&path, &handle)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("auth: the %s app's group no longer exists", route.handle)
		}
		if err != nil {
			return "", false, fmt.Errorf("auth: %s app group lookup: %w", route.handle, err)
		}
		if handle != route.handle {
			return "", false, fmt.Errorf("auth: the %s app's group no longer carries that handle", route.handle)
		}
		return path, true, nil
	}
}

// appHostRouter looks at the request's host first: a host that is the app
// host of a published group app is served by that app's handler, every
// other host — the main host included — by the main mux. The built
// handler is cached per host and rebuilt when the route under it changes
// (a republish of another version, a group whose name changed).
type appHostRouter struct {
	hosts *appHosts
	mux   http.Handler
	build func(appRoute) http.Handler

	mu     sync.Mutex
	cached map[string]struct {
		route   appRoute
		handler http.Handler
	}
}

func (h *appHostRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, ok := h.hosts.Lookup(r.Host)
	if !ok {
		h.mux.ServeHTTP(w, r)
		return
	}
	h.mu.Lock()
	if h.cached == nil {
		h.cached = map[string]struct {
			route   appRoute
			handler http.Handler
		}{}
	}
	entry := h.cached[r.Host]
	if entry.handler == nil || entry.route != route {
		entry.route, entry.handler = route, h.build(route)
		h.cached[r.Host] = entry
	}
	handler := entry.handler
	h.mu.Unlock()
	handler.ServeHTTP(w, r)
}

// appHostDeps are the shared dependencies every app host handler is built
// from: the same engine, limiter, authenticator and token endpoint the
// main host serves, the public origin the manifest and the CSP name, and
// the live directory table the app's files are served from.
type appHostDeps struct {
	eng             *engine.Engine
	limiter         *planRateLimiter
	authenticator   *auth.Authenticator
	oauth           *oauthServer
	obs             *observability.Observer
	live            *liveApps
	publicOrigin    string
	queryReplyLimit int
	log             *slog.Logger
}

// appHostHandler serves one group app's host. It answers only:
//
//	GET  /omni-app.json    the app's sign-in descriptor
//	POST /oauth/token      the token endpoint, answering only for this app's client
//	POST /query            the GraphQL endpoint, mounted through MiddlewareOnly(the app origin)
//	/subscriptions         the WebSocket endpoint; the connection's authentication accepts only the app origin
//	/files/…               durable file downloads, as on the main host
//
// and the app's files from its live version directory, with the same
// behaviour webappHandler gives a directory and connect-src naming the
// app origin and the public origin. Every other path that is not one of
// the app's files answers 404 — /auth/, /oauth/authorize, /oauth/continue,
// /oauth/register, /oauth/grants, /apps/publish, /mcp, /plugin/,
// /plugins/, /schema/, /scim/, /v1/, /audit/, /accessrequests/, /metrics
// and /health/ are the main host's, and an app host has none of them. A
// file in the app that has the name of one of the fixed routes is never
// served in its place: the fixed routes are dispatched before the files.
func appHostHandler(route appRoute, d appHostDeps) http.Handler {
	// The live directory is consulted per request, so a publish takes
	// effect without a restart; the file handler is cached per directory.
	var fmu sync.Mutex
	var cachedDir string
	var cachedFiles http.Handler
	serveFiles := func(w http.ResponseWriter, r *http.Request) {
		dir := ""
		if d.live != nil {
			dir = d.live.GroupDir(route.groupID)
		}
		if dir == "" {
			http.NotFound(w, r)
			return
		}
		fmu.Lock()
		if cachedFiles == nil || cachedDir != dir {
			var storageOrigins func() []string
			if d.eng != nil {
				storageOrigins = d.eng.StorageOrigins
			}
			cachedFiles = webappHandler(dir, d.publicOrigin, storageOrigins)
			cachedDir = dir
		}
		files := cachedFiles
		fmu.Unlock()
		files.ServeHTTP(w, r)
	}

	// The API surface, with the same rate limiting as on the main host,
	// mounted through MiddlewareOnly(the app origin): an API key, an
	// audience-less session, a delegated token, an /mcp token or another
	// app's token each get 401.
	query := d.authenticator.MiddlewareOnly(route.origin)(
		rateLimit(d.limiter, idempotencyKey(
			d.obs.HTTPMiddleware("graphql", appQueryHandler(d.eng, route, d.queryReplyLimit)))))
	filesRoute := d.authenticator.MiddlewareOnly(route.origin)(
		rateLimit(d.limiter,
			d.obs.HTTPMiddleware("files-path", filesPathHandler(d.eng))))
	// The WebSocket endpoint cannot ride the HTTP auth middleware (it
	// wraps the ResponseWriter, breaking the upgrade), so the wrapper
	// authenticates a Bearer header at upgrade time — missing or invalid,
	// a 401 — and stamps the accepted audience on the upgrade request's
	// context: the engine authenticates the connection from its
	// connection_init payload through the connection's authentication
	// running with that context, which accepts only this app's audience.
	subs := appSubscriptionsHandler(route, d.authenticator, d.eng.WebSocketHandler())
	// An app host only exists where OAuth is mounted (a group app's origin
	// is built from the public origin), so the token endpoint is always
	// there in production; the nil guard keeps a misbuilt handler from
	// panicking the router.
	var token http.Handler
	if d.oauth != nil {
		token = appTokenGuard(route.clientID, d.obs.HTTPMiddleware("oauth-token",
			http.HandlerFunc(d.oauth.token)))
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/omni-app.json":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			writeAppManifest(w, route, d.publicOrigin)
		case r.URL.Path == "/oauth/token":
			if token == nil {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "POST only", http.StatusMethodNotAllowed)
				return
			}
			token.ServeHTTP(w, r)
		case r.URL.Path == "/query":
			query.ServeHTTP(w, r)
		case r.URL.Path == "/subscriptions":
			subs.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/files/"):
			filesRoute.ServeHTTP(w, r)
		default:
			serveFiles(w, r)
		}
	})
}

// writeAppManifest serves GET /omni-app.json, the app's sign-in
// descriptor: the app's OAuth client, the authorize endpoint (sign-in
// always happens on the main host — the public origin's), this app
// host's token endpoint, the resource the issued token carries (the app
// origin), and the group the app belongs to.
func writeAppManifest(w http.ResponseWriter, route appRoute, publicOrigin string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id":     route.clientID,
		"authorize_url": publicOrigin + "/oauth/authorize",
		"token_url":     route.origin + "/oauth/token",
		"resource":      route.origin,
		"group": map[string]any{
			"id":     route.groupID,
			"name":   route.name,
			"handle": route.handle,
		},
	})
}

// appQueryHandler serves POST /query on an app host: the same decode,
// reply limit and refusal shape the main host's /query gives, with the
// audit provenance an app host request carries — source "app" and a
// message naming the group's handle — stamped on the context before the
// engine runs, so every trail row the request writes says where it came
// from. The engine's own HTTP handler cannot be reused here: it stamps
// source "graphql" unconditionally.
func appQueryHandler(eng *engine.Engine, route appRoute, replyLimit int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, ok := engine.ReadQueryBody(w, r)
		if !ok {
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
			return
		}
		ctx := engine.WithAuditRequest(r.Context(), r.RemoteAddr, "app")
		ctx = engine.WithAuditMessage(ctx, "app host "+route.handle)
		result := eng.Execute(ctx, req.Query, req.Variables)
		w.Header().Set("Content-Type", "application/json")
		if replyLimit <= 0 {
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		var buf bytes.Buffer
		lw := &appReplyLimitWriter{buf: &buf, limit: replyLimit}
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
				"limit", replyLimit,
				"query", string(q),
			)
			body := fmt.Sprintf(`{"data":null,"errors":[{"message":"reply is larger than the %d byte limit: select fewer fields, add a filter, or read in pages with limit and offset","extensions":{"code":"%s","limit":%d}}]}`,
				replyLimit, engine.CodeReplyTooLarge, replyLimit)
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write(buf.Bytes())
	})
}

// appReplyLimitWriter buffers writes and refuses, without keeping
// anything more, the first write that would take the buffered total past
// limit — the same contract internal/engine's replyLimitWriter gives the
// main host's /query.
type appReplyLimitWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *appReplyLimitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		return 0, errAppReplyTooLarge
	}
	return w.buf.Write(p)
}

// errAppReplyTooLarge is the sentinel appReplyLimitWriter returns once a
// write would take the buffered total past its limit.
var errAppReplyTooLarge = errors.New("reply is larger than the byte limit")

// appSubscriptionsHandler serves /subscriptions on an app host: the same
// contract the app's /query and /files/ carry. A Bearer token whose
// audience is the app origin is authenticated at upgrade time — a missing
// or invalid credential is a 401, never an anonymous or unbound
// connection. The upgrade request's context stamps the app origin as the
// accepted audience, so the engine authenticates the connection from its
// connection_init payload through the connection's authentication
// (AuthenticateConnection), which with that context admits only this
// app's token: an init payload can never re-authenticate the connection
// with a weaker credential.
func appSubscriptionsHandler(route appRoute, a *auth.Authenticator, ws http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.WithAcceptedAudience(r.Context(), route.origin)
		const prefix = "Bearer "
		h := r.Header.Get("Authorization")
		if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
			http.Error(w, "auth: missing bearer token", http.StatusUnauthorized)
			return
		}
		u, err := a.AuthenticateConnection(ctx, strings.TrimSpace(h[len(prefix):]))
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ws.ServeHTTP(w, r.WithContext(auth.WithUser(ctx, u)))
	})
}

// appTokenBodyLimit is the most a token request body may be for the guard
// to buffer it: an OAuth form with PKCE parameters is a few hundred bytes,
// and a body past the cap is refused before it is read whole, so a client
// cannot make the app host buffer an unbounded request.
const appTokenBodyLimit = 64 << 10

// appTokenGuard answers the token endpoint for one app's client only: a
// request carrying any other client_id is refused before the endpoint
// sees it, so an app host never mints another client's tokens. The body
// is handed back untouched so the endpoint re-parses it as it would on
// the main host.
func appTokenGuard(clientID string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, appTokenBodyLimit+1))
		if err != nil {
			next.ServeHTTP(w, r) // the endpoint reports the read error itself
			return
		}
		_ = r.Body.Close()
		if len(raw) > appTokenBodyLimit {
			oauthError(w, http.StatusBadRequest, "invalid_request", "request body too large")
			return
		}
		restore := func() {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			r.ContentLength = int64(len(raw))
		}
		restore()
		if perr := r.ParseForm(); perr != nil {
			restore() // the parse consumed the body; the endpoint reports the error itself
			next.ServeHTTP(w, r)
			return
		}
		got := r.PostFormValue("client_id")
		restore() // the parse consumed the body; the endpoint parses it as on the main host
		if got != clientID {
			oauthError(w, http.StatusUnauthorized, "invalid_client",
				"this token endpoint answers only for the app that owns this host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

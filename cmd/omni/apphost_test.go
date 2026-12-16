package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/observability"
)

// The app host plane (plan 1035.2, step 4): host routing, the fixed route
// list, and the audience contract — an app's token is admitted only on its
// own host, and nowhere else.

const (
	appHostDomain = "apps.example.test"
	appHostPublic = "https://omni.example.test"
	appHostMCP    = appHostPublic + "/mcp"
)

// appHostRig builds one published group app's host handler with real
// auth: an issuer, an authenticator whose bound lookup resolves the app
// origin to its group's ltree path, a nil-db rate limiter (server
// defaults), and a minimal engine. Tokens are minted the way /oauth/token
// mints them (see oauthaudience_test.go).
type appHostRig struct {
	dir     string
	route   appRoute
	eng     *engine.Engine
	auth    *auth.Authenticator
	handler http.Handler

	appToken     string
	otherAppTok  string
	sessionTok   string
	delegatedTok string
	mcpTok       string
	apiKey       string
}

func newAppHostRig(t *testing.T) appHostRig {
	t.Helper()
	origin := appOrigin(appHostPublic, "accounting", appHostDomain)
	if origin != "https://accounting."+appHostDomain {
		t.Fatalf("app origin = %q", origin)
	}
	route := appRoute{
		groupID:  "g-accounting",
		handle:   "accounting",
		name:     "Accounting",
		clientID: "client-accounting",
		origin:   origin,
	}

	dir := t.TempDir()
	for name, body := range map[string]string{
		"index.html":    "<html>accounting app</html>",
		"widget.js":     "console.log(1);",
		"omni-app.json": `{"decoy":"this file must never answer the fixed route"}`,
		"query":         `{"decoy":"this file must never answer the fixed route"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	iss := auth.NewIssuer([]byte("test-secret"), time.Hour)
	mint := func(user auth.User, audience string) string {
		tok, err := iss.IssueFor(user, time.Hour, audience)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	human := func(id string) auth.User {
		return auth.User{ID: id, PermissionVersion: 3, Kind: "human"}
	}
	sessionTok, err := iss.Issue(human("u-alice"))
	if err != nil {
		t.Fatal(err)
	}
	r := appHostRig{
		dir:          dir,
		route:        route,
		appToken:     mint(human("u-app"), origin),
		otherAppTok:  mint(human("u-sales"), appOrigin(appHostPublic, "sales", appHostDomain)),
		sessionTok:   sessionTok,
		delegatedTok: mint(human("u-deleg"), auth.DelegatedAudience),
		mcpTok:       mint(human("u-mcp"), appHostMCP),
		apiKey:       "omni_test_key",
	}

	versions := func(context.Context, string) (int, error) { return 3, nil }
	apiKeys := func(_ context.Context, key string) (auth.User, error) {
		if key == r.apiKey {
			return human("u-key"), nil
		}
		return auth.User{}, errors.New("unknown api key")
	}
	r.auth = auth.NewAuthenticator(iss, versions, apiKeys)
	// The real bound lookup over a fake group row: the app origin
	// resolves to its group's ltree path, anything else is not ok.
	registry := newAppHosts(appHostDomain)
	registry.Set(route)
	r.auth.SetBoundLookup(appBoundLookup(registry, appBoundFakeDB{path: "system.accounting", handle: "accounting", found: true}))

	irSchema := ir.Schema{Tables: map[string]ir.TableDef{
		"Widgets": {
			Name:   "Widgets",
			Fields: []ir.FieldDef{{Name: "id", Type: ir.FieldType{Base: "uuid"}, PrimaryKey: true}},
		},
	}}
	eng, err := engine.New(engine.Config{IR: irSchema})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	eng.SetSubscriptionAuthenticator(r.auth.AuthenticateConnection)
	r.eng = eng

	live := &liveApps{}
	live.SetGroup(route.groupID, dir)
	r.handler = appHostHandler(route, appHostDeps{
		eng:             eng,
		limiter:         newRateLimiter(nil, time.Now, nil),
		authenticator:   r.auth,
		obs:             observability.New(io.Discard, slog.LevelInfo),
		live:            live,
		publicOrigin:    appHostPublic,
		queryReplyLimit: 1 << 20,
		log:             slog.Default(),
	})
	return r
}

func (r appHostRig) do(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.handler.ServeHTTP(w, req)
	return w
}

func bearer(path, body, token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// TestAppHostServesOnlyItsList: on the app host the app's files, "/" and
// the manifest answer 200; every main-host route answers 404; a file in
// the app that has the name of a fixed route is never served in its place.
func TestAppHostServesOnlyItsList(t *testing.T) {
	rig := newAppHostRig(t)

	for _, path := range []string{"/", "/widget.js"} {
		if w := rig.do(t, httptest.NewRequest(http.MethodGet, path, nil)); w.Code != http.StatusOK {
			t.Errorf("GET %s: %d, want 200: %s", path, w.Code, w.Body.String())
		}
	}
	if w := rig.do(t, httptest.NewRequest(http.MethodGet, "/", nil)); !strings.Contains(w.Body.String(), "accounting app") {
		t.Errorf("GET / body = %q, want the app's index.html", w.Body.String())
	}

	// The manifest: the documented keys, the authorize endpoint on the
	// public origin, the token endpoint and resource on the app host.
	w := rig.do(t, httptest.NewRequest(http.MethodGet, "/omni-app.json", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /omni-app.json: %d, want 200: %s", w.Code, w.Body.String())
	}
	var manifest struct {
		ClientID     string `json:"client_id"`
		AuthorizeURL string `json:"authorize_url"`
		TokenURL     string `json:"token_url"`
		Resource     string `json:"resource"`
		Group        struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Handle string `json:"handle"`
		} `json:"group"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("manifest decode: %v: %s", err, w.Body.String())
	}
	if manifest.ClientID != rig.route.clientID {
		t.Errorf("client_id = %q, want %q", manifest.ClientID, rig.route.clientID)
	}
	if manifest.AuthorizeURL != appHostPublic+"/oauth/authorize" {
		t.Errorf("authorize_url = %q", manifest.AuthorizeURL)
	}
	if manifest.TokenURL != rig.route.origin+"/oauth/token" {
		t.Errorf("token_url = %q", manifest.TokenURL)
	}
	if manifest.Resource != rig.route.origin {
		t.Errorf("resource = %q, want the app origin", manifest.Resource)
	}
	if manifest.Group.ID != rig.route.groupID || manifest.Group.Name != rig.route.name || manifest.Group.Handle != rig.route.handle {
		t.Errorf("group = %+v, want the accounting identity", manifest.Group)
	}
	if strings.Contains(w.Body.String(), "decoy") {
		t.Errorf("manifest served the app's decoy file: %s", w.Body.String())
	}

	// Every main-host route is absent from the app host.
	for _, path := range []string{
		"/auth/google/login", "/auth/email/start", "/auth/keys",
		"/oauth/authorize", "/oauth/continue", "/oauth/register", "/oauth/grants",
		"/apps/publish", "/mcp", "/plugin/x", "/plugins/enable",
		"/schema/dsl", "/scim/v2/Users", "/v1/models", "/audit/export",
		"/metrics", "/health/backup",
	} {
		if w := rig.do(t, httptest.NewRequest(http.MethodGet, path, nil)); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404: %s", path, w.Code, w.Body.String())
		}
	}

	// A file named like a fixed route never answers in its place: /query
	// is the API (401 without a token, not the file's contents).
	if w := rig.do(t, bearer("/query", `{"query":"{__typename}"}`, "")); w.Code != http.StatusUnauthorized {
		t.Errorf("POST /query without a token: %d, want 401: %s", w.Code, w.Body.String())
	}
	if w := rig.do(t, httptest.NewRequest(http.MethodPost, "/apps/publish", strings.NewReader("{}"))); w.Code != http.StatusNotFound {
		t.Errorf("POST /apps/publish: %d, want 404", w.Code)
	}
}

// TestAppHostAcceptsOnlyItsToken: on /query, /files/ and the websocket,
// the app's own token is admitted; an API key, an audience-less session,
// a delegated token, an /mcp token and another app's token each get 401.
func TestAppHostAcceptsOnlyItsToken(t *testing.T) {
	rig := newAppHostRig(t)
	query := `{"query":"{__typename}"}`

	if w := rig.do(t, bearer("/query", query, rig.appToken)); w.Code != http.StatusOK {
		t.Errorf("app token on /query: %d, want 200: %s", w.Code, w.Body.String())
	}
	for name, tok := range map[string]string{
		"api key":    rig.apiKey,
		"session":    rig.sessionTok,
		"delegated":  rig.delegatedTok,
		"/mcp token": rig.mcpTok,
		"other app":  rig.otherAppTok,
		"garbage":    "not-a-token",
	} {
		if w := rig.do(t, bearer("/query", query, tok)); w.Code != http.StatusUnauthorized {
			t.Errorf("%s on /query: %d, want 401", name, w.Code)
		}
	}

	// /files/ rides the same middleware: the app's token passes auth
	// (the download itself fails against the minimal engine — anything
	// but 401), every other credential is refused before it.
	if w := rig.do(t, func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/files/accounting/widget.png", nil)
		req.Header.Set("Authorization", "Bearer "+rig.appToken)
		return req
	}()); w.Code == http.StatusUnauthorized {
		t.Errorf("app token on /files/: 401, want auth admitted")
	}
	if w := rig.do(t, bearer("/files/accounting/widget.png", "", rig.mcpTok)); w.Code != http.StatusUnauthorized {
		t.Errorf("/mcp token on /files/: %d, want 401", w.Code)
	}

	// The websocket: the upgrade carries the same contract as /query and
	// /files/ — a Bearer token whose audience is the app origin. A missing
	// or bad credential is a 401 at upgrade time, never an anonymous or
	// unbound connection, and the app's own token upgrades; the token in
	// connection_init is authenticated by the connection's authentication
	// with the app origin as accepted audience, so it can never re-
	// authenticate the connection with a weaker credential.
	srv := httptest.NewServer(rig.handler)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/subscriptions"
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}

	if _, resp, err := dialer.Dial(wsURL, nil); err == nil {
		t.Errorf("header-less websocket upgrade: succeeded, want 401")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("header-less websocket upgrade: err = %v, resp = %v, want a 401 refusal", err, resp)
	}

	for name, tok := range map[string]string{
		"api key":    rig.apiKey,
		"session":    rig.sessionTok,
		"delegated":  rig.delegatedTok,
		"/mcp token": rig.mcpTok,
		"other app":  rig.otherAppTok,
	} {
		header := http.Header{}
		header.Set("Authorization", "Bearer "+tok)
		conn, resp, err := dialer.Dial(wsURL, header)
		if err == nil {
			conn.Close()
			t.Errorf("%s on websocket: upgrade succeeded, want 401", name)
			continue
		}
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s on websocket: err = %v, resp = %v, want a 401 upgrade refusal", name, err, resp)
		}
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+rig.appToken)
	conn, _, err := dialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("app token websocket upgrade: %v", err)
	}
	defer conn.Close()
	init, err := json.Marshal(map[string]any{
		"type":    "connection_init",
		"payload": map[string]string{"Authorization": "Bearer " + rig.appToken},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, init); err != nil {
		t.Fatal(err)
	}
	// The protocol answers connection_init with connection_ack: the
	// connection is alive and the init was accepted. The audience
	// contract itself — the connection's authentication admitting only
	// this app's token — is the authenticator running with the app
	// origin as accepted audience, checked below.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("websocket init reply: %v", err)
	}
	var frame struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(msg, &frame); err != nil || frame.Type != "connection_ack" {
		t.Errorf("websocket init reply = %s, want connection_ack", msg)
	}

	// The connection's authentication — the function the engine runs on
	// connection_init with the upgrade request's context — accepts only
	// this app's audience: the app's token resolves to the app's group,
	// and an API key, an audience-less session, a delegated token, an
	// /mcp token and another app's token are each refused, so a token in
	// the init payload can never re-authenticate the connection with a
	// weaker credential than the header carried.
	wsHandler, ok := rig.eng.WebSocketHandler().(*engine.WebSocketHandler)
	if !ok {
		t.Fatalf("engine WebSocketHandler = %T, want *engine.WebSocketHandler", rig.eng.WebSocketHandler())
	}
	if wsHandler.Authenticate == nil {
		t.Fatal("the engine's connection authentication is not wired")
	}
	ctx := auth.WithAcceptedAudience(context.Background(), rig.route.origin)
	u, err := wsHandler.Authenticate(ctx, rig.appToken)
	if err != nil {
		t.Errorf("app token connection authentication: %v", err)
	} else if u.Audience != rig.route.origin || u.GroupBound != "system.accounting" {
		t.Errorf("app token user = %+v, want the app origin bound to its group", u)
	}
	for name, tok := range map[string]string{
		"api key":    rig.apiKey,
		"session":    rig.sessionTok,
		"delegated":  rig.delegatedTok,
		"/mcp token": rig.mcpTok,
		"other app":  rig.otherAppTok,
	} {
		if u, err := wsHandler.Authenticate(ctx, tok); err == nil {
			t.Errorf("%s authenticated by the connection's authentication, want refusal: %+v", name, u)
		}
	}

	// Without an accepted audience — the main host's /subscriptions — the
	// connection's authentication is the plain one: an audience-less
	// session is admitted there, unchanged.
	if _, err := wsHandler.Authenticate(context.Background(), rig.sessionTok); err != nil {
		t.Errorf("main host session over the connection's authentication: %v", err)
	}
}

// TestAppTokenRefusedElsewhere: the app's token is refused everywhere
// the app host is not — the main host's mounts, the main host's
// websocket authentication, and another group's app host.
func TestAppTokenRefusedElsewhere(t *testing.T) {
	rig := newAppHostRig(t)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	// The main host's mounts: /query and the delegated audience, /mcp,
	// and the plain Middleware mounts (/auth/keys, /schema/dsl,
	// /plugin/x). The app token carries the app origin, which none of
	// them accepts.
	mounts := map[string]func(http.Handler) http.Handler{
		"/query":     rig.auth.MiddlewareFor(auth.DelegatedAudience),
		"/mcp":       rig.auth.MiddlewareFor(appHostMCP),
		"/auth/keys": rig.auth.Middleware,
	}
	for path, mw := range mounts {
		w := httptest.NewRecorder()
		mw(ok).ServeHTTP(w, bearer(path, "", rig.appToken))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("app token on main host %s: %d, want 401", path, w.Code)
		}
	}

	// The main host's websocket authenticates from connection_init with
	// no accepted audience: the app token fails that authentication, so
	// the connection stays anonymous (the main host's refusal shape).
	if _, err := rig.auth.Authenticate(context.Background(), rig.appToken); err == nil {
		t.Errorf("app token authenticated on the main host, want refusal")
	}

	// Another group's app host: the sales host's /query and its
	// websocket refuse the accounting app's token.
	salesOrigin := appOrigin(appHostPublic, "sales", appHostDomain)
	salesRoute := appRoute{groupID: "g-sales", handle: "sales", name: "Sales", clientID: "client-sales", origin: salesOrigin}
	sales := appHostHandler(salesRoute, appHostDeps{
		eng:             rig.eng,
		limiter:         newRateLimiter(nil, time.Now, nil),
		authenticator:   rig.auth,
		obs:             observability.New(io.Discard, slog.LevelInfo),
		live:            &liveApps{},
		publicOrigin:    appHostPublic,
		queryReplyLimit: 1 << 20,
		log:             slog.Default(),
	})
	w := httptest.NewRecorder()
	sales.ServeHTTP(w, bearer("/query", `{"query":"{__typename}"}`, rig.appToken))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("app token on the sales app host /query: %d, want 401", w.Code)
	}
}

// TestAppHostRouting: the router looks at the request's host first — the
// app host is served by that app's handler, every other host, the main
// host included, by the main mux. The handler is cached per host and
// rebuilt when the route changes. With the domain empty nothing is ever
// registered and every request goes to the mux.
func TestAppHostRouting(t *testing.T) {
	registry := newAppHosts(appHostDomain)
	if got := registry.Host("Accounting"); got != "accounting."+appHostDomain {
		t.Errorf("Host = %q", got)
	}
	registry.Set(appRoute{groupID: "g1", handle: "accounting", name: "Accounting", clientID: "c1", origin: "https://accounting." + appHostDomain})
	if _, ok := registry.Lookup("ACCOUNTING." + appHostDomain + ":8443"); !ok {
		t.Errorf("lookup of the app host with port and case failed")
	}
	if _, ok := registry.Lookup("omni." + appHostDomain); ok {
		t.Errorf("unregistered host routed to an app")
	}

	built := 0
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	router := &appHostRouter{
		hosts: registry,
		mux:   mux,
		build: func(appRoute) http.Handler {
			built++
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-App-Host", "yes")
				w.WriteHeader(http.StatusOK)
			})
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Host = "accounting." + appHostDomain
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Header().Get("X-App-Host") != "yes" {
		t.Errorf("app host request went to the mux, status %d", w.Code)
	}
	req.Host = "omni.example.test"
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Header().Get("X-App-Host") != "" {
		t.Errorf("main host request went to an app handler")
	}

	// A republish changes the route: the next request rebuilds.
	registry.Set(appRoute{groupID: "g1", handle: "accounting", name: "Accounting v2", clientID: "c1", origin: "https://accounting." + appHostDomain})
	req.Host = "accounting." + appHostDomain
	router.ServeHTTP(httptest.NewRecorder(), req)
	if built != 2 {
		t.Errorf("builds = %d, want 2 (cache rebuilt on route change)", built)
	}

	// Domain empty: group apps are off — no host is ever an app host.
	off := newAppHosts("")
	off.Set(appRoute{handle: "accounting", origin: "https://accounting." + appHostDomain})
	if got := off.Host("accounting"); got != "" {
		t.Errorf("Host with the domain off = %q, want empty", got)
	}
	if _, ok := off.Lookup("accounting." + appHostDomain); ok {
		t.Errorf("domain off routed a host to an app")
	}
	offRouter := &appHostRouter{hosts: off, mux: mux, build: func(appRoute) http.Handler {
		t.Error("built an app host handler with the domain off")
		return mux
	}}
	req.Host = "accounting." + appHostDomain
	offRouter.ServeHTTP(httptest.NewRecorder(), req)
}

// TestAppTokenGuard: the app host's /oauth/token answers only for its
// own client; the body is handed back untouched so the endpoint parses
// it as on the main host.
func TestAppTokenGuard(t *testing.T) {
	var gotBody string
	var gotClient string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_ = r.ParseForm()
		gotClient = r.PostFormValue("client_id")
		w.WriteHeader(http.StatusOK)
	})
	guard := appTokenGuard("client-accounting", next)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		guard.ServeHTTP(w, req)
		return w
	}

	if w := post("client_id=client-sales&grant_type=authorization_code"); w.Code != http.StatusUnauthorized {
		t.Errorf("other client: %d, want 401", w.Code)
	} else if !strings.Contains(w.Body.String(), "invalid_client") {
		t.Errorf("other client body = %s, want invalid_client", w.Body.String())
	}
	w := post("client_id=client-accounting&grant_type=authorization_code&code=abc")
	if w.Code != http.StatusOK {
		t.Errorf("own client: %d, want 200", w.Code)
	}
	if gotClient != "client-accounting" || gotBody != "client_id=client-accounting&grant_type=authorization_code&code=abc" {
		t.Errorf("body not handed back untouched: client %q body %q", gotClient, gotBody)
	}

	// A body past the cap is refused before it is read whole; a body at
	// the cap still passes.
	const prefix = "client_id=client-accounting&grant_type=authorization_code&code="
	gotBody = ""
	if w := post(prefix + strings.Repeat("c", appTokenBodyLimit)); w.Code != http.StatusBadRequest {
		t.Errorf("oversized body: %d, want 400", w.Code)
	} else if !strings.Contains(w.Body.String(), "invalid_request") {
		t.Errorf("oversized body: %s, want invalid_request", w.Body.String())
	}
	if gotBody != "" {
		t.Errorf("oversized body reached the endpoint (%d bytes read)", len(gotBody))
	}
	atCap := prefix + strings.Repeat("c", appTokenBodyLimit-len(prefix))
	if w := post(atCap); w.Code != http.StatusOK {
		t.Errorf("body at the cap: %d, want 200", w.Code)
	} else if len(gotBody) != appTokenBodyLimit {
		t.Errorf("body at the cap read %d bytes, want %d", len(gotBody), appTokenBodyLimit)
	}
}

// appBoundFakeDB is the fake group row the bound-lookup tests answer
// with: one row per lookup, its path and handle.
type appBoundFakeDB struct {
	path, handle string
	found        bool
}

func (d appBoundFakeDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	if !d.found {
		return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
	}
	path, handle := d.path, d.handle
	return fakeRow{scan: func(dest ...any) error {
		*dest[0].(*string) = path
		*dest[1].(*string) = handle
		return nil
	}}
}

// TestAppBoundLookup: an audience that is the app origin of a published
// group app resolves to that app's group's ltree path; anything else is
// not ok; a route whose group was deleted or lost its handle answers an
// error, so its tokens stop working.
func TestAppBoundLookup(t *testing.T) {
	origin := appOrigin(appHostPublic, "accounting", appHostDomain)
	registry := newAppHosts(appHostDomain)
	registry.Set(appRoute{groupID: "g-accounting", handle: "accounting", name: "Accounting", clientID: "c", origin: origin})
	lookup := appBoundLookup(registry, appBoundFakeDB{path: "system.accounting", handle: "accounting", found: true})

	path, ok, err := lookup(context.Background(), origin)
	if err != nil || !ok || path != "system.accounting" {
		t.Errorf("app origin: path %q ok %v err %v, want system.accounting, true, nil", path, ok, err)
	}
	for _, audience := range []string{"", auth.DelegatedAudience, appHostMCP, "https://sales." + appHostDomain} {
		path, ok, err := lookup(context.Background(), audience)
		if err != nil || ok || path != "" {
			t.Errorf("audience %q: path %q ok %v err %v, want empty, false, nil", audience, path, ok, err)
		}
	}

	// The group was deleted: an error, so the app's tokens stop working.
	deleted := appBoundLookup(registry, appBoundFakeDB{})
	if _, ok, err := deleted(context.Background(), origin); err == nil || ok {
		t.Errorf("deleted group: ok %v err %v, want an error", ok, err)
	}
	// The group lost its handle (or took another): an error as well.
	renamed := appBoundLookup(registry, appBoundFakeDB{path: "system.accounting", handle: "finance", found: true})
	if _, ok, err := renamed(context.Background(), origin); err == nil || ok {
		t.Errorf("renamed group: ok %v err %v, want an error", ok, err)
	}
	// A lookup failure is an error, not a quiet pass.
	broken := appBoundLookup(registry, errorDB{})
	if _, ok, err := broken(context.Background(), origin); err == nil || ok {
		t.Errorf("lookup failure: ok %v err %v, want an error", ok, err)
	}
}

type errorDB struct{}

func (errorDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return fakeRow{scan: func(...any) error { return errors.New("connection lost") }}
}

// auditTrailDB captures the trail rows the engine's recorder issues — the
// recorder-DB style internal/engine's own audit tests use. Inserts resolve
// with a fixed row id; Exec (the pg_notify publish) is recorded too.
type auditTrailDB struct {
	stmts []string
	args  [][]any
}

func (f *auditTrailDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.stmts = append(f.stmts, sql)
	f.args = append(f.args, args)
	return pgconn.CommandTag{}, nil
}

func (f *auditTrailDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.stmts = append(f.stmts, sql)
	f.args = append(f.args, args)
	return fakeRow{scan: func(dest ...any) error {
		*(dest[0].(*string)) = "audit-row"
		return nil
	}}
}

// appAuditDDL is the scratch database's schema for TestAppAuditSource: the
// one scoped table the mutation writes.
var appAuditDDL = []string{
	`CREATE TABLE widgets(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text, group_id uuid)`,
}

// TestAppAuditSource: a write made with an app token on the app host
// leaves an audit row whose source is "app" and whose message names the
// group's handle. The engine runs over a scratch database; the trail
// recorder writes into the fake above, so the row's columns are read
// straight off the INSERT's arguments.
func TestAppAuditSource(t *testing.T) {
	pool := sharedScratchDB(t, "omni_appaudit_test", appAuditDDL)

	fields := []ir.FieldDef{
		{Name: "id", Type: ir.FieldType{Base: "uuid"}, PrimaryKey: true},
		{Name: "name", Type: ir.FieldType{Base: "text"}},
		{Name: "group_id", Type: ir.FieldType{Base: "uuid"}, Nullable: true},
	}
	byName := make(map[string]*ir.FieldDef, len(fields))
	for i := range fields {
		byName[fields[i].Name] = &fields[i]
	}
	// The one table an app may write: scoped, so its create is a
	// bound-safe root field.
	irSchema := ir.Schema{Tables: map[string]ir.TableDef{
		"Widgets": {Name: "Widgets", Fields: fields, FieldsByName: byName, Directives: ir.TableDirectives{Scoped: true}},
	}}
	trail := &auditTrailDB{}
	eng, err := engine.New(engine.Config{IR: irSchema, Pool: pool, Audit: &engine.AuditConfig{DB: trail, Log: slog.Default()}})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	route := appRoute{
		groupID:  "g-accounting",
		handle:   "accounting",
		name:     "Accounting",
		clientID: "client-accounting",
		origin:   appOrigin(appHostPublic, "accounting", appHostDomain),
	}
	iss := auth.NewIssuer([]byte("test-secret"), time.Hour)
	appToken, err := iss.IssueFor(auth.User{ID: "u-app", PermissionVersion: 3, Kind: "human"}, time.Hour, route.origin)
	if err != nil {
		t.Fatal(err)
	}
	versions := func(context.Context, string) (int, error) { return 3, nil }
	authn := auth.NewAuthenticator(iss, versions, nil)
	registry := newAppHosts(appHostDomain)
	registry.Set(route)
	authn.SetBoundLookup(appBoundLookup(registry, appBoundFakeDB{path: "system.accounting", handle: "accounting", found: true}))

	live := &liveApps{}
	live.SetGroup(route.groupID, t.TempDir())
	handler := appHostHandler(route, appHostDeps{
		eng:             eng,
		limiter:         newRateLimiter(nil, time.Now, nil),
		authenticator:   authn,
		obs:             observability.New(io.Discard, slog.LevelInfo),
		live:            live,
		publicOrigin:    appHostPublic,
		queryReplyLimit: 1 << 20,
		log:             slog.Default(),
	})

	body := `{"query":"mutation { createWidgets(input: {name: \"app write\", groupId: \"11111111-1111-1111-1111-111111111111\"}) { id name } }"}`
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, bearer("/query", body, appToken))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /query: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"errors"`) {
		t.Fatalf("mutation failed: %s", w.Body.String())
	}

	var row []any
	for i, s := range trail.stmts {
		if strings.Contains(s, "INSERT INTO auditevents") {
			row = trail.args[i]
			break
		}
	}
	if row == nil {
		t.Fatalf("no trail row written; statements: %v", trail.stmts)
	}
	// auditInsertSQL's columns in order: actor_id, actor_kind, actor_name,
	// action, resource_type, resource_id, group_id, before, after, result,
	// message, source, request_ip, via_id.
	if got := row[9]; got != "ok" {
		t.Errorf("result = %v, want ok", got)
	}
	if got, _ := row[10].(string); !strings.Contains(got, "accounting") {
		t.Errorf("message = %v, want it to name the group's handle", row[10])
	}
	if got, _ := row[11].(string); got != "app" {
		t.Errorf("source = %v, want app", row[11])
	}
}

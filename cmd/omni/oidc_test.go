package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

func newTestOIDC(t *testing.T) *oidcHandler {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return &oidcHandler{cookieKey: key}
}

func TestSealStateRoundTrip(t *testing.T) {
	t.Parallel()
	h := newTestOIDC(t)
	in := oauthState{State: "abc", Verifier: "v-123", Redirect: "http://127.0.0.1:9000/cb", TokenType: "apikey"}
	out, ok := h.openState(h.sealState(in))
	if !ok {
		t.Fatal("openState rejected a freshly sealed cookie")
	}
	if out != in {
		t.Fatalf("round trip mismatch: got %+v want %+v", out, in)
	}
	// The callback must honor the credential type from the sealed cookie, not a
	// callback query arg — so it has to survive the round trip.
	if out.TokenType != "apikey" {
		t.Errorf("TokenType not preserved: got %q", out.TokenType)
	}
}

func TestOpenStateRejectsTampering(t *testing.T) {
	t.Parallel()
	h := newTestOIDC(t)
	sealed := h.sealState(oauthState{State: "abc", Verifier: "v", Redirect: "/x"})

	// Flip the first byte of the base64 payload portion.
	tampered := []byte(sealed)
	tampered[0] ^= 0x01
	if _, ok := h.openState(string(tampered)); ok {
		t.Error("openState accepted a tampered payload")
	}

	// A cookie sealed with a different key must not verify.
	other := newTestOIDC(t)
	if _, ok := h.openState(other.sealState(oauthState{State: "abc"})); ok {
		t.Error("openState accepted a cookie sealed with a foreign key")
	}

	// Garbage shapes.
	for _, bad := range []string{"", "noseparator", ".", "a.b"} {
		if _, ok := h.openState(bad); ok {
			t.Errorf("openState accepted malformed cookie %q", bad)
		}
	}
}

func TestRedirectAllowed(t *testing.T) {
	t.Parallel()
	h := &oidcHandler{allowRedirect: []string{"https://app.example.com/"}}
	cases := []struct {
		redirect string
		want     bool
	}{
		{"http://127.0.0.1:9000/cb", true},     // loopback always ok
		{"http://localhost:9000/cb", true},     // loopback always ok
		{"http://[::1]:9000/cb", true},         // ipv6 loopback
		{"https://app.example.com/done", true}, // matches configured prefix
		{"https://evil.example.com/", false},   // not in allowlist
		{"https://app.example.com.evil.com/", false},
		{"", false},
		{"://bad", false},
	}
	for _, c := range cases {
		if got := h.redirectAllowed(c.redirect); got != c.want {
			t.Errorf("redirectAllowed(%q) = %v, want %v", c.redirect, got, c.want)
		}
	}
}

func TestResolveSignup(t *testing.T) {
	t.Parallel()
	allow := func(path, group, role string) signupRule {
		return signupRule{effect: "allow", path: path, group: group, role: role}
	}
	deny := func(path string) signupRule { return signupRule{effect: "deny", path: path} }

	tests := []struct {
		name       string
		rules      []signupRule
		wantOK     bool
		wantGroups []string // groups of the returned placements ("" = global, no membership)
	}{
		{"no rules → blocked", nil, false, nil},
		{"global allow", []signupRule{allow("", "", "")}, true, []string{""}},
		{"global deny only", []signupRule{deny("")}, false, nil},
		{"global deny beats global allow", []signupRule{allow("", "", ""), deny("")}, false, nil},
		{"deny at same group vetoes its allow", []signupRule{allow("co", "gco", "r"), deny("co")}, false, nil},
		// Company deny over a department allow: the dept allow sits in the denied
		// subtree, so it's vetoed — deny wins.
		{"company deny over department allow", []signupRule{deny("co"), allow("co.eng", "geng", "r")}, false, nil},
		// Department deny under a company allow: the company allow is above the
		// deny, so it survives (admits into the company group); the dept's stricter
		// deny only blocks allows within its own subtree.
		{"department deny under company allow", []signupRule{allow("co", "gco", "r"), deny("co.eng")}, true, []string{"gco"}},
		{"multiple surviving allows → multiple placements", []signupRule{allow("co", "gco", "r1"), allow("co.sales", "gsales", "r2")}, true, []string{"gco", "gsales"}},
		{"specific deny does not veto a global allow", []signupRule{allow("", "", ""), deny("co")}, true, []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			placements, ok := resolveSignup(tt.rules)
			if ok != tt.wantOK {
				t.Fatalf("allowed = %v, want %v", ok, tt.wantOK)
			}
			var groups []string
			for _, p := range placements {
				groups = append(groups, p.group)
			}
			sort.Strings(groups)
			want := append([]string(nil), tt.wantGroups...)
			sort.Strings(want)
			if !slices.Equal(groups, want) {
				t.Errorf("placement groups = %v, want %v", groups, want)
			}
		})
	}
}

// TestResolveSignupAddressDenyWins: deny still beats allow in every
// combination of address and domain rules. The rule sets below are what
// fetchSignupRules returns for the candidate named in each case — the
// fetch filters by domain, exact address or "*", and resolveSignup
// applies deny-overrides without regard to which shape admitted a row.
func TestResolveSignupAddressDenyWins(t *testing.T) {
	t.Parallel()
	allowDomain := signupRule{effect: "allow", path: "system", group: "g", role: "r"}
	allowAddress := signupRule{effect: "allow", path: "system", group: "g", role: "r"}
	denyAddress := signupRule{effect: "deny", path: "system"}
	denyDomain := signupRule{effect: "deny", path: "system"}

	if _, ok := resolveSignup([]signupRule{allowAddress}); !ok {
		t.Error("an address allow alone must admit")
	}
	if _, ok := resolveSignup([]signupRule{allowDomain, allowAddress}); !ok {
		t.Error("a domain allow plus an address allow must admit")
	}
	// A deny on the address beats an allow on its domain.
	if _, ok := resolveSignup([]signupRule{allowDomain, denyAddress}); ok {
		t.Error("an address deny must beat a domain allow")
	}
	// A deny on the domain beats an allow on the address.
	if _, ok := resolveSignup([]signupRule{allowAddress, denyDomain}); ok {
		t.Error("a domain deny must beat an address allow")
	}
}

// TestFetchSignupRulesExactAddress: the domain column holds domains, exact
// addresses and "*"; the fetch returns the rows matching the candidate's
// domain, its exact address, or the wildcard — and no other address's rows.
func TestFetchSignupRulesExactAddress(t *testing.T) {
	// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
	pool := fallbackTestPool(t)
	ctx := context.Background()
	for _, r := range []struct{ effect, domain string }{
		{"allow", "example.com"},
		{"allow", "alice@example.com"},
		{"deny", "mallory@example.com"},
		{"allow", "*"},
		{"allow", "other.com"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO signuprules(effect, domain) VALUES ($1, $2)`, r.effect, r.domain); err != nil {
			t.Fatalf("insert %v: %v", r, err)
		}
	}
	h := &oidcHandler{pool: pool, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	got, err := h.fetchSignupRules(ctx, "example.com", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// The rows carry no domain field back, so count by effect: two allows
	// (domain + address) plus the wildcard allow, no deny.
	allows, denies := 0, 0
	for _, r := range got {
		if r.effect == "allow" {
			allows++
		} else {
			denies++
		}
	}
	if allows != 3 || denies != 0 {
		t.Errorf("alice fetch = %d allows %d denies, want 3 allows 0 denies", allows, denies)
	}

	got, err = h.fetchSignupRules(ctx, "example.com", "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	allows, denies = 0, 0
	for _, r := range got {
		if r.effect == "allow" {
			allows++
		} else {
			denies++
		}
	}
	if allows != 2 || denies != 0 {
		t.Errorf("bob fetch = %d allows %d denies, want 2 allows 0 denies (his address holds no rule)", allows, denies)
	}
}

// TestFindOrLinkExactAddressRule: an exact-address allow admits that address
// and no other address at the same domain; a deny on the address beats an
// allow on its domain, and a deny on the domain beats an allow on the address.
func TestFindOrLinkExactAddressRule(t *testing.T) {
	// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
	insert := func(t *testing.T, pool *pgxpool.Pool, effect, domain string) {
		t.Helper()
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO signuprules(effect, domain) VALUES ($1, $2)`, effect, domain); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, pool *pgxpool.Pool, email string) error {
		t.Helper()
		h := &oidcHandler{pool: pool, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		_, err := h.findOrLink(context.Background(), "google", auth.Identity{
			Subject: "sub-" + email, Email: email, EmailVerified: true,
		})
		return err
	}

	t.Run("address allow admits only that address", func(t *testing.T) {
		// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
		pool := fallbackTestPool(t)
		insert(t, pool, "allow", "alice@example.com")
		if err := link(t, pool, "alice@example.com"); err != nil {
			t.Errorf("alice: err = %v, want admission", err)
		}
		if err := link(t, pool, "bob@example.com"); !errors.Is(err, errSSONotAllowed) {
			t.Errorf("bob: err = %v, want errSSONotAllowed", err)
		}
	})

	t.Run("address deny beats domain allow", func(t *testing.T) {
		// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
		pool := fallbackTestPool(t)
		insert(t, pool, "allow", "example.com")
		insert(t, pool, "deny", "bob@example.com")
		if err := link(t, pool, "alice@example.com"); err != nil {
			t.Errorf("alice: err = %v, want admission", err)
		}
		if err := link(t, pool, "bob@example.com"); !errors.Is(err, errSSONotAllowed) {
			t.Errorf("bob: err = %v, want errSSONotAllowed", err)
		}
	})

	t.Run("domain deny beats address allow", func(t *testing.T) {
		// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
		pool := fallbackTestPool(t)
		insert(t, pool, "allow", "alice@example.com")
		insert(t, pool, "deny", "example.com")
		if err := link(t, pool, "alice@example.com"); !errors.Is(err, errSSONotAllowed) {
			t.Errorf("alice: err = %v, want errSSONotAllowed", err)
		}
	})
}

func TestAppendToken(t *testing.T) {
	t.Parallel()
	if got := appendToken("https://omni.example", "http://127.0.0.1:9000/cb", "tok en/+"); got != "http://127.0.0.1:9000/cb?token=tok+en%2F%2B" {
		t.Errorf("appendToken (no query) = %q", got)
	}
	if got := appendToken("https://omni.example", "http://127.0.0.1:9000/cb?x=1", "t"); got != "http://127.0.0.1:9000/cb?x=1&token=t" {
		t.Errorf("appendToken (existing query) = %q", got)
	}
	// Non-loopback (browser) targets get the token in the URL fragment so it
	// stays out of access logs and Referer headers.
	if got := appendToken("https://omni.example", "https://app.codega.io/", "tok en/+"); got != "https://app.codega.io/#token=tok+en%2F%2B" {
		t.Errorf("appendToken (browser → fragment) = %q", got)
	}
	// A page of the server itself is a browser target on loopback too.
	if got := appendToken("http://127.0.0.1:8080", "http://127.0.0.1:8080/", "t"); got != "http://127.0.0.1:8080/#token=t" {
		t.Errorf("appendToken (own page on loopback) = %q", got)
	}
	if got := appendToken("http://127.0.0.1:8080", "http://127.0.0.1:9000/cb", "t"); got != "http://127.0.0.1:9000/cb?token=t" {
		t.Errorf("appendToken (native app beside a loopback server) = %q", got)
	}
}

func TestEmailEndpoints503WithoutPlugin(t *testing.T) {
	t.Parallel()
	h := newTestOIDC(t) // dispatch == nil: plugin absent
	cases := map[string]func(http.ResponseWriter, *http.Request){
		"/auth/email/start":    h.emailStart,
		"/auth/email/complete": h.emailComplete,
	}
	for path, fn := range cases {
		req := httptest.NewRequest(http.MethodPost, path,
			strings.NewReader(`{"email":"a@example.com","code":"123456"}`))
		rec := httptest.NewRecorder()
		fn(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without plugin = %d, want 503", path, rec.Code)
		}
	}
}

func TestEmailEndpointsRejectMalformed(t *testing.T) {
	t.Parallel()
	h := newTestOIDC(t)
	req := httptest.NewRequest(http.MethodPost, "/auth/email/start",
		strings.NewReader(`not json`))
	rec := httptest.NewRecorder()
	h.emailStart(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed body = %d, want 400", rec.Code)
	}
}

// fakeAuthConn answers thin-router dispatches per handler for tests: the
// handlers it serves are registered on the router; every other dispatch
// gets UNSUPPORTED, like a plugin with no driver for the name.
type fakeAuthConn struct {
	t        *testing.T
	router   *engine.PluginRouter
	mu       sync.Mutex
	calls    []string
	describe string // JSON result for auth.describe
	beginURL string // consent URL answered for auth.oidc.begin
	complete string // JSON result for auth.oidc.complete
}

func (c *fakeAuthConn) PluginID() string { return "auth-test-conn" }
func (c *fakeAuthConn) Identity() string { return "auth-plugin" }
func (c *fakeAuthConn) Close(string)     {}

func (c *fakeAuthConn) Send(f engine.PluginFrame) error {
	var req engine.RPCRequestPayload
	if err := json.Unmarshal(f.Payload, &req); err != nil {
		c.t.Errorf("decode rpc request: %v", err)
		return err
	}
	c.mu.Lock()
	c.calls = append(c.calls, req.Handler)
	c.mu.Unlock()
	var resp engine.PluginFrame
	respond := func(result string) {
		raw, _ := json.Marshal(engine.RPCResponsePayload{Result: json.RawMessage(result)})
		resp = engine.PluginFrame{Type: engine.FrameRPCResponse, Payload: raw}
	}
	refuse := func(code, msg string) {
		raw, _ := json.Marshal(engine.RPCErrorPayload{Code: code, Message: msg})
		resp = engine.PluginFrame{Type: engine.FrameRPCError, Payload: raw}
	}
	switch req.Handler {
	case "auth.describe":
		respond(c.describe)
	case "auth.oidc.begin":
		respond(`{"url":` + strconv.Quote(c.beginURL) + `}`)
	case "auth.oidc.complete":
		respond(c.complete)
	default:
		refuse(pluginproto.CodeUnsupported, "no driver for "+req.Handler)
	}
	resp.ID = f.ID
	go c.router.DeliverResponse(c, resp)
	return nil
}

func (c *fakeAuthConn) called(handler string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.calls, handler)
}

// thinRouterHandler wires an oidcHandler to the fake plugin: describe
// lists one enabled OIDC connection ("corp"), begin answers beginURL,
// complete answers a verified identity for it.
func thinRouterHandler(t *testing.T, conn *fakeAuthConn) *oidcHandler {
	t.Helper()
	r := engine.NewPluginRouter()
	conn.router = r
	if err := r.Register(conn, engine.RegisterPayload{
		Handlers: []string{"auth.describe", "auth.oidc.begin", "auth.oidc.complete", "auth.resolve"},
	}); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if conn.describe == "" {
		conn.describe = `{"connections":[{"name":"corp","type":"oidc","display_name":"Corp","login":"oidc","enabled":true}]}`
	}
	if conn.beginURL == "" {
		conn.beginURL = "https://idp.example/auth?client_id=x"
	}
	if conn.complete == "" {
		conn.complete = `{"provider":"corp","subject":"sub-1","email":"a@example.com","verified":true,"link_by_email":false}`
	}
	return &oidcHandler{
		providers:    map[string]*auth.OIDCProvider{},
		cookieKey:    key,
		redirectBase: "https://app.example",
		log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		dispatch:     r,
	}
}

// Login for a plugin-only connection redirects to the URL the plugin's
// auth.oidc.begin returns, with the flow's state cookie sealed.
func TestThinRouterLoginPluginConnection(t *testing.T) {
	t.Parallel()
	conn := &fakeAuthConn{t: t}
	h := thinRouterHandler(t, conn)
	req := httptest.NewRequest(http.MethodGet, "/auth/corp/login", nil)
	req.SetPathValue("provider", "corp")
	rec := httptest.NewRecorder()
	h.login(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); loc != conn.beginURL {
		t.Errorf("Location = %q, want the plugin's consent URL %q", loc, conn.beginURL)
	}
	if !conn.called("auth.oidc.begin") {
		t.Error("login for a plugin connection must dispatch auth.oidc.begin")
	}
	var sealed bool
	for _, c := range res.Cookies() {
		if c.Name == hostPrefixedCookie(h.redirectBase, stateCookie) && c.Value != "" {
			sealed = true
		}
	}
	if !sealed {
		t.Error("login must seal the state cookie exactly like the legacy flow")
	}
}

// A callback with a bad cookie never dispatches auth.oidc.complete:
// cookie verification runs before any plugin round trip.
func TestThinRouterCallbackBadCookieNeverDispatchesComplete(t *testing.T) {
	t.Parallel()
	conn := &fakeAuthConn{t: t}
	h := thinRouterHandler(t, conn)
	for name, cookie := range map[string]*http.Cookie{
		"missing": nil,
		"bogus":   {Name: hostPrefixedCookie(h.redirectBase, stateCookie), Value: "bogus"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/auth/corp/callback?code=c&state=s", nil)
		req.SetPathValue("provider", "corp")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.callback(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s cookie: status = %d, want 400", name, rec.Code)
		}
	}
	if conn.called("auth.oidc.complete") {
		t.Error("a bad cookie must never dispatch auth.oidc.complete")
	}
}

// A legacy env provider still serves login while the plugin is connected
// but has no connection of that name.
func TestThinRouterLoginLegacyWhenPluginLacksName(t *testing.T) {
	t.Parallel()
	conn := &fakeAuthConn{t: t}
	h := thinRouterHandler(t, conn)
	h.providers["google"] = &auth.OIDCProvider{}
	req := httptest.NewRequest(http.MethodGet, "/auth/google/login", nil)
	req.SetPathValue("provider", "google")
	rec := httptest.NewRecorder()
	h.login(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("legacy login status = %d, want 302", res.StatusCode)
	}
	if conn.called("auth.oidc.begin") {
		t.Error("a name the plugin lacks must not dispatch auth.oidc.begin")
	}
	// Unknown to both tables still 404s.
	req = httptest.NewRequest(http.MethodGet, "/auth/nosuch/login", nil)
	req.SetPathValue("provider", "nosuch")
	rec = httptest.NewRecorder()
	h.login(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown provider status = %d, want 404", rec.Code)
	}
}

// fallbackDDL is the schema of the tables the local findOrLink fallback
// reads and writes.
var fallbackDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS ltree`,
	`CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL, kind text NOT NULL DEFAULT 'human', created_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE oauthidentities(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES users(id), provider text NOT NULL, subject text NOT NULL, email text, UNIQUE(provider, subject))`,
	`CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), path ltree NOT NULL, kind text DEFAULT 'user', owner_user_id uuid, org_id uuid)`,
	`CREATE TABLE signuprules(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), effect text NOT NULL, domain text NOT NULL, group_id uuid, role_id uuid)`,
}

// fallbackTestPool returns a scratch database carrying only the tables in
// fallbackDDL, all empty. Skips without a live Postgres, like the other
// integration tests.
func fallbackTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return sharedScratchDB(t, "omni_fallback_test", fallbackDDL)
}

// The local fallback never links by email: an existing user with the same
// address but no (provider, subject) row is not claimed — resolution fails
// closed and records no link. Linking by email is a plugin decision
// (link_by_email per connection) only.
func TestFallbackNeverLinksByEmail(t *testing.T) {
	// Sequential: shares the omni_fallback_test database, so it must not run in parallel (see sharedScratchDB invariant).
	pool := fallbackTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users(email, kind) VALUES ('victim@example.com', 'human')`); err != nil {
		t.Fatal(err)
	}
	// Signup closed, so the only question is the (removed) email step: the
	// old fallback would have linked here; the new one must refuse.
	if _, err := pool.Exec(ctx,
		`INSERT INTO signuprules(effect, domain) VALUES ('deny', '*')`); err != nil {
		t.Fatal(err)
	}
	h := &oidcHandler{pool: pool, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_, err := h.findOrLink(ctx, "google", auth.Identity{
		Subject: "new-sub", Email: "Victim@Example.com", EmailVerified: true,
	})
	if !errors.Is(err, errSSONotAllowed) {
		t.Fatalf("findOrLink = %v, want errSSONotAllowed (no email linking in the fallback)", err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM oauthidentities WHERE provider = 'google' AND subject = 'new-sub'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("fallback recorded %d email link(s), want none", n)
	}
}

// Sign-in must never mint for a plugin service account: email linking or a
// compromised resolver could otherwise hand out a plugin-kind bearer.
func TestMintCredentialRefusesNonHuman(t *testing.T) {
	t.Parallel()
	h := &oidcHandler{issuer: auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute)}
	for _, tokenType := range []string{"", "apikey"} {
		if _, err := h.mintCredential(context.Background(), tokenType, auth.User{ID: "p1", Kind: "plugin"}, "auth-plugin@localhost"); !errors.Is(err, errNotHuman) {
			t.Errorf("token_type %q: err = %v, want errNotHuman", tokenType, err)
		}
	}
	if tok, err := h.mintCredential(context.Background(), "", auth.User{ID: "u1", Kind: "human"}, "a@b.c"); err != nil || tok == "" {
		t.Errorf("a human session token: %v", err)
	}
}

// Regression: the allow-list was a string-prefix match, so an entry
// without a trailing slash also admitted look-alike hosts that would
// receive the minted token.
func TestRedirectAllowListMatchesHostExactly(t *testing.T) {
	t.Parallel()
	h := &oidcHandler{allowRedirect: []string{"https://app.codega.io", "https://codega.io/web/"}}
	cases := map[string]bool{
		"https://app.codega.io":                   true,
		"https://app.codega.io/":                  true,
		"https://app.codega.io/editor?x=1":        true,
		"https://APP.codega.io/editor":            true,
		"https://codega.io/web/":                  true,
		"https://codega.io/web/page":              true,
		"https://app.codega.io.evil.com/":         false,
		"https://app.codega.io@evil.com/":         false,
		"http://app.codega.io/":                   false,
		"https://app.codega.io:8443/":             false,
		"https://codega.io/webfake":               false,
		"https://codega.io/":                      false,
		"https:app.codega.io":                     false,
		"http://127.0.0.1:5173/callback":          true, // loopback, native clients
		"http://127.0.0.1.evil.com:5173/callback": false,
		"http://localhost@evil.com:5173/callback": false,
	}
	for redirect, want := range cases {
		if got := h.redirectAllowed(redirect); got != want {
			t.Errorf("redirectAllowed(%q) = %v, want %v", redirect, got, want)
		}
	}
}

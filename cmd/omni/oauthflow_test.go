package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
)

const testRedirect = "http://127.0.0.1:53211/callback"

// verifierFor returns a PKCE verifier and its S256 challenge.
func verifierFor() (verifier, challenge string) {
	verifier = oauthRandom(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// oauthRig is a full authorization server over the in-memory store, with a
// real bearer authenticator and a stubbed login that issues session JWTs.
type oauthRig struct {
	o        *oauthServer
	store    *memOAuthStore
	issuer   *auth.Issuer
	clientID string
	pv       int // the user's current permission_version
}

func newOAuthRig(t *testing.T) *oauthRig {
	t.Helper()
	o, st := newTestOAuth(t)
	rig := &oauthRig{o: o, store: st, issuer: auth.NewIssuer([]byte("test-secret"), 15*time.Minute)}
	o.oidc = &oidcHandler{cookieKey: []byte("0123456789abcdef0123456789abcdef"), providers: map[string]*auth.OIDCProvider{"google": nil}}
	versions := func(context.Context, string) (int, error) { return rig.pv, nil }
	o.authenticate = auth.NewAuthenticator(rig.issuer, versions, nil).Authenticate
	_, out := register(t, o, `{"client_name":"Claude Code","redirect_uris":["`+testRedirect+`"]}`)
	rig.clientID = out["client_id"].(string)
	return rig
}

func (g *oauthRig) authorizeURL(mutate func(url.Values)) string {
	_, challenge := verifierFor()
	return g.authorizeWith(challenge, mutate)
}

func (g *oauthRig) authorizeWith(challenge string, mutate func(url.Values)) string {
	q := url.Values{
		"client_id": {g.clientID}, "redirect_uri": {"http://127.0.0.1:61000/callback"}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"state": {"xyz"}, "resource": {"https://omni.example.com/mcp"},
	}
	if mutate != nil {
		mutate(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

func do(h http.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

// flowCookie names one of the flow cookies for the rig's public origin.
func (g *oauthRig) flowCookie(name string) string { return hostPrefixedCookie(g.o.origin, name) }

// signInAs plays the stubbed login: it issues a session JWT for the user.
func (g *oauthRig) signInAs(t *testing.T, userID string) *http.Cookie {
	t.Helper()
	tok, err := g.issuer.Issue(auth.User{ID: userID, PermissionVersion: g.pv, Kind: "human"})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: g.flowCookie(oauthSessionCookie), Value: tok}
}

// authorizeCode runs authorize → sign-in → consent → allow and returns the
// code the client's redirect receives, for the given PKCE challenge.
func (g *oauthRig) authorizeCode(t *testing.T, userID, challenge string) string {
	t.Helper()
	rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeWith(challenge, nil), nil))
	pendingCookie := cookieNamed(rec, g.flowCookie(oauthPendingCookie))
	if rec.Code != http.StatusFound || pendingCookie == nil {
		t.Fatalf("authorize: status %d cookie %v body %s", rec.Code, pendingCookie, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/auth/google/login?redirect=%2Foauth%2Fcontinue" {
		t.Fatalf("sign-in hand-off = %q", loc)
	}
	session := g.signInAs(t, userID)
	get := httptest.NewRequest("GET", oauthContinuePath, nil)
	get.AddCookie(pendingCookie)
	get.AddCookie(session)
	page := do(g.o.continueFlow, get)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Allow <strong>Claude Code</strong> to act as <strong>"+userID+"@example.com</strong> on omni?") {
		t.Fatalf("consent page: %d %s", page.Code, page.Body)
	}
	nonce := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(page.Body.String())[1]
	post := httptest.NewRequest("POST", oauthContinuePath, strings.NewReader(url.Values{"nonce": {nonce}, "decision": {"allow"}}.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(pendingCookie)
	post.AddCookie(session)
	done := do(g.o.continueFlow, post)
	loc, _ := url.Parse(done.Header().Get("Location"))
	if done.Code != http.StatusSeeOther || loc == nil || loc.Host != "127.0.0.1:61000" || loc.Path != "/callback" {
		t.Fatalf("allow: %d %q", done.Code, done.Header().Get("Location"))
	}
	if loc.Query().Get("state") != "xyz" {
		t.Errorf("state not echoed: %q", loc.RawQuery)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in %q", loc)
	}
	return code
}

func TestOAuthAuthorizeRoundTripMintsCode(t *testing.T) {
	g := newOAuthRig(t)
	_, challenge := verifierFor()
	code := g.authorizeCode(t, "user-1", challenge)
	// Only the hash of the code is stored.
	for _, gr := range g.store.grants {
		if gr.CodeHash != auth.HashAPIKey(code) || gr.CodeHash == code || gr.UserID != "user-1" || gr.CodeChallenge != challenge || gr.Resource != "https://omni.example.com/mcp" {
			t.Errorf("stored grant = %+v", gr)
		}
	}
	if len(g.store.grants) != 1 {
		t.Fatalf("grants = %d", len(g.store.grants))
	}
}

func TestOAuthAuthorizeRefusesBeforeSignIn(t *testing.T) {
	g := newOAuthRig(t)
	cases := []struct {
		name   string
		mutate func(url.Values)
		code   string
	}{
		{"wrong resource", func(q url.Values) { q.Set("resource", "https://other.example.com/mcp") }, "invalid_target"},
		{"missing resource", func(q url.Values) { q.Del("resource") }, "invalid_target"},
		{"missing challenge", func(q url.Values) { q.Del("code_challenge") }, "invalid_request"},
		{"plain method", func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request"},
		{"missing method", func(q url.Values) { q.Del("code_challenge_method") }, "invalid_request"},
		{"missing state", func(q url.Values) { q.Del("state") }, "invalid_request"},
		{"token response", func(q url.Values) { q.Set("response_type", "token") }, "unsupported_response_type"},
	}
	for _, c := range cases {
		rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(c.mutate), nil))
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusSeeOther || loc == nil || loc.Host != "127.0.0.1:61000" || loc.Query().Get("error") != c.code {
			t.Errorf("%s: %d %q", c.name, rec.Code, rec.Header().Get("Location"))
		}
		if cookieNamed(rec, g.flowCookie(oauthPendingCookie)) != nil {
			t.Errorf("%s: a pending authorization was sealed", c.name)
		}
	}
	// An unregistered redirect and an unknown client never redirect at all.
	for name, mutate := range map[string]func(url.Values){
		"unregistered redirect": func(q url.Values) { q.Set("redirect_uri", "http://127.0.0.1:61000/other") },
		"foreign redirect":      func(q url.Values) { q.Set("redirect_uri", "https://evil.example.com/callback") },
		"unknown client":        func(q url.Values) { q.Set("client_id", "nope") },
	} {
		rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(mutate), nil))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || cookieNamed(rec, g.flowCookie(oauthPendingCookie)) != nil {
			t.Errorf("%s: %d location %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestOAuthDeclineIsAccessDenied(t *testing.T) {
	g := newOAuthRig(t)
	rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(nil), nil))
	pendingCookie := cookieNamed(rec, g.flowCookie(oauthPendingCookie))
	pending, _ := g.o.pendingFrom(func() *http.Request { r := httptest.NewRequest("GET", "/", nil); r.AddCookie(pendingCookie); return r }())
	post := httptest.NewRequest("POST", oauthContinuePath, strings.NewReader(url.Values{"nonce": {pending.Nonce}, "decision": {"deny"}}.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(pendingCookie)
	post.AddCookie(g.signInAs(t, "user-1"))
	done := do(g.o.continueFlow, post)
	loc, _ := url.Parse(done.Header().Get("Location"))
	if done.Code != http.StatusSeeOther || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "xyz" || loc.Query().Get("code") != "" {
		t.Errorf("decline: %d %q", done.Code, done.Header().Get("Location"))
	}
	if len(g.store.grants) != 0 {
		t.Error("a grant was stored for a decline")
	}
}

func TestOAuthContinueRefusals(t *testing.T) {
	g := newOAuthRig(t)
	rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(nil), nil))
	pendingCookie := cookieNamed(rec, g.flowCookie(oauthPendingCookie))

	// No session: the consent page is not shown.
	req := httptest.NewRequest("GET", oauthContinuePath, nil)
	req.AddCookie(pendingCookie)
	if got := do(g.o.continueFlow, req); got.Code != http.StatusUnauthorized {
		t.Errorf("no session: %d", got.Code)
	}
	// A forged session is not a session.
	req = httptest.NewRequest("GET", oauthContinuePath, nil)
	req.AddCookie(pendingCookie)
	req.AddCookie(&http.Cookie{Name: g.flowCookie(oauthSessionCookie), Value: "a.b.c"})
	if got := do(g.o.continueFlow, req); got.Code != http.StatusUnauthorized {
		t.Errorf("forged session: %d", got.Code)
	}
	// No pending authorization.
	req = httptest.NewRequest("GET", oauthContinuePath, nil)
	req.AddCookie(g.signInAs(t, "user-1"))
	if got := do(g.o.continueFlow, req); got.Code != http.StatusBadRequest {
		t.Errorf("no pending: %d", got.Code)
	}
	// A POST without the page's nonce cannot decide.
	post := httptest.NewRequest("POST", oauthContinuePath, strings.NewReader("decision=allow"))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(pendingCookie)
	post.AddCookie(g.signInAs(t, "user-1"))
	if got := do(g.o.continueFlow, post); got.Code != http.StatusBadRequest || len(g.store.grants) != 0 {
		t.Errorf("no nonce: %d grants %d", got.Code, len(g.store.grants))
	}
}

func TestOAuthSignInChooser(t *testing.T) {
	g := newOAuthRig(t)
	g.o.oidc.providers = map[string]*auth.OIDCProvider{"google": nil, "okta": nil}
	rec := do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(nil), nil))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "/auth/google/login?redirect=%2Foauth%2Fcontinue") || !strings.Contains(body, "/auth/okta/login") || !strings.Contains(body, "Claude Code") {
		t.Errorf("chooser: %d %s", rec.Code, body)
	}
}

func TestFinishLoginLeavesConsentSessionInCookie(t *testing.T) {
	h := &oidcHandler{redirectBase: "https://omni.example.com"}
	rec := httptest.NewRecorder()
	h.finishLogin(rec, httptest.NewRequest("GET", "/auth/google/callback", nil), oauthState{Redirect: oauthContinuePath}, "the.session.jwt")
	c := cookieNamed(rec, hostPrefixedCookie(h.redirectBase, oauthSessionCookie))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != oauthContinuePath || c == nil || c.Value != "the.session.jwt" || !c.HttpOnly || !c.Secure {
		t.Errorf("finish: %d %q %+v", rec.Code, rec.Header().Get("Location"), c)
	}
	if strings.Contains(rec.Header().Get("Location"), "jwt") {
		t.Error("session leaked into the redirect URL")
	}
	if !h.redirectAllowed(oauthContinuePath) || h.redirectAllowed("/oauth/continue/../x") || h.redirectAllowed("//evil.example.com/oauth/continue") {
		t.Error("redirectAllowed admits the wrong targets")
	}
}

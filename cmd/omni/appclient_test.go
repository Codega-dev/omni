package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The app-side fixture for TestAuthorizeAppClient: the apps domain, the
// accounting app and its origin, and the OAuth rig's public origin
// (newTestOAuth serves https://omni.example.com).
const (
	appOAuthDomain = "apps.example.test"
	appOAuthOrigin = "https://accounting." + appOAuthDomain
	appOAuthClient = "client-accounting"
	appOAuthMain   = "https://omni.example.com"
)

// newAppOAuthRig is the OAuth rig with group apps on: the apps domain set,
// the accounting app's client in the store, and a lookup that knows only
// that client.
func newAppOAuthRig(t *testing.T) *oauthRig {
	t.Helper()
	g := newOAuthRig(t)
	g.o.appsDomain = appOAuthDomain
	g.o.appClientOrigin = func(_ context.Context, clientID string) (string, bool, error) {
		if clientID == appOAuthClient {
			return appOAuthOrigin, true, nil
		}
		return "", false, nil
	}
	if err := g.store.insertClient(context.Background(), oauthClient{
		ClientID: appOAuthClient, Name: "Accounting app",
		RedirectURIs: []string{appOAuthOrigin + "/"},
	}); err != nil {
		t.Fatalf("insert app client: %v", err)
	}
	return g
}

// appAuthorizeURL is a complete authorization request for one client.
func appAuthorizeURL(clientID, redirectURI, resource string) string {
	_, challenge := verifierFor()
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirectURI}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"state": {"xyz"}, "resource": {resource},
	}
	return "/oauth/authorize?" + q.Encode()
}

func TestAuthorizeAppClient(t *testing.T) {
	g := newAppOAuthRig(t)

	// An app client with its own origin as resource and its registered
	// redirect is accepted: the pending authorization is sealed and the
	// browser goes on to sign-in.
	rec := do(g.o.authorize, httptest.NewRequest("GET", appAuthorizeURL(appOAuthClient, appOAuthOrigin+"/", appOAuthOrigin), nil))
	if cookieNamed(rec, g.flowCookie(oauthPendingCookie)) == nil {
		t.Fatalf("app client with its own origin refused: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	// An app client asking for /mcp — its own origin's or the public
	// origin's — is refused with invalid_target.
	for _, resource := range []string{appOAuthOrigin + "/mcp", appOAuthMain + "/mcp"} {
		rec := do(g.o.authorize, httptest.NewRequest("GET", appAuthorizeURL(appOAuthClient, appOAuthOrigin+"/", resource), nil))
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusSeeOther || loc == nil || loc.Query().Get("error") != "invalid_target" {
			t.Errorf("app client asking for %s: %d %q", resource, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Another client asking for an app origin is refused with invalid_target.
	rec = do(g.o.authorize, httptest.NewRequest("GET", appAuthorizeURL(g.clientID, "http://127.0.0.1:61000/callback", appOAuthOrigin), nil))
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || loc == nil || loc.Query().Get("error") != "invalid_target" {
		t.Errorf("self-registered client asking for an app origin: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// A self-registered client using a redirect on the main host or on any
	// host under the apps domain is refused — even when it registered the
	// address, as a client created before the rule could have. The resource
	// is a valid one for an ordinary client, so only the redirect rule can
	// refuse these.
	for _, c := range []struct{ clientID, redirectURI string }{
		{"client-mainhost", appOAuthMain + "/cb"},
		{"client-mainhost-port", appOAuthMain + ":443/cb"},
		{"client-appdomain", "https://" + appOAuthDomain + "/cb"},
		{"client-apphost", appOAuthOrigin + "/"},
	} {
		if err := g.store.insertClient(context.Background(), oauthClient{
			ClientID: c.clientID, Name: c.clientID, RedirectURIs: []string{c.redirectURI},
		}); err != nil {
			t.Fatalf("insert %s: %v", c.clientID, err)
		}
		rec := do(g.o.authorize, httptest.NewRequest("GET", appAuthorizeURL(c.clientID, c.redirectURI, appOAuthMain+"/mcp"), nil))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || cookieNamed(rec, g.flowCookie(oauthPendingCookie)) != nil {
			t.Errorf("%s redirecting to %s: %d location %q", c.clientID, c.redirectURI, rec.Code, rec.Header().Get("Location"))
		}
	}

	// POST /oauth/register refuses such a redirect address at all.
	for _, u := range []string{
		appOAuthMain + "/cb",
		appOAuthMain + ":443/cb",
		"http://omni.example.com/cb",
		"https://" + appOAuthDomain + "/cb",
		appOAuthOrigin + "/cb",
		"https://sales." + appOAuthDomain + "/cb",
	} {
		code, out := register(t, g.o, `{"client_name":"Self registered","redirect_uris":["`+u+`"]}`)
		if code != http.StatusBadRequest || out["error"] != "invalid_redirect_uri" {
			t.Errorf("register %s: %d %v", u, code, out)
		}
	}
	// A legitimate address still registers.
	if code, _ := register(t, g.o, `{"client_name":"Okay","redirect_uris":["http://127.0.0.1:53211/callback","https://claude.ai/cb"]}`); code != http.StatusCreated {
		t.Errorf("legitimate registration refused: %d", code)
	}

	// redirectAllowed refuses an app host: the legacy token hand-off can
	// never deliver a credential to one, unless OAUTH_ALLOWED_REDIRECTS
	// lists it.
	h := &oidcHandler{appsDomain: appOAuthDomain}
	for _, redirect := range []string{appOAuthOrigin + "/cb", "https://" + appOAuthDomain + "/cb", "https://sales." + appOAuthDomain + "/cb"} {
		if h.redirectAllowed(redirect) {
			t.Errorf("redirectAllowed admitted %q", redirect)
		}
	}
	h.allowRedirect = []string{"https://sales." + appOAuthDomain}
	if !h.redirectAllowed("https://sales." + appOAuthDomain + "/cb") {
		t.Error("redirectAllowed refused the allow-listed app host")
	}
	if h.redirectAllowed(appOAuthOrigin + "/cb") {
		t.Error("redirectAllowed admitted an app host beside the allow-listed one")
	}
	if !h.redirectAllowed("http://127.0.0.1:9999/cb") {
		t.Error("redirectAllowed refused a loopback address")
	}
}

// consentGet is a GET /oauth/continue carrying the sealed pending
// authorization and a signed-in session.
func consentGet(t *testing.T, g *oauthRig, pending *http.Cookie) *http.Request {
	t.Helper()
	req := httptest.NewRequest("GET", "/oauth/continue", nil)
	if pending != nil {
		req.AddCookie(pending)
	}
	req.AddCookie(g.signInAs(t, "user-1"))
	return req
}

func TestConsentNamesGroup(t *testing.T) {
	g := newAppOAuthRig(t)
	g.o.appClientGroup = func(_ context.Context, clientID string) (string, bool, error) {
		if clientID == appOAuthClient {
			return "Accounting", true, nil
		}
		return "", false, nil
	}

	// The app client's consent page names the app, the group it acts
	// inside, and the limit on it.
	rec := do(g.o.authorize, httptest.NewRequest("GET", appAuthorizeURL(appOAuthClient, appOAuthOrigin+"/", appOAuthOrigin), nil))
	page := do(g.o.continueFlow, consentGet(t, g, cookieNamed(rec, g.flowCookie(oauthPendingCookie))))
	body := page.Body.String()
	if page.Code != http.StatusOK ||
		!strings.Contains(body, "<strong>the Accounting app</strong>") ||
		!strings.Contains(body, "inside <strong>Accounting</strong> and the groups beneath it?") ||
		!strings.Contains(body, "It cannot see or change anything else.") {
		t.Errorf("app consent page: %d %s", page.Code, body)
	}

	// Another client's page is unchanged.
	rec = do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(nil), nil))
	page = do(g.o.continueFlow, consentGet(t, g, cookieNamed(rec, g.flowCookie(oauthPendingCookie))))
	body = page.Body.String()
	if page.Code != http.StatusOK ||
		!strings.Contains(body, "on omni?") ||
		!strings.Contains(body, "It will be able to do whatever you can, until you revoke it.") ||
		strings.Contains(body, "cannot see or change") {
		t.Errorf("ordinary consent page changed: %d %s", page.Code, body)
	}
}

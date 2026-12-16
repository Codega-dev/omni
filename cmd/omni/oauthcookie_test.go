package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The flow cookies are Secure exactly when the public origin is https: a
// browser drops a Secure cookie on a plain-http origin, so a development
// server on http://localhost could never finish a sign-in.
func TestOAuthCookiesAreSecureOnlyOnAnHTTPSOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		secure bool
	}{
		{"https://omni.example.com", true},
		{"http://localhost:8080", false},
	} {
		rec := httptest.NewRecorder()
		setOAuthSession(rec, "tok", tc.origin)
		clearOAuthCookie(rec, tc.origin, oauthPendingCookie)
		cookies := rec.Result().Cookies()
		if len(cookies) != 2 {
			t.Fatalf("%s: %d cookies, want 2", tc.origin, len(cookies))
		}
		for _, c := range cookies {
			if c.Secure != tc.secure {
				t.Errorf("%s: cookie %s Secure = %v, want %v", tc.origin, c.Name, c.Secure, tc.secure)
			}
		}
	}
}

// TestSignInCookiesHostPrefix pins what the app-host rule requires of the
// three sign-in cookies — the state cookie and the two flow cookies. On an
// https public origin they carry the __Host- prefix with Path=/, Secure
// and no Domain, so a host under OMNI_APPS_DOMAIN cannot plant one for the
// main host, and a request carrying the old bare names is not accepted.
// On an http origin the names are unchanged and nothing is Secure.
func TestSignInCookiesHostPrefix(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"

	// https: the state cookie is __Host- prefixed with Path=/.
	h := &oidcHandler{cookieKey: []byte(key), redirectBase: "https://omni.example.com"}
	rec := httptest.NewRecorder()
	h.setSignInCookie(rec, "sealed", 600)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("state: %d cookies", len(cookies))
	}
	if c := cookies[0]; c.Name != "__Host-"+stateCookie || c.Path != "/" || !c.Secure || c.Domain != "" {
		t.Errorf("state cookie on https: %+v", c)
	}

	// The callback reads only the prefixed name: the bare one is missing,
	// and the prefixed one is opened — a value that does not seal fails
	// the state check, never the missing-cookie one.
	callback := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=c&state=s", nil)
		req.SetPathValue("provider", "google")
		req.AddCookie(&http.Cookie{Name: name, Value: "sealed"})
		rec := httptest.NewRecorder()
		h.callback(rec, req)
		return rec
	}
	if rec := callback(stateCookie); !strings.Contains(rec.Body.String(), "missing oauth state cookie") {
		t.Errorf("bare state name on https: %d %q", rec.Code, rec.Body.String())
	}
	if rec := callback("__Host-" + stateCookie); !strings.Contains(rec.Body.String(), "oauth state mismatch") {
		t.Errorf("prefixed state name on https: %d %q", rec.Code, rec.Body.String())
	}

	// https: the flow cookies are __Host- prefixed with Path=/ too.
	g := newOAuthRig(t) // serves https://omni.example.com
	rec = do(g.o.authorize, httptest.NewRequest("GET", g.authorizeURL(nil), nil))
	pending := cookieNamed(rec, g.flowCookie(oauthPendingCookie))
	if pending == nil || pending.Path != "/" || !pending.Secure || pending.Domain != "" {
		t.Fatalf("pending cookie on https: %d %v", rec.Code, pending)
	}
	rec = httptest.NewRecorder()
	setOAuthSession(rec, "tok", g.o.origin)
	session := cookieNamed(rec, g.flowCookie(oauthSessionCookie))
	if session == nil || session.Name != "__Host-"+oauthSessionCookie || session.Path != "/" || !session.Secure || session.Domain != "" {
		t.Errorf("session cookie on https: %v", session)
	}

	// The reads accept only the prefixed names on https.
	bare := httptest.NewRequest("GET", "/oauth/continue", nil)
	bare.AddCookie(&http.Cookie{Name: oauthPendingCookie, Value: pending.Value})
	bare.AddCookie(&http.Cookie{Name: oauthSessionCookie, Value: "a.b.c"})
	if _, ok := g.o.pendingFrom(bare); ok {
		t.Error("bare pending name accepted on https")
	}
	if _, ok := g.o.sessionUser(bare); ok {
		t.Error("bare session name accepted on https")
	}
	sealedReq := httptest.NewRequest("GET", "/oauth/continue", nil)
	sealedReq.AddCookie(pending)
	sealedReq.AddCookie(g.signInAs(t, "user-1"))
	if _, ok := g.o.pendingFrom(sealedReq); !ok {
		t.Error("prefixed pending name not accepted on https")
	}
	if _, ok := g.o.sessionUser(sealedReq); !ok {
		t.Error("prefixed session name not accepted on https")
	}

	// http: the names are unchanged, nothing is Secure, and the bare
	// pending name is still accepted.
	httpH := &oidcHandler{cookieKey: []byte(key), redirectBase: "http://localhost:8080"}
	rec = httptest.NewRecorder()
	httpH.setSignInCookie(rec, "sealed", 600)
	setOAuthSession(rec, "tok", "http://localhost:8080")
	clearOAuthCookie(rec, "http://localhost:8080", oauthPendingCookie)
	byName := map[string]*http.Cookie{}
	for _, c := range rec.Result().Cookies() {
		byName[c.Name] = c
	}
	// The state cookie stays Secure on http exactly as before — this step
	// changes names only.
	if c := byName[stateCookie]; c == nil || c.Path != "/auth/" || c.Domain != "" {
		t.Errorf("http state cookie: %+v", c)
	}
	for _, n := range []string{oauthSessionCookie, oauthPendingCookie} {
		if c := byName[n]; c == nil || c.Path != "/oauth/" || c.Secure || c.Domain != "" {
			t.Errorf("http flow cookie %s: %+v", n, c)
		}
	}
	httpO := &oauthServer{oauthMetadata: newOAuthMetadata("http://localhost:8080"), oidc: &oidcHandler{cookieKey: []byte(key)}}
	raw := httpO.oidc.sealBytes([]byte(`{"c":"x","r":"y","p":"z","s":"w","n":"nonce-1","e":` + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + `}`))
	httpReq := httptest.NewRequest("GET", "/oauth/continue", nil)
	httpReq.AddCookie(&http.Cookie{Name: oauthPendingCookie, Value: raw})
	if _, ok := httpO.pendingFrom(httpReq); !ok {
		t.Error("bare pending name not accepted on http")
	}
}

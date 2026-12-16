package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"example.com/omni/internal/auth"
)

const (
	// oauthContinuePath is where sign-in returns the browser: the consent page.
	oauthContinuePath = "/oauth/continue"
	// oauthSessionTokenType asks the email sign-in to leave its session in the
	// consent cookie rather than show it.
	oauthSessionTokenType = "oauth_session"

	// oauthSessionCookie holds the session JWT sign-in just issued, for the
	// consent page only. oauthPendingCookie holds the sealed pending
	// authorization. On an https public origin both carry the __Host-
	// prefix with Path=/ and are Secure; on http (development) they keep
	// their bare names, scoped to /oauth/ and not Secure.
	oauthSessionCookie = "omni_oauth_session"
	oauthPendingCookie = "omni_oauth_pending"

	// oauthPendingTTL bounds how long a person has to sign in and decide.
	oauthPendingTTL = 10 * time.Minute
)

// oauthPending is the authorization request after validation, sealed into
// oauthPendingCookie across the sign-in round trip. Nonce is echoed by the
// consent form so a cross-site POST cannot decide for the person.
type oauthPending struct {
	ClientID    string `json:"c"`
	RedirectURI string `json:"r"`
	Challenge   string `json:"p"`
	State       string `json:"s"`
	Resource    string `json:"u"`
	Nonce       string `json:"n"`
	Expires     int64  `json:"e"`
}

// httpsOrigin reports whether the public origin (OAUTH_REDIRECT_BASE) is
// served over TLS. The flow cookies are Secure exactly then: a browser drops
// a Secure cookie on a plain-http origin, so a development server on
// http://localhost could never finish a sign-in.
func httpsOrigin(origin string) bool { return strings.HasPrefix(origin, "https://") }

// hostPrefixedCookie names a sign-in cookie for the public origin's scheme.
// On https the __Host- prefix makes a browser reject any cookie that
// carries a Domain attribute, so a host under OMNI_APPS_DOMAIN — the
// public origin's parent zone — cannot plant a sign-in cookie for the main
// host, and the server accepts only the prefixed name. On http
// (development) the bare name stands, exactly as before.
func hostPrefixedCookie(origin, name string) string {
	if httpsOrigin(origin) {
		return "__Host-" + name
	}
	return name
}

// setOAuthCookie sets one of the flow's short-lived cookies for the public
// origin: __Host- prefixed with Path=/ on https, the bare name scoped to
// /oauth/ on http.
func setOAuthCookie(w http.ResponseWriter, origin, name, value string, ttl time.Duration) {
	secure := httpsOrigin(origin)
	c := &http.Cookie{
		Name: hostPrefixedCookie(origin, name), Value: value, MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	}
	if secure {
		c.Path = "/" // __Host- requires Path=/ and forbids Domain
	} else {
		c.Path = "/oauth/"
	}
	http.SetCookie(w, c)
}

func clearOAuthCookie(w http.ResponseWriter, origin, name string) {
	secure := httpsOrigin(origin)
	c := &http.Cookie{Name: hostPrefixedCookie(origin, name), MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode}
	if secure {
		c.Path = "/" // the cookie being cleared carries Path=/
	} else {
		c.Path = "/oauth/"
	}
	http.SetCookie(w, c)
}

// setOAuthSession leaves the session JWT sign-in minted for /oauth/continue.
func setOAuthSession(w http.ResponseWriter, token, origin string) {
	setOAuthCookie(w, origin, oauthSessionCookie, token, oauthPendingTTL)
}

// oauthRedirectMatch reports whether got is one of the registered redirect
// URIs: an exact match, or for a loopback http URI the same scheme, host and
// path on any port (RFC 8252 §7.3).
func oauthRedirectMatch(registered []string, got string) bool {
	g, err := url.Parse(got)
	if err != nil || g.Fragment != "" || g.User != nil {
		return false
	}
	for _, reg := range registered {
		if reg == got {
			return true
		}
		r, err := url.Parse(reg)
		if err != nil || r.Scheme != "http" || !loopbackHost(r.Hostname()) {
			continue
		}
		if g.Scheme == "http" && g.Hostname() == r.Hostname() && g.Path == r.Path && g.RawQuery == r.RawQuery {
			return true
		}
	}
	return false
}

// authorize serves GET /oauth/authorize. It validates the whole request
// before anyone signs in: an unknown client or unregistered redirect gets
// an error page (never a redirect — there is nobody safe to send the
// browser to), any other fault redirects to the registered URI with an
// RFC 6749 error. A valid request is sealed and the browser is sent to
// sign in.
func (o *oauthServer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, err := o.store.client(r.Context(), q.Get("client_id"))
	if err != nil {
		if errors.Is(err, errOAuthNoClient) {
			oauthPage(w, http.StatusBadRequest, "Unknown client", "This application is not registered with omni. Start again from the application.")
			return
		}
		o.log.Error("oauth: client lookup failed", "err", err)
		oauthPage(w, http.StatusInternalServerError, "Something went wrong", "Try again in a moment.")
		return
	}
	redirectURI, state := q.Get("redirect_uri"), q.Get("state")
	if !oauthRedirectMatch(client.RedirectURIs, redirectURI) {
		oauthPage(w, http.StatusBadRequest, "Redirect not registered", "The application asked to return to an address it did not register.")
		return
	}
	// An app's client asks for its app's origin and nothing else; every other
	// client asks for <origin>/mcp. The lookup also decides whether a
	// redirect on omni's own hosts belongs to this client at all.
	appOrigin, isApp, appErr := o.appClientOf(r.Context(), client.ClientID)
	if appErr != nil {
		o.log.Error("oauth: app client lookup failed", "err", appErr, "client_id", client.ClientID)
		oauthPage(w, http.StatusInternalServerError, "Something went wrong", "Try again in a moment.")
		return
	}
	if !o.redirectOwnedByClient(isApp, appOrigin, redirectURI) {
		oauthPage(w, http.StatusBadRequest, "Redirect not allowed", "The application asked to return to an address on omni's own hosts; only the app that owns an address may be sent there.")
		return
	}
	refuse := func(code, desc string) {
		oauthRedirect(w, r, redirectURI, url.Values{"error": {code}, "error_description": {desc}}, state)
	}
	switch {
	case q.Get("response_type") != "code":
		refuse("unsupported_response_type", `response_type must be "code"`)
		return
	case q.Get("code_challenge") == "":
		refuse("invalid_request", "code_challenge is required (PKCE)")
		return
	case q.Get("code_challenge_method") != "S256":
		refuse("invalid_request", `code_challenge_method must be "S256"`)
		return
	case state == "":
		refuse("invalid_request", "state is required")
		return
	case isApp:
		if q.Get("resource") != appOrigin {
			refuse("invalid_target", "resource must be "+appOrigin)
			return
		}
	case q.Get("resource") != o.resource():
		refuse("invalid_target", "resource must be "+o.resource())
		return
	}
	payload, _ := json.Marshal(oauthPending{
		ClientID: client.ClientID, RedirectURI: redirectURI, Challenge: q.Get("code_challenge"),
		State: state, Resource: q.Get("resource"), Nonce: oauthRandom(18),
		Expires: time.Now().Add(oauthPendingTTL).Unix(),
	})
	setOAuthCookie(w, o.origin, oauthPendingCookie, o.oidc.sealBytes(payload), oauthPendingTTL)
	o.signIn(w, r, client.Name)
}

// appClientOf answers, for a client id, the origin of the group app whose
// OAuth client it is. A nil lookup — group apps off, tests — answers
// ok=false: every client is an ordinary one.
func (o *oauthServer) appClientOf(ctx context.Context, clientID string) (string, bool, error) {
	if o.appClientOrigin == nil {
		return "", false, nil
	}
	return o.appClientOrigin(ctx, clientID)
}

// appClientGroupOf answers, for a client id, the name of the group whose
// app the client belongs to. A nil lookup — group apps off, tests —
// answers ok=false: every client is an ordinary one.
func (o *oauthServer) appClientGroupOf(ctx context.Context, clientID string) (string, bool, error) {
	if o.appClientGroup == nil {
		return "", false, nil
	}
	return o.appClientGroup(ctx, clientID)
}

// redirectOwnedByClient reports whether a client may be sent back to
// redirectURI. An address on omni's own hosts belongs to omni, not to a
// registered client: a host under the apps domain may only receive the code
// of the app client whose origin it is, and the public origin's own
// host:port belongs to no app client at all. Everywhere else the registered
// list — already checked — decides.
func (o *oauthServer) redirectOwnedByClient(isApp bool, appOrigin, redirectURI string) bool {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Host == "" {
		return true // oauthRedirectMatch has already refused it
	}
	if underAppsDomain(u.Hostname(), o.appsDomain) {
		if !isApp {
			return false
		}
		p, err := url.Parse(appOrigin)
		return err == nil && originOf(u) == originOf(p)
	}
	if p, err := url.Parse(o.origin); err == nil && p.Host != "" && hostPort(u) == hostPort(p) {
		return false
	}
	return true
}

// signInPage is the chooser shown when more than one way to sign in exists.
type signInPage struct {
	Client string
	Links  []signInLink
	Email  bool
}

type signInLink struct{ Label, URL string }

// signIn hands the browser to the login: straight to the one SSO connection
// when that is all there is, else a chooser listing the connections and, when
// email sign-in is on, an email form.
func (o *oauthServer) signIn(w http.ResponseWriter, r *http.Request, clientName string) {
	page := signInPage{Client: clientName}
	for _, c := range o.oidc.listConnections(r.Context()) {
		switch c.Login {
		case "oidc":
			page.Links = append(page.Links, signInLink{Label: c.DisplayName, URL: "/auth/" + url.PathEscape(c.Name) + "/login?redirect=" + url.QueryEscape(oauthContinuePath)})
		case "email":
			page.Email = true
		}
	}
	switch {
	case len(page.Links) == 0 && !page.Email:
		oauthPage(w, http.StatusServiceUnavailable, "No way to sign in", "No sign-in method is enabled on this server.")
	case len(page.Links) == 1 && !page.Email:
		http.Redirect(w, r, page.Links[0].URL, http.StatusFound)
	default:
		oauthHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = signInTemplate.Execute(w, page)
	}
}

// sessionUser is the signed-in human behind the consent request's session
// cookie, verified exactly as a bearer token is.
func (o *oauthServer) sessionUser(r *http.Request) (auth.User, bool) {
	c, err := r.Cookie(hostPrefixedCookie(o.origin, oauthSessionCookie))
	if err != nil || o.authenticate == nil {
		return auth.User{}, false
	}
	u, err := o.authenticate(r.Context(), c.Value)
	if err != nil || u.Kind != "human" || u.ID == "" {
		return auth.User{}, false
	}
	return u, true
}

// pendingFrom opens the sealed pending authorization.
func (o *oauthServer) pendingFrom(r *http.Request) (oauthPending, bool) {
	c, err := r.Cookie(hostPrefixedCookie(o.origin, oauthPendingCookie))
	if err != nil {
		return oauthPending{}, false
	}
	raw, ok := o.oidc.openBytes(c.Value)
	if !ok {
		return oauthPending{}, false
	}
	var p oauthPending
	if json.Unmarshal(raw, &p) != nil || time.Now().Unix() > p.Expires || p.Nonce == "" {
		return oauthPending{}, false
	}
	return p, true
}

// continueFlow serves /oauth/continue. GET shows the consent page naming
// the client and the person; POST carries the decision. Allow mints a
// single-use code bound to the PKCE challenge, redirect and resource;
// decline redirects with access_denied.
//
// **invariant:** a code is minted only for a POST that carries the sealed
// pending authorization, its nonce, and a verified human session — and the
// pending authorization is spent by it.
func (o *oauthServer) continueFlow(w http.ResponseWriter, r *http.Request) {
	pending, ok := o.pendingFrom(r)
	if !ok {
		oauthPage(w, http.StatusBadRequest, "Sign-in expired", "This sign-in is no longer valid. Start again from the application.")
		return
	}
	user, ok := o.sessionUser(r)
	if !ok {
		oauthPage(w, http.StatusUnauthorized, "Not signed in", "Sign-in did not complete. Start again from the application.")
		return
	}
	client, err := o.store.client(r.Context(), pending.ClientID)
	if err != nil {
		oauthPage(w, http.StatusBadRequest, "Unknown client", "This application is no longer registered. Start again from the application.")
		return
	}
	email, err := o.store.userEmail(r.Context(), user.ID)
	if err != nil {
		o.log.Error("oauth: user lookup failed", "err", err)
		oauthPage(w, http.StatusInternalServerError, "Something went wrong", "Try again in a moment.")
		return
	}
	if r.Method == http.MethodGet {
		// An app's client consents inside its group and the groups beneath
		// it, and can see or change nothing else: the page says so, naming
		// the group. Every other client keeps the whatever-you-can text.
		group := ""
		if name, isApp, err := o.appClientGroupOf(r.Context(), pending.ClientID); err != nil {
			o.log.Error("oauth: app client group lookup failed", "err", err)
			oauthPage(w, http.StatusInternalServerError, "Something went wrong", "Try again in a moment.")
			return
		} else if isApp {
			group = name
		}
		oauthHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = consentTemplate.Execute(w, map[string]string{"Client": client.Name, "Email": email, "Nonce": pending.Nonce, "Group": group})
		return
	}
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostFormValue("nonce")), []byte(pending.Nonce)) != 1 {
		oauthPage(w, http.StatusBadRequest, "Request not recognised", "Start again from the application.")
		return
	}
	// The pending authorization is single-use however this ends.
	clearOAuthCookie(w, o.origin, oauthPendingCookie)
	clearOAuthCookie(w, o.origin, oauthSessionCookie)
	if r.PostFormValue("decision") != "allow" {
		auditAdmin(r.Context(), o.auditDB, o.log, adminAuditEvent{Action: "oauth.authorize", ResourceType: "oauthgrants", Result: "denied", Message: "client: " + client.Name + " declined", Source: "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
		oauthRedirect(w, r, pending.RedirectURI, url.Values{"error": {"access_denied"}}, pending.State)
		return
	}
	code := oauthRandom(32)
	err = o.store.insertCode(r.Context(), oauthGrant{
		ClientID: client.ClientID, UserID: user.ID, CodeHash: auth.HashAPIKey(code),
		RefreshHash:   auth.HashAPIKey(oauthRandom(32)), // placeholder until the code is redeemed
		CodeChallenge: pending.Challenge, RedirectURI: pending.RedirectURI, Resource: pending.Resource,
	})
	if err != nil {
		o.log.Error("oauth: mint code failed", "err", err)
		oauthRedirect(w, r, pending.RedirectURI, url.Values{"error": {"server_error"}}, pending.State)
		return
	}
	auditAdmin(r.Context(), o.auditDB, o.log, adminAuditEvent{Action: "oauth.authorize", ResourceType: "oauthgrants", Message: "client: " + client.Name, Source: "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
	oauthRedirect(w, r, pending.RedirectURI, url.Values{"code": {code}}, pending.State)
}

// oauthRedirect sends the browser to the client's redirect URI with params
// (and state) added to its query.
func oauthRedirect(w http.ResponseWriter, r *http.Request, redirectURI string, params url.Values, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		oauthPage(w, http.StatusBadRequest, "Redirect not registered", "The application asked to return to an invalid address.")
		return
	}
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// oauthHeaders keeps the flow's pages out of frames and caches.
func oauthHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// oauthPage renders a plain message page for faults with no safe redirect.
func oauthPage(w http.ResponseWriter, status int, title, message string) {
	oauthHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = messageTemplate.Execute(w, map[string]string{"Title": title, "Message": message})
}

const oauthPageHead = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>omni</title></head>
<body style="font-family:system-ui;max-width:32rem;margin:3rem auto;padding:0 1rem">`

var messageTemplate = template.Must(template.New("message").Parse(oauthPageHead + `
<h1>{{.Title}}</h1><p>{{.Message}}</p></body></html>`))

// consentTemplate is the consent page. For a group app's client (Group
// set) it says the app acts inside its group and the groups beneath it and
// can see or change nothing else; every other client keeps the
// whatever-you-can wording.
var consentTemplate = template.Must(template.New("consent").Parse(oauthPageHead + `
<h1>Allow access?</h1>
{{if .Group}}
<p>Allow <strong>the {{.Client}}</strong> to act as <strong>{{.Email}}</strong> inside <strong>{{.Group}}</strong> and the groups beneath it?</p>
<p>It cannot see or change anything else.</p>
{{else}}
<p>Allow <strong>{{.Client}}</strong> to act as <strong>{{.Email}}</strong> on omni?</p>
<p>It will be able to do whatever you can, until you revoke it.</p>
{{end}}
<form method="post" action="/oauth/continue">
<input type="hidden" name="nonce" value="{{.Nonce}}">
<button type="submit" name="decision" value="allow">Allow</button>
<button type="submit" name="decision" value="deny">Decline</button>
</form></body></html>`))

var signInTemplate = template.Must(template.New("signin").Parse(oauthPageHead + `
<h1>Sign in to omni</h1>
<p>to connect <strong>{{.Client}}</strong></p>
{{range .Links}}<p><a href="{{.URL}}">Continue with {{.Label}}</a></p>{{end}}
{{if .Email}}
<form id="email" onsubmit="return false">
<p><label>Email <input id="addr" type="email" required></label> <button id="send">Send code</button></p>
<p id="codebox" hidden><label>Code <input id="code" autocomplete="one-time-code"></label> <button id="verify">Sign in</button></p>
<p id="msg"></p>
</form>
<script>
const $ = id => document.getElementById(id);
const post = (path, body) => fetch(path, {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)});
$("send").onclick = async () => {
  const r = await post("/auth/email/start", {email: $("addr").value});
  $("msg").textContent = r.ok ? "Check your email for a code." : "Could not send a code.";
  if (r.ok) $("codebox").hidden = false;
};
$("verify").onclick = async () => {
  const r = await post("/auth/email/complete", {email: $("addr").value, code: $("code").value, token_type: "oauth_session"});
  if (r.ok) { location.href = (await r.json()).redirect; } else { $("msg").textContent = "That code did not work."; }
};
</script>
{{end}}
</body></html>`))

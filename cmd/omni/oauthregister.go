package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Registration limits: a public endpoint takes small bodies.
const (
	oauthMaxRegisterBody = 16 << 10
	oauthMaxRedirects    = 10
	oauthMaxClientName   = 200
)

// oauthError writes an RFC 6749 / RFC 7591 error body.
func oauthError(w http.ResponseWriter, status int, code, description string) {
	writeOAuthJSON(w, status, map[string]string{"error": code, "error_description": description})
}

// registerRequest is the RFC 7591 client metadata omni understands.
type registerRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// registerClient serves POST /oauth/register (RFC 7591). It is
// unauthenticated by design — what a client may do is decided at authorize
// time by the person who signs in — and sits under the auth IP limiter.
// Only public clients (token_endpoint_auth_method "none") register.
//
// **invariant:** a registered client has a non-empty name and only https or
// loopback-http redirect URIs, so a code can never be delivered to a plain
// http host on the network.
func (o *oauthServer) registerClient(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, oauthMaxRegisterBody)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "request body is not valid JSON client metadata")
		return
	}
	name := strings.TrimSpace(req.ClientName)
	switch {
	case name == "":
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name is required")
		return
	case len(name) > oauthMaxClientName:
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name is too long")
		return
	case req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none":
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", `only public clients are supported: token_endpoint_auth_method must be "none"`)
		return
	case !subsetOf(req.GrantTypes, "authorization_code", "refresh_token"):
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "grant_types may only be authorization_code and refresh_token")
		return
	case !subsetOf(req.ResponseTypes, "code"):
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", `response_types may only be "code"`)
		return
	case len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > oauthMaxRedirects:
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must list between 1 and 10 URIs")
		return
	}
	for _, u := range req.RedirectURIs {
		if !o.registrableRedirect(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must be https URLs or loopback http URLs (127.0.0.1, localhost, [::1]), and never an address on omni's own hosts: "+u)
			return
		}
	}
	c := oauthClient{ClientID: oauthRandom(18), Name: name, RedirectURIs: req.RedirectURIs}
	if err := o.store.insertClient(r.Context(), c); err != nil {
		o.log.Error("oauth: register client failed", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register the client")
		return
	}
	writeOAuthJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ClientID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

// subsetOf reports whether every element of got is one of allowed.
func subsetOf(got []string, allowed ...string) bool {
	for _, g := range got {
		ok := false
		for _, a := range allowed {
			ok = ok || g == a
		}
		if !ok {
			return false
		}
	}
	return true
}

// loopbackHost reports whether host is one of the loopback names RFC 8252
// permits for native-app redirects.
func loopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// registrableRedirect reports whether u may be registered: an absolute
// https URL, or an http URL on a loopback host; never with userinfo or a
// fragment, and never an address on omni's own hosts (see onOmniHost).
func (o *oauthServer) registrableRedirect(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" || p.User != nil || p.Fragment != "" || p.Opaque != "" {
		return false
	}
	if o.onOmniHost(p) {
		return false
	}
	switch p.Scheme {
	case "https":
		return true
	case "http":
		return loopbackHost(p.Hostname())
	}
	return false
}

// onOmniHost reports whether p is an address omni itself owns: a host under
// the apps domain, where the group apps live, or the public origin's own
// host:port. Such an address belongs to the main app or to a group app and
// its own client; a self-registered client may never redirect there.
func (o *oauthServer) onOmniHost(p *url.URL) bool {
	if underAppsDomain(p.Hostname(), o.appsDomain) {
		return true
	}
	if pub, err := url.Parse(o.origin); err == nil && pub.Host != "" && hostPort(p) == hostPort(pub) {
		return true
	}
	return false
}

// oauthRandom returns n random bytes as URL-safe base64.
func oauthRandom(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

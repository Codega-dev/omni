package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"example.com/omni/internal/auth"
)

// OAuth 2.1 for AI clients. omni is the authorization server for its own MCP
// endpoint: a client discovers it (RFC 9728, RFC 8414), registers itself
// (RFC 7591), runs an authorization-code flow with PKCE in the person's
// browser, and presents the resulting bearer on POST /mcp. Sign-in itself is
// the existing login (SSO or email); this file only issues and redeems.
// The flow's handlers are in oauthflow.go, registration in oauthregister.go,
// tokens in oauthtoken.go and self-service revocation in oauthgrants.go.

// oauthResourcePath is the protected resource: the MCP endpoint. Tokens are
// audience-bound to it (RFC 8707).
const oauthResourcePath = "/mcp"

// oauthServer is the OAuth endpoints' shared state.
type oauthServer struct {
	oauthMetadata
	store oauthStore
	log   *slog.Logger
	// oidc is the login handler: it lists the sign-in connections and seals
	// the pending authorization with its cookie key.
	oidc *oidcHandler
	// authenticate verifies the session credential a sign-in left behind, the
	// same check the bearer middleware runs.
	authenticate func(ctx context.Context, token string) (auth.User, error)
	// issuer signs access tokens (IssueFor), the same Issuer that signs
	// sessions, so the bearer middleware verifies them unchanged.
	issuer *auth.Issuer
	// userState is the person's current permission_version, or an error for a
	// disabled or deleted account (versionLookup).
	userState func(ctx context.Context, userID string) (int, error)
	// auditDB receives the trail rows; nil records nothing.
	auditDB adminAuditDB
	// appsDomain is the lowercased OMNI_APPS_DOMAIN: the domain group apps
	// take their hosts from. Empty means group apps are off.
	appsDomain string
	// appClientOrigin answers, for an OAuth client id, the origin of the
	// group app that client belongs to, ok=false when the client is not an
	// app's client. Nil behaves like empty: no client is an app's.
	appClientOrigin func(ctx context.Context, clientID string) (origin string, ok bool, err error)
	// appClientGroup answers, for an OAuth client id, the name of the group
	// whose app the client belongs to, ok=false when the client is not an
	// app's client. The consent page names that group for an app's client.
	appClientGroup func(ctx context.Context, clientID string) (name string, ok bool, err error)
}

// oauthMetadata holds the public origin the discovery documents derive from.
type oauthMetadata struct {
	origin string // the configured public origin (OAUTH_REDIRECT_BASE), no trailing slash
}

func newOAuthMetadata(origin string) oauthMetadata {
	return oauthMetadata{origin: strings.TrimRight(strings.TrimSpace(origin), "/")}
}

// resource is the canonical resource identifier: <origin>/mcp.
func (m oauthMetadata) resource() string { return m.origin + oauthResourcePath }

// resourceMetadataURL is where the protected resource document is served.
func (m oauthMetadata) resourceMetadataURL() string {
	return m.origin + "/.well-known/oauth-protected-resource"
}

// protectedResource serves GET /.well-known/oauth-protected-resource
// (RFC 9728). Unauthenticated.
func (m oauthMetadata) protectedResource(w http.ResponseWriter, r *http.Request) {
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 m.resource(),
		"authorization_servers":    []string{m.origin},
		"bearer_methods_supported": []string{"header"},
	})
}

// authorizationServer serves GET /.well-known/oauth-authorization-server
// (RFC 8414). Unauthenticated.
func (m oauthMetadata) authorizationServer(w http.ResponseWriter, r *http.Request) {
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                m.origin,
		"authorization_endpoint":                m.origin + "/oauth/authorize",
		"token_endpoint":                        m.origin + "/oauth/token",
		"registration_endpoint":                 m.origin + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// challenge wraps the MCP handler chain so a 401 from the bearer gate
// carries the WWW-Authenticate pointer a client follows to find the
// authorization server without configuration.
func (m oauthMetadata) challenge(next http.Handler) http.Handler {
	value := `Bearer resource_metadata="` + m.resourceMetadataURL() + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&challengeWriter{ResponseWriter: w, value: value}, r)
	})
}

// challengeWriter adds the challenge header when the status is 401.
type challengeWriter struct {
	http.ResponseWriter
	value string
}

func (c *challengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized {
		c.Header().Set("WWW-Authenticate", c.value)
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *challengeWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// writeOAuthJSON writes an OAuth response body; token and error responses
// must never be cached (RFC 6749 §5.1).
func writeOAuthJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// underAppsDomain reports whether host is the apps domain itself or a host
// beneath it — an address the group apps own. An empty domain (group apps
// off) answers false for every host.
func underAppsDomain(host, appsDomain string) bool {
	if appsDomain == "" {
		return false
	}
	host = strings.ToLower(host)
	return host == appsDomain || strings.HasSuffix(host, "."+appsDomain)
}

// originOf returns u's origin — lowercased scheme, host and port, the port
// dropped when it is the scheme's default — so two spellings of one origin
// compare equal.
func originOf(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		return strings.ToLower(u.Scheme) + "://" + host
	}
	if port != "" {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// hostPort returns u's host with its non-default port, lowercased: the two
// spellings of one host:port compare equal whatever the scheme.
func hostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		return host
	}
	if port != "" {
		host += ":" + port
	}
	return host
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni/plugin"
)

// Handler API (v1). Every handler speaks JSON over the reverse-RPC shim;
// errors are plain fmt.Errorf so the server surfaces the message.
//
//	auth.describe        {}                                              -> {connections: [...]}
//	auth.resolve         {provider, subject, email, verified}           -> {user_id, kind}
//	auth.email.start     {email}                                         -> {ok}
//	auth.email.complete  {email, code}                                   -> {user_id, kind} (first factor; mint happens server-side)
//	auth.email.sign.start    {email}                                     -> {ok}
//	auth.email.sign.complete {email, code}                               -> {email, purpose: "sign"} (proves the inbox; no user resolved)
//	auth.oidc.begin      {connection, state, verifier, redirect_url, fresh?} -> {url}
//	auth.oidc.complete   {connection, code, verifier, redirect_url}     -> {provider, subject, email, verified, link_by_email, auth_time?, name?, given_name?, family_name?}
//	auth.scim.request    {connection, method, path, query, ...}         -> {status, etag, body}
//	ad/local/totp/webauthn/saml.*  (stubs)                               -> error: not implemented
//
// Mint discipline: NO handler mints JWTs or API keys. Handlers resolve
// identity only; the server's mintCredential (cmd/omni/oidc.go) signs.
// A plugin that could sign would not need the server at all — that is
// the line this file holds.

// engine bundles the plugin's collaborators for handlers.
type engine struct {
	registry *Registry
	resolver *Resolver
	email    *emailDriver
}

// registerHandlers attaches every handler to p.
func (e *engine) registerHandlers(p *plugin.Plugin) {
	p.Handle("auth.describe", e.describe)
	// Resolution trusts its body (a verified identity, an email to send a
	// code to), so only the server's login handlers may call these. The
	// server's proxy also refuses auth.* to clients; this is the second
	// lock, in case a proxy ever relays one.
	p.Handle("auth.resolve", plugin.RequireServer(e.resolve))
	p.Handle("auth.email.start", plugin.RequireServer(e.emailStart))
	p.Handle("auth.email.complete", plugin.RequireServer(e.emailComplete))
	p.Handle("auth.email.sign.start", plugin.RequireServer(e.emailSignStart))
	p.Handle("auth.email.sign.complete", plugin.RequireServer(e.emailSignComplete))
	p.Handle("auth.oidc.begin", plugin.RequireServer(e.oidcBegin))
	p.Handle("auth.oidc.complete", plugin.RequireServer(e.oidcComplete))
	// SCIM push provisioning: the server's /scim/v2 route dispatches
	// here with its own identity after authenticating the connection's
	// bearer. The body is IdP-controlled, so the handler answers
	// in-envelope errors (400/404/409/412), never Go errors, for
	// malformed input.
	p.Handle("auth.scim.request", plugin.RequireServer(e.scimRequest))
	// Stub namespaces: registered so the names are taken and the refusal
	// is explicit, not a confusing 503 "no plugin registered".
	p.Handle("auth.ad.login", stubRefusal("ad"))
	p.Handle("auth.local.login", stubRefusal("local"))
	p.Handle("auth.totp.enroll", stubRefusal("totp"))
	p.Handle("auth.totp.verify", stubRefusal("totp"))
	p.Handle("auth.webauthn.register", stubRefusal("webauthn"))
	p.Handle("auth.webauthn.authenticate", stubRefusal("webauthn"))
	p.Handle("auth.saml.login", stubRefusal("saml"))
}

func stubRefusal(name string) plugin.HandleFunc {
	return func(_ context.Context, _ []byte) ([]byte, error) {
		return nil, fmt.Errorf("%s: phase-4 stub — not implemented until a customer asks for it", name)
	}
}

func (e *engine) describe(_ context.Context, _ []byte) ([]byte, error) {
	return json.Marshal(map[string]any{"connections": e.registry.List()})
}

type resolveRequest struct {
	Provider string `json:"provider"`
	Subject  string `json:"subject"`
	Email    string `json:"email"`
	Verified bool   `json:"verified"`
}

// resolve is the shared issuance gate every driver funnels through: it
// runs FindOrLink and returns the Users row. The caller (today the
// server's thin /auth router, Phase-1 follow-up) mints the bearer —
// this handler never signs anything.
func (e *engine) resolve(ctx context.Context, body []byte) ([]byte, error) {
	var req resolveRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.resolve: malformed request: %w", err)
	}
	req.Provider = strings.TrimSpace(req.Provider)
	req.Subject = strings.TrimSpace(req.Subject)
	req.Email = strings.TrimSpace(req.Email)
	if req.Provider == "" || req.Subject == "" || req.Email == "" || !req.Verified {
		return nil, fmt.Errorf("auth.resolve: provider, subject, and a verified email are all required")
	}
	drv := e.registry.Get(req.Provider)
	if drv == nil {
		// Not ours to resolve (the server's built-in Google provider, say):
		// UNSUPPORTED tells the server to resolve it itself.
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.resolve: unknown connection %q", req.Provider)
	}
	if req.Provider == "email" {
		// An email identity is proven only by a code (auth.email.complete),
		// never asserted by a caller.
		return nil, fmt.Errorf("auth.resolve: email identities resolve through auth.email.complete")
	}
	linkByEmail := false
	if d, ok := drv.(*oidcDriver); ok {
		linkByEmail = d.spec.LinkByEmail
	}
	userID, kind, err := e.resolver.FindOrLink(ctx, VerifiedIdentity{
		Provider:      req.Provider,
		Subject:       req.Subject,
		Email:         req.Email,
		EmailVerified: true,
		LinkByEmail:   linkByEmail,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"user_id": userID, "kind": kind})
}

type oidcBeginRequest struct {
	Connection  string `json:"connection"`
	State       string `json:"state"`
	Verifier    string `json:"verifier"`
	RedirectURL string `json:"redirect_url"`
	Fresh       bool   `json:"fresh"` // make the provider authenticate the person again
}

// oidcBegin starts the upstream authorization-code flow for one OIDC
// connection: it returns the provider's consent URL for the server's
// thin /auth router to redirect to. The redirect URL is the server's own
// callback (it owns OAUTH_REDIRECT_BASE); the plugin never derives it.
func (e *engine) oidcBegin(_ context.Context, body []byte) ([]byte, error) {
	var req oidcBeginRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.oidc.begin: malformed request: %w", err)
	}
	req.Connection = strings.ToLower(strings.TrimSpace(req.Connection))
	if req.Connection == "" || strings.TrimSpace(req.State) == "" ||
		strings.TrimSpace(req.Verifier) == "" || strings.TrimSpace(req.RedirectURL) == "" {
		return nil, fmt.Errorf("auth.oidc.begin: connection, state, verifier, and redirect_url are all required")
	}
	drv := e.registry.Get(req.Connection)
	if drv == nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.oidc.begin: unknown connection %q", req.Connection)
	}
	d, ok := drv.(*oidcDriver)
	if !ok {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.oidc.begin: connection %q is not an OIDC connection", req.Connection)
	}
	u, err := d.AuthCodeURL(req.State, req.Verifier, req.RedirectURL, req.Fresh)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"url": u})
}

type oidcCompleteRequest struct {
	Connection  string `json:"connection"`
	Code        string `json:"code"`
	Verifier    string `json:"verifier"`
	RedirectURL string `json:"redirect_url"`
}

// oidcComplete finishes the upstream flow: it exchanges the code for a
// verified identity and returns it — never a user (resolution via
// auth.resolve and minting stay server-side). A verification failure is
// an error, never a partial identity.
func (e *engine) oidcComplete(ctx context.Context, body []byte) ([]byte, error) {
	var req oidcCompleteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.oidc.complete: malformed request: %w", err)
	}
	req.Connection = strings.ToLower(strings.TrimSpace(req.Connection))
	if req.Connection == "" || strings.TrimSpace(req.Code) == "" ||
		strings.TrimSpace(req.Verifier) == "" || strings.TrimSpace(req.RedirectURL) == "" {
		return nil, fmt.Errorf("auth.oidc.complete: connection, code, verifier, and redirect_url are all required")
	}
	drv := e.registry.Get(req.Connection)
	if drv == nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.oidc.complete: unknown connection %q", req.Connection)
	}
	d, ok := drv.(*oidcDriver)
	if !ok {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.oidc.complete: connection %q is not an OIDC connection", req.Connection)
	}
	id, err := d.Exchange(ctx, req.Code, req.Verifier, req.RedirectURL)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"provider":      id.Provider,
		"subject":       id.Subject,
		"email":         id.Email,
		"verified":      id.EmailVerified,
		"link_by_email": id.LinkByEmail,
	}
	if id.AuthTime > 0 {
		out["auth_time"] = id.AuthTime
	}
	for claim, text := range map[string]string{"name": id.Name, "given_name": id.GivenName, "family_name": id.FamilyName} {
		if text != "" {
			out[claim] = text
		}
	}
	return json.Marshal(out)
}

type emailStartRequest struct {
	Email string `json:"email"`
}

func (e *engine) emailStart(ctx context.Context, body []byte) ([]byte, error) {
	var req emailStartRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.email.start: malformed request: %w", err)
	}
	if e.email == nil {
		return nil, fmt.Errorf("auth.email.start: email driver is not enabled")
	}
	if err := e.email.Start(ctx, req.Email); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": true})
}

type emailCompleteRequest struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

// emailComplete verifies the code and resolves the user. Like resolve,
// it returns identity only — minting stays server-side.
func (e *engine) emailComplete(ctx context.Context, body []byte) ([]byte, error) {
	var req emailCompleteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.email.complete: malformed request: %w", err)
	}
	if e.email == nil {
		return nil, fmt.Errorf("auth.email.complete: email driver is not enabled")
	}
	id, err := e.email.Verify(ctx, req.Email, req.Code)
	if err != nil {
		return nil, err
	}
	userID, kind, err := e.resolver.FindOrLink(ctx, id)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"user_id": userID, "kind": kind})
}

// emailSignStart sends a signing code to the address the server names: the
// signed-in account's own stored one. It is a handler of its own rather than a
// field on auth.email.start, so a server asking an older plugin gets "no
// handler" and never a login code.
func (e *engine) emailSignStart(ctx context.Context, body []byte) ([]byte, error) {
	var req emailStartRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.email.sign.start: malformed request: %w", err)
	}
	if e.email == nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.email.sign.start: email driver is not enabled")
	}
	if err := e.email.StartSign(ctx, req.Email); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": true})
}

// emailSignComplete checks a signing code and answers the address it proved.
//
// **invariant:** it resolves no user, so completing a signing code never links
// an identity or creates an account.
func (e *engine) emailSignComplete(_ context.Context, body []byte) ([]byte, error) {
	var req emailCompleteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.email.sign.complete: malformed request: %w", err)
	}
	if e.email == nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "auth.email.sign.complete: email driver is not enabled")
	}
	email, err := e.email.VerifySign(req.Email, req.Code)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"email": email, "purpose": purposeSign})
}

package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// stateCookie carries the per-flow CSRF state, PKCE verifier, and post-login
// redirect between the login and callback requests. It is HMAC-sealed, HttpOnly,
// single-use, and scoped to /auth/.
const stateCookie = "omni_oauth"

// errSSONotAllowed marks a verified identity that resolves to no user and is not
// eligible for auto-create — answered with 403, never a 500.
var errSSONotAllowed = errors.New("oidc: no user for identity and auto-create not permitted")

// oidcHandler serves the browser SSO endpoints: GET /auth/{provider}/login starts
// the OAuth2 authorization-code flow and GET /auth/{provider}/callback completes
// it, linking the verified identity to a Users row and issuing a JWT.
//
// **invariant:** a JWT is issued only after the callback verifies the flow's
// state cookie (CSRF) and the provider verifies the ID token; an unverified or
// state-mismatched callback never reaches Issue.
type oidcHandler struct {
	providers     map[string]*auth.OIDCProvider
	issuer        *auth.Issuer
	pool          *pgxpool.Pool
	allowRedirect []string // additional permitted redirect prefixes (loopback is always allowed)
	appsDomain    string   // lowercased OMNI_APPS_DOMAIN: its hosts are group app hosts, refused unless allow-listed
	cookieKey     []byte   // per-process HMAC key sealing the state cookie
	log           *slog.Logger
	// redirectBase is the server's public origin (OAUTH_REDIRECT_BASE);
	// the callback URL handed to the plugin's auth.oidc.begin per flow
	// derives from it. Empty means no browser flow can start.
	redirectBase string
	// dispatch routes to the auth plugin's auth.resolve handler when the
	// plugin is connected. Nil (tests, plugin absent) means the local
	// findOrLink path below — today's behavior, unchanged.
	dispatch *engine.PluginRouter
	// signing finishes callbacks of signing flows (signing.go), which share
	// the provider's one registered callback URL with sign-in. Nil: none.
	signing *signingHandler
}

// oauthState is the sealed state-cookie payload for one in-flight login.
// TokenType records the credential the caller asked for at /login time so the
// callback honors it from the sealed cookie, not a spoofable callback query arg.
type oauthState struct {
	State     string `json:"s"`
	Verifier  string `json:"v"`
	Redirect  string `json:"r"`
	TokenType string `json:"t,omitempty"` // "apikey" = long-lived per-user key; "" = session JWT

	// The rest belongs to a signing flow (signing.go); all zero for a login.
	Purpose    string `json:"p,omitempty"` // signPurpose, or "" = login
	UserID     string `json:"u,omitempty"` // the account that started the flow
	Version    int    `json:"n,omitempty"` // its permission version at the start
	Connection string `json:"c,omitempty"` // the connection the flow was sent to
	Started    int64  `json:"i,omitempty"` // Unix time of the redirect to the provider
}

// stateMatches reports whether r returns the state st was sealed with. An
// empty state never matches: other payloads are sealed with the same key.
func stateMatches(st oauthState, r *http.Request) bool {
	return st.State != "" && subtle.ConstantTimeCompare([]byte(st.State), []byte(r.URL.Query().Get("state"))) == 1
}

// newOIDCHandler builds the SSO handler from server configuration. The
// thin router mounts whenever OAUTH_REDIRECT_BASE is set — even with no
// legacy env provider, so plugin-only connections can start their flow.
// Legacy env providers (today only Google) keep working only while the
// plugin has no connection of that name; a plugin connection wins on
// collision. It returns ok=false when no redirect base is configured, so
// the caller mounts no dead endpoints. Add a provider by reading its
// client secret in Secrets here — the flow itself is provider-agnostic.
//
// Non-secret values (OAUTH_REDIRECT_BASE, OAUTH_ALLOWED_REDIRECTS, the
// public GOOGLE_OAUTH_CLIENT_ID) come from cfg (ini + defaults); only
// the Google client secret (googleClientSecret, from the secrets file) is a
// secret.
func newOIDCHandler(ctx context.Context, pool *pgxpool.Pool, issuer *auth.Issuer, log *slog.Logger, cfg serverConfig, googleClientSecret string) (*oidcHandler, bool) {
	redirectBase := strings.TrimRight(strings.TrimSpace(cfg.OAuthRedirectBase), "/")
	providers := map[string]*auth.OIDCProvider{}

	if id, secret := cfg.GoogleOAuthClientID, googleClientSecret; id != "" && secret != "" {
		switch {
		case redirectBase == "":
			log.Warn("oidc: GOOGLE_OAUTH_CLIENT_ID set but OAUTH_REDIRECT_BASE is empty; skipping google")
		default:
			p, err := auth.NewOIDCProvider(ctx, auth.ProviderConfig{
				Name:         "google",
				IssuerURL:    "https://accounts.google.com",
				ClientID:     id,
				ClientSecret: secret,
				Scopes:       []string{"email", "profile"},
			}, redirectBase+"/auth/google/callback")
			if err != nil {
				log.Error("oidc: google provider init failed", "err", err)
			} else {
				providers["google"] = p
			}
		}
	}

	if redirectBase == "" {
		return nil, false
	}

	// Env providers are deprecated: the auth plugin owns every identity
	// connection. See docs/kb/plugins/auth/auth.md "Cutover runbook".
	if len(providers) > 0 {
		log.Warn("oidc: legacy env OIDC providers are deprecated — move each connection into the auth plugin (see the cutover runbook in docs/kb/plugins/auth/auth.md); the plugin wins on name collision")
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &oidcHandler{
		providers:     providers,
		issuer:        issuer,
		pool:          pool,
		allowRedirect: splitNonEmpty(cfg.OAuthAllowedRedirects),
		appsDomain:    strings.ToLower(strings.TrimSpace(cfg.AppsDomain)),
		cookieKey:     key,
		redirectBase:  redirectBase,
		log:           log,
	}, true
}

// providerNames returns the configured provider ids, sorted, for logging.
func (h *oidcHandler) providerNames() []string {
	names := make([]string, 0, len(h.providers))
	for n := range h.providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// setSignInCookie writes the sign-in state cookie for the public origin's
// scheme: __Host- prefixed with Path=/ on https — a host under
// OMNI_APPS_DOMAIN then cannot plant it for the main host — and the bare
// name scoped to /auth/ on http, exactly as before. maxAge -1 clears it.
func (h *oidcHandler) setSignInCookie(w http.ResponseWriter, value string, maxAge int) {
	c := &http.Cookie{
		Name:     hostPrefixedCookie(h.redirectBase, stateCookie),
		Value:    value,
		Path:     "/auth/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
	if httpsOrigin(h.redirectBase) {
		c.Path = "/" // __Host- requires Path=/ and forbids Domain
	}
	http.SetCookie(w, c)
}

// login starts the flow: it stores a sealed state cookie and redirects the
// browser to the provider's consent screen. When the name is a plugin
// connection (auth.describe lists it enabled), the consent URL comes from
// the plugin's auth.oidc.begin — the server only seals state + PKCE and
// redirects. Otherwise the legacy env table serves it; a plugin connection
// wins on collision. Unknown names 404.
func (h *oidcHandler) login(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	redirect := r.URL.Query().Get("redirect")
	if redirect != "" && !h.redirectAllowed(redirect) {
		http.Error(w, "redirect not allowed", http.StatusBadRequest)
		return
	}
	state := randToken()
	verifier := oauth2.GenerateVerifier()
	st := oauthState{State: state, Verifier: verifier, Redirect: redirect, TokenType: r.URL.Query().Get("token_type")}
	sealed := h.sealState(st)
	if h.servesPlugin(r.Context(), name) {
		h.setSignInCookie(w, sealed, int((10 * time.Minute).Seconds()))
		u, err := h.beginPluginFlow(r.Context(), name, state, verifier, h.callbackRedirectURL(name), false)
		if err != nil {
			if isPluginAbsent(err) {
				h.legacyLogin(w, r, name, st, sealed)
				return
			}
			h.log.Warn("oidc: auth.oidc.begin failed", "connection", name, "err", err)
			http.Error(w, "authentication failed", http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, u, http.StatusFound)
		return
	}
	h.legacyLogin(w, r, name, st, sealed)
}

// legacyLogin runs the env-provider flow for name, 404ing unknown names.
// st/sealed carry the already-generated state cookie payload.
func (h *oidcHandler) legacyLogin(w http.ResponseWriter, r *http.Request, name string, st oauthState, sealed string) {
	provider, ok := h.providers[name]
	if !ok {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}
	h.setSignInCookie(w, sealed, int((10 * time.Minute).Seconds()))
	http.Redirect(w, r, provider.AuthCodeURL(st.State, st.Verifier), http.StatusFound)
}

// servesPlugin reports whether name is an enabled plugin connection. Any
// describe fault (absent plugin, error) means no — the caller falls back
// to the legacy table.
func (h *oidcHandler) servesPlugin(ctx context.Context, name string) bool {
	if h.dispatch == nil || strings.TrimSpace(name) == "" {
		return false
	}
	names, err := h.pluginConnectionNames(ctx)
	if err != nil {
		return false
	}
	return names[name]
}

// callback completes the flow: it verifies the state cookie, exchanges the code
// for a verified identity, resolves it to a user, and returns a JWT.
//
// When the name is a plugin connection the code is verified by the
// plugin's auth.oidc.complete; otherwise the legacy env provider exchanges
// it. Either way the cookie is verified first — a bad cookie never
// dispatches — and resolution (resolveIdentity) → mint → audit run
// unchanged afterwards. A plugin connection wins on collision.
//
// **invariant:** a signing flow's state is handled by the signing handler
// alone and never signs anyone in; a login's state never mints a proof.
func (h *oidcHandler) callback(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	// The state cookie is single-use — clear it however this request ends.
	h.setSignInCookie(w, "", -1)

	if st, ok := h.signState(r); ok {
		h.signing.oidcCallback(w, r, name, st)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "provider error: " + e, Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "provider error: "+e, http.StatusBadRequest)
		return
	}
	cookie, err := r.Cookie(hostPrefixedCookie(h.redirectBase, stateCookie))
	if err != nil {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "missing oauth state cookie", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "missing oauth state cookie", http.StatusBadRequest)
		return
	}
	st, ok := h.openState(cookie.Value)
	if !ok || st.Purpose != "" || !stateMatches(st, r) {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "oauth state mismatch", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "oauth state mismatch", http.StatusBadRequest)
		return
	}
	if h.servesPlugin(r.Context(), name) {
		h.pluginCallback(w, r, name, st)
		return
	}
	provider, ok := h.providers[name]
	if !ok {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}
	id, err := provider.Exchange(r.Context(), r.URL.Query().Get("code"), st.Verifier)
	if err != nil {
		h.log.Warn("oidc: exchange failed", "provider", provider.Name(), "err", err)
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "code exchange failed", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "authentication failed", http.StatusBadGateway)
		return
	}
	if !id.EmailVerified {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "email not verified with provider", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "email not verified with provider", http.StatusForbidden)
		return
	}
	user, err := h.resolveIdentity(r.Context(), provider.Name(), id)
	switch {
	case errors.Is(err, errSSONotAllowed):
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "no account for this identity", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "no account for this identity", http.StatusForbidden)
		return
	case err != nil:
		h.log.Error("oidc: find-or-link failed", "err", err)
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "find-or-link failed", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	token, err := h.mintCredential(r.Context(), st.TokenType, user, id.Email)
	if errors.Is(err, errNotHuman) || errors.Is(err, errAccountDisabled) {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Result: "denied", Message: "sign-in refused: " + err.Error(), Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "no account for this identity", http.StatusForbidden)
		return
	}
	if err != nil {
		h.log.Error("oidc: mint credential failed", "tokenType", st.TokenType, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Message: "sso login via " + provider.Name(), Source: "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
	h.fillEmptyName(r, user, provider.Name(), id.Names)
	h.finishLogin(w, r, st, token)
}

// finishLogin hands the minted credential to the caller: the OAuth consent
// page picks it up from a short-lived cookie (never a URL), any other
// redirect target carries it per appendToken, and with no target it is shown
// for copying.
func (h *oidcHandler) finishLogin(w http.ResponseWriter, r *http.Request, st oauthState, token string) {
	switch {
	case st.Redirect == oauthContinuePath:
		setOAuthSession(w, token, h.redirectBase)
		http.Redirect(w, r, oauthContinuePath, http.StatusFound)
	case st.Redirect != "":
		http.Redirect(w, r, appendToken(h.redirectBase, st.Redirect, token), http.StatusFound)
	default:
		h.renderToken(w, token)
	}
}

// pluginCallback completes the flow for a plugin connection: the code is
// verified by auth.oidc.complete, then resolution → mint → audit run the
// existing path unchanged. A completion failure is a failed login, never
// a fallback to a second resolver.
func (h *oidcHandler) pluginCallback(w http.ResponseWriter, r *http.Request, name string, st oauthState) {
	pid, err := h.completePluginFlow(r.Context(), name, r.URL.Query().Get("code"), st.Verifier, h.callbackRedirectURL(name))
	if err != nil {
		h.log.Warn("oidc: auth.oidc.complete failed", "connection", name, "err", err)
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "code exchange failed", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "authentication failed", http.StatusBadGateway)
		return
	}
	if !pid.Verified {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "email not verified with provider", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "email not verified with provider", http.StatusForbidden)
		return
	}
	provider := pid.Provider
	if strings.TrimSpace(provider) == "" {
		provider = name
	}
	id := auth.Identity{Subject: pid.Subject, Email: pid.Email, EmailVerified: pid.Verified}
	user, err := h.resolveIdentity(r.Context(), provider, id)
	switch {
	case errors.Is(err, errSSONotAllowed):
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "no account for this identity", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "no account for this identity", http.StatusForbidden)
		return
	case err != nil:
		h.log.Error("oidc: find-or-link failed", "err", err)
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "find-or-link failed", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	token, err := h.mintCredential(r.Context(), st.TokenType, user, id.Email)
	if errors.Is(err, errNotHuman) || errors.Is(err, errAccountDisabled) {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Result: "denied", Message: "sign-in refused: " + err.Error(), Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "no account for this identity", http.StatusForbidden)
		return
	}
	if err != nil {
		h.log.Error("oidc: mint credential failed", "tokenType", st.TokenType, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Message: "sso login via " + provider, Source: "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
	h.fillEmptyName(r, user, provider, auth.ProfileNames{Name: pid.Name, Given: pid.GivenName, Family: pid.FamilyName})
	h.finishLogin(w, r, st, token)
}

// errNotHuman refuses to mint for a non-human account. A plugin service
// account must never sign in: a token for it would carry kind "plugin",
// which bypasses role checks.
var errNotHuman = errors.New("oidc: sign-in issues credentials only for human accounts")

// mintCredential produces the bearer the client gets back. "apikey" yields a
// long-lived per-user API key (the native/desktop path — it outlives the 15-minute
// JWT TTL, so a desktop session needs no refresh); anything else yields a session
// JWT (the web path).
func (h *oidcHandler) mintCredential(ctx context.Context, tokenType string, user auth.User, email string) (string, error) {
	if user.Kind != "human" {
		return "", errNotHuman
	}
	// A session token carries the account's current permission version,
	// so it stays valid until the next grant change or sign-out-everywhere;
	// a disabled account gets nothing. (A nil pool is the token-only test
	// handler.)
	if h.pool != nil {
		version, err := accountState(ctx, h.pool, user.ID)
		if err != nil {
			return "", err
		}
		user.PermissionVersion = version
	}
	if tokenType == "apikey" {
		return h.mintAPIKey(ctx, user.ID, email)
	}
	return h.issuer.Issue(user)
}

// mintAPIKey issues a fresh per-user API key valid for 90 days and stores its
// hash in the same apikeys table apiKeyLookup authenticates against, so the key
// works immediately. The raw key is returned once and never persisted.
func (h *oidcHandler) mintAPIKey(ctx context.Context, userID, email string) (string, error) {
	raw, hash, err := auth.GenerateAPIKey()
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("garnish desktop — %s — %s", email, time.Now().Format("2006-01-02"))
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO apikeys (user_id, key_hash, name, expires_at)
		      VALUES ($1::uuid, $2, $3, now() + interval '90 days')`,
		userID, hash, name); err != nil {
		return "", fmt.Errorf("oidc: mint api key: %w", err)
	}
	auditAdmin(ctx, h.pool, h.log, adminAuditEvent{Action: "apikey.issue", ResourceType: "apikeys", Message: name, Source: "auth", ActorID: userID})
	return raw, nil
}

// findOrLink resolves a verified OIDC identity to the Users row to mint a JWT
// for, trying in order: an existing (provider, subject) link; auto-create
// when the DB signup policy admits the email's domain or exact address.
// Otherwise it returns
// errSSONotAllowed. Linking by email is never done here — that is a plugin
// decision only (link_by_email per connection, enforced by the plugin's
// auth.resolve). The local fallback is deliberately narrower than the
// plugin path: it only ever reuses an explicit link or creates a new user.
//
// **invariant:** findOrLink never links an existing user by email alone;
// an identity without a (provider, subject) row resolves only to a newly
// created user (or not at all).
func (h *oidcHandler) findOrLink(ctx context.Context, provider string, id auth.Identity) (auth.User, error) {
	// 1. Already linked on the stable (provider, subject) pair.
	var userID, kind string
	err := h.pool.QueryRow(ctx,
		`SELECT u.id::text, u.kind
		   FROM oauthidentities oi JOIN users u ON u.id = oi.user_id
		  WHERE oi.provider = $1 AND oi.subject = $2`,
		provider, id.Subject).Scan(&userID, &kind)
	if err == nil {
		return auth.User{ID: userID, Kind: kind}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return auth.User{}, fmt.Errorf("oidc: identity lookup: %w", err)
	}

	// 2. No link: consult the DB signup policy (deny-overrides over the group
	// tree). The surviving allow rules name where the new user is enrolled.
	address := normalizeEmail(id.Email)
	domain := emailDomain(address)
	if domain == "" {
		return auth.User{}, errSSONotAllowed
	}
	rules, err := h.fetchSignupRules(ctx, domain, address)
	if err != nil {
		return auth.User{}, err
	}
	placements, allowed := resolveSignup(rules)
	if !allowed {
		return auth.User{}, errSSONotAllowed
	}
	err = h.pool.QueryRow(ctx,
		`INSERT INTO users (email, kind) VALUES (lower($1), 'human') RETURNING id::text, kind`,
		id.Email).Scan(&userID, &kind)
	if err != nil {
		return auth.User{}, fmt.Errorf("oidc: create user: %w", err)
	}
	auditAdmin(ctx, h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: userID, Message: "sso auto-created user " + id.Email, Source: "auth", ActorID: userID, ActorKind: kind})
	if err := h.linkIdentity(ctx, userID, provider, id); err != nil {
		return auth.User{}, err
	}
	h.enrollPlacements(ctx, userID, placements)
	return auth.User{ID: userID, Kind: kind}, nil
}

// resolveIdentity is the issuance seam: when the auth plugin is connected
// it resolves the verified identity through the plugin's auth.resolve
// handler (same findOrLink semantics, owned by the plugin). Only when no
// plugin serves auth.resolve (absent, unapproved, restarting) does it fall
// back to the local findOrLink below, which keeps Google working before the
// plugin is installed. Every answer from a connected plugin is final: a
// refusal is a refusal, and a fault is a failed login rather than a second
// opinion from a resolver that may apply different rules. Minting and
// auditing stay here either way, so the trail never depends on which side
// resolved.
//
// **invariant:** resolveIdentity returns a user only for a verified
// identity (EmailVerified must already hold); resolution source never
// weakens that gate.
func (h *oidcHandler) resolveIdentity(ctx context.Context, provider string, id auth.Identity) (auth.User, error) {
	if h.dispatch == nil {
		return h.findOrLink(ctx, provider, id)
	}
	body, _ := json.Marshal(map[string]any{
		"provider": provider,
		"subject":  id.Subject,
		"email":    id.Email,
		"verified": id.EmailVerified,
	})
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.resolve", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
	switch {
	case errors.Is(err, engine.ErrNoHandler), pluginErrorCode(err) == pluginproto.CodeUnsupported:
		// No plugin, or one with no driver for this provider.
		return h.findOrLink(ctx, provider, id)
	case pluginErrorCode(err) == pluginproto.CodeNotAllowed:
		return auth.User{}, errSSONotAllowed
	case err != nil:
		return auth.User{}, fmt.Errorf("oidc: auth.resolve: %w", err)
	}
	var out struct {
		UserID string `json:"user_id"`
		Kind   string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.UserID == "" {
		return auth.User{}, fmt.Errorf("oidc: auth.resolve answered without a user (%v)", err)
	}
	return auth.User{ID: out.UserID, Kind: out.Kind}, nil
}

// pluginErrorCode is the rpc.error code of a plugin's answer, or "" when err
// is not a plugin error.
func pluginErrorCode(err error) string {
	var rpcErr *engine.PluginRPCError
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return ""
}

// emailStartBody is the POST /auth/email/start payload.
type emailStartBody struct {
	Email string `json:"email"`
}

// emailCompleteBody is the POST /auth/email/complete payload. TokenType
// mirrors the OIDC sealed-cookie token_type ("apikey" = 90-day desktop
// key, else session JWT). Unlike the browser flow there is no sealed
// cookie here — the caller is a direct API client asking for its own
// account's bearer, so honoring the field grants no privilege it does
// not already hold by proving inbox control.
type emailCompleteBody struct {
	Email     string `json:"email"`
	Code      string `json:"code"`
	TokenType string `json:"token_type,omitempty"`
}

// emailStart begins an email-OTP login: it dispatches to the auth
// plugin's auth.email.start, which issues the challenge and sends the
// code through comms. 503 when the plugin is absent — the code path,
// not a silent no-op.
func (h *oidcHandler) emailStart(w http.ResponseWriter, r *http.Request) {
	var req emailStartBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	if h.dispatch == nil {
		http.Error(w, "auth plugin not connected", http.StatusServiceUnavailable)
		return
	}
	body, _ := json.Marshal(map[string]any{"email": req.Email})
	dctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if _, err := h.dispatch.Dispatch(dctx, "auth.email.start", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body); err != nil {
		if errors.Is(err, engine.ErrNoHandler) {
			http.Error(w, "auth plugin not connected", http.StatusServiceUnavailable)
			return
		}
		if pluginErrorCode(err) == pluginproto.CodeRateLimited {
			// The address's code budget is spent (or a code is already on
			// its way). Say so plainly: the caller already named the address.
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many codes requested for this address; try again later", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "challenge failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// emailComplete finishes an email-OTP login: it dispatches to the auth
// plugin's auth.email.complete, which verifies the code and resolves the
// user, then mints exactly like the OIDC callback (same credential
// shapes, same audit events) so the trail cannot tell which driver
// issued.
func (h *oidcHandler) emailComplete(w http.ResponseWriter, r *http.Request) {
	var req emailCompleteBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	if h.dispatch == nil {
		http.Error(w, "auth plugin not connected", http.StatusServiceUnavailable)
		return
	}
	body, _ := json.Marshal(map[string]any{"email": req.Email, "code": req.Code})
	dctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.email.complete", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
	if err != nil {
		if errors.Is(err, engine.ErrNoHandler) {
			http.Error(w, "auth plugin not connected", http.StatusServiceUnavailable)
			return
		}
		if pluginErrorCode(err) == pluginproto.CodeNotAllowed {
			// The code was right, but no account exists and signup policy
			// does not admit this address.
			auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "no account for this identity", Source: "auth", RequestIP: r.RemoteAddr})
			http.Error(w, "no account for this identity", http.StatusForbidden)
			return
		}
		h.log.Warn("oidc: auth.email.complete failed", "err", err)
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", Result: "denied", Message: "email otp verify failed", Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}
	var out struct {
		UserID string `json:"user_id"`
		Kind   string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.UserID == "" {
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}
	user := auth.User{ID: out.UserID, Kind: out.Kind}
	token, err := h.mintCredential(r.Context(), req.TokenType, user, req.Email)
	if errors.Is(err, errNotHuman) || errors.Is(err, errAccountDisabled) {
		auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Result: "denied", Message: "email otp refused: " + err.Error(), Source: "auth", RequestIP: r.RemoteAddr})
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.log.Error("oidc: mint credential failed", "tokenType", req.TokenType, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	auditAdmin(r.Context(), h.pool, h.log, adminAuditEvent{Action: "login", ResourceType: "users", ResourceID: user.ID, Message: "email otp login", Source: "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
	if req.TokenType == oauthSessionTokenType {
		// The OAuth sign-in page's script: the session rides a cookie to
		// /oauth/continue instead of being shown.
		setOAuthSession(w, token, h.redirectBase)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "redirect": oauthContinuePath})
		return
	}
	h.renderToken(w, token)
}

// signupRule is one SignupRules row joined to its group's ltree path. An empty
// path/group means the rule is global (NULL group_id) and applies to every group.
// The row's domain column holds a match target: an email domain
// ("example.com"), an exact address ("alice@example.com", recognised by the
// "@"), or "*" for any verified email.
type signupRule struct {
	effect string // "allow" | "deny"
	path   string // group's ltree path; "" = global
	group  string // group_id; "" = global
	role   string // role_id; "" = none
}

// placement is where an admitted signup is enrolled: a group and the role to
// grant there. An empty group means "allowed, no membership" (a global allow).
type placement struct {
	group string
	role  string
}

// fetchSignupRules returns every SignupRules row matching the candidate — the
// row's domain equals the candidate's domain, the candidate's exact address,
// or the "*" wildcard — each carrying its group's ltree path for hierarchy
// resolution.
func (h *oidcHandler) fetchSignupRules(ctx context.Context, domain, address string) ([]signupRule, error) {
	rows, err := h.pool.Query(ctx,
		`SELECT s.effect,
		        COALESCE(g.path::text, ''),
		        COALESCE(s.group_id::text, ''),
		        COALESCE(s.role_id::text, '')
		   FROM signuprules s
		   LEFT JOIN groups g ON g.id = s.group_id
		  WHERE s.domain = $1 OR s.domain = '*' OR s.domain = $2`,
		domain, address)
	if err != nil {
		return nil, fmt.Errorf("oidc: fetch signup rules: %w", err)
	}
	defer rows.Close()
	var out []signupRule
	for rows.Next() {
		var r signupRule
		if err := rows.Scan(&r.effect, &r.path, &r.group, &r.role); err != nil {
			return nil, fmt.Errorf("oidc: scan signup rule: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// resolveSignup applies deny-overrides across the group hierarchy to rules
// already filtered to the candidate (its domain, its exact address, or "*").
// An allow at group G
// survives only if no deny sits at G or any ancestor (a deny's path is a prefix
// of G's) and no global deny exists; deny always wins. Returns the placements an
// admitted signup is enrolled into and whether signup is permitted at all.
func resolveSignup(rules []signupRule) (placements []placement, allowed bool) {
	var denyPaths []string
	for _, r := range rules {
		if r.effect == "deny" {
			denyPaths = append(denyPaths, r.path)
		}
	}
	covered := func(p string) bool {
		for _, d := range denyPaths {
			if pathCovers(d, p) {
				return true
			}
		}
		return false
	}
	for _, r := range rules {
		if r.effect != "allow" || covered(r.path) {
			continue
		}
		placements = append(placements, placement{group: r.group, role: r.role})
		allowed = true
	}
	return placements, allowed
}

// pathCovers reports whether ancestor's ltree path is an ancestor of (or equal
// to) descendant's. An empty ancestor ("" = global) covers everything. ltree
// labels are dot-separated, so coverage is an exact match or a "<ancestor>." prefix.
func pathCovers(ancestor, descendant string) bool {
	if ancestor == "" {
		return true
	}
	return descendant == ancestor || strings.HasPrefix(descendant, ancestor+".")
}

// normalizeEmail lowercases and trims an address into the canonical form
// signup rules and user rows are compared in: the same normalisation the
// auth plugin applies before it compares.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// emailDomain returns the lowercased domain of an email, or "" if malformed.
func emailDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}

// enrollPlacements adds a Memberships row for each placement naming a group and a
// role, de-duplicated. A global allow (empty group) grants no membership; a group
// allow missing a role is a misconfiguration (Memberships requires a role) and is
// skipped with a warning rather than failing the login.
func (h *oidcHandler) enrollPlacements(ctx context.Context, userID string, placements []placement) {
	seen := map[string]bool{}
	for _, p := range placements {
		if p.group == "" {
			continue
		}
		if p.role == "" {
			h.log.Warn("oidc: signup allow rule has no role; user created without membership", "user", userID, "group", p.group)
			continue
		}
		key := p.group + "/" + p.role
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := h.pool.Exec(ctx,
			`INSERT INTO memberships (user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`,
			userID, p.group, p.role); err != nil {
			h.log.Error("oidc: enroll membership failed", "user", userID, "group", p.group, "err", err)
		}
	}
}

// linkIdentity records the (provider, subject) → user link, idempotently.
func (h *oidcHandler) linkIdentity(ctx context.Context, userID, provider string, id auth.Identity) error {
	_, err := h.pool.Exec(ctx,
		`INSERT INTO oauthidentities (user_id, provider, subject, email)
		      VALUES ($1::uuid, $2, $3, $4)
		 ON CONFLICT (provider, subject) DO NOTHING`,
		userID, provider, id.Subject, id.Email)
	if err != nil {
		return fmt.Errorf("oidc: link identity: %w", err)
	}
	return nil
}

// redirectAllowed gates the post-login redirect target. Loopback addresses are
// always permitted (RFC 8252 native-app pattern); any other target must match a
// configured OAUTH_ALLOWED_REDIRECTS prefix. An open redirect here would leak the
// minted JWT, so the default is closed. A host under OMNI_APPS_DOMAIN is an app
// host: only an allow-listed one receives the hand-off, never a group app.
func (h *oidcHandler) redirectAllowed(redirect string) bool {
	if redirect == oauthContinuePath {
		return true // the OAuth consent page on this server, reached with a cookie not a token
	}
	target, err := url.Parse(redirect)
	if err != nil {
		return false
	}
	if isLoopbackRedirect(redirect) {
		return true
	}
	if underAppsDomain(target.Hostname(), h.appsDomain) {
		// The apps domain or a host beneath it: the legacy token hand-off
		// must never deliver a credential to a group app, so only an exact
		// OAUTH_ALLOWED_REDIRECTS entry admits one.
		for _, allowed := range h.allowRedirect {
			if redirectMatches(target, allowed) {
				return true
			}
		}
		return false
	}
	for _, allowed := range h.allowRedirect {
		if redirectMatches(target, allowed) {
			return true
		}
	}
	return false
}

// redirectMatches reports whether target falls under one allow-list entry:
// the same scheme and host exactly, and a path at or below the entry's.
// Comparing parsed parts, not string prefixes, keeps an entry written
// without a trailing slash ("https://app.codega.io") from also admitting
// https://app.codega.io.evil.com or https://app.codega.io@evil.com, either
// of which would receive the minted token.
func redirectMatches(target *url.URL, allowed string) bool {
	a, err := url.Parse(strings.TrimSpace(allowed))
	if err != nil || a.Scheme == "" || a.Host == "" {
		return false
	}
	if target.User != nil || target.Opaque != "" {
		return false
	}
	if !strings.EqualFold(target.Scheme, a.Scheme) || !strings.EqualFold(target.Host, a.Host) {
		return false
	}
	dir := strings.TrimSuffix(a.Path, "/")
	return target.Path == dir || strings.HasPrefix(target.Path, dir+"/") || (dir == "" && target.Path == "")
}

// sealState HMAC-signs the state payload into a cookie value.
func (h *oidcHandler) sealState(st oauthState) string {
	payload, _ := json.Marshal(st)
	return h.sealBytes(payload)
}

// sealBytes HMAC-signs an arbitrary payload into a cookie value; the OAuth
// authorization server seals its pending authorization the same way.
func (h *oidcHandler) sealBytes(payload []byte) string {
	mac := hmac.New(sha256.New, h.cookieKey)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// openState verifies and decodes a sealed state cookie.
func (h *oidcHandler) openState(cookie string) (oauthState, bool) {
	payload, ok := h.openBytes(cookie)
	if !ok {
		return oauthState{}, false
	}
	var st oauthState
	if err := json.Unmarshal(payload, &st); err != nil {
		return oauthState{}, false
	}
	return st, true
}

// openBytes verifies a sealed cookie value and returns its payload.
func (h *oidcHandler) openBytes(cookie string) ([]byte, bool) {
	payloadB64, sigB64, ok := strings.Cut(cookie, ".")
	if !ok {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, h.cookieKey)
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	return payload, true
}

// tokenPage is the fallback shown when no redirect target is supplied — the user
// copies the bearer token into their client by hand.
var tokenPage = template.Must(template.New("token").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>omni — signed in</title></head>
<body style="font-family:system-ui;max-width:40rem;margin:3rem auto">
<h1>Signed in</h1>
<p>Copy this bearer token into your client:</p>
<textarea readonly rows="6" style="width:100%">{{.}}</textarea>
</body></html>`))

func (h *oidcHandler) renderToken(w http.ResponseWriter, token string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = tokenPage.Execute(w, token)
}

// appendToken attaches the minted credential to the post-login redirect.
//
// For a loopback target (the RFC 8252 native-app listener) it goes in the query
// string, which the local HTTP listener reads off the request.
//
// For any other (browser) target it goes in the URL *fragment* instead.
// Fragments are never sent to a server, so the credential stays out of access
// logs and Referer headers; the page's JS reads it from location.hash and
// clears it immediately. This is the security-relevant difference — a token in
// the query string would be logged by every hop that sees the redirected GET.
// A page of this server is such a target on loopback too, where a developer or
// a test runs it: no native app listens on the server's own address. base is
// the server's public origin.
func appendToken(base, redirect, token string) string {
	return appendResult(base, redirect, "token", token)
}

// appendResult is appendToken for a result named key.
func appendResult(base, redirect, key, value string) string {
	if isLoopbackRedirect(redirect) && !sameOrigin(base, redirect) {
		sep := "?"
		if strings.Contains(redirect, "?") {
			sep = "&"
		}
		return redirect + sep + key + "=" + url.QueryEscape(value)
	}
	return redirect + "#" + key + "=" + url.QueryEscape(value)
}

// sameOrigin reports whether two absolute URLs have one scheme and host.
func sameOrigin(a, b string) bool {
	x, errX := url.Parse(a)
	y, errY := url.Parse(b)
	return errX == nil && errY == nil && x.Host != "" && strings.EqualFold(x.Scheme, y.Scheme) && strings.EqualFold(x.Host, y.Host)
}

// isLoopbackRedirect reports whether redirect targets a loopback host.
func isLoopbackRedirect(redirect string) bool {
	u, err := url.Parse(redirect)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return (u.Scheme == "http" || u.Scheme == "https") &&
		(host == "127.0.0.1" || host == "localhost" || host == "::1")
}

// randToken returns a URL-safe 192-bit random string for the CSRF state value.
func randToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// splitNonEmpty splits a comma-separated list, dropping blanks.
func splitNonEmpty(csv string) []string {
	var out []string
	for _, s := range strings.Split(csv, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

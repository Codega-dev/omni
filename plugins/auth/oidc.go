package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// oidcProviderSpec is one AUTH_OIDC_PROVIDERS entry:
// {name, issuer_url, client_id}. The secret arrives as
// AUTH_OIDC_<NAME>_SECRET via the secrets file, never the ini.
//
// Optional keys (all defaulted when absent):
//   - scopes: OAuth scopes to request (default ["openid","email","profile"]).
//     An explicitly empty list is a configuration fault.
//   - email_claim: ID-token claim carrying the address (default "email").
//   - email_verified: "claim" (default: the token's email_verified must be
//     true) or "trusted" (the operator vouches this provider only asserts
//     verified addresses; for providers with no such claim, Vault being the
//     known case).
//   - subject_claim: ID-token claim carrying the stable subject (default
//     "sub"; "oid" for Entra so the stored subject later matches a SCIM
//     externalId).
//   - display_name: login-button label (default the connection name).
type oidcProviderSpec struct {
	Name      string `json:"name"`
	IssuerURL string `json:"issuer_url"`
	ClientID  string `json:"client_id"`
	// LinkByEmail lets this provider claim an existing account by email on
	// first sign-in. Off by default: turn it on only for a provider that is
	// authoritative for the addresses it asserts (a company's own IdP for
	// its own domain), never for one where users choose their own email.
	LinkByEmail bool `json:"link_by_email,omitempty"`
	// Scopes to request. Nil means absent (default applies); non-nil empty
	// is a configuration fault (see parseOIDCProviders).
	Scopes *[]string `json:"scopes,omitempty"`
	// EmailClaim names the claim carrying the address. Default "email".
	EmailClaim string `json:"email_claim,omitempty"`
	// EmailVerified is the verification policy: "claim" (default) or
	// "trusted". Anything else is a configuration fault.
	EmailVerified string `json:"email_verified,omitempty"`
	// SubjectClaim names the claim carrying the stable subject. Default
	// "sub". "oid" for Entra.
	SubjectClaim string `json:"subject_claim,omitempty"`
	// DisplayName is the login-button label. Default the connection name.
	DisplayName string `json:"display_name,omitempty"`
}

// Default OIDC request scopes when the entry names none.
var defaultOIDCScopes = []string{oidc.ScopeOpenID, "email", "profile"}

// Resolved accessors: defaults apply when the entry leaves the key absent,
// so drivers built directly (tests) behave like parsed ones.
func (s oidcProviderSpec) scopes() []string {
	if s.Scopes == nil {
		return append([]string(nil), defaultOIDCScopes...)
	}
	return *s.Scopes
}

func (s oidcProviderSpec) emailClaim() string {
	if strings.TrimSpace(s.EmailClaim) == "" {
		return "email"
	}
	return strings.TrimSpace(s.EmailClaim)
}

func (s oidcProviderSpec) emailVerifiedPolicy() string {
	if strings.TrimSpace(s.EmailVerified) == "" {
		return "claim"
	}
	return strings.ToLower(strings.TrimSpace(s.EmailVerified))
}

func (s oidcProviderSpec) subjectClaim() string {
	if strings.TrimSpace(s.SubjectClaim) == "" {
		return "sub"
	}
	return strings.TrimSpace(s.SubjectClaim)
}

func (s oidcProviderSpec) displayName() string {
	if strings.TrimSpace(s.DisplayName) == "" {
		return s.Name
	}
	return strings.TrimSpace(s.DisplayName)
}

// parseOIDCProviders decodes AUTH_OIDC_PROVIDERS. An empty string enables
// no providers — the driver reports needs-configuration rather than
// failing the whole plugin.
func parseOIDCProviders(raw string) ([]oidcProviderSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var specs []oidcProviderSpec
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		return nil, fmt.Errorf("auth: AUTH_OIDC_PROVIDERS is not valid JSON: %w", err)
	}
	for i, s := range specs {
		if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.IssuerURL) == "" || strings.TrimSpace(s.ClientID) == "" {
			return nil, fmt.Errorf("auth: AUTH_OIDC_PROVIDERS[%d]: name, issuer_url, and client_id are all required", i)
		}
		specs[i].Name = strings.ToLower(strings.TrimSpace(s.Name))
		switch specs[i].emailVerifiedPolicy() {
		case "claim", "trusted":
		default:
			return nil, fmt.Errorf("auth: AUTH_OIDC_PROVIDERS[%d]: email_verified %q must be \"claim\" or \"trusted\"", i, s.EmailVerified)
		}
		if s.Scopes != nil && len(*s.Scopes) == 0 {
			return nil, fmt.Errorf("auth: AUTH_OIDC_PROVIDERS[%d]: scopes must not be empty", i)
		}
		if s.Scopes != nil {
			for _, sc := range *s.Scopes {
				if strings.TrimSpace(sc) == "" {
					return nil, fmt.Errorf("auth: AUTH_OIDC_PROVIDERS[%d]: scopes must not contain an empty scope", i)
				}
			}
		}
	}
	return specs, nil
}

// oidcDriver is the ConnOIDC driver: one entry per configured upstream
// IdP (Google, Entra, Keycloak, …). Discovery runs once at startup per
// provider; code exchange + ID-token verify per login. It reuses
// coreos/go-oidc (the same library internal/auth/oidc.go uses) and
// golang.org/x/oauth2 — no new crypto, no new parsers.
type oidcDriver struct {
	name     string // connection id, e.g. "google"; written to OAuthIdentities.provider
	spec     oidcProviderSpec
	verifier *oidc.IDTokenVerifier
	oauthCfg oauth2.Config
	ready    bool
	problem  string // set when discovery failed; Describe surfaces it
}

// newOIDCDriver runs OIDC discovery for spec and returns the driver.
// Discovery failure is a per-driver fault (problem), never fatal to the
// plugin — one down IdP must not darken the others. The redirect URL is
// NOT captured here: the server supplies it per flow (it owns
// OAUTH_REDIRECT_BASE), so begin/complete set it on a per-call copy of
// the OAuth config — never mutated shared state.
func newOIDCDriver(ctx context.Context, spec oidcProviderSpec, secret string) *oidcDriver {
	d := &oidcDriver{name: spec.Name, spec: spec}
	if secret == "" {
		d.problem = "client secret AUTH_OIDC_" + strings.ToUpper(spec.Name) + "_SECRET is not set"
		return d
	}
	provider, err := oidc.NewProvider(ctx, spec.IssuerURL)
	if err != nil {
		d.problem = "discovery failed: " + err.Error()
		return d
	}
	d.oauthCfg = oauth2.Config{
		ClientID:     spec.ClientID,
		ClientSecret: secret,
		Endpoint:     provider.Endpoint(),
		Scopes:       spec.scopes(),
	}
	d.verifier = provider.Verifier(&oidc.Config{ClientID: spec.ClientID})
	d.ready = true
	return d
}

func (d *oidcDriver) Type() ConnectionType { return ConnOIDC }

func (d *oidcDriver) Describe() Connection {
	if !d.ready {
		return Connection{Name: d.name, Type: ConnOIDC, Enabled: false, Detail: "needs-configuration: " + d.problem, DisplayName: d.spec.displayName(), Login: "none"}
	}
	return Connection{Name: d.name, Type: ConnOIDC, Enabled: true, Detail: d.spec.IssuerURL, DisplayName: d.spec.displayName(), Login: "oidc"}
}

// AuthCodeURL returns the upstream consent URL for state, binding the
// eventual exchange to pkceVerifier with an S256 challenge. redirectURL
// is the server-supplied callback URL for this flow (the server owns
// OAUTH_REDIRECT_BASE); it rides a per-call copy so concurrent logins
// never race on shared config. fresh asks the provider to authenticate the
// person again whatever session it holds (prompt=login, max_age=0); whether it
// did is known only from the ID token's auth_time.
func (d *oidcDriver) AuthCodeURL(state, pkceVerifier, redirectURL string, fresh bool) (string, error) {
	if !d.ready {
		return "", fmt.Errorf("%s: %s", d.name, d.problem)
	}
	if strings.TrimSpace(redirectURL) == "" {
		return "", fmt.Errorf("%s: redirect_url is required", d.name)
	}
	cfg := d.oauthCfg
	cfg.RedirectURL = redirectURL
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(pkceVerifier)}
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	return cfg.AuthCodeURL(state, opts...), nil
}

// Exchange swaps code for tokens, verifies the ID token, and returns the
// normalized identity. Invariant (same as internal/auth/oidc.go): an
// Identity returns only for a signature- and audience-verified token;
// anything else is an error, never a partial identity. Email must still
// be verified upstream or the login is refused by the caller.
//
// Claims are read through the connection's settings: the address from
// email_claim (default "email"), the subject from subject_claim (default
// "sub"), and verification per the email_verified policy — "claim"
// requires the token's email_verified to be true, "trusted" vouches for
// providers with no such claim (Vault being the known case).
func (d *oidcDriver) Exchange(ctx context.Context, code, pkceVerifier, redirectURL string) (VerifiedIdentity, error) {
	if !d.ready {
		return VerifiedIdentity{}, fmt.Errorf("%s: %s", d.name, d.problem)
	}
	if strings.TrimSpace(redirectURL) == "" {
		return VerifiedIdentity{}, fmt.Errorf("%s: redirect_url is required", d.name)
	}
	cfg := d.oauthCfg
	cfg.RedirectURL = redirectURL
	tok, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(pkceVerifier))
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%s: code exchange: %w", d.name, err)
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok {
		return VerifiedIdentity{}, fmt.Errorf("%s: token response carried no id_token", d.name)
	}
	idTok, err := d.verifier.Verify(ctx, rawID)
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%s: id_token verification: %w", d.name, err)
	}
	var claims map[string]any
	if err := idTok.Claims(&claims); err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%s: decoding id_token claims: %w", d.name, err)
	}
	return d.identityFromClaims(idTok.Subject, claims)
}

// identityFromClaims normalizes verified ID-token claims into the stored
// identity, reading the address, subject, and verification through the
// connection's settings (see oidcProviderSpec). Pure for tests: the
// signature/audience verification above already ran.
func (d *oidcDriver) identityFromClaims(tokenSubject string, claims map[string]any) (VerifiedIdentity, error) {
	email, _ := claims[d.spec.emailClaim()].(string)
	email = strings.TrimSpace(email)
	if email == "" {
		return VerifiedIdentity{}, fmt.Errorf("%s: email not verified with provider", d.name)
	}
	subject := tokenSubject
	if sc := d.spec.subjectClaim(); sc != "sub" {
		sub, _ := claims[sc].(string)
		sub = strings.TrimSpace(sub)
		if sub == "" {
			return VerifiedIdentity{}, fmt.Errorf("%s: id_token carried no %q claim", d.name, sc)
		}
		subject = sub
	}
	if subject == "" {
		return VerifiedIdentity{}, fmt.Errorf("%s: id_token carried no subject", d.name)
	}
	switch d.spec.emailVerifiedPolicy() {
	case "trusted":
		// The operator vouches this provider only asserts verified
		// addresses; no email_verified claim is consulted.
	case "claim":
		verified, _ := claims["email_verified"].(bool)
		if !verified {
			return VerifiedIdentity{}, fmt.Errorf("%s: email not verified with provider", d.name)
		}
	}
	// A missing or non-numeric auth_time stays 0: reported as unknown, never
	// guessed. Sign-in does not need it.
	authTime, _ := claims["auth_time"].(float64)
	text := func(claim string) string { s, _ := claims[claim].(string); return s }
	return VerifiedIdentity{
		AuthTime:      int64(authTime),
		Provider:      d.name,
		Subject:       subject,
		Email:         email,
		EmailVerified: true,
		LinkByEmail:   d.spec.LinkByEmail,
		Name:          text("name"),
		GivenName:     text("given_name"),
		FamilyName:    text("family_name"),
	}, nil
}

// Verify is not applicable to code-flow drivers — verification happens in
// Exchange. It exists only to satisfy the Driver interface.
func (d *oidcDriver) Verify(_ context.Context, _, _ string) (VerifiedIdentity, error) {
	return VerifiedIdentity{}, fmt.Errorf("%s: use the browser code flow, not direct verify", d.name)
}

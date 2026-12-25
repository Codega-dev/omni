package auth

import (
	"context"
	"fmt"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ProviderConfig configures one OIDC identity provider. IssuerURL is the
// provider's discovery base (e.g. https://accounts.google.com — go-oidc fetches
// its .well-known/openid-configuration); the remaining fields are the OAuth2
// client credentials registered with that provider. Because every value is data,
// adding a provider (Microsoft Entra, Okta, a self-hosted Keycloak) is config,
// not code.
type ProviderConfig struct {
	Name         string   // short id used in routes and OAuthIdentities.provider, e.g. "google"
	IssuerURL    string   // discovery base URL
	ClientID     string   // OAuth2 client id
	ClientSecret string   // OAuth2 client secret
	Scopes       []string // requested scopes; "openid" is prepended if absent
}

// Identity is the verified subset of an OIDC ID token the server links a user
// against.
//
// Subject is the provider's stable user id (the OIDC "sub") — the only safe join
// key. Emails get reassigned, so they are never the match key, only a one-time
// linking convenience captured in HostedDomain/Email for display and gating.
type Identity struct {
	Subject       string
	Email         string
	EmailVerified bool
	HostedDomain  string // Google "hd" claim; "" for providers that do not set it
	Names         ProfileNames
}

// OIDCProvider drives the OAuth2 authorization-code + OIDC flow for one provider:
// it builds the consent-redirect URL and exchanges the returned code for a
// verified Identity.
//
// **invariant:** Exchange returns an Identity only for an ID token whose
// signature and audience (ClientID) verified against the provider's published
// keys; a token that fails verification yields an error, never a partial Identity.
type OIDCProvider struct {
	name     string
	config   oauth2.Config
	verifier *oidc.IDTokenVerifier
}

// NewOIDCProvider runs OIDC discovery against cfg.IssuerURL and returns a
// provider that redirects back to redirectURL after consent. The network call to
// the discovery endpoint happens here, once, at startup.
func NewOIDCProvider(ctx context.Context, cfg ProviderConfig, redirectURL string) (*OIDCProvider, error) {
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("auth: oidc discovery for %q: %w", cfg.Name, err)
	}
	scopes := cfg.Scopes
	if !hasScope(scopes, oidc.ScopeOpenID) {
		scopes = append([]string{oidc.ScopeOpenID}, scopes...)
	}
	return &OIDCProvider{
		name: cfg.Name,
		config: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  redirectURL,
			Scopes:       scopes,
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
	}, nil
}

// Name is the provider's short id — the value stored in OAuthIdentities.provider.
func (p *OIDCProvider) Name() string { return p.name }

// AuthCodeURL returns the provider's consent URL for state, binding the eventual
// code exchange to pkceVerifier with an S256 PKCE challenge.
func (p *OIDCProvider) AuthCodeURL(state, pkceVerifier string) string {
	return p.config.AuthCodeURL(state, oauth2.S256ChallengeOption(pkceVerifier))
}

// Exchange swaps an authorization code for tokens, verifies the returned ID
// token, and returns its Identity. pkceVerifier must be the verifier whose
// challenge was sent to AuthCodeURL for this flow.
func (p *OIDCProvider) Exchange(ctx context.Context, code, pkceVerifier string) (Identity, error) {
	tok, err := p.config.Exchange(ctx, code, oauth2.VerifierOption(pkceVerifier))
	if err != nil {
		return Identity{}, fmt.Errorf("auth: code exchange: %w", err)
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok {
		return Identity{}, fmt.Errorf("auth: token response carried no id_token")
	}
	idTok, err := p.verifier.Verify(ctx, rawID)
	if err != nil {
		return Identity{}, fmt.Errorf("auth: id_token verification: %w", err)
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		HostedDomain  string `json:"hd"`
	}
	if err := idTok.Claims(&c); err != nil {
		return Identity{}, fmt.Errorf("auth: decoding id_token claims: %w", err)
	}
	// Read apart from the claims above: a provider that sends a name as anything
	// but text must not fail the sign-in.
	var profile map[string]any
	_ = idTok.Claims(&profile)
	text := func(claim string) string { s, _ := profile[claim].(string); return s }
	return Identity{
		Subject:       idTok.Subject, // taken from the verified token, not the raw claims
		Email:         c.Email,
		EmailVerified: c.EmailVerified,
		HostedDomain:  c.HostedDomain,
		Names:         ProfileNames{Name: text("name"), Given: text("given_name"), Family: text("family_name")},
	}, nil
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

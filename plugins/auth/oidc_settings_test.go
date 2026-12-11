package main

import (
	"strings"
	"testing"
)

func TestParseOIDCProvidersConnectionSettings(t *testing.T) {
	// Defaults: scopes, email_claim, email_verified, subject_claim, display
	// name all fall back when absent.
	specs, err := parseOIDCProviders(`[{"name":"google","issuer_url":"https://accounts.google.com","client_id":"id"}]`)
	if err != nil || len(specs) != 1 {
		t.Fatalf("parse: %v %+v", err, specs)
	}
	s := specs[0]
	if got := s.scopes(); len(got) != 3 || got[0] != "openid" || got[1] != "email" || got[2] != "profile" {
		t.Errorf("default scopes = %v", got)
	}
	if s.emailClaim() != "email" {
		t.Errorf("default email_claim = %q", s.emailClaim())
	}
	if s.emailVerifiedPolicy() != "claim" {
		t.Errorf("default email_verified = %q", s.emailVerifiedPolicy())
	}
	if s.subjectClaim() != "sub" {
		t.Errorf("default subject_claim = %q", s.subjectClaim())
	}
	if s.displayName() != "google" {
		t.Errorf("default display_name = %q", s.displayName())
	}

	// Explicit values survive.
	specs, err = parseOIDCProviders(`[{"name":"entra","issuer_url":"https://login.example","client_id":"id",` +
		`"scopes":["openid","email"],"email_claim":"mail","email_verified":"trusted",` +
		`"subject_claim":"oid","display_name":"Work account","link_by_email":true}]`)
	if err != nil || len(specs) != 1 {
		t.Fatalf("parse explicit: %v %+v", err, specs)
	}
	s = specs[0]
	if got := s.scopes(); len(got) != 2 || got[0] != "openid" {
		t.Errorf("explicit scopes = %v", got)
	}
	if s.emailClaim() != "mail" || s.emailVerifiedPolicy() != "trusted" ||
		s.subjectClaim() != "oid" || s.displayName() != "Work account" || !s.LinkByEmail {
		t.Errorf("explicit settings lost: %+v", s)
	}

	// Unknown email_verified policy is a configuration fault.
	if _, err := parseOIDCProviders(`[{"name":"x","issuer_url":"https://x.example","client_id":"c","email_verified":"bogus"}]`); err == nil {
		t.Error("unknown email_verified policy must fail")
	}
	// Explicitly empty scopes are a configuration fault; absent scopes
	// take the default.
	if _, err := parseOIDCProviders(`[{"name":"x","issuer_url":"https://x.example","client_id":"c","scopes":[]}]`); err == nil {
		t.Error("empty scopes must fail")
	}
	if _, err := parseOIDCProviders(`[{"name":"x","issuer_url":"https://x.example","client_id":"c","scopes":["openid",""]}]`); err == nil {
		t.Error("blank scope entry must fail")
	}
}

func TestIdentityFromClaimsPolicies(t *testing.T) {
	newDriver := func(spec oidcProviderSpec) *oidcDriver {
		spec.Name = "test"
		return &oidcDriver{name: "test", spec: spec, ready: true}
	}

	// claim (default): email_verified must be true.
	d := newDriver(oidcProviderSpec{})
	if _, err := d.identityFromClaims("sub-1", map[string]any{
		"email": "a@example.com",
	}); err == nil {
		t.Error("claim policy without email_verified must refuse")
	}
	id, err := d.identityFromClaims("sub-1", map[string]any{
		"email": "a@example.com", "email_verified": true,
	})
	if err != nil || id.Email != "a@example.com" || id.Subject != "sub-1" || !id.EmailVerified {
		t.Errorf("claim policy with verified email: %v %+v", err, id)
	}

	// trusted: no email_verified claim needed (Vault has none); the
	// operator vouches the provider only asserts verified addresses.
	d = newDriver(oidcProviderSpec{EmailVerified: "trusted"})
	id, err = d.identityFromClaims("sub-9", map[string]any{"email": "ops@example.com"})
	if err != nil || id.Email != "ops@example.com" || !id.EmailVerified {
		t.Errorf("trusted policy yields a verified identity: %v %+v", err, id)
	}
	if _, err := d.identityFromClaims("sub-9", map[string]any{}); err == nil {
		t.Error("trusted policy with no email must still refuse")
	}

	// subject_claim picks oid (Entra) instead of sub.
	d = newDriver(oidcProviderSpec{SubjectClaim: "oid"})
	id, err = d.identityFromClaims("ignored-sub", map[string]any{
		"email": "a@example.com", "email_verified": true, "oid": "entra-id-7",
	})
	if err != nil || id.Subject != "entra-id-7" {
		t.Errorf("subject_claim oid: %v %+v", err, id)
	}
	if _, err := d.identityFromClaims("ignored-sub", map[string]any{
		"email": "a@example.com", "email_verified": true,
	}); err == nil {
		t.Error("missing oid claim must refuse")
	}

	// email_claim reads a non-default address claim.
	d = newDriver(oidcProviderSpec{EmailClaim: "mail"})
	id, err = d.identityFromClaims("s", map[string]any{
		"mail": "b@example.com", "email_verified": true,
	})
	if err != nil || id.Email != "b@example.com" {
		t.Errorf("email_claim mail: %v %+v", err, id)
	}

	// Never a partial identity: failures carry no subject or email.
	if id, err := newDriver(oidcProviderSpec{}).identityFromClaims("", map[string]any{}); err == nil || id.Email != "" || id.Subject != "" {
		t.Errorf("failure must not return a partial identity: %v %+v", err, id)
	}
	if !strings.Contains("", "") {
		t.Fatal("unreachable")
	}
}

package main

import (
	"context"
	"fmt"
	"sort"
)

// ConnectionType names a driver family. Only oidc and email are
// implemented; every other value is a reserved stub that refuses starts
// until its phase lands (see stubs.go). Keeping one closed enum — rather
// than per-driver stringly names — is what lets the login page, the
// OAuthIdentities.provider column, and the audit trail agree.
type ConnectionType string

const (
	ConnOIDC     ConnectionType = "oidc"
	ConnEmail    ConnectionType = "email"
	ConnAD       ConnectionType = "ad"       // Phase-4 stub: Active Directory (LDAP bind now, Kerberos SSO later). No generic-LDAP driver will exist.
	ConnLocal    ConnectionType = "local"    // Phase-4 stub: quarantined password hashes. Default OFF.
	ConnTOTP     ConnectionType = "totp"     // Phase-4 stub: second factor.
	ConnWebAuthn ConnectionType = "webauthn" // Phase-4 stub: second factor + future first-factor passwordless.
	ConnSAML     ConnectionType = "saml"     // Reserved stub: only on enterprise demand; prefer OIDC.
)

// VerifiedIdentity is the normalized profile every driver produces —
// Auth0's "connection" abstraction reduced to the fields omni links on.
// Subject is the provider's stable user id (OIDC sub, AD objectGUID,
// lowercased email for the email driver); it is the ONLY safe join key.
// Email is a one-time linking convenience, never the match key.
type VerifiedIdentity struct {
	Provider      string // connection id; written to OAuthIdentities.provider
	Subject       string // stable id; written to OAuthIdentities.subject
	Email         string // verified address at link time (informational)
	EmailVerified bool
	// LinkByEmail is whether this source is trusted to claim an existing
	// account by its email address. The email driver is (it proved the
	// inbox); an OIDC provider is only when configured with link_by_email,
	// because an identity provider can assert any address it likes.
	LinkByEmail bool
	// AuthTime is when the provider last authenticated the person (the
	// verified ID token's auth_time, Unix seconds); 0 when it did not say.
	AuthTime int64
	// Name, GivenName and FamilyName are the verified ID token's claims as the
	// provider wrote them, "" for one that is missing or not text. The server
	// cleans them and decides whether an account gets one.
	Name, GivenName, FamilyName string
}

// Driver is the seam every issuance path implements. Implemented drivers
// verify against the external source; stubs return ErrNotImplemented from
// every method except Describe.
type Driver interface {
	// Type is the ConnectionType this driver serves.
	Type() ConnectionType
	// Describe reports operator-facing status for auth.describe and the
	// login page: enabled, and why not when disabled.
	Describe() Connection
	// Verify checks a driver-native credential (OTP code, password) and
	// returns the verified identity. OIDC-style drivers verify in their
	// own BeginLogin/CompleteLogin pair and return ErrNotApplicable here.
	Verify(ctx context.Context, email, credential string) (VerifiedIdentity, error)
}

// Connection is the operator/login-page view of one connection.
type Connection struct {
	Name        string         `json:"name"`
	Type        ConnectionType `json:"type"`
	Enabled     bool           `json:"enabled"`
	Detail      string         `json:"detail,omitempty"` // "needs-configuration", "stub: …", provider count, …
	DisplayName string         `json:"display_name,omitempty"`
	// Login names how the login page starts this connection's flow:
	// "oidc" (browser authorization-code flow), "email" (OTP note), or
	// "none" (stubs render no control).
	Login string `json:"login,omitempty"`
}

// Registry holds the drivers by connection name.
type Registry struct {
	drivers map[string]Driver
}

// NewRegistry builds an empty registry; drivers register themselves in
// registerHandlers.
func NewRegistry() *Registry {
	return &Registry{drivers: map[string]Driver{}}
}

// Add registers a driver under name. Later adds replace earlier ones so
// tests can override.
func (r *Registry) Add(name string, d Driver) {
	r.drivers[name] = d
}

// Get returns the driver for name, or nil.
func (r *Registry) Get(name string) Driver {
	return r.drivers[name]
}

// List returns connections sorted by name for deterministic output.
func (r *Registry) List() []Connection {
	out := make([]Connection, 0, len(r.drivers))
	for _, d := range r.drivers {
		out = append(out, d.Describe())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// stubDriver is the shared base for Phase-4 families: it describes itself
// honestly and refuses every start with a message naming the phase. One
// type keeps the six stubs from drifting into six ad-hoc errors.
type stubDriver struct {
	name   string
	typ    ConnectionType
	reason string // operator-facing: why this refuses, e.g. "phase-4 stub: …"
}

func (s *stubDriver) Type() ConnectionType { return s.typ }

func (s *stubDriver) Describe() Connection {
	return Connection{Name: s.name, Type: s.typ, Enabled: false, Detail: s.reason, DisplayName: s.name, Login: "none"}
}

func (s *stubDriver) Verify(_ context.Context, _, _ string) (VerifiedIdentity, error) {
	return VerifiedIdentity{}, fmt.Errorf("%s: %s", s.name, s.reason)
}

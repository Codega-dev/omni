package auth

import (
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// DelegatedAudience is the "aud" of a delegated token: one omni mints for the
// person behind a relayed plugin call, so the plugin handler can call omni as
// that person. Only the routes mounted with MiddlewareFor(DelegatedAudience)
// accept it.
const DelegatedAudience = "urn:omni:delegated"

// DelegatedTTL is a delegated token's lifetime: long enough for a hand-off job
// that writes to omni near its end, and no longer. A grant change ends the
// token earlier through its permission version.
const DelegatedTTL = time.Hour

// actClaim is the RFC 8693 actor claim: the principal acting for the subject.
type actClaim struct {
	Sub string `json:"sub"`
}

// claims is the JWT payload: the standard registered claims plus the user's
// permission version and principal kind.
type claims struct {
	jwt.RegisteredClaims
	PermissionVersion int    `json:"pv"`
	Kind              string `json:"kind"`
	// Client names the OAuth client a token was issued to; absent on session
	// tokens.
	Client string `json:"client,omitempty"`
	// Act names the plugin acting for the subject under a delegated token;
	// absent on every other token.
	Act *actClaim `json:"act,omitempty"`
	// Limit is the ceiling of the credential the token stands for; absent when it
	// has none.
	Limit *Limit `json:"limit,omitempty"`
}

// Issuer signs and verifies the server's JSON Web Tokens with a shared HMAC
// secret.
//
// **invariant:** Verify accepts exactly the tokens Issue produced with the
// same secret for a human account, and only before they expire.
type Issuer struct {
	secret []byte
	ttl    time.Duration
}

// NewIssuer returns an Issuer that signs with secret and mints tokens living
// for ttl.
func NewIssuer(secret []byte, ttl time.Duration) *Issuer {
	return &Issuer{secret: secret, ttl: ttl}
}

// Issue mints a signed token for u.
func (i *Issuer) Issue(u User) (string, error) {
	return i.IssueFor(u, i.ttl, "")
}

// IssueFor mints a token for u living for ttl. A non-empty audience is
// recorded as the token's "aud" (RFC 8707 resource); u.Client, when set, is
// recorded as the "client" claim. Both ride on the same signature and the
// same permission-version binding as a session token, so a grant change ends
// them alike.
func (i *Issuer) IssueFor(u User, ttl time.Duration, audience string) (string, error) {
	if audience == SigningAudience {
		return "", fmt.Errorf("auth: signing proofs are minted only by IssueSigningProof")
	}
	now := time.Now()
	rc := jwt.RegisteredClaims{
		Subject:   u.ID,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
	}
	if audience != "" {
		rc.Audience = jwt.ClaimStrings{audience}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		RegisteredClaims:  rc,
		PermissionVersion: u.PermissionVersion,
		Kind:              u.Kind,
		Client:            u.Client,
		Limit:             u.Limit,
	})
	return tok.SignedString(i.secret)
}

// IssueDelegated mints a delegated token for u, acted on by the plugin
// identity actorID: audience DelegatedAudience, act.sub actorID, and the same
// permission-version binding as a session token. A caller's limit goes with it, or
// a plugin acting for a limited key could do more than the key.
//
// **invariant:** only a human or service account with an id is delegated, and
// only to a named actor; every other request is refused.
func (i *Issuer) IssueDelegated(u User, actorID string, ttl time.Duration) (string, error) {
	switch {
	case u.ID == "":
		return "", fmt.Errorf("auth: delegated token needs a subject")
	case actorID == "":
		return "", fmt.Errorf("auth: delegated token needs an actor")
	case u.Kind != "human" && u.Kind != "service":
		return "", fmt.Errorf("auth: delegated tokens are issued only for human and service accounts, not kind %q", u.Kind)
	case u.GroupBound != "":
		return "", fmt.Errorf("auth: delegated tokens are not issued for callers bound to a group")
	}
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   u.ID,
			Audience:  jwt.ClaimStrings{DelegatedAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		PermissionVersion: u.PermissionVersion,
		Kind:              u.Kind,
		Act:               &actClaim{Sub: actorID},
		Limit:             u.Limit,
	})
	return tok.SignedString(i.secret)
}

// Verify checks a bearer token's signature and expiry and returns its User.
//
// **invariant:** a signing proof is never a bearer: a token naming
// SigningAudience is refused here, whatever audience the route accepts.
func (i *Issuer) Verify(token string) (User, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		// Reject any non-HMAC algorithm — this is what defeats the classic
		// "alg" confusion attack.
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("auth: unexpected signing method %v", t.Header["alg"])
		}
		return i.secret, nil
	})
	if err != nil {
		return User{}, fmt.Errorf("auth: invalid token: %w", err)
	}
	if slices.Contains(c.Audience, SigningAudience) {
		return User{}, fmt.Errorf("auth: invalid token: a signing proof is not a credential")
	}
	// IssueFor writes a single audience value; read that one back.
	var aud string
	if len(c.Audience) > 0 {
		aud = c.Audience[0]
	}
	// Only people sign in, so only people hold session and OAuth tokens.
	// Plugins authenticate with keys, and a token claiming kind "plugin"
	// would bypass role checks. A service account never signs in either; it
	// holds a token only when a plugin tool it called acts for it.
	switch {
	case c.Kind == "human":
	case c.Kind == "service" && aud == DelegatedAudience:
	case c.Kind == "service":
		return User{}, fmt.Errorf("auth: invalid token: a service account holds only delegated tokens")
	default:
		return User{}, fmt.Errorf("auth: invalid token: tokens are issued only to human and service accounts")
	}
	// An actor and the delegated audience come together or not at all: a
	// delegated token without an actor would read as the person themselves,
	// and an actor on any other token would reach routes delegation never may.
	var actor string
	if c.Act != nil {
		actor = c.Act.Sub
	}
	if aud == DelegatedAudience && actor == "" {
		return User{}, fmt.Errorf("auth: invalid token: delegated token names no actor")
	}
	if c.Act != nil && aud != DelegatedAudience {
		return User{}, fmt.Errorf("auth: invalid token: actor claim outside a delegated token")
	}
	return User{ID: c.Subject, PermissionVersion: c.PermissionVersion, Kind: c.Kind, Client: c.Client, Audience: aud, Actor: actor, Limit: c.Limit}, nil
}

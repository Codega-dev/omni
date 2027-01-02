package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// SigningAudience is the "aud" of a signing proof: a token that records that
// one person has just signed in again. It authenticates nothing. Verify
// refuses it, so no route accepts one as a bearer, and VerifySigningProof
// refuses every other token.
const SigningAudience = "urn:omni:signing"

// SigningTTL is how long after the fresh sign-in its proof can be used, and
// how old a sign-in may be when a proof is minted from it.
const SigningTTL = 5 * time.Minute

// signingSkew is how far ahead of this server's clock a provider's auth_time
// may be. A later one is refused; one inside it counts as "now".
const signingSkew = time.Minute

// The ways a fresh sign-in can be completed, as recorded in a signing proof.
const (
	SignInOIDC  = "oidc"
	SignInEmail = "email"
)

var (
	// ErrSignInNotFresh refuses to mint a proof from a sign-in whose time is
	// missing, older than SigningTTL, or in the future.
	ErrSignInNotFresh = errors.New("auth: the sign-in is not fresh")
	// ErrProofInvalid is a token that is not a signing proof of this server.
	ErrProofInvalid = errors.New("auth: not a valid signing proof")
	// ErrProofExpired is a genuine signing proof past its expiry.
	ErrProofExpired = errors.New("auth: signing proof expired")
)

// SigningProof is the verified content of a signing proof.
type SigningProof struct {
	ID                string // names the proof for single use and the audit trail; useless without the signature
	UserID            string
	PermissionVersion int
	AuthTime          time.Time // when the person signed in
	Method            string    // SignInOIDC | SignInEmail
	ExpiresAt         time.Time
}

// signingClaims is a signing proof's payload. Act and Client are read only to
// refuse a token that carries them.
type signingClaims struct {
	claims
	AuthTime   int64  `json:"auth_time"`
	AuthMethod string `json:"auth_method"`
}

// IssueSigningProof mints a proof that u signed in by method at authTime. It
// expires SigningTTL after that sign-in, not after the mint, so a proof never
// vouches for a sign-in older than SigningTTL.
//
// **invariant:** a proof is minted only for a human account with an id, never
// for a plugin, a service account, or a credential that acts for someone; and
// only from a sign-in by a known method within SigningTTL of now.
func (i *Issuer) IssueSigningProof(u User, authTime time.Time, method string, now time.Time) (string, SigningProof, error) {
	switch {
	case u.ID == "":
		return "", SigningProof{}, errors.New("auth: signing proof needs a subject")
	case u.Kind != "human" || u.Actor != "" || u.Client != "" || u.Audience != "" || u.GroupBound != "" || u.Limit != nil:
		return "", SigningProof{}, errors.New("auth: signing proofs are issued only to a person, never to an acting or bound credential")
	case method != SignInOIDC && method != SignInEmail:
		return "", SigningProof{}, fmt.Errorf("auth: unknown sign-in method %q", method)
	case authTime.Unix() <= 0 || now.Sub(authTime) >= SigningTTL || authTime.Sub(now) > signingSkew:
		return "", SigningProof{}, ErrSignInNotFresh
	}
	if authTime.After(now) {
		authTime = now
	}
	id := make([]byte, 24)
	if _, err := rand.Read(id); err != nil {
		return "", SigningProof{}, fmt.Errorf("auth: signing proof id: %w", err)
	}
	p := SigningProof{
		ID:                base64.RawURLEncoding.EncodeToString(id),
		UserID:            u.ID,
		PermissionVersion: u.PermissionVersion,
		AuthTime:          time.Unix(authTime.Unix(), 0),
		Method:            method,
		ExpiresAt:         time.Unix(authTime.Unix(), 0).Add(SigningTTL),
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, signingClaims{
		claims: claims{
			RegisteredClaims: jwt.RegisteredClaims{
				ID:        p.ID,
				Subject:   p.UserID,
				Audience:  jwt.ClaimStrings{SigningAudience},
				IssuedAt:  jwt.NewNumericDate(now),
				ExpiresAt: jwt.NewNumericDate(p.ExpiresAt),
			},
			PermissionVersion: p.PermissionVersion,
			Kind:              u.Kind,
		},
		AuthTime:   p.AuthTime.Unix(),
		AuthMethod: p.Method,
	}).SignedString(i.secret)
	if err != nil {
		return "", SigningProof{}, err
	}
	return tok, p, nil
}

// VerifySigningProof checks a proof's signature, shape and expiry at now. It
// does not consume the proof: single use is the caller's to enforce on ID.
//
// **invariant:** it accepts only what IssueSigningProof minted. A session,
// delegated or OAuth token and an API key are ErrProofInvalid, expired or not.
func (i *Issuer) VerifySigningProof(token string, now time.Time) (SigningProof, error) {
	var c signingClaims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return i.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithTimeFunc(func() time.Time { return now }),
		jwt.WithExpirationRequired())
	// The library checks the signature before the times, so an expiry error
	// means the claims are ours; anything else is not a proof.
	expired := errors.Is(err, jwt.ErrTokenExpired)
	if err != nil && !expired {
		return SigningProof{}, fmt.Errorf("%w: %v", ErrProofInvalid, err)
	}
	if len(c.Audience) != 1 || c.Audience[0] != SigningAudience ||
		c.Subject == "" || c.ID == "" || c.ExpiresAt == nil || c.AuthTime <= 0 ||
		c.Kind != "human" || c.Act != nil || c.Client != "" ||
		(c.AuthMethod != SignInOIDC && c.AuthMethod != SignInEmail) {
		return SigningProof{}, ErrProofInvalid
	}
	if expired {
		return SigningProof{}, ErrProofExpired
	}
	return SigningProof{
		ID: c.ID, UserID: c.Subject, PermissionVersion: c.PermissionVersion,
		AuthTime: time.Unix(c.AuthTime, 0), Method: c.AuthMethod, ExpiresAt: c.ExpiresAt.Time,
	}, nil
}

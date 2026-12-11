package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"time"

	"example.com/omni/internal/auth"
)

// oauthAccessTTL is an access token's life: one hour, still bound to
// permission_version so a grant change ends it like any session.
const oauthAccessTTL = time.Hour

// pkceVerifier is RFC 7636's code_verifier grammar: 43-128 unreserved chars.
var pkceVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// pkceMatches reports whether verifier hashes (S256) to challenge.
func pkceMatches(verifier, challenge string) bool {
	if !pkceVerifier.MatchString(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// token serves POST /oauth/token for the authorization_code and
// refresh_token grants. Clients are public: there is no secret, so the PKCE
// verifier (code grant) and the secrecy of the rotating refresh token are
// the proof of possession.
//
// **invariant:** an authorization code redeems at most once; presenting it a
// second time revokes the grant that it produced (RFC 6749 §4.1.2). A refresh
// token is valid only until it is used: rotation invalidates the old hash at
// once.
func (o *oauthServer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		o.exchangeCode(w, r)
	case "refresh_token":
		o.refresh(w, r)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

// invalidGrant is the one answer for every way a code or refresh token can
// be unusable, so the endpoint does not say which.
func invalidGrant(w http.ResponseWriter) {
	oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization code or refresh token is invalid, expired or revoked")
}

func (o *oauthServer) exchangeCode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	code, clientID := r.PostFormValue("code"), r.PostFormValue("client_id")
	if code == "" || clientID == "" || r.PostFormValue("code_verifier") == "" || r.PostFormValue("redirect_uri") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, redirect_uri and code_verifier are required")
		return
	}
	codeHash := auth.HashAPIKey(code)
	g, err := o.store.grantByCode(ctx, codeHash)
	if errors.Is(err, errOAuthNoGrant) {
		invalidGrant(w)
		return
	}
	if err != nil {
		o.serverError(w, "code lookup", err)
		return
	}
	if g.CodeChallenge == "" {
		// The code was already redeemed: whoever holds the tokens it made is
		// suspect, so end the grant.
		if err := o.store.revokeGrant(ctx, g.ID); err != nil {
			o.serverError(w, "revoke on code reuse", err)
			return
		}
		auditAdmin(ctx, o.auditDB, o.log, adminAuditEvent{Action: "oauth.revoke", ResourceType: "oauthgrants", ResourceID: g.ID, Result: "denied", Message: "client: " + g.ClientName + "; authorization code reused, grant revoked", Source: "auth", RequestIP: r.RemoteAddr, ActorID: g.UserID, ActorKind: "human"})
		invalidGrant(w)
		return
	}
	if g.RevokedAt != nil || !g.ExpiresAt.After(time.Now()) || g.ClientID != clientID || g.RedirectURI != r.PostFormValue("redirect_uri") || !pkceMatches(r.PostFormValue("code_verifier"), g.CodeChallenge) {
		invalidGrant(w)
		return
	}
	version, err := o.userState(ctx, g.UserID)
	if err != nil {
		invalidGrant(w) // disabled or deleted account
		return
	}
	refresh := oauthRandom(32)
	won, err := o.store.redeemCode(ctx, codeHash, auth.HashAPIKey(refresh))
	if err != nil {
		o.serverError(w, "redeem code", err)
		return
	}
	if !won {
		// A concurrent redemption took it: treat as reuse.
		_ = o.store.revokeGrant(ctx, g.ID)
		invalidGrant(w)
		return
	}
	o.writeTokens(w, r, g, version, refresh, "oauth.token")
}

func (o *oauthServer) refresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	presented, clientID := r.PostFormValue("refresh_token"), r.PostFormValue("client_id")
	if presented == "" || clientID == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}
	oldHash := auth.HashAPIKey(presented)
	g, err := o.store.grantByRefresh(ctx, oldHash)
	if errors.Is(err, errOAuthNoGrant) {
		invalidGrant(w)
		return
	}
	if err != nil {
		o.serverError(w, "refresh lookup", err)
		return
	}
	if g.CodeChallenge != "" || g.RevokedAt != nil || !g.ExpiresAt.After(time.Now()) || g.ClientID != clientID {
		invalidGrant(w)
		return
	}
	version, err := o.userState(ctx, g.UserID)
	if err != nil {
		invalidGrant(w)
		return
	}
	next := oauthRandom(32)
	won, err := o.store.rotateRefresh(ctx, oldHash, auth.HashAPIKey(next))
	if err != nil {
		o.serverError(w, "rotate refresh", err)
		return
	}
	if !won {
		invalidGrant(w) // used by a concurrent request: only one rotation wins
		return
	}
	o.writeTokens(w, r, g, version, next, "oauth.refresh")
}

// writeTokens issues the access JWT beside the refresh token and records the
// issue in the trail.
func (o *oauthServer) writeTokens(w http.ResponseWriter, r *http.Request, g oauthGrant, version int, refresh, action string) {
	access, err := o.issuer.IssueFor(auth.User{ID: g.UserID, PermissionVersion: version, Kind: "human", Client: g.ClientName}, oauthAccessTTL, g.Resource)
	if err != nil {
		o.serverError(w, "issue access token", err)
		return
	}
	auditAdmin(r.Context(), o.auditDB, o.log, adminAuditEvent{Action: action, ResourceType: "oauthgrants", ResourceID: g.ID, Message: "client: " + g.ClientName, Source: "auth", RequestIP: r.RemoteAddr, ActorID: g.UserID, ActorKind: "human"})
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTTL.Seconds()),
		"refresh_token": refresh,
	})
}

func (o *oauthServer) serverError(w http.ResponseWriter, what string, err error) {
	o.log.Error("oauth: "+what+" failed", "err", err)
	oauthError(w, http.StatusInternalServerError, "server_error", "try again in a moment")
}

package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// errStaleToken is returned when a JWT's permission version no longer matches
// the user's current one — the client should refresh.
var errStaleToken = errors.New("auth: permission version stale; refresh token")

// errWrongAudience is returned when a JWT carries an audience the request
// does not accept: a token issued for one resource is not valid on another.
var errWrongAudience = errors.New("auth: token audience not valid for this endpoint")

// audienceKey carries the audience a request accepts.
type audienceKey struct{}

// WithAcceptedAudience returns a copy of ctx recording that a JWT whose
// audience is resource is valid for the request. Without it, only a JWT with
// no audience is.
func WithAcceptedAudience(ctx context.Context, resource string) context.Context {
	return context.WithValue(ctx, audienceKey{}, resource)
}

// errLimited is returned when a limited credential is presented to an endpoint
// that does not hold its callers to a limit.
var errLimited = errors.New("auth: this key is limited and not valid for this endpoint")

// limitedKey marks a request context whose endpoint admits a limited credential.
type limitedKey struct{}

func withLimited(ctx context.Context) context.Context {
	return context.WithValue(ctx, limitedKey{}, true)
}

func admitsLimited(ctx context.Context) bool {
	ok, _ := ctx.Value(limitedKey{}).(bool)
	return ok
}

// acceptedAudience reads the audience WithAcceptedAudience stored, or "".
func acceptedAudience(ctx context.Context) string {
	a, _ := ctx.Value(audienceKey{}).(string)
	return a
}

// VersionLookup returns a user's current permission_version — one indexed
// database read. The middleware compares it to the version embedded in a JWT,
// so a token goes stale the moment the user's roles change.
type VersionLookup func(ctx context.Context, userID string) (int, error)

// APIKeyLookup resolves a presented API key to its user, or an error if no
// active key matches.
type APIKeyLookup func(ctx context.Context, key string) (User, error)

// Authenticator authenticates requests from the Authorization header. A token
// shaped like a JWT — two dots — is verified as one; anything else is treated
// as an API key.
//
// **invariant:** Middleware calls the next handler only for a request whose
// credential verified; every other request gets 401.
// BoundLookup resolves an audience (a token's "aud") to the ltree path of the
// group a caller holding that token is bound to. ok reports whether the
// audience is known to the lookup.
type BoundLookup func(ctx context.Context, audience string) (string, bool, error)

type Authenticator struct {
	issuer      *Issuer
	version     VersionLookup
	apiKey      APIKeyLookup
	boundLookup BoundLookup
}

// NewAuthenticator wires an Authenticator. version and apiKey are injected, so
// the package needs no database of its own.
func NewAuthenticator(issuer *Issuer, version VersionLookup, apiKey APIKeyLookup) *Authenticator {
	return &Authenticator{issuer: issuer, version: version, apiKey: apiKey}
}

// SetBoundLookup installs the function that resolves a JWT audience to a bound
// group path. With none installed, no caller is bound.
func (a *Authenticator) SetBoundLookup(fn BoundLookup) {
	a.boundLookup = fn
}

// Middleware authenticates each request and attaches the resolved user to its
// context before calling next.
//
// **invariant:** a JWT with an audience passes only where the request context
// accepts exactly that audience; Middleware accepts none.
// **invariant:** a limited credential (User.Limit) gets 401: an endpoint that
// decides by who the caller is, and not through the permission engine, would not
// hold them to the limit. MiddlewareFor is for the endpoints that do.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return a.middleware("", next)
}

// MiddlewareFor is Middleware for the endpoint whose resource identifier is
// resource: it additionally admits a JWT whose audience is exactly resource,
// and carries that acceptance in the request context so a second
// authentication further in (the MCP schema gate) agrees. An empty resource
// admits no such JWT. It also admits a limited credential, so what the endpoint
// lets a caller do has to be decided by the permission engine.
func (a *Authenticator) MiddlewareFor(resource string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		inner := a.middleware(resource, next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inner.ServeHTTP(w, r.WithContext(withLimited(r.Context())))
		})
	}
}

// MiddlewareOnly admits only a JWT whose audience is exactly resource and
// that the bound lookup resolved to a group. An API key, an audience-less
// session, a delegated token, or any other audience gets 401.
func (a *Authenticator) MiddlewareOnly(resource string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearerToken(r)
			if !ok {
				http.Error(w, "auth: missing bearer token", http.StatusUnauthorized)
				return
			}
			ctx := r.Context()
			ctx = WithAcceptedAudience(ctx, resource)
			user, err := a.authenticate(ctx, token)
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			if user.Actor != "" || user.Audience != resource || user.GroupBound == "" {
				http.Error(w, errWrongAudience.Error(), http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithUser(ctx, user)))
		})
	}
}

func (a *Authenticator) middleware(resource string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			http.Error(w, "auth: missing bearer token", http.StatusUnauthorized)
			return
		}
		ctx := r.Context()
		if resource != "" {
			ctx = WithAcceptedAudience(ctx, resource)
		}
		user, err := a.authenticate(ctx, token)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(ctx, user)))
	})
}

// authenticate verifies a credential and returns its user.
func (a *Authenticator) authenticate(ctx context.Context, token string) (User, error) {
	user, err := a.verify(ctx, token)
	if err == nil && user.Limit != nil && !admitsLimited(ctx) {
		return User{}, errLimited
	}
	return user, err
}

func (a *Authenticator) verify(ctx context.Context, token string) (User, error) {
	if strings.Count(token, ".") == 2 {
		user, err := a.issuer.Verify(token)
		if err != nil {
			return User{}, err
		}
		if user.Audience != "" && user.Audience != acceptedAudience(ctx) {
			return User{}, errWrongAudience
		}
		if a.boundLookup != nil && user.Audience != "" {
			path, ok, err := a.boundLookup(ctx, user.Audience)
			if err != nil {
				return User{}, err
			}
			if ok {
				user.GroupBound = path
			}
		}
		current, err := a.version(ctx, user.ID)
		if err != nil {
			return User{}, fmt.Errorf("auth: permission version lookup: %w", err)
		}
		if current != user.PermissionVersion {
			return User{}, errStaleToken
		}
		return user, nil
	}
	return a.apiKey(ctx, token)
}

// Authenticate verifies a credential and returns its resolved User. It is the
// same check Middleware runs, exposed for handlers outside the middleware chain
// (e.g. schema endpoints) that need identity without the full HTTP wrapper.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (User, error) {
	return a.authenticate(ctx, token)
}

// AuthenticateConnection is Authenticate for a long-lived connection (a
// WebSocket subscription) whose request context may record an accepted
// audience. When the context accepts an audience — an app host stamps its
// origin on the upgrade request — only a JWT whose audience is exactly that
// audience and that the bound lookup resolved to a group is admitted: an API
// key, an audience-less session, a delegated token or a token for any other
// audience is refused, so a connection can never outrun the endpoint that
// mounted it. Without an accepted audience it is Authenticate, except that it
// admits a limited credential: what may be subscribed to is a grant like any other.
func (a *Authenticator) AuthenticateConnection(ctx context.Context, token string) (User, error) {
	user, err := a.authenticate(withLimited(ctx), token)
	if err != nil {
		return user, err
	}
	if aud := acceptedAudience(ctx); aud != "" && (user.Actor != "" || user.Audience != aud || user.GroupBound == "") {
		return User{}, errWrongAudience
	}
	return user, nil
}

// bearerToken extracts the token from an "Authorization: Bearer <token>"
// header.
func bearerToken(r *http.Request) (string, bool) {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

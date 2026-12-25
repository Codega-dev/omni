package auth

import (
	"context"
	"strings"
)

// User is the authenticated principal attached to a request context.
type User struct {
	ID                string
	PermissionVersion int
	Kind              string // "human" | "plugin" | "service" (Users.kind)
	Client            string // OAuth client name from the token's "client" claim; "" for every other credential
	Audience          string // the token's "aud" (RFC 8707 resource); "" for session tokens and every other credential
	Actor             string // the plugin identity acting for this user under a delegated token; "" for every other credential
	GroupBound        string // ltree path of the group a caller is bound to; "" when unbound
}

// Agent returns the agent acting for this user, or "" when the person
// is acting by hand. A delegated token names the plugin in Actor; an
// AI client signed in as the person (an OAuth token whose audience is
// <origin>/mcp) is named "client:<Client>". Any other credential — a
// session, a person's own API key, a plugin on its own key, or an app
// client whose audience is not <origin>/mcp — is by hand.
func (u User) Agent() string {
	if u.Actor != "" {
		return u.Actor
	}
	if u.Client != "" && strings.HasSuffix(u.Audience, "/mcp") {
		return "client:" + u.Client
	}
	return ""
}

// contextKey is unexported so no other package can collide with it.
type contextKey struct{}

// WithUser returns a copy of ctx carrying u.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, contextKey{}, u)
}

// UserFromContext returns the user attached by WithUser, and whether one was
// present.
func UserFromContext(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(contextKey{}).(User)
	return u, ok
}

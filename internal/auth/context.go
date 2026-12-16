package auth

import "context"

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

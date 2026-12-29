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
	KeyID             string // the ApiKeys row the caller presented; "" for every other credential
	Limit             *Limit // what the credential may do at most; nil when it may do all that its owner may
}

// Limit is the ceiling of a credential that can do less than its owner: an API
// key a person made for a program. The owner's own grants are still what
// decides, resolved on every request; a request must be within both. A limit
// therefore never gives anything, and follows the owner down.
//
// **invariant:** a limited caller reaches only the routes that say they admit
// one (Authenticator.MiddlewareFor and AuthenticateConnection), and there
// everything the permission engine decides is held to the limit.
type Limit struct {
	// Roles are role templates, "<plugin>/<role>" as in GroupRoles.template. The
	// credential may do what one of them allows, and nothing when there is none.
	Roles []string `json:"roles"`
	// InGroups holds the credential to Groups and the groups beneath them. With no
	// group left (each was deleted) it may do nothing.
	InGroups bool     `json:"in_groups,omitempty"`
	Groups   []string `json:"groups,omitempty"` // ltree paths
}

// Reaches reports whether a request at the group with the ltree path target is
// inside the limit's groups. An empty target names no group, and is answered by
// asking for each of the limit's groups instead.
func (l *Limit) Reaches(target string) bool {
	if l == nil || !l.InGroups {
		return true
	}
	for _, g := range l.Groups {
		if target == g || strings.HasPrefix(target, g+".") {
			return true
		}
	}
	return false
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

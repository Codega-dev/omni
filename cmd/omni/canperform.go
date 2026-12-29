package main

import (
	"errors"
	"strings"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// errNotYourHandler refuses canPerform's question about somebody else.
var errNotYourHandler = errors.New("canPerform: only the plugin that serves a handler may ask whether another user may invoke it")

// canPerformQuery returns a GraphQL field answering "would the permission
// engine allow me to <action> on <resource>?" — the same decision every
// resolver hook makes, exposed read-only so clients can show or hide edit
// affordances instead of offering writes that will be refused. Pure policy
// introspection: no consumer concepts, no side effects.
//
// With user, the question is about that person: may they invoke a handler? Only
// the plugin that serves the handler may ask, for work somebody ordered from it
// and it does later, when their token has long expired. It learns nothing new:
// every call the server relays to it already says that its caller was allowed.
//
// **Ensures:** a disabled or deleted account may do nothing, and the rules used
// are those of its permission version now, never older ones from the cache.
// **On a question about somebody else from anyone but the handler's plugin:**
// errNotYourHandler, whatever the answer would be.
//
// With groupId the question is about that group, as a write to one of its rows
// is: a grant counts when it is held there, above it or in the root group. A
// plugin that serves several groups asks it as its caller, or about the person it
// works for later, because the grant to invoke its handler only says that they
// hold one somewhere.
//
// owner names the account of the plugin that serves a handler, "" for none.
func canPerformQuery(eng *permissions.Engine, scope engine.WriteScope, owner func(handler string) string, db adminAuditDB) *graphql.Field {
	return &graphql.Field{
		Type:        graphql.Boolean,
		Description: "Whether the caller may perform action (read/write/delete/subscribe/invoke) on the resource (lowercased table name, or handler:<name> for invoke). With user, whether that user may: only for invoking a handler, and only for the plugin that serves it. With groupId, in that group.",
		Args: graphql.FieldConfigArgument{
			"resource": {Type: graphql.NewNonNull(graphql.String)},
			"action":   {Type: graphql.NewNonNull(graphql.String)},
			"user":     {Type: graphql.ID},
			"groupId":  {Type: graphql.ID},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			resource, _ := p.Args["resource"].(string)
			action, _ := p.Args["action"].(string)
			req := permissions.Request{ResourceType: strings.ToLower(resource), Action: strings.ToLower(action)}
			if u, ok := auth.UserFromContext(p.Context); ok {
				req.UserID = u.ID
			}
			if other, _ := p.Args["user"].(string); other != "" && other != req.UserID {
				handler, isHandler := strings.CutPrefix(resource, "handler:")
				if !isHandler || req.Action != "invoke" || req.UserID == "" || owner(handler) != req.UserID {
					return false, errNotYourHandler
				}
				version, err := accountState(p.Context, db, other)
				if errors.Is(err, errAccountDisabled) || errors.Is(err, errAccountGone) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				req.UserID, req.PermissionVersion = other, version
			}
			if group, given := p.Args["groupId"].(string); given {
				// An empty id is a caller that lost its group, not one that asks
				// about none.
				ctx := p.Context
				if u, _ := auth.UserFromContext(ctx); u.ID != req.UserID {
					ctx = auth.WithUser(ctx, auth.User{ID: req.UserID, PermissionVersion: req.PermissionVersion})
				}
				allowed, err := engine.AllowedInGroup(ctx, eng, scope, req.Action, req.ResourceType, group)
				return err == nil && allowed, err
			}
			allowed, err := eng.Authorize(p.Context, req)
			if err != nil {
				return false, err
			}
			return allowed, nil
		},
	}
}

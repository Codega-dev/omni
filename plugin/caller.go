package plugin

import (
	"context"
	"errors"

	"example.com/omni/internal/pluginproto"
)

// ErrNoCaller is AsCaller's answer for a request that carries no caller
// token: a server dispatch, a plugin or operator caller, or a server that
// predates delegation. A handler that must act as its caller refuses the
// call (NOT_ALLOWED) rather than falling back to its own key.
var ErrNoCaller = errors.New("plugin: this request carries no caller token")

// actingKey carries the bearer AsCaller or AsSelf chose: the caller token, or
// "" for the plugin's own key.
type actingKey struct{}

// AsCaller returns a context in which this SDK's omni calls (Execute, Query,
// Mutate, and Client.Bearer for hand-built requests) authenticate as the
// person who made the relayed request, with the delegated token omni minted
// for it. Without a caller token on ctx it returns ErrNoCaller.
//
// **invariant:** acting as the caller is opt-in per context; a handler that
// never calls AsCaller calls omni with the plugin's own key, as before.
func AsCaller(ctx context.Context) (context.Context, error) {
	tok, ok := pluginproto.CallerTokenFromContext(ctx)
	if !ok {
		return ctx, ErrNoCaller
	}
	return context.WithValue(ctx, actingKey{}, tok), nil
}

// AsSelf returns a context in which this SDK's omni calls use the plugin's
// own key, even inside a relayed request already switched by AsCaller. The
// plugin's own key is for its own background work.
func AsSelf(ctx context.Context) context.Context {
	return context.WithValue(ctx, actingKey{}, "")
}

// callerBearer returns the caller token AsCaller chose for ctx, if any.
func callerBearer(ctx context.Context) (string, bool) {
	tok, _ := ctx.Value(actingKey{}).(string)
	return tok, tok != ""
}

// Bearer returns the token a request to omni made under ctx carries: the
// caller token under AsCaller, the plugin's own key otherwise. Plugins that
// build their own HTTP requests to omni set "Authorization: Bearer " + it.
// Handle it as a secret.
func (c *Client) Bearer(ctx context.Context) string {
	if tok, ok := callerBearer(ctx); ok {
		return tok
	}
	return c.APIKey()
}

// WithCallerToken returns a copy of ctx carrying token as the request's
// caller token, exactly as the SDK does before dispatching a reverse-RPC
// request to a handler. It exists so out-of-module plugin tests can
// fabricate a delegated request for a handler under test, as WithIdentity
// does for the identity. Production plugin code never needs it — the SDK
// attaches the token itself.
func WithCallerToken(ctx context.Context, token string) context.Context {
	return pluginproto.WithCallerToken(ctx, token)
}

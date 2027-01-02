package plugin

import (
	"context"
	"encoding/json"
	"errors"

	"example.com/omni/internal/pluginproto"
)

// CallerMayInvoke reports whether the caller of the relayed request ctx belongs
// to may invoke handler for groupID: whether their grant is held in that group,
// above it or in the root group.
//
// omni has already checked that they hold the grant somewhere, which is enough
// for a plugin with one subject. A plugin that serves several groups' own things
// (a repository, a mailbox, a ledger for each) asks this for the group of the one
// the request is about, before it does anything: a role in one group is then
// nothing in another.
//
// **Requires:** a handler's context, as the SDK gave it.
// **Ensures:** the question goes out with the caller's delegated token, never the
// plugin's own key. A caller that is itself a plugin is not asked about: a plugin
// has one role, in the root group, which reaches every group. Nor is the server.
// **On error:** false with the error. A request that names no caller who can be
// asked about is ErrNoCaller, and an empty groupID is an error.
func (c *Client) CallerMayInvoke(ctx context.Context, handler, groupID string) (bool, error) {
	if groupID == "" {
		return false, errors.New("plugin: no group to ask about")
	}
	if id, ok := pluginproto.IdentityFromContext(ctx); ok && (id.Kind == "plugin" || id.Kind == KindServer) {
		return true, nil
	}
	callerCtx, err := AsCaller(ctx)
	if err != nil {
		return false, err
	}
	raw, err := c.Execute(callerCtx, `query($resource: String!, $group: ID!) { canPerform(resource: $resource, action: "invoke", groupId: $group) }`,
		map[string]any{"resource": "handler:" + handler, "group": groupID})
	if err != nil {
		return false, err
	}
	var out struct {
		CanPerform bool `json:"canPerform"`
	}
	err = json.Unmarshal(raw, &out)
	return err == nil && out.CanPerform, err
}

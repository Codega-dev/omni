package main

import (
	"context"
	"fmt"

	"example.com/omni/internal/auth"
)

// newDelegationMinter returns the PluginHTTPHandler.Delegate that signs a
// relayed call's caller token: a delegated JWT for caller, acted on by
// pluginIdentity, living auth.DelegatedTTL. A human or service caller is
// minted for; any other kind is refused by auth.Issuer.IssueDelegated.
//
// **invariant:** the token carries the caller's permission version as the
// database holds it at mint time, never the one on the request's credential:
// an API-key caller's auth.User carries none, and a stale version would make
// the token fail on arrival.
func newDelegationMinter(lookup auth.VersionLookup, issuer *auth.Issuer) func(ctx context.Context, caller auth.User, pluginIdentity string) (string, error) {
	return func(ctx context.Context, caller auth.User, pluginIdentity string) (string, error) {
		pv, err := lookup(ctx, caller.ID)
		if err != nil {
			return "", fmt.Errorf("delegation: permission version lookup: %w", err)
		}
		caller.PermissionVersion = pv
		return issuer.IssueDelegated(caller, pluginIdentity, auth.DelegatedTTL)
	}
}

package plugin

import (
	"context"
	"time"
)

// freshSignInSkew is the clock difference RequireFreshSignIn allows between
// the server and the plugin's host, either way.
const freshSignInSkew = time.Minute

// RequireFreshSignIn returns the caller's identity if they signed in again
// for this very request, no longer than maxAge ago, and otherwise a refusal
// with code CodeFreshSignInRequired, which a client answers by running the
// fresh sign-in and repeating the call with its proof. Use it as the first
// line of a handler that records something in a person's name:
//
//	id, err := plugin.RequireFreshSignIn(ctx, 5*time.Minute)
//	if err != nil {
//		return nil, err
//	}
//	// id.UserID signed in at time.Unix(id.AuthTime, 0) by id.AuthMethod.
//
// The server verified the proof and used it up before the handler ran, so a
// repeated request does not pass again.
//
// **invariant:** it succeeds only for a human caller the server vouched a
// sign-in for; an ordinary session, however new, is refused.
func RequireFreshSignIn(ctx context.Context, maxAge time.Duration) (Identity, error) {
	id, _ := IdentityFromContext(ctx)
	age := time.Since(time.Unix(id.AuthTime, 0))
	if id.UserID == "" || id.Kind != "human" || id.AuthTime <= 0 || id.AuthMethod == "" ||
		age > maxAge+freshSignInSkew || age < -freshSignInSkew {
		return Identity{}, Refusef(CodeFreshSignInRequired, "sign in again to confirm this")
	}
	return id, nil
}

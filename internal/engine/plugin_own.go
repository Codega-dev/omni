package engine

import (
	"context"
	"strings"

	"example.com/omni/internal/auth"
)

// OwnPrefix begins the names of the handlers that the server answers itself, as a
// plugin's name begins those of the plugin. No plugin may register one.
const OwnPrefix = "omni."

// OwnHandler is a handler of the server itself (PluginHTTPHandler.Own).
type OwnHandler struct {
	Answer func(ctx context.Context, body []byte) ([]byte, error)
	// Public answers everybody who is signed in: for what says nothing about the
	// server's data, such as how a page looks, or is about the caller's own account
	// alone. Without it the caller needs invoke on
	// "handler:<name>", as for a plugin's.
	Public bool
}

func isOwn(handler string) bool { return strings.HasPrefix(strings.ToLower(handler), OwnPrefix) }

// callOwn is call for a handler of the server itself. A call with a signing proof is
// refused, and the proof is not used up: none of these asks for a fresh sign-in.
//
// **On error:** ErrNotAuthorized, also for a public handler when nobody is signed in,
// ErrNoHandler, *SigningProofError, or the handler's own.
func (h *PluginHTTPHandler) callOwn(ctx context.Context, handler string, body []byte, proof bool) ([]byte, error) {
	own, ok := h.Own[handler]
	if u, known := auth.UserFromContext(ctx); own.Public && (!known || u.ID == "") {
		return nil, ErrNotAuthorized
	}
	if !own.Public && h.Authorize != nil {
		if err := h.Authorize(ctx, "invoke", "handler:"+strings.ToLower(handler)); err != nil {
			return nil, ErrNotAuthorized
		}
	}
	if !ok {
		return nil, ErrNoHandler
	}
	if proof {
		return nil, &SigningProofError{CodeProofUnavailable, handler + " takes no signing proof"}
	}
	cctx, cancel := context.WithTimeout(ctx, h.timeoutFor(handler))
	defer cancel()
	return own.Answer(cctx, body)
}

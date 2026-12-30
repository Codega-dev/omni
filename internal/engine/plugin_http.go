package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/internal/ratelimit"
)

// PluginHTTPHandler proxies client HTTP requests to whichever plugin
// has registered a matching handler via the PluginRouter. Mount it
// under "/plugin/" — the URL path after the prefix becomes the
// handler name dispatched through router.Dispatch.
//
// Body is opaque: the handler reads the request body verbatim and
// forwards it as the rpc.request payload; the plugin's rpc.response
// body becomes the response body. Content-Type is fixed to
// application/json since the wire protocol uses JSON.
//
// **invariant:** every successful Dispatch returns the plugin's body
// untouched. Error status codes map: ErrNoHandler → 503, context
// timeout → 504, a request too large for the plugin connection → 413, any
// other rpc.error → 502, a refused signing proof → 403 (503 when it could not
// be checked), all other errors → 500.
// **invariant:** a handler named in Timeouts waits that long; every other
// handler waits Timeout (DispatchTimeout when unset).
type PluginHTTPHandler struct {
	Router *PluginRouter
	// Prefix is the URL prefix stripped before the path becomes the
	// handler name. Defaults to "/plugin/".
	Prefix string
	// Timeout caps the round-trip wait. Zero falls back to
	// DispatchTimeout.
	Timeout time.Duration
	// Timeouts overrides Timeout per handler name (the path after Prefix).
	// Long LLM-backed handlers outlive the 30s default — review.ask runs a
	// multi-round tool loop over the row, its shots, and its contract —
	// so they name a longer budget here instead of 504ing mid-thought.
	// Handlers absent from the map wait Timeout. Set it before the first
	// call: every call reads it without a lock, so a later write can crash
	// the server. A budget known only at call time goes to CallWithin.
	Timeouts map[string]time.Duration
	// EnrichIdentity, when set, fills the email / group_ids fields of
	// the identity the server vouches for. It receives the base
	// identity already populated from the authenticated session
	// (UserID + Kind) and returns the enriched copy. cmd/server wires
	// one that looks the values up in the DB; tests may leave it nil
	// (the envelope then carries just UserID + Kind). An error from
	// the resolver is non-fatal — the base identity is forwarded.
	EnrichIdentity func(ctx context.Context, base pluginproto.Identity) (pluginproto.Identity, error)

	// EnrichQuota, when set, resolves the billing quotas for the user
	// making the request: the user's own plan quota and their billing
	// group's plan quota (see Groups.plan_id / Users.billing_group_id).
	// cmd/server wires one that looks up the user's plan and sums
	// current-period usage from the DB, per axis. Tests and callers
	// without a billing integration may leave it nil — the unlimited
	// sentinel is forwarded for both axes in that case. Errors are
	// non-fatal: the returned quotas (sentinels on failure) are
	// forwarded rather than failing the call.
	EnrichQuota func(ctx context.Context, userID string, groupIDs []string) (userQuota, groupQuota pluginproto.Quota, err error)

	// ServerOnlyPrefixes names handler-name prefixes the proxy never relays:
	// those handlers answer only the server's own dispatches (the auth
	// plugin's "auth." resolution trusts its body, so a client must not
	// reach it). A matching name answers 404, as if no such handler existed.
	ServerOnlyPrefixes []string

	// Own are the handlers of the server itself, by their whole name, which
	// begins with OwnPrefix. A client calls them as it calls a plugin's.
	Own map[string]OwnHandler

	// Authorize, when non-nil, gates handler invocation: the proxy calls it
	// as Authorize(ctx, "invoke", "handler:<name>") before relaying, for
	// every caller. A non-nil error answers 403 naming the handler. Nil
	// skips the check (tests, and callers that gate elsewhere).
	Authorize func(ctx context.Context, action, resource string) error

	// Redeem, when non-nil, verifies and uses up the signing proof a request
	// carries in SigningProofHeader, for the authenticated caller, and
	// returns the sign-in the server then vouches for. An error refuses the
	// call; a *SigningProofError names why. Nil refuses every proof.
	Redeem func(ctx context.Context, caller auth.User, proof, remoteAddr string) (SignIn, error)

	// Delegate, when non-nil, mints the delegated caller token a relayed
	// request carries (RPCRequestPayload.CallerToken). Call arranges it
	// for every authorized call whose caller is delegable, and Dispatch
	// calls it once with the identity of the plugin it picked; an error
	// relays the call without a token. Nil sends no token (tests, and
	// servers without an issuer).
	Delegate func(ctx context.Context, caller auth.User, pluginIdentity string) (string, error)
}

// SigningProofHeader carries a signing proof beside a POST /plugin/<handler>
// call. A header, not a body field: the body is the plugin's and is relayed
// untouched, so the plugin would receive a proof put there.
const SigningProofHeader = "X-Omni-Signing-Proof"

// SignIn is a fresh sign-in the server vouches for on one relayed call.
type SignIn struct {
	Time   time.Time
	Method string // auth.SignInOIDC | auth.SignInEmail
}

// Codes of a SigningProofError, stable for clients to branch on. On every one
// but CodeProofUnavailable the person has to sign in again.
const (
	CodeProofInvalid     = "SIGNING_PROOF_INVALID"     // not a proof of this server, or the account's sessions were ended since
	CodeProofExpired     = "SIGNING_PROOF_EXPIRED"     // past its five minutes
	CodeProofUsed        = "SIGNING_PROOF_USED"        // already spent
	CodeProofForeign     = "SIGNING_PROOF_FOREIGN"     // not the caller's own, or the caller is not a person
	CodeProofUnavailable = "SIGNING_PROOF_UNAVAILABLE" // the server could not check or record it
)

// SigningProofError refuses a call because of the signing proof it carried.
type SigningProofError struct{ Code, Message string }

func (e *SigningProofError) Error() string { return "plugin: " + e.Message }

// redeemFunc is Redeem bound to one request's proof.
type redeemFunc func(ctx context.Context, caller auth.User) (SignIn, error)

// redeemer returns what call must redeem for r: nil when r carries no proof.
// A header that is present but empty or repeated is a bad proof, not an
// absent one.
func (h *PluginHTTPHandler) redeemer(r *http.Request) redeemFunc {
	proofs := r.Header.Values(SigningProofHeader)
	if len(proofs) == 0 {
		return nil
	}
	return func(ctx context.Context, caller auth.User) (SignIn, error) {
		if h.Redeem == nil {
			return SignIn{}, &SigningProofError{CodeProofUnavailable, "this server accepts no signing proofs"}
		}
		if len(proofs) > 1 || strings.TrimSpace(proofs[0]) == "" {
			// Redeem refuses an empty proof and records it; the answer here
			// is a refusal whatever it returns.
			_, _ = h.Redeem(ctx, caller, "", r.RemoteAddr)
			return SignIn{}, &SigningProofError{CodeProofInvalid, "the signing proof is malformed"}
		}
		return h.Redeem(ctx, caller, strings.TrimSpace(proofs[0]), r.RemoteAddr)
	}
}

// delegable reports whether u may be handed to a plugin as a delegated
// token: an identified person or service account, never a plugin.
func delegable(u auth.User) bool {
	return u.ID != "" && (u.Kind == "human" || u.Kind == "service")
}

// serverOnly reports whether handler falls under a ServerOnlyPrefixes entry.
func (h *PluginHTTPHandler) serverOnly(handler string) bool {
	for _, p := range h.ServerOnlyPrefixes {
		if strings.HasPrefix(handler, p) {
			return true
		}
	}
	return false
}

// NewPluginHTTPHandler wraps a router with default config.
func NewPluginHTTPHandler(router *PluginRouter) *PluginHTTPHandler {
	return &PluginHTTPHandler{
		Router:  router,
		Prefix:  "/plugin/",
		Timeout: DispatchTimeout,
	}
}

// identityFor builds the verified identity for r. It is derived ONLY
// from the authenticated session attached by the auth middleware —
// never from the request body — so a client cannot spoof who it is.
func (h *PluginHTTPHandler) identityFor(ctx context.Context) pluginproto.Identity {
	id := pluginproto.Identity{}
	if u, ok := auth.UserFromContext(ctx); ok {
		id.UserID = u.ID
		id.Kind = u.Kind
	}
	if h.EnrichIdentity != nil {
		if enriched, err := h.EnrichIdentity(ctx, id); err == nil {
			id = enriched
		}
	}
	return id
}

// timeoutFor resolves the round-trip budget for handler: its Timeouts
// entry when named, else Timeout, else DispatchTimeout.
func (h *PluginHTTPHandler) timeoutFor(handler string) time.Duration {
	if h.Timeouts != nil {
		if d, ok := h.Timeouts[handler]; ok && d > 0 {
			return d
		}
	}
	if h.Timeout > 0 {
		return h.Timeout
	}
	return DispatchTimeout
}

// ErrServerOnly is Call's refusal of a handler under ServerOnlyPrefixes.
var ErrServerOnly = errors.New("plugin: handler is server-only")

// ErrNotAuthorized is Call's refusal when Authorize rejects the caller.
var ErrNotAuthorized = errors.New("plugin: not authorized to invoke handler")

// Call relays one invocation of handler with the given body: the
// server-only refusal, Authorize, identity and quota enrichment, the
// per-handler timeout, and Dispatch. It is the one relay the HTTP proxy
// and the MCP endpoint share. The wait on the plugin is excluded from the
// caller's rate-limit charge; what the plugin does on this server as the
// caller is charged by those requests themselves.
//
// **invariant:** a call through here never carries a fresh sign-in: only
// ServeHTTP can present a signing proof, so MCP and any other relay sends
// the plugin empty AuthTime and AuthMethod.
// **invariant:** errors are typed: ErrServerOnly, ErrNotAuthorized,
// ErrNoHandler, context.DeadlineExceeded, *PluginRPCError (tested with
// errors.Is / errors.As); anything else is a dispatch failure.
func (h *PluginHTTPHandler) Call(ctx context.Context, handler string, body []byte) ([]byte, error) {
	return h.call(ctx, handler, body, nil)
}

// CallWithin is Call with a round-trip budget for this one call. A budget
// the Timeouts map names for handler still wins.
func (h *PluginHTTPHandler) CallWithin(ctx context.Context, handler string, body []byte, budget time.Duration) ([]byte, error) {
	if d, ok := h.Timeouts[handler]; ok && d > 0 {
		budget = d
	}
	return h.callWithin(ctx, handler, body, nil, budget)
}

// call is Call, plus the redemption of the proof the request carried (nil for
// none). The proof is used up after the caller's right to the handler is
// known and before the plugin sees anything, so a refused or unroutable call
// costs no proof and a proof never reaches two calls.
//
// **invariant:** with a redeem the call reaches the plugin only if it
// succeeded; a refused proof never continues as a call without one.
func (h *PluginHTTPHandler) call(ctx context.Context, handler string, body []byte, redeem redeemFunc) ([]byte, error) {
	return h.callWithin(ctx, handler, body, redeem, h.timeoutFor(handler))
}

// callWithin is call with the round-trip budget given.
func (h *PluginHTTPHandler) callWithin(ctx context.Context, handler string, body []byte, redeem redeemFunc, budget time.Duration) ([]byte, error) {
	if h.serverOnly(handler) {
		return nil, ErrServerOnly
	}
	if isOwn(handler) {
		return h.callOwn(ctx, handler, body, redeem != nil)
	}
	if h.Authorize != nil {
		if err := h.Authorize(ctx, "invoke", "handler:"+strings.ToLower(handler)); err != nil {
			return nil, ErrNotAuthorized
		}
	}
	var signIn SignIn
	if redeem != nil {
		if h.Router.pickEntry(handler) == nil {
			return nil, ErrNoHandler
		}
		caller, _ := auth.UserFromContext(ctx)
		var err error
		if signIn, err = redeem(ctx, caller); err != nil {
			return nil, err
		}
	}
	if u, ok := auth.UserFromContext(ctx); ok && h.Delegate != nil && delegable(u) {
		mctx := ctx
		ctx = withDelegation(ctx, func(pluginIdentity string) (string, error) {
			return h.Delegate(mctx, u, pluginIdentity)
		})
	}
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	identity := h.identityFor(ctx)
	// Set last and unconditionally, so nothing upstream can supply them.
	identity.AuthTime, identity.AuthMethod = 0, ""
	if redeem != nil {
		identity.AuthTime, identity.AuthMethod = signIn.Time.Unix(), signIn.Method
	}
	userQuota := pluginproto.UnlimitedQuota()
	groupQuota := pluginproto.UnlimitedQuota()
	if h.EnrichQuota != nil && identity.UserID != "" {
		// Fail-open and explicit: the resolver returns the unlimited
		// sentinel for any axis it cannot resolve, and Call forwards
		// whatever came back even when err != nil.
		uq, gq, _ := h.EnrichQuota(ctx, identity.UserID, identity.GroupIDs)
		userQuota, groupQuota = uq, gq
	}
	start := time.Now()
	out, err := h.Router.Dispatch(cctx, handler, identity, userQuota, groupQuota, json.RawMessage(body))
	ratelimit.Exclude(ctx, time.Since(start))
	return out, err
}

// Budget is the round-trip wait Call grants handler.
func (h *PluginHTTPHandler) Budget(handler string) time.Duration { return h.timeoutFor(handler) }

func (h *PluginHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Router == nil {
		http.Error(w, "plugin router not configured", http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	prefix := h.Prefix
	if prefix == "" {
		prefix = "/plugin/"
	}
	handler := strings.TrimPrefix(r.URL.Path, prefix)
	if handler == "" || strings.ContainsAny(handler, "/?") {
		http.Error(w, "missing or malformed handler name", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	result, err := h.call(WithAuditRequest(r.Context(), r.RemoteAddr, "plugin"), handler, body, h.redeemer(r))
	var proofErr *SigningProofError
	switch {
	case errors.As(err, &proofErr):
		status := http.StatusForbidden
		if proofErr.Code == CodeProofUnavailable {
			status = http.StatusServiceUnavailable
		}
		payload, _ := json.Marshal(map[string]string{"code": proofErr.Code, "message": proofErr.Message})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(payload)
		return
	case errors.Is(err, ErrServerOnly):
		http.NotFound(w, r)
		return
	case errors.Is(err, ErrNotAuthorized):
		http.Error(w, "not authorized to invoke "+handler, http.StatusForbidden)
		return
	case errors.Is(err, ErrNoHandler):
		http.Error(w, "no plugin registered for "+handler, http.StatusServiceUnavailable)
		return
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "plugin handler timed out", http.StatusGatewayTimeout)
		return
	case err != nil:
		var rpcErr *PluginRPCError
		if errors.As(err, &rpcErr) {
			payload, _ := json.Marshal(map[string]string{
				"code":    rpcErr.Code,
				"message": rpcErr.Message,
			})
			status := http.StatusBadGateway
			if rpcErr.Code == pluginproto.CodeRequestTooLarge {
				status = http.StatusRequestEntityTooLarge
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(payload)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(result)
}

// Package pluginproto holds the wire types shared between the server's
// plugin router (internal/engine) and the plugin SDK (codegen/plugin).
// Keeping them here avoids a dependency cycle and gives both sides one
// definition of the reverse-RPC identity envelope.
package pluginproto

import (
	"context"
	"encoding/json"
	"fmt"
)

// Quota carries the billing limits and current-period usage for one billing
// axis — the calling user (see Quota) or their billing group (see the
// GroupQuota envelope field). The server populates it from the plans +
// usage tables and injects it into each rpc.request envelope alongside
// Identity. A missing quota (ok == false from QuotaFromContext) means the
// request carried no quota envelope — treat as unlimited.
//
// **invariant:** a NEGATIVE MaxStorageBytes / MaxAISpendCents means
// "unlimited"; ZERO means "deny-all" — even when usage is also zero, the
// axis is over. Usage fields stay >= 0 (the server clamps the summed
// StorageDelta at read time so deletes that overshoot read back as 0).
type Quota struct {
	// MaxStorageBytes is the plan limit for B2 storage in bytes.
	// <0 = unlimited, 0 = deny-all.
	MaxStorageBytes int64 `json:"max_storage_bytes"`
	// StorageBytesUsed is the sum of all StorageDelta rows for this axis,
	// clamped at zero.
	StorageBytesUsed int64 `json:"storage_bytes_used"`
	// MaxAISpendCents is the monthly cap for LLM spend in USD cents.
	// <0 = unlimited, 0 = deny-all. 100 = $1.00.
	MaxAISpendCents int64 `json:"max_ai_spend_cents"`
	// AISpendCentsMonth is the total LLM spend charged so far in the current
	// calendar month (UTC), in USD cents.
	AISpendCentsMonth int64 `json:"ai_spend_cents_month"`
}

// UnlimitedQuota is the explicit fail-open sentinel the server forwards
// when no plan configures an axis (no plan row, unknown user/group, or a
// query error): negative limits on every axis, zero usage. It is never
// the zero value — Quota{} means deny-all on every axis.
func UnlimitedQuota() Quota {
	return Quota{MaxStorageBytes: -1, MaxAISpendCents: -1}
}

// StorageOver reports whether the storage axis is exhausted: a
// non-negative limit with usage at or above it. Negative usage (which the
// server never sends — it clamps) counts as zero.
func (q Quota) StorageOver() bool {
	if q.MaxStorageBytes < 0 {
		return false
	}
	used := q.StorageBytesUsed
	if used < 0 {
		used = 0
	}
	return used >= q.MaxStorageBytes
}

// AIOver reports whether the monthly AI-spend axis is exhausted, with the
// same negative-means-unlimited / zero-means-deny rule as StorageOver.
func (q Quota) AIOver() bool {
	if q.MaxAISpendCents < 0 {
		return false
	}
	used := q.AISpendCentsMonth
	if used < 0 {
		used = 0
	}
	return used >= q.MaxAISpendCents
}

// Over reports whether any axis of q is exhausted.
func (q Quota) Over() bool { return q.StorageOver() || q.AIOver() }

// Allow reports whether an action gated on BOTH the user's quota and their
// billing group's quota may proceed: allowed only while NEITHER axis is
// over (deny if userOver OR groupOver). Either axis missing (a negative
// limit) never denies on its own.
func Allow(user, group Quota) bool { return !user.Over() && !group.Over() }

// Heartbeat is the optional body of a heartbeat frame — the plugin's
// self-sampled state of health. Pointer fields: nil means "the sampler
// could not produce this metric" (non-Linux dev boxes, or the first
// beat before a CPU delta exists) — the server writes no row for a nil
// metric rather than recording zeros.
type Heartbeat struct {
	// CPUPercent is percent of one core over the interval since the
	// previous beat (100 = one core fully busy; can exceed 100 on
	// multi-threaded plugins).
	CPUPercent *float64 `json:"cpu_percent,omitempty"`
	// RSSBytes is the process resident set size in bytes.
	RSSBytes *int64 `json:"rss_bytes,omitempty"`
	// GPUs is one reading per card from the reporter's inventory. Empty
	// or nil means "no probe" (no nvidia-smi, or a plugin with nothing
	// to say about cards) — the server writes no rows rather than zeros.
	// Name is the reporter's card slug, unique within its inventory
	// ("rtx_5060_ti", or "rtx_5060_ti_0" / "_1" when two cards share a
	// model); the server stores it inside the metric name, so slug
	// stability across restarts is the reporter's contract.
	GPUs []GPUHealth `json:"gpus,omitempty"`
}

// GPUHealth is one graphics card's reading at one heartbeat: the numbers
// nvidia-smi reports, as floats for the decimal value column. A card
// present in the slice was measured; there is no partial-card state.
type GPUHealth struct {
	// Name is the card slug (see Heartbeat.GPUs).
	Name string `json:"name"`
	// UtilPct is percent compute utilization, 0..100.
	UtilPct float64 `json:"util_pct"`
	// MemUsedMB / MemTotalMB are megabytes used and installed. Total
	// rides along so a chart can render percent without a second query.
	MemUsedMB  float64 `json:"mem_used_mb"`
	MemTotalMB float64 `json:"mem_total_mb"`
	// TempC is degrees Celsius; PowerW is watts drawn.
	TempC  float64 `json:"temp_c"`
	PowerW float64 `json:"power_w"`
}

type quotaKey struct{}

// WithQuota returns a copy of ctx carrying q. The plugin SDK calls this
// before dispatching so handlers can read the billing quota off the context.
func WithQuota(ctx context.Context, q Quota) context.Context {
	return context.WithValue(ctx, quotaKey{}, q)
}

// QuotaFromContext returns the quota the SDK attached, and whether one was
// present. A missing quota (ok == false) means the request carried no quota
// envelope — treat as unlimited.
func QuotaFromContext(ctx context.Context) (Quota, bool) {
	q, ok := ctx.Value(quotaKey{}).(Quota)
	return q, ok
}

type groupQuotaKey struct{}

// WithGroupQuota returns a copy of ctx carrying the billing GROUP quota
// for the request: the plan limits + usage of the caller's billing group
// (see Groups.plan_id / Users.billing_group_id). The plugin SDK calls
// this alongside WithQuota before dispatching.
func WithGroupQuota(ctx context.Context, q Quota) context.Context {
	return context.WithValue(ctx, groupQuotaKey{}, q)
}

// GroupQuotaFromContext returns the billing-group quota the SDK attached,
// and whether one was present. A missing group quota (ok == false) means
// the request carried no group-quota envelope — treat as unlimited (no
// billing group resolved for this caller).
func GroupQuotaFromContext(ctx context.Context) (Quota, bool) {
	q, ok := ctx.Value(groupQuotaKey{}).(Quota)
	return q, ok
}

// Identity is the verified principal the server vouches for when it
// proxies a client request to a plugin. The server populates it from
// the authenticated session and OVERWRITES anything the client put in
// the request — so a plugin can trust these fields without re-checking.
//
// The shape deliberately mirrors the claim set a JWT would carry
// (subject, email, groups), so a future JWT auth path is a drop-in
// source: whether the client authenticated with an API key today or a
// JWT later, the server fills the same struct and the plugin never
// changes.
//
// **invariant:** a plugin reads identity ONLY from here (via the
// context helper below), never from the client-supplied request body.
type Identity struct {
	UserID   string   `json:"user_id,omitempty"`
	Email    string   `json:"email,omitempty"`
	GroupIDs []string `json:"group_ids,omitempty"`
	// BillingGroupID is the group whose plan quota gates this caller
	// (Users.billing_group_id, else the single direct membership, else
	// empty = no billing group). Writers stamp it onto usage rows
	// (StorageDelta.group_id, AiCalls.group_id) so group sums stay
	// exact; empty stamps NULL (excluded from group sums).
	BillingGroupID string `json:"billing_group_id,omitempty"`
	Kind           string `json:"kind,omitempty"` // "human" | "plugin" | "service" | KindServer
	// AuthTime and AuthMethod say that the caller signed in again for this
	// one request: the Unix time of that sign-in and how it was done
	// ("oidc" or "email"). Both are zero on an ordinary request, which says
	// nothing about how old the caller's session is. Read them through the
	// SDK's RequireFreshSignIn.
	//
	// **invariant:** only the server sets them, and only after it verified
	// and used up a signing proof belonging to the caller; nothing in the
	// request body, and no identity a client names, ever reaches them.
	AuthTime   int64  `json:"auth_time,omitempty"`
	AuthMethod string `json:"auth_method,omitempty"`
}

// KindServer marks a request the server itself dispatched, as opposed to
// one it relayed for an authenticated client. No account can carry it:
// users.kind is human, plugin or service, and the HTTP proxy derives Kind from the
// authenticated account. Handlers that must only ever answer the server
// (the auth plugin's identity resolution) require it.
const KindServer = "server"

// BootstrapSocketPath is where a production server serves plugin bootstrap
// over a Unix socket. The server reads the caller's OS user from the kernel
// and issues a plugin's key only to that plugin's own system user, so no
// key is stored or configured. When the socket is absent (development, or a
// non-Linux host) bootstrap falls back to loopback HTTP.
const BootstrapSocketPath = "/run/omni/bootstrap.sock"

// Stable rpc.error codes a handler may return so its caller can act on the
// outcome rather than parse a message. Anything else arrives as
// HANDLER_ERROR, a fault.
const (
	// CodeNotAllowed is a deliberate refusal: the request was understood
	// and the answer is no. A caller must not retry it elsewhere.
	CodeNotAllowed = "NOT_ALLOWED"
	// CodeRateLimited is a refusal that lifts with time.
	CodeRateLimited = "RATE_LIMITED"
	// CodeUnsupported means the handler does not serve this request's
	// subject (an identity provider it has no driver for); the caller may
	// handle it some other way.
	CodeUnsupported = "UNSUPPORTED"
	// CodeNotFound says the thing the request names does not exist, as opposed
	// to a fault in looking for it.
	CodeNotFound = "NOT_FOUND"
	// CodeFreshSignInRequired asks the caller to sign in again and repeat
	// the request with the signing proof that gives them.
	CodeFreshSignInRequired = "FRESH_SIGN_IN_REQUIRED"
)

// Codes of a call the plugin connection could not carry. The server or the
// SDK sets them, not a handler.
const (
	// CodeRequestTooLarge refuses a request over MaxRequestBytes. The
	// handler never saw it.
	CodeRequestTooLarge = "REQUEST_TOO_LARGE"
	// CodeReplyTooLarge stands in for an answer over MaxReplyBytes. The
	// handler has run.
	CodeReplyTooLarge = "REPLY_TOO_LARGE"
	// CodeDisconnected ends a call whose plugin went away before it
	// answered. The handler may have run.
	CodeDisconnected = "PLUGIN_DISCONNECTED"
)

// The largest message each side of a plugin connection reads, as encoded: the
// envelope counts, and so does JSON escaping. One connection carries every
// call to a plugin, and the SDK's reader drops it over a larger message, so a
// sender checks first.
//
// **invariant:** MaxRequestBytes is what every published SDK reads and
// MaxReplyBytes what every released server reads; neither may grow for a
// peer that has not said it reads more.
const (
	MaxRequestBytes = 8 << 20
	MaxReplyBytes   = 16 << 20
)

// TooLargeMessage explains a message over limit; what is "request" or "answer".
func TooLargeMessage(what string, limit int) string {
	return fmt.Sprintf("the %s is larger than the %d bytes one message to or from a plugin may be", what, limit)
}

// Grant is one declared permission: an action on a resource.
// Resources are lower-cased table names (read/write/delete/subscribe)
// or handler:<name> (invoke). Actions are read, write, delete,
// subscribe, or invoke.
type Grant struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

// RoleTemplate is one named role template a plugin ships (roles.txt):
// the grants a group instantiates when the operator enables the module
// for it. Grants use the same shape as Grant; invoke resources name
// handler:<name> handlers the plugin announces.
type RoleTemplate struct {
	Name   string  `json:"name"`
	Grants []Grant `json:"grants"`
}

// ServerIdentity is the identity the server attaches to its own dispatches.
func ServerIdentity() Identity { return Identity{Kind: KindServer} }

type identityKey struct{}

// WithIdentity returns a copy of ctx carrying id. The plugin SDK calls
// this before dispatching to a handler so the handler can read the
// verified identity off the context.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// IdentityFromContext returns the identity the SDK attached, and
// whether one was present. A missing identity (ok == false) means the
// request didn't carry an envelope — treat that as unauthenticated.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

type callerTokenKey struct{}

// WithCallerToken returns a copy of ctx carrying token, the delegated token
// the server minted for the request's caller. The plugin SDK calls this
// beside WithIdentity before dispatching to a handler.
func WithCallerToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, callerTokenKey{}, token)
}

// CallerTokenFromContext returns the caller token WithCallerToken attached,
// and whether a non-empty one was present.
func CallerTokenFromContext(ctx context.Context) (string, bool) {
	tok, _ := ctx.Value(callerTokenKey{}).(string)
	return tok, tok != ""
}

// ToolSpec is one handler a plugin advertises as a model-facing tool
// (see Plugin.Tool). It rides the register frame beside Handlers; the
// server lists it on the MCP endpoint. Name must be one of the frame's
// handlers and Description must be non-empty.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
}

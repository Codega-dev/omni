package marks

// Durable claim-then-run bookkeeping for bound-state handlers.
//
// The SDK Deduper (plugin/dedup.go) is in-memory, per-process, and
// time-coarse: a restart loses it, and two instances share nothing. Marks
// are its durable successor with the same call position (first line of the
// handler) and relay's proven semantics (claim-then-run, leases, bounded
// attempts, dead-lettering — see plugins/relay/jobs.go):
//
//   - Claim inserts (or adopts) one row per (plugin, ticket, state,
//     generation). Concurrent claimants serialize on the key: exactly one
//     wins, the rest skip. Re-entry after completion starts a new
//     generation — new entry, new work.
//   - Complete closes the lineage. Fail spends one attempt (exponential
//     backoff, relay's 30s→1h curve); exhausted attempts go dead.
//   - Leases bound crash recovery: an expired open claim is adoptable, so
//     a dead worker's tickets re-fire instead of parking forever.
//
// Key = (plugin, ticket, state, generation) doubles as the idempotency
// key handed to external systems (charge, deploy, notify): one key from
// event to external effect.

import (
	"context"
	"time"
)

// Statuses mirror relay's job lifecycle, minus schedules.
const (
	StatusClaimed    = "claimed"
	StatusBackingOff = "backing_off"
	StatusDeferred   = "deferred"
	StatusDone       = "done"
	StatusDead       = "dead"
)

// Key names one unit of bound-state work. Generation is assigned by
// Claim: callers pass -1 (meaning "resolve") — or omit Key entirely and
// use the Store methods' plugin/ticket/state arguments.
type Key struct {
	Plugin     string
	Ticket     string
	State      string
	Generation int
}

// Claim is a won unit of work: the generation owned plus the 0-based
// attempt number about to run.
type Claim struct {
	Key     Key
	Attempt int
}

// OpenClaimInfo reports one open lineage for (ticket, state): the claim,
// its owner, its last touch, and whether the row is deferred (waiting for
// its next-run time rather than backing off from a failure).
type OpenClaimInfo struct {
	Claim    Claim
	Owner    string
	Updated  time.Time
	Deferred bool
}

// Store is the marks backend. Implementations must serialize concurrent
// Claim calls on the key (unique constraint or mutex): at most one
// claimant wins per generation.
type Store interface {
	// Claim wins the current unit of work for (plugin, ticket, state):
	// inserts generation 0, advances past terminal lineage, or adopts an
	// expired/overdue open claim. A fresh open claim (own or foreign)
	// loses: claimed=false. Lease bounds crash recovery.
	Claim(ctx context.Context, plugin, ticket, state, owner string, lease time.Duration) (Claim, bool, error)
	// OpenClaim reports any open (claimed/backing_off/deferred-due)
	// lineage for (ticket, state) across plugins, with its owner, last
	// touch, and whether the row is deferred. Used for cooperative
	// deference: another plugin's fresh work is not yours to redo.
	OpenClaim(ctx context.Context, ticket, state string, lease time.Duration) (OpenClaimInfo, bool, error)
	// Defer parks the won claim until until without spending an attempt:
	// the row becomes deferred with its next-run time set to until and
	// its last error set to the reason (clipped like Fail's). A deferred
	// row is open: Claim refuses it while until is in the future and
	// adopts the same generation with the same attempt count once it has
	// passed, exactly as it adopts a backing_off row that is due.
	Defer(ctx context.Context, c Claim, until time.Time, reason string) error
	// Complete closes the lineage. Idempotent: repeating Complete is a no-op.
	Complete(ctx context.Context, c Claim) error
	// Fail spends one attempt with exponential backoff; attempts past
	// maxAttempts go dead. Returns terminal=true when the lineage is dead.
	Fail(ctx context.Context, c Claim, maxAttempts int, problem error) (bool, error)
	// Renew stamps the claim's update time when its row is still `claimed`
	// at that generation. It returns false when the claim is no longer
	// ours: completed, failed, reset, or adopted by another owner.
	// While a handler runs, the runner calls it every third of the lease
	// so a live claim is never adopted mid-run.
	Renew(ctx context.Context, c Claim) (stillOurs bool, err error)
	// Reset drops all lineage for (plugin, ticket, state). Called when the
	// ticket is observed elsewhere: exits abandon lineages, unblocking
	// future re-entry (dead lineage must not veto genuinely new work) and
	// orphaning claims whose ticket moved under another mover.
	Reset(ctx context.Context, plugin, ticket, state string) error
	// Prune deletes terminal lineage older than before. Returns rows removed.
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// ComputeBackoff is relay's curve (plugins/relay/jobs.go): 30s base,
// doubling, 1h cap. Pure, so handlers and tests share it.
func ComputeBackoff(attempts int) time.Duration {
	base := 30 * time.Second
	cap := time.Hour
	d := base
	for i := 0; i < attempts && d < cap; i++ {
		d *= 2
	}
	if d > cap {
		d = cap
	}
	return d
}

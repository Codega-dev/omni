package plugin

// Bound-state runner: the shared-library half of state–function binding.
//
// A plugin declares "I do the work for entries into this state" and the
// runner supplies everything around the domain function: filtered
// subscription, refetch-and-compare, durable claims (marks package),
// outcome-constrained moves with edge verification and TicketLog rows,
// and a reconciliation sweep (downtime catch-up + stuck detection) that
// feeds the same entry point as events.
//
// Wiring (relay precedent: sweep as a sibling goroutine sharing ctx):
//
//	r, err := p.OnBoundState(store, cfg) // validates + subscribes
//	if err != nil { log.Fatal(err) }
//	if err := r.Resolve(ctx); err != nil { log.Fatal(err) } // state/outcome IDs
//	go r.Run(ctx) // sweep loop; returns on ctx done
//	log.Fatal(p.Run(ctx))
//
// Ground rules enforced here: entry requires the ticket to still be in
// the bound state (refetch-and-compare — the move is the marker);
// MoveTo only crosses declared outcomes along existing edges; duplicate
// deliveries collapse on claims; dead lineage parks until the ticket is
// observed elsewhere.

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"example.com/omni/plugin/marks"
)

// BoundTicket is one unit of bound-state work handed to the domain function.
type BoundTicket struct {
	ID          string
	Kind        string
	GroupID     string
	AssigneeID  string // assignee user id, empty when unassigned
	OwnerUserID string // owner user id
	StateID     string
	State       string // bound state name
	Attempt     int    // 0-based attempt from the marks lineage
	Generation  int    // marks lineage generation; re-entry advances it
}

// BoundConfig declares one state binding client-side. Exactly one of Kind
// (ticket-kind discriminator, e.g. "bugs") or Template (template name)
// scopes the state lookup; State names the bound state; Outcomes maps
// outcome keys to state names in the same workflow.
type BoundConfig struct {
	Kind, Template string
	State          string
	Outcomes       map[string]string
	// Assignee restricts this runner to one user id: when set, tickets
	// assigned to anyone else are skipped before any claim, and the sweep
	// asks only for tickets assigned to this user or to nobody. Empty (the
	// default) works every ticket in the bound state.
	Assignee string
	// CompletionTimeout bounds residence: an own open claim older than
	// this spends an attempt (then parks at MaxAttempts). Default 30m.
	CompletionTimeout time.Duration
	// MaxAttempts bounds whole-unit retries before parking. 1 = never
	// auto-retry (deploys). Default 3.
	MaxAttempts int
	// SweepInterval paces the reconciliation sweep. Default 120s.
	SweepInterval time.Duration
	// SweepLimit bounds tickets handled per sweep tick. Default 100.
	SweepLimit int
	// Lease bounds crash recovery for one attempt. Default 60s.
	Lease time.Duration
	// Plugin names this actor for marks lineage (roster id). Required:
	// lineage without an owner is unaccountable.
	Plugin string
	// OnFailure optionally names a state of the same workflow reached when
	// attempts run out: instead of parking in the bound state, the runner
	// moves the ticket there through an existing transition from the bound
	// state, writes one TicketLog error row, resets the lineage and then
	// calls OnExhausted as usual. Empty (the default) parks in place.
	OnFailure string
	// Do does the work and returns an outcome key from Outcomes.
	Do func(ctx context.Context, t BoundTicket) (string, error)
	// OnExhausted pages the operator when attempts run out (parked ticket
	// needs a human). Optional but strongly recommended.
	OnExhausted func(ctx context.Context, t BoundTicket, attempts int, lastErr error)
	// Concurrency bounds how many tickets one runner works at once.
	// Events and the sweep hand ticket ids to a pool of this many workers
	// and return without waiting for the handler. Default 1.
	Concurrency int
}

func (c BoundConfig) withDefaults() BoundConfig {
	if c.CompletionTimeout <= 0 {
		c.CompletionTimeout = 30 * time.Minute
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.SweepInterval <= 0 {
		c.SweepInterval = 120 * time.Second
	}
	if c.SweepLimit <= 0 {
		c.SweepLimit = 100
	}
	if c.Lease <= 0 {
		c.Lease = 60 * time.Second
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 1
	}
	return c
}

// BoundRunner executes one BoundConfig: subscription entry, sweep entry,
// and outcome-constrained moves.
type BoundRunner struct {
	p          *Plugin
	store      marks.Store
	cfg        BoundConfig
	mu         sync.Mutex
	resolved   bool
	stateID    string
	outcomeIDs map[string]string
	failureID  string
	// inflight tracks ticket ids with a handler running in this process
	// so a second trigger for the same ticket does not start it again.
	// sem bounds concurrently running handlers to cfg.Concurrency; wg
	// lets Run wait for dispatched workers on shutdown.
	inflightMu sync.Mutex
	inflight   map[string]struct{}
	sem        chan struct{}
	wg         sync.WaitGroup
	// deferLogged remembers the last logged defer reason per claim so the
	// first deferral logs and repeats with the same reason stay quiet.
	deferLogged map[marks.Key]string
	// pending is the bounded FIFO of tickets kept while the worker pool
	// was full, deduped by (ticket + "\x00" + state), guarded by
	// inflightMu. Capacity is cfg.SweepLimit.
	pending    []BoundTicket
	pendingSet map[string]bool
	// now is the clock for residence accounting (stuck detection).
	// Defaults to time.Now; tests inject a manual clock so the timeout
	// path is deterministic regardless of platform clock granularity.
	now func() time.Time
}

// marksState is the state part of every marks key this runner touches: the
// resolved state id, never the state name. Names repeat across workflows
// ("designing" is a state of both the Plans and the Designs workflow), and
// every runner hears every ticket event, so a name key let one workflow's
// runner, refetching a ticket that is not in its own state, reset the
// claim a handler in the other workflow was running under — the next
// renewal then cancelled that handler. Callers have resolved first.
func (r *BoundRunner) marksState() string {
	return r.stateID
}

func (r *BoundRunner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// OnBoundState validates the declaration and subscribes to ticket updates.
// Resolution (state/outcome IDs) happens in Resolve — call it before Run;
// entry points also resolve lazily so a cold start still converges.
func (p *Plugin) OnBoundState(store marks.Store, cfg BoundConfig) (*BoundRunner, error) {
	if store == nil {
		return nil, fmt.Errorf("bound state %q: nil marks store", cfg.State)
	}
	if cfg.Plugin == "" {
		return nil, fmt.Errorf("bound state %q: Plugin name required", cfg.State)
	}
	if (cfg.Kind == "") == (cfg.Template == "") {
		return nil, fmt.Errorf("bound state %q: exactly one of Kind or Template scopes the state", cfg.State)
	}
	if cfg.State == "" {
		return nil, fmt.Errorf("bound state: State name required")
	}
	if cfg.Do == nil {
		return nil, fmt.Errorf("bound state %q: Do func required", cfg.State)
	}
	cfg = cfg.withDefaults()
	r := &BoundRunner{p: p, store: store, cfg: cfg, outcomeIDs: map[string]string{},
		inflight: map[string]struct{}{}, sem: make(chan struct{}, cfg.Concurrency)}
	p.OnEvent("ticketsEvents", map[string]any{"eventType": boundEventTypes}, func(ctx context.Context, ev Event) error {
		return r.handleEvent(ctx, ev)
	})
	return r, nil
}

// Resolve maps the bound state and outcome names to IDs (cached). Safe to
// call repeatedly; entry points resolve lazily on first use.
func (r *BoundRunner) Resolve(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved {
		return nil
	}
	stateID, err := r.lookupStateID(ctx, r.cfg.State)
	if err != nil {
		return err
	}
	outcomeIDs := make(map[string]string, len(r.cfg.Outcomes))
	for outcome, name := range r.cfg.Outcomes {
		id, err := r.lookupStateID(ctx, name)
		if err != nil {
			return fmt.Errorf("outcome %q: %w", outcome, err)
		}
		outcomeIDs[outcome] = id
	}
	if r.cfg.OnFailure != "" {
		if r.cfg.OnFailure == r.cfg.State {
			return fmt.Errorf("onFailure %q: must name a different state than the bound state", r.cfg.OnFailure)
		}
		id, err := r.lookupStateID(ctx, r.cfg.OnFailure)
		if err != nil {
			return fmt.Errorf("onFailure %q: %w", r.cfg.OnFailure, err)
		}
		r.failureID = id
	}
	r.stateID = stateID
	r.outcomeIDs = outcomeIDs
	r.resolved = true
	return nil
}

func (r *BoundRunner) lookupStateID(ctx context.Context, name string) (string, error) {
	var resp struct {
		WorkflowStates []struct {
			ID string `json:"id"`
		} `json:"workflowStates"`
	}
	if r.cfg.Kind != "" {
		q := `query($k: String!, $n: String!) { workflowStates(filter: {ticketKind: {_eq: $k}, name: {_eq: $n}}) { id } }`
		if err := r.p.Query(ctx, q, map[string]any{"k": r.cfg.Kind, "n": name}, &resp); err != nil {
			return "", err
		}
	} else {
		var tmpl struct {
			TicketTemplates []struct {
				ID string `json:"id"`
			} `json:"ticketTemplates"`
		}
		if err := r.p.Query(ctx, `query($n: String!) { ticketTemplates(filter: {name: {_eq: $n}}) { id } }`,
			map[string]any{"n": r.cfg.Template}, &tmpl); err != nil {
			return "", fmt.Errorf("resolve template %q: %w", r.cfg.Template, err)
		}
		if len(tmpl.TicketTemplates) == 0 {
			return "", fmt.Errorf("template %q not found", r.cfg.Template)
		}
		q := `query($t: UUID!, $n: String!) { workflowStates(filter: {templateId: {_eq: $t}, name: {_eq: $n}}) { id } }`
		if err := r.p.Query(ctx, q, map[string]any{"t": tmpl.TicketTemplates[0].ID, "n": name}, &resp); err != nil {
			return "", err
		}
	}
	if len(resp.WorkflowStates) == 0 {
		return "", fmt.Errorf("state %q not found in scope", name)
	}
	return resp.WorkflowStates[0].ID, nil
}

type boundTicketRow struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	GroupID     string `json:"groupId"`
	StateID     string `json:"stateId"`
	AssigneeID  string `json:"assigneeId"`
	OwnerUserID string `json:"ownerUserId"`
}

func (r *BoundRunner) fetchTicket(ctx context.Context, ticketID string) (*boundTicketRow, error) {
	var resp struct {
		Ticket *boundTicketRow `json:"ticketsByID"`
	}
	if err := r.p.Query(ctx, `query($id: ID!) { ticketsByID(id: $id) { id kind stateId groupId assigneeId ownerUserId } }`,
		map[string]any{"id": ticketID}, &resp); err != nil {
		return nil, err
	}
	return resp.Ticket, nil
}

// boundEventTypes are the anchor events a runner reacts to: an update
// that may have moved a ticket into the state, and an insert, so a
// ticket created directly in the bound state starts at once instead of
// waiting for the next sweep. Both are handled the same way: refetch,
// compare the state, hand the ticket to the pool.
var boundEventTypes = []string{"tickets.inserted", "tickets.updated"}

func (r *BoundRunner) handleEvent(ctx context.Context, ev Event) error {
	if ev.EventType != "" && !slices.Contains(boundEventTypes, ev.EventType) {
		return nil
	}
	if ev.ResourceID == "" {
		return nil
	}
	r.dispatch(ctx, ev.ResourceID)
	return nil
}

// concurrencyOf reports the worker pool size (1 when unset, for
// zero-value runners in tests that bypass OnBoundState).
func (r *BoundRunner) concurrencyOf() int {
	if r.cfg.Concurrency > 0 {
		return r.cfg.Concurrency
	}
	return 1
}

// tryBegin reserves a worker slot for ticketID without waiting: it
// reports started=false when the ticket is already in flight in this
// process, and full=true when every worker is busy. A full pool leaves
// an event's ticket to the sweep, and the sweep stops offering.
func (r *BoundRunner) tryBegin(ticketID string) (started bool, full bool) {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if r.inflight == nil {
		r.inflight = map[string]struct{}{}
	}
	if _, ok := r.inflight[ticketID]; ok {
		return false, false
	}
	if r.sem == nil {
		r.sem = make(chan struct{}, r.concurrencyOf())
	}
	select {
	case r.sem <- struct{}{}:
		r.inflight[ticketID] = struct{}{}
		return true, false
	default:
		return false, true
	}
}

func (r *BoundRunner) finish(args ...interface{}) {
	ctx := context.Background()
	ticketID := ""
	for _, a := range args {
		switch v := a.(type) {
		case context.Context:
			ctx = v
		case string:
			if ticketID == "" {
				ticketID = v
			}
		}
	}
	r.inflightMu.Lock()
	delete(r.inflight, ticketID)
	r.inflightMu.Unlock()
	<-r.sem
	r.startPending(ctx)
	r.wg.Done()
}

func (r *BoundRunner) pendingCap() int {
	if r.cfg.SweepLimit > 0 {
		return r.cfg.SweepLimit
	}
	return 100
}

func (r *BoundRunner) keepPending(args ...interface{}) {
	ctx := context.Background()
	var t BoundTicket
	haveTicket := false
	for _, a := range args {
		switch v := a.(type) {
		case context.Context:
			ctx = v
		case BoundTicket:
			t = v
			haveTicket = true
		case string:
			if t.ID == "" {
				t.ID = v
			} else if t.State == "" {
				t.State = v
			}
			haveTicket = true
		}
	}
	_ = ctx
	if !haveTicket {
		return
	}
	if t.State == "" {
		t.State = r.cfg.State
	}
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if r.pendingSet == nil {
		r.pendingSet = map[string]bool{}
	}
	key := t.ID + "\x00" + t.State
	if r.pendingSet[key] {
		return
	}
	if len(r.pending) >= r.pendingCap() {
		log.Printf("bound %s: pending queue full; dropping ticket %s", r.cfg.State, t.ID)
		return
	}
	r.pending = append(r.pending, t)
	r.pendingSet[key] = true
}

func (r *BoundRunner) takePending(args ...interface{}) (BoundTicket, bool) {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if len(r.pending) == 0 {
		return BoundTicket{}, false
	}
	t := r.pending[0]
	r.pending = r.pending[1:]
	key := t.ID + "\x00" + t.State
	delete(r.pendingSet, key)
	return t, true
}

func (r *BoundRunner) putBackPending(args ...interface{}) {
	var t BoundTicket
	have := false
	for _, a := range args {
		switch v := a.(type) {
		case context.Context:
		case BoundTicket:
			t = v
			have = true
		case string:
			if t.ID == "" {
				t.ID = v
			} else if t.State == "" {
				t.State = v
			}
			have = true
		}
	}
	if !have {
		return
	}
	if t.State == "" {
		t.State = r.cfg.State
	}
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if r.pendingSet == nil {
		r.pendingSet = map[string]bool{}
	}
	key := t.ID + "\x00" + t.State
	if r.pendingSet[key] {
		return
	}
	if len(r.pending) >= r.pendingCap() {
		log.Printf("bound %s: pending queue full; dropping ticket %s", r.cfg.State, t.ID)
		return
	}
	r.pending = append([]BoundTicket{t}, r.pending...)
	r.pendingSet[key] = true
}

func (r *BoundRunner) isPending(id string) bool {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	key := id + "\x00" + r.cfg.State
	_, ok := r.pendingSet[key]
	return ok
}

func (r *BoundRunner) startPending(args ...interface{}) {
	ctx := context.Background()
	for _, a := range args {
		if c, ok := a.(context.Context); ok {
			ctx = c
		}
	}
	for {
		t, ok := r.takePending()
		if !ok {
			return
		}
		started, full := r.tryBegin(t.ID)
		if full {
			r.putBackPending(t)
			return
		}
		if !started {
			continue
		}
		r.wg.Add(1)
		go func(ticket BoundTicket) {
			defer r.finish(ctx, ticket.ID)
			if err := r.runTicket(ctx, ticket.ID); err != nil {
				log.Printf("bound %s ticket %s: %v", r.cfg.State, ticket.ID, err)
			}
		}(t)
		return
	}
}

func (r *BoundRunner) runTicket(args ...interface{}) error {
	ctx := context.Background()
	var ticketID string
	var bt BoundTicket
	haveBT := false
	for _, a := range args {
		switch v := a.(type) {
		case context.Context:
			ctx = v
		case string:
			if ticketID == "" {
				ticketID = v
			}
		case BoundTicket:
			bt = v
			haveBT = true
		case *boundJob:
			if v != nil && v.t != nil {
				bt = BoundTicket{ID: v.t.ID, State: r.cfg.State}
				haveBT = true
			}
		}
	}
	if haveBT && ticketID == "" {
		ticketID = bt.ID
	}
	if ticketID == "" {
		return nil
	}
	job, err := r.claimTicket(ctx, ticketID)
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}
	return r.work(ctx, job)
}

// dispatch hands ticketID to a worker and returns without waiting for
// the handler. Duplicates are ignored; full-pool tickets are kept pending
// for the next free worker instead of dropped.
func (r *BoundRunner) dispatch(ctx context.Context, ticketID string) {
	started, full := r.tryBegin(ticketID)
	if started {
		r.wg.Add(1)
		go func() {
			defer r.finish(ctx, ticketID)
			if err := r.handleTicket(ctx, ticketID); err != nil {
				log.Printf("bound %s ticket %s: %v", r.cfg.State, ticketID, err)
			}
		}()
		return
	}
	if full {
		r.keepPending(BoundTicket{ID: ticketID, State: r.cfg.State})
	}
}

// handleTicket is the single entry point for events and sweeps: fetch,
// compare, claim, act. Every early return is a deliberate no-op.
func (r *BoundRunner) handleTicket(ctx context.Context, ticketID string) error {
	job, err := r.claimTicket(ctx, ticketID)
	if err != nil || job == nil {
		return err
	}
	return r.work(ctx, job)
}

// boundJob is a claim the runner won: the ticket as read and the claim
// whose attempt work runs.
type boundJob struct {
	t     *boundTicketRow
	claim marks.Claim
}

// claimTicket is the first half of handleTicket: fetch, compare, the
// residence check, and the claim. It returns a nil job (and no error)
// for every ticket this runner will not work now — gone, out of the
// state (lineage reset), another plugin's open claim, or a claim the
// store refuses (fresh claim, backing off, deferred, or parked). The
// residence check (Reset on exit, Fail past CompletionTimeout) runs for
// every ticket it is called on, whether or not the claim is then won.
func (r *BoundRunner) claimTicket(ctx context.Context, ticketID string) (*boundJob, error) {
	if err := r.Resolve(ctx); err != nil {
		log.Printf("bound %s: resolve: %v (retry on next trigger)", r.cfg.State, err)
		return nil, nil
	}
	t, err := r.fetchTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, nil // deleted between event and read
	}
	if t.StateID != r.stateID {
		// Not (or no longer) in the bound state: exits abandon lineage,
		// so dead rows never veto genuinely new work on re-entry, and
		// orphaned claims from movers-under-us clear promptly.
		_ = r.store.Reset(ctx, r.cfg.Plugin, ticketID, r.marksState())
		return nil, nil
	}
	if r.cfg.Assignee != "" && t.AssigneeID != "" && t.AssigneeID != r.cfg.Assignee {
		// Assigned to another user: skip before any claim and drop this
		// runner's own lineage for it, so a deferred or backing-off claim
		// held for the old assignee does not keep retrying another
		// worker's ticket. An unassigned ticket stays eligible.
		_ = r.store.Reset(ctx, r.cfg.Plugin, ticketID, r.marksState())
		return nil, nil
	}
	// Cooperative deference + stuck accounting on open lineage. A deferred
	// claim is waiting, not residing: it never fails for overstay.
	if oc, found, err := r.store.OpenClaim(ctx, ticketID, r.marksState(), r.cfg.Lease); err != nil {
		return nil, err
	} else if found {
		if oc.Claim.Key.Plugin != r.cfg.Plugin {
			return nil, nil // another plugin's fresh work is not ours to redo
		}
		if !oc.Deferred && r.clock().Sub(oc.Updated) > r.cfg.CompletionTimeout {
			terminal, err := r.store.Fail(ctx, oc.Claim, r.cfg.MaxAttempts, fmt.Errorf("residence exceeded %v", r.cfg.CompletionTimeout))
			if err != nil {
				return nil, err
			}
			if terminal {
				r.exhausted(ctx, BoundTicket{ID: t.ID, Kind: t.Kind, GroupID: t.GroupID, AssigneeID: t.AssigneeID, OwnerUserID: t.OwnerUserID, StateID: t.StateID, State: r.cfg.State, Attempt: oc.Claim.Attempt, Generation: oc.Claim.Key.Generation}, fmt.Errorf("attempts exhausted after %v residence", r.cfg.CompletionTimeout))
				return nil, nil
			}
		}
	}
	claim, ok, err := r.store.Claim(ctx, r.cfg.Plugin, ticketID, r.marksState(), r.cfg.Plugin, r.cfg.Lease)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil // duplicate delivery, backing off, deferred, or parked: not ours
	}
	return &boundJob{t: t, claim: claim}, nil
}

// work is the second half of handleTicket: run Do under the won claim,
// then move, fail, defer or complete.
func (r *BoundRunner) work(ctx context.Context, job *boundJob) error {
	t, claim := job.t, job.claim
	bt := BoundTicket{ID: t.ID, Kind: t.Kind, GroupID: t.GroupID, AssigneeID: t.AssigneeID, OwnerUserID: t.OwnerUserID, StateID: t.StateID, State: r.cfg.State, Attempt: claim.Attempt, Generation: claim.Key.Generation}
	// The handler runs under two bounds. Its context ends CompletionTimeout
	// after the claim was taken; a handler that outlives the lease would
	// otherwise be adopted mid-run, so the runner renews the claim every
	// third of the lease while Do runs. When renewal reports the claim is
	// no longer ours (completed, failed, reset, or adopted), Do's context
	// is cancelled and its result is discarded with no move, Fail or
	// Complete. A failed Renew call (the store is unreachable) is logged
	// and retried at the next interval.
	claimTaken := time.Now()
	doCtx, doCancel := context.WithDeadline(ctx, claimTaken.Add(r.cfg.CompletionTimeout))
	var lost atomic.Bool
	renewStop := make(chan struct{})
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		interval := r.cfg.Lease / 3
		if interval <= 0 {
			interval = r.cfg.Lease
		}
		if interval <= 0 {
			interval = time.Second
		}
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-renewStop:
				return
			case <-doCtx.Done():
				return
			case <-tick.C:
				ok, rerr := r.store.Renew(ctx, claim)
				if rerr != nil {
					log.Printf("bound %s: ticket %s renew: %v", r.cfg.State, t.ID, rerr)
					continue
				}
				if !ok {
					lost.Store(true)
					doCancel()
					return
				}
			}
		}
	}()
	outcome, err := r.cfg.Do(doCtx, bt)
	close(renewStop)
	doCancel()
	<-renewDone
	if lost.Load() {
		return nil // reset or adopted under us: context cancelled, outcome discarded
	}
	if ctx.Err() != nil && doCtx.Err() != nil {
		return ctx.Err() // parent went away: discard, propagate
	}
	if doCtx.Err() == context.DeadlineExceeded || !time.Now().Before(claimTaken.Add(r.cfg.CompletionTimeout)) {
		// Overstayed the completion deadline: the claim fails once with
		// the timeout error, spending an attempt. A Defer returned after
		// the deadline counts as the timeout, not as a deferral, and a
		// handler that ignores cancellation still has its late result
		// discarded here.
		timeoutErr := fmt.Errorf("completion timeout after %v", r.cfg.CompletionTimeout)
		terminal, ferr := r.store.Fail(ctx, claim, r.cfg.MaxAttempts, timeoutErr)
		if ferr != nil {
			return ferr
		}
		if terminal {
			r.exhausted(ctx, bt, timeoutErr)
		}
		return nil
	}
	if err != nil {
		if until, reason, ok := IsDefer(err); ok {
			// "Not now" spends no attempt, moves nothing and writes no
			// log row: the claim waits and runs again at the first
			// sweep or event at or after until.
			now := r.clock()
			if !until.After(now) {
				until = now.Add(r.cfg.SweepInterval)
			}
			if derr := r.store.Defer(ctx, claim, until, reason); derr != nil {
				return derr
			}
			r.noteDeferral(claim.Key, t.ID, until, reason)
			return nil
		}
		terminal, ferr := r.store.Fail(ctx, claim, r.cfg.MaxAttempts, err)
		if ferr != nil {
			return ferr
		}
		if terminal {
			r.exhausted(ctx, bt, err)
		}
		return nil
	}
	_, err = r.MoveTo(ctx, bt, outcome)
	if err != nil {
		terminal, ferr := r.store.Fail(ctx, claim, r.cfg.MaxAttempts, err)
		if ferr != nil {
			return ferr
		}
		if terminal {
			r.exhausted(ctx, bt, err)
		}
		return nil
	}
	// A lineage closes only when the ticket left the state. A move that did
	// not take (or a replay that wrongly matched) would otherwise complete
	// the claim and let the next sweep re-run Do without ever spending an
	// attempt. Self-loops stay by design and are exempt.
	if r.outcomeIDs[outcome] != r.stateID {
		cur, err := r.fetchTicket(ctx, t.ID)
		if err != nil {
			return err
		}
		if cur != nil && cur.StateID == r.stateID {
			lost := fmt.Errorf("outcome %q reported but the ticket is still in %s", outcome, r.cfg.State)
			terminal, ferr := r.store.Fail(ctx, claim, r.cfg.MaxAttempts, lost)
			if ferr != nil {
				return ferr
			}
			if terminal {
				r.exhausted(ctx, bt, lost)
			}
			return nil
		}
	}
	if err := r.store.Complete(ctx, claim); err != nil {
		return err
	}
	r.forgetDeferral(claim.Key)
	return nil
}

// noteDeferral logs the first deferral of a claim with its reason; repeats
// with the same reason stay quiet.
func (r *BoundRunner) noteDeferral(key marks.Key, ticketID string, until time.Time, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deferLogged == nil {
		r.deferLogged = map[marks.Key]string{}
	}
	if prev, ok := r.deferLogged[key]; ok && prev == reason {
		return
	}
	r.deferLogged[key] = reason
	log.Printf("bound %s: ticket %s deferred until %s: %s", r.cfg.State, ticketID, until.Format(time.RFC3339), reason)
}

// forgetDeferral drops deferral log state for a settled claim so the map
// does not grow across generations.
func (r *BoundRunner) forgetDeferral(key marks.Key) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.deferLogged, key)
}

func (r *BoundRunner) exhausted(ctx context.Context, t BoundTicket, lastErr error) {
	r.forgetDeferral(marks.Key{Plugin: r.cfg.Plugin, Ticket: t.ID, State: r.marksState(), Generation: t.Generation})
	moved := false
	if r.cfg.OnFailure != "" {
		moved = r.failover(ctx, t, lastErr)
	}
	if !moved {
		log.Printf("bound %s: ticket %s parked after %d attempts: %v", r.cfg.State, t.ID, r.cfg.MaxAttempts, lastErr)
	}
	if r.cfg.OnExhausted != nil {
		r.cfg.OnExhausted(ctx, t, r.cfg.MaxAttempts, lastErr)
	}
}

// failover moves a ticket that ran out of attempts to the OnFailure state
// through an existing transition from the bound state, writes one TicketLog
// error row and resets the lineage. It reports whether the ticket moved:
// when the move cannot be made (no such edge, or the server refuses it)
// the ticket parks in place as it does with OnFailure empty.
func (r *BoundRunner) failover(ctx context.Context, t BoundTicket, lastErr error) bool {
	edge, err := r.findEdge(ctx, t.StateID, r.failureID)
	if err != nil {
		log.Printf("bound %s: ticket %s on-failure move unavailable (%v); parking in place", r.cfg.State, t.ID, err)
		return false
	}
	var moved struct {
		UpdateTickets map[string]any `json:"updateTickets"`
	}
	if err := r.p.Mutate(ctx, `mutation($id: ID!, $in: TicketsUpdateInput!) { updateTickets(id: $id, input: $in) { id } }`,
		map[string]any{"id": t.ID, "in": map[string]any{"stateId": r.failureID}}, &moved); err != nil {
		log.Printf("bound %s: ticket %s on-failure move refused (%v); parking in place", r.cfg.State, t.ID, err)
		return false
	}
	var logged struct {
		CreateTicketLog map[string]any `json:"createTicketLog"`
	}
	_ = r.p.Mutate(ctx, `mutation($in: TicketLogCreateInput!) { createTicketLog(input: $in) { id } }`,
		map[string]any{"in": map[string]any{
			"ticketId": t.ID, "groupId": t.GroupID, "kind": "error", "status": "failed",
			"transition": edge.name, "fromStateId": t.StateID, "toStateId": r.failureID,
			"message": fmt.Sprintf("bound %s: attempts exhausted: %v", r.cfg.State, lastErr),
			"data":    map[string]any{"handler": r.cfg.Plugin, "state": r.cfg.State, "attempts": r.cfg.MaxAttempts, "generation": t.Generation},
		}}, &logged)
	_ = r.store.Reset(ctx, r.cfg.Plugin, t.ID, r.marksState())
	log.Printf("bound %s: ticket %s moved to %s after %d attempts: %v", r.cfg.State, t.ID, r.cfg.OnFailure, r.cfg.MaxAttempts, lastErr)
	return true
}

// MoveTo crosses one declared outcome edge for a bound ticket: the outcome
// must be in the bound map and a transition must exist from the ticket's
// current state to the target. The move is its own marker: before writing,
// the ticket is refetched and a ticket that is gone or no longer in
// t.StateID returns moved=false (someone already moved it). A self-loop
// cannot use that marker, so it consults the TicketLog scoped to
// t.Generation instead. The move writes stateId plus a TicketLog
// transition row. The server enforces the move (workflow, edge, roles,
// guard, no-trap rules); a refusal returns as the move's error.
func (r *BoundRunner) MoveTo(ctx context.Context, t BoundTicket, outcome string) (bool, error) {
	if err := r.Resolve(ctx); err != nil {
		return false, err
	}
	target, ok := r.outcomeIDs[outcome]
	if !ok {
		return false, fmt.Errorf("bound %s: outcome %q not in %v — refusing to route outside the declared map", r.cfg.State, outcome, keys(r.cfg.Outcomes))
	}
	if target != t.StateID {
		cur, err := r.fetchTicket(ctx, t.ID)
		if err != nil {
			return false, err
		}
		if cur == nil || cur.StateID != t.StateID {
			return false, nil
		}
	} else {
		replayed, err := r.movedAlready(ctx, t, outcome)
		if err != nil {
			return false, err
		}
		if replayed {
			return false, nil
		}
	}
	edge, err := r.findEdge(ctx, t.StateID, target)
	if err != nil {
		return false, err
	}
	var moved struct {
		UpdateTickets map[string]any `json:"updateTickets"`
	}
	if err := r.p.Mutate(ctx, `mutation($id: ID!, $in: TicketsUpdateInput!) { updateTickets(id: $id, input: $in) { id } }`,
		map[string]any{"id": t.ID, "in": map[string]any{"stateId": target}}, &moved); err != nil {
		return false, fmt.Errorf("move ticket %s to %s: %w", t.ID, outcome, err)
	}
	var logged struct {
		CreateTicketLog map[string]any `json:"createTicketLog"`
	}
	_ = r.p.Mutate(ctx, `mutation($in: TicketLogCreateInput!) { createTicketLog(input: $in) { id } }`,
		map[string]any{"in": map[string]any{
			"ticketId": t.ID, "groupId": t.GroupID, "kind": "transition", "status": "ok",
			"transition": edge.name, "fromStateId": t.StateID, "toStateId": target,
			"message": fmt.Sprintf("bound %s: %s → %s", r.cfg.State, outcome, edge.name),
			"data":    map[string]any{"handler": r.cfg.Plugin, "outcome": outcome, "state": r.cfg.State, "attempt": t.Attempt, "generation": t.Generation},
		}}, &logged)
	return true, nil
}

// movedAlready reports whether this outcome already completed for this
// ticket in this entry (same handler, outcome, origin and generation).
// Only self-loops need it: their move is not a marker when from==to. The
// read is deliberately coarse — ticket only, matched in Go — so it never
// depends on enum-filter casing. A row without a generation never matches.
func (r *BoundRunner) movedAlready(ctx context.Context, t BoundTicket, outcome string) (bool, error) {
	var resp struct {
		TicketLog []struct {
			Kind        string         `json:"kind"`
			Status      string         `json:"status"`
			FromStateID string         `json:"fromStateId"`
			Data        map[string]any `json:"data"`
		} `json:"ticketLog"`
	}
	if err := r.p.Query(ctx, `query($id: UUID!, $n: Int!) { ticketLog(filter: {ticketId: {_eq: $id}}, limit: $n) { kind status fromStateId data } }`,
		map[string]any{"id": t.ID, "n": 50}, &resp); err != nil {
		return false, err
	}
	for _, row := range resp.TicketLog {
		if !strings.EqualFold(row.Kind, "transition") || !strings.EqualFold(row.Status, "ok") {
			continue
		}
		if row.FromStateID != t.StateID {
			continue
		}
		if row.Data == nil {
			continue
		}
		h, _ := row.Data["handler"].(string)
		o, _ := row.Data["outcome"].(string)
		g, ok := row.Data["generation"].(float64)
		if ok && h == r.cfg.Plugin && o == outcome && int(g) == t.Generation {
			return true, nil
		}
	}
	return false, nil
}

type boundEdge struct {
	name string
}

func (r *BoundRunner) findEdge(ctx context.Context, fromStateID, target string) (boundEdge, error) {
	var resp struct {
		WorkflowTransitions []struct {
			Name string `json:"name"`
		} `json:"workflowTransitions"`
	}
	if err := r.p.Query(ctx, `query($f: UUID!, $t: UUID!) { workflowTransitions(filter: {fromStateId: {_eq: $f}, toStateId: {_eq: $t}}) { name } }`,
		map[string]any{"f": fromStateID, "t": target}, &resp); err != nil {
		return boundEdge{}, err
	}
	if len(resp.WorkflowTransitions) == 0 {
		return boundEdge{}, fmt.Errorf("no transition from the bound state to the outcome state")
	}
	// The server decides who may cross; the runner only needs the edge's
	// name for its own TicketLog row.
	return boundEdge{resp.WorkflowTransitions[0].Name}, nil
}

// Run owns the reconciliation sweep: bounded oldest-first batches of
// tickets resting in the bound state feed the worker pool shared with
// events (downtime catch-up + stuck detection). One pass per tick; work
// becoming due mid-sweep waits for the next tick (relay sweepOnce shape).
// Run returns only after ctx is done and the dispatched workers have
// finished or their contexts are cancelled.
func (r *BoundRunner) Run(ctx context.Context) error {
	if err := r.Resolve(ctx); err != nil {
		return fmt.Errorf("bound %s resolve: %w", r.cfg.State, err)
	}
	interval := r.cfg.SweepInterval + time.Duration(rand.Int63n(int64(r.cfg.SweepInterval)/4+1))
	t := time.NewTicker(interval)
	defer t.Stop()
	if err := r.sweepOnce(ctx); err != nil {
		log.Printf("bound %s sweep: %v", r.cfg.State, err)
	}
	for {
		select {
		case <-ctx.Done():
			r.wg.Wait()
			return ctx.Err()
		case <-t.C:
			if err := r.sweepOnce(ctx); err != nil {
				log.Printf("bound %s sweep: %v", r.cfg.State, err)
			}
		}
	}
}

func (r *BoundRunner) sweepOnce(ctx context.Context) error {
	var resp struct {
		Tickets []struct {
			ID string `json:"id"`
		} `json:"tickets"`
	}
	query := `query($s: UUID!, $n: Int!) { tickets(filter: {stateId: {_eq: $s}}, orderBy: [{field: UPDATED_AT, direction: ASC}], limit: $n) { id } }`
	vars := map[string]any{"s": r.stateID, "n": r.cfg.SweepLimit}
	if r.cfg.Assignee != "" {
		query = `query($s: UUID!, $a: UUID!, $n: Int!) { tickets(filter: {stateId: {_eq: $s}, _or: [{assigneeId: {_eq: $a}}, {assigneeId: {_is_null: true}}]}, orderBy: [{field: UPDATED_AT, direction: ASC}], limit: $n) { id } }`
		vars["a"] = r.cfg.Assignee
	}
	if err := r.p.Query(ctx, query, vars, &resp); err != nil {
		return err
	}
	// A row the runner will not work this tick (parked after spent
	// attempts, deferred until later, backing off, or freshly claimed
	// elsewhere) must not hold a worker while later rows wait: oldest-
	// first, a parked ticket nobody updates would otherwise take the only
	// worker every tick. The sweep therefore runs the claim half
	// (claimTicket) itself, in order, while holding the row's slot; a
	// refused claim gives the slot back at once and the sweep goes on to
	// the next row, and only a won claim's work goes to a goroutine.
	// This costs no store call beyond the ones handleTicket already makes
	// per row (OpenClaim, Claim), where asking the store before taking a
	// slot would add one per row. A slot is still taken first so an
	// in-flight ticket is never claimed twice, and a full pool still
	// ends the tick; SweepLimit bounds the rows read.
	for i, row := range resp.Tickets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.isPending(row.ID) {
			continue // already queued for a freed worker
		}
		started, full := r.tryBegin(row.ID)
		if full {
			// Keep the remaining listed rows (from this one onward) for
			// the next free worker instead of dropping them; stay bounded
			// at SweepLimit (no pagination past it).
			for _, rem := range resp.Tickets[i:] {
				r.keepPending(BoundTicket{ID: rem.ID, State: r.cfg.State})
			}
			break // every worker busy: stop offering for this tick
		}
		if !started {
			continue // already being handled in this process
		}
		r.wg.Add(1)
		job, err := r.claimTicket(ctx, row.ID)
		if err != nil {
			log.Printf("bound %s sweep ticket %s: %v", r.cfg.State, row.ID, err)
		}
		if job == nil {
			r.finish(ctx, row.ID) // not workable now: the slot goes to the next row
			continue
		}
		go func(id string, job *boundJob) {
			defer r.finish(ctx, id)
			if err := r.work(ctx, job); err != nil {
				log.Printf("bound %s sweep ticket %s: %v", r.cfg.State, id, err)
			}
		}(row.ID, job)
	}
	return nil
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

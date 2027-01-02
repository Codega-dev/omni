package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// Ephemeral channels and event-delivery scoping.
//
// A channel is configured by a `channel` block in the schema
// (ir.ChannelDef): its access mode decides who may publish on it and who
// may subscribe. Tables have their own gate (BeforeSubscribe hooks); this
// file adds the channel gate, the gate the bulk `events` field runs over
// every subject it fans in, and the per-subscription eventGate that drops
// events a subscriber may not see — @personal rows that are not theirs,
// and rows or channel events in groups outside their visible set.
//
// **invariant:** an undeclared channel cannot be published on or
// subscribed to; an open channel needs an authenticated caller; a
// granted or scoped channel runs the BeforeChannel hooks (the permission
// engine, in production); a scoped channel additionally confines each
// event to the group it names, for the publisher and for every
// subscriber: the grant has to be held there or above, not merely
// somewhere.

// authorizeChannel resolves name to its declaration and checks the caller
// may perform action ("write" to publish, "subscribe" to listen) on it.
func (b *schemaBuilder) authorizeChannel(ctx context.Context, name, action string) (ir.ChannelDef, error) {
	ch, ok := b.s.ChannelFor(name)
	if !ok {
		return ir.ChannelDef{}, fmt.Errorf("channel %q is not declared: add a `channel` block to the schema to configure who may use it", name)
	}
	switch ch.Access {
	case ir.ChannelOpen:
		if _, ok := auth.UserFromContext(ctx); !ok {
			return ch, fmt.Errorf("channel %q requires an authenticated caller", name)
		}
		return ch, nil
	default:
		if err := b.hooks.RunBeforeChannel(ctx, ch, action, ""); err != nil {
			return ch, err
		}
		return ch, nil
	}
}

// requireCallerInGroup enforces the scoped channel's publish rule: the
// event names a group, the publisher is a member (directly or by
// ancestry), and their write grant reaches that group. Without a group
// resolver scoping is inert, as for rows.
func (b *schemaBuilder) requireCallerInGroup(ctx context.Context, ch ir.ChannelDef, channel, groupID string) error {
	if groupID == "" {
		return fmt.Errorf("channel %q is scoped: publish requires a groupID", channel)
	}
	if b.groups == nil {
		return nil
	}
	set, err := b.groups(ctx)
	if err != nil {
		return fmt.Errorf("channel %q: resolve groups: %w", channel, err)
	}
	if !contains(set.Visible, groupID) {
		return fmt.Errorf("channel %q: group %q is outside the caller's memberships", channel, groupID)
	}
	return b.hooks.RunBeforeChannel(ctx, ch, "write", groupID)
}

// authorizeSubjects resolves the bulk subscription's types into the
// subjects it may fan in — every table when types is empty, else the
// named tables plus any name that matches no table, taken as a channel —
// running each subject's gate. The first refusal refuses the whole
// subscription: narrowing silently would let a subscriber believe it
// hears everything while it hears only part.
func (b *schemaBuilder) authorizeSubjects(ctx context.Context, types []string) ([]string, error) {
	tables := b.tablesForTypes(types)
	matched := make(map[string]bool, len(tables))
	var out []string
	for _, name := range tables {
		if err := b.hooks.RunBeforeSubscribe(ctx, b.s.Tables[name]); err != nil {
			return nil, err
		}
		matched[strings.ToLower(name)] = true
		out = append(out, name)
	}
	for _, t := range types {
		if t == "" || matched[strings.ToLower(t)] {
			continue
		}
		if _, err := b.authorizeChannel(ctx, t, "subscribe"); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// groupGateTTL is how long an eventGate trusts the group set it resolved.
// Membership changes reach a live subscription within this window; the
// alternative — a resolver call per event per subscriber — would turn one
// mutation into a thousand database reads at a thousand subscribers.
const groupGateTTL = 10 * time.Second

// eventGate decides, for one subscription, which events the subscriber
// may see. It caches the subscriber's group set, and which of their channel
// grants reach which group, for groupGateTTL.
type eventGate struct {
	b   *schemaBuilder
	ctx context.Context

	mu      sync.Mutex
	set     GroupSet
	reach   map[channelGroup]bool
	fetched time.Time
}

// channelGroup is a scoped channel's declared name and an event's group.
type channelGroup struct{ channel, group string }

// newEventGate builds the gate for the subscription whose context is ctx.
func (b *schemaBuilder) newEventGate(ctx context.Context) *eventGate {
	return &eventGate{b: b, ctx: ctx}
}

// visible reports whether e may be delivered: @personal rows only to their
// owner, addressed channel events (publish recipientID) only to their
// recipient, ticket comments, saved tree filters and board layouts only to a subscriber who
// may read the row, and events of a @scoped table or a scoped channel only to a
// subscriber whose visible groups include the event's group, and for a channel
// whose subscribe grant reaches that group. An event of
// a scoped source that names no group is dropped — it cannot be placed.
// A channel event without an OwnerID keeps today's behavior.
func (g *eventGate) visible(e eventbus.Event) bool {
	if !g.b.personalEventVisible(g.ctx, e) {
		return false
	}
	if !g.b.commentEventVisible(g.ctx, e) {
		return false
	}
	if !g.b.savedFilterEventVisible(g.ctx, e) {
		return false
	}
	if !g.b.identityEventVisible(g.ctx, e) {
		return false
	}
	scoped := false
	if t := g.b.tableForResourceType(e.ResourceType); t != nil {
		scoped = t.Directives.Scoped
	} else if ch, ok := g.b.s.ChannelFor(e.ResourceType); ok {
		if ch.Access == ir.ChannelScoped {
			return g.groupVisible(e.GroupID) && g.channelReaches(ch, e.GroupID)
		}
	}
	if !scoped {
		return true
	}
	return g.groupVisible(e.GroupID)
}

// admit decides whether e reaches the subscriber, applying match to the
// event and to its prior view. It delivers e unchanged when match(e)
// holds and the gate sees it. Otherwise, when a prior view exists, it
// delivers the prior view when match holds for it and the prior
// placement is visible to the subscriber. A prior-only viewer therefore
// receives the event with the group they already knew, never the new
// one. The Prev* fields never leave the server.
func (g *eventGate) admit(e eventbus.Event, match func(eventbus.Event) bool) (eventbus.Event, bool) {
	if match(e) && g.visible(e) {
		return e, true
	}
	if view, ok := savedFilterPriorView(e); ok {
		if match(view) && g.b.savedFilterPriorVisible(g.ctx, view) {
			return view, true
		}
	}
	return eventbus.Event{}, false
}

// groupVisible reports whether gid is in the subscriber's visible set,
// resolving the set lazily and re-resolving after groupGateTTL. A nil
// resolver leaves scoping inert; a resolver error drops the event.
func (g *eventGate) groupVisible(gid string) bool {
	if g.b.groups == nil {
		return true
	}
	if gid == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fetched.IsZero() || time.Since(g.fetched) > groupGateTTL {
		set, err := g.b.groups(g.ctx)
		if err != nil {
			return false
		}
		g.set, g.reach, g.fetched = set, nil, time.Now()
	}
	return contains(g.set.Visible, gid)
}

// channelReaches reports whether the subscriber's grant on ch reaches gid.
// The answer is kept as long as the group set is. An error drops the event.
//
// **Requires:** groupVisible has just answered for the same event.
func (g *eventGate) channelReaches(ch ir.ChannelDef, gid string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := channelGroup{ch.Name, gid}
	if ok, known := g.reach[key]; known {
		return ok
	}
	ok, err := g.b.hooks.RunChannelReach(g.ctx, ch, gid)
	if err != nil {
		return false
	}
	if g.reach == nil {
		g.reach = map[channelGroup]bool{}
	}
	g.reach[key] = ok
	return ok
}

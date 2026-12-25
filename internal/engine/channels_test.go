package engine

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// The channel gate: who may publish on and subscribe to an ephemeral
// channel is what its `channel` block says, and nothing else. These tests
// drive the real publish mutation and the real subscription resolvers
// against the real Hub.

const channelTestDSL = `
table Groups {
  id uuid pk
}
table Widgets {
  id   uuid pk
  name text
}
table Secrets {
  id   uuid pk
  name text
}
table Invoices {
  id       uuid pk
  group_id uuid ->Groups.id
  @scoped
}
channel lobby.* {
  access open
}
channel chat.* {
  access granted
}
channel ops.* {
  access scoped
}
`

func userCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

// allowRules is a permission resolver that allows every (user, resource,
// action) the predicate accepts and knows nothing else — default deny.
func allowRules(ok func(q permissions.Query) bool) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if ok(q) {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
}

// groupsByUser is a GroupResolver for tests: each user id maps to the
// groups it belongs to; unknown or anonymous callers belong nowhere.
func groupsByUser(m map[string][]string) GroupResolver {
	return func(ctx context.Context) (GroupSet, error) {
		u, ok := auth.UserFromContext(ctx)
		if !ok {
			return GroupSet{Direct: []string{}, Visible: []string{}}, nil
		}
		g := m[u.ID]
		if g == nil {
			g = []string{}
		}
		return GroupSet{Direct: g, Visible: g}, nil
	}
}

type channelFixture struct {
	schema graphql.Schema
	hub    *eventbus.Hub
}

func newChannelFixture(t *testing.T, eng *permissions.Engine, groups GroupResolver) channelFixture {
	t.Helper()
	return newChannelFixtureOf(t, parseSchema(t, channelTestDSL), eng, groups)
}

func newChannelFixtureOf(t *testing.T, s ir.Schema, eng *permissions.Engine, groups GroupResolver) channelFixture {
	t.Helper()
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{}
	hooks := NewHooks()
	if eng != nil {
		RegisterPermissionHooks(hooks, eng, newTestRecorder(&recordingAuditDB{}), nil, nil, ir.Schema{})
	}
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, hubAdapter{hub: hub}, hooks, groups, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return channelFixture{schema: gqlSchema, hub: hub}
}

// publish runs the publish mutation and returns its error message ("" on
// success).
func (f channelFixture) publish(t *testing.T, ctx context.Context, req string) string {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: f.schema, Context: ctx, RequestString: req})
	if len(res.Errors) > 0 {
		return res.Errors[0].Message
	}
	return ""
}

// subscribe opens a subscription and returns its result stream.
func (f channelFixture) subscribe(ctx context.Context, query string) chan *graphql.Result {
	return graphql.Subscribe(graphql.Params{Schema: f.schema, Context: ctx, RequestString: query})
}

// firstError waits for the subscription's first result and returns its
// error message — the way a refused subscribe surfaces: one errored
// result, then the stream closes.
func firstError(t *testing.T, out chan *graphql.Result) string {
	t.Helper()
	select {
	case res, ok := <-out:
		if !ok {
			t.Fatal("subscription closed with no result at all")
		}
		if len(res.Errors) == 0 {
			t.Fatalf("subscription opened; want a refusal (data %v)", res.Data)
		}
		return res.Errors[0].Message
	case <-time.After(2 * time.Second):
		t.Fatal("subscription neither opened nor refused")
		return ""
	}
}

// expectEvent reads one delivered event's eventType from the field.
func expectEvent(t *testing.T, out chan *graphql.Result, field string) map[string]any {
	t.Helper()
	select {
	case res, ok := <-out:
		if !ok {
			t.Fatal("subscription closed before delivering")
		}
		if len(res.Errors) > 0 {
			t.Fatalf("subscription errored: %v", res.Errors)
		}
		ev, _ := res.Data.(map[string]any)[field].(map[string]any)
		if ev == nil {
			t.Fatalf("no %s in %v", field, res.Data)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no event delivered")
		return nil
	}
}

func waitSubscribers(t *testing.T, hub *eventbus.Hub, n int) {
	t.Helper()
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() >= n })
}

// TestChannel_UndeclaredIsRefusedOnBothEnds: a channel no block
// configures cannot be published on or listened to, however the caller
// is authenticated.
func TestChannel_UndeclaredIsRefusedOnBothEnds(t *testing.T) {
	f := newChannelFixture(t, nil, nil)
	ctx := userCtx("u-a")
	if msg := f.publish(t, ctx, `mutation { publish(type: "nope.room", payload: {x: 1}) }`); !strings.Contains(msg, "not declared") {
		t.Errorf("publish on an undeclared channel: %q, want a 'not declared' refusal", msg)
	}
	msg := firstError(t, f.subscribe(ctx, `subscription { events(types: ["nope.room"]) { eventType } }`))
	if !strings.Contains(msg, "not declared") {
		t.Errorf("subscribe to an undeclared channel: %q, want a 'not declared' refusal", msg)
	}
	if f.hub.SubscriberCount() != 0 {
		t.Errorf("a refused subscription left %d hub subscribers", f.hub.SubscriberCount())
	}
}

// TestChannel_OpenNeedsACallerAndNothingElse: an open channel refuses the
// anonymous socket and admits any authenticated caller without a grant,
// even when a permission engine that grants nothing is installed.
func TestChannel_OpenNeedsACallerAndNothingElse(t *testing.T) {
	f := newChannelFixture(t, allowRules(func(permissions.Query) bool { return false }), nil)
	anon := context.Background()
	if msg := f.publish(t, anon, `mutation { publish(type: "lobby.main", payload: {x: 1}) }`); !strings.Contains(msg, "authenticated") {
		t.Errorf("anonymous publish on an open channel: %q, want an authentication refusal", msg)
	}
	if msg := firstError(t, f.subscribe(anon, `subscription { events(types: ["lobby.main"]) { eventType } }`)); !strings.Contains(msg, "authenticated") {
		t.Errorf("anonymous subscribe on an open channel: %q, want an authentication refusal", msg)
	}

	out := f.subscribe(userCtx("u-b"), `subscription { events(types: ["lobby.main"]) { eventType payload } }`)
	waitSubscribers(t, f.hub, 1)
	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "lobby.main", payload: {hi: true}) }`); msg != "" {
		t.Fatalf("authenticated publish on an open channel refused: %s", msg)
	}
	if ev := expectEvent(t, out, "events"); ev["eventType"] != "lobby.main" {
		t.Errorf("delivered %v, want lobby.main", ev)
	}
}

// TestChannel_GrantedAuthorizesOnTheChannelResource: a granted channel
// consults the permission engine with resource channel:<pattern> — write
// for publish, subscribe for listen — so the grant is per channel family.
func TestChannel_GrantedAuthorizesOnTheChannelResource(t *testing.T) {
	var seen []permissions.Query
	eng := allowRules(func(q permissions.Query) bool {
		seen = append(seen, q)
		return q.UserID == "u-a" && q.ResourceType == "channel:chat.*"
	})
	f := newChannelFixture(t, eng, nil)

	if msg := f.publish(t, userCtx("u-b"), `mutation { publish(type: "chat.room42", payload: {x: 1}) }`); !strings.Contains(msg, "not authorized to write channel:chat.*") {
		t.Errorf("ungranted publish: %q, want 'not authorized to write channel:chat.*'", msg)
	}
	if msg := firstError(t, f.subscribe(userCtx("u-b"), `subscription { events(types: ["chat.room42"]) { eventType } }`)); !strings.Contains(msg, "not authorized to subscribe channel:chat.*") {
		t.Errorf("ungranted subscribe: %q, want 'not authorized to subscribe channel:chat.*'", msg)
	}

	out := f.subscribe(userCtx("u-a"), `subscription { events(types: ["chat.room42"]) { eventType } }`)
	waitSubscribers(t, f.hub, 1)
	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "chat.room42", payload: {x: 1}) }`); msg != "" {
		t.Fatalf("granted publish refused: %s", msg)
	}
	expectEvent(t, out, "events")

	wantActions := map[string]bool{"write": false, "subscribe": false}
	for _, q := range seen {
		if q.ResourceType == "channel:chat.*" {
			wantActions[q.Action] = true
		}
	}
	for action, ok := range wantActions {
		if !ok {
			t.Errorf("the permission engine was never asked about %s on channel:chat.*; queries: %+v", action, seen)
		}
	}
}

// TestChannel_LongestNameDecides: with doc.* and doc.wiki.* both declared, one
// grant is asked for, that of the longest name that fits, and a name that only
// looks like the longer family belongs to the shorter one. A pattern in the
// subscribed name is a name like any other and hears nothing else.
func TestChannel_LongestNameDecides(t *testing.T) {
	eng := allowRules(func(q permissions.Query) bool {
		return q.UserID == "editor" && q.ResourceType == "channel:doc.wiki.*" || q.UserID == "filer" && q.ResourceType == "channel:doc.*"
	})
	f := newChannelFixtureOf(t, parseSchema(t, "table T {\n  id uuid pk\n}\nchannel doc.* {\n  access granted\n}\nchannel doc.wiki.* {\n  access granted\n}\n"), eng, nil)
	for name, want := range map[string]string{
		"doc.wiki.new%20season/a.md": "channel:doc.wiki.*",
		"DOC.Wiki.X":                 "channel:doc.wiki.*",
		"doc.wi\u212ai.x":            "channel:doc.wiki.*", // the Kelvin sign, a k in lower case
		"doc.wiki.*":                 "channel:doc.wiki.*",
		"doc.a.md":                   "channel:doc.*",
		"doc.*":                      "channel:doc.*",
		"doc.wiki":                   "channel:doc.*",
		"doc.wiki.":                  "channel:doc.*",
		"doc.wikix.a":                "channel:doc.*",
		"doc..wiki.a":                "channel:doc.*",
		"doc.%77iki.a":               "channel:doc.*",
		"doc.wiki%2ea":               "channel:doc.*",
		"doc. wiki.a":                "channel:doc.*",
		"doc.":                       "", // not declared
		" doc.wiki.a":                "",
	} {
		for who, holds := range map[string]string{"editor": "channel:doc.wiki.*", "filer": "channel:doc.*", "nobody": "none"} {
			refusal := f.publish(t, userCtx(who), `mutation { publish(type: `+strconv.Quote(name)+`) }`)
			if (refusal == "") != (holds == want) {
				t.Errorf("%s publishes on %q: %q", who, name, refusal)
			}
			if who == "nobody" && want != "" && !strings.HasSuffix(refusal, "not authorized to write "+want) {
				t.Errorf("%q asks for the wrong grant, want %q: %s", name, want, refusal)
			}
		}
	}

	out := f.subscribe(userCtx("editor"), `subscription { events(types: ["doc.wiki.*"]) { eventType } }`)
	waitSubscribers(t, f.hub, 1)
	for _, name := range []string{"doc.wiki.a", "doc.wiki.*"} {
		if msg := f.publish(t, userCtx("editor"), `mutation { publish(type: "`+name+`") }`); msg != "" {
			t.Fatal(msg)
		}
	}
	if ev := expectEvent(t, out, "events"); ev["eventType"] != "doc.wiki.*" {
		t.Errorf("listening to the pattern heard %v", ev)
	}
}

// TestChannel_ScopedConfinesEventsToTheGroup: a scoped channel needs a
// groupID the publisher belongs to, and delivers only to subscribers who
// can see that group.
func TestChannel_ScopedConfinesEventsToTheGroup(t *testing.T) {
	eng := allowRules(func(q permissions.Query) bool { return q.ResourceType == "channel:ops.*" })
	groups := groupsByUser(map[string][]string{"u-a": {"g1"}, "u-b": {"g2"}, "u-both": {"g1", "g2"}})
	f := newChannelFixture(t, eng, groups)

	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "ops.alerts", payload: {x: 1}) }`); !strings.Contains(msg, "requires a groupID") {
		t.Errorf("scoped publish without a group: %q, want 'requires a groupID'", msg)
	}
	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "ops.alerts", payload: {x: 1}, groupID: "g2") }`); !strings.Contains(msg, "outside the caller's memberships") {
		t.Errorf("scoped publish into a foreign group: %q, want a membership refusal", msg)
	}

	outA := f.subscribe(userCtx("u-a"), `subscription { events(types: ["ops.alerts"]) { eventType groupID } }`)
	outB := f.subscribe(userCtx("u-b"), `subscription { events(types: ["ops.alerts"]) { eventType groupID } }`)
	outBoth := f.subscribe(userCtx("u-both"), `subscription { events(types: ["ops.alerts"]) { eventType groupID } }`)
	waitSubscribers(t, f.hub, 3)

	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "ops.alerts", payload: {x: 1}, groupID: "g1") }`); msg != "" {
		t.Fatalf("scoped publish into the caller's own group refused: %s", msg)
	}
	if ev := expectEvent(t, outA, "events"); ev["groupID"] != "g1" {
		t.Errorf("member received %v, want group g1", ev)
	}
	if ev := expectEvent(t, outBoth, "events"); ev["groupID"] != "g1" {
		t.Errorf("member of both received %v, want group g1", ev)
	}
	// Silence is proved by a fence: u-b's first delivery is the event
	// published into its own group, so the g1 event was filtered for it.
	if msg := f.publish(t, userCtx("u-b"), `mutation { publish(type: "ops.alerts", payload: {x: 2}, groupID: "g2") }`); msg != "" {
		t.Fatalf("scoped publish into the caller's own group refused: %s", msg)
	}
	if ev := expectEvent(t, outB, "events"); ev["groupID"] != "g2" {
		t.Errorf("a subscriber outside the group received %v first, want its own group g2 (the g1 event leaked)", ev)
	}
}

// TestScopedTable_EventsReachOnlyTheGroupsMembers enforces what the
// documentation promised: a @scoped table's events are delivered only to
// subscribers whose visible groups include the row's group — on the
// per-table field and on the bulk field alike — and an event that names
// no group cannot be placed and is dropped.
func TestScopedTable_EventsReachOnlyTheGroupsMembers(t *testing.T) {
	eng := allowRules(func(q permissions.Query) bool { return true })
	groups := groupsByUser(map[string][]string{"u-a": {"g1"}, "u-b": {"g2"}})
	f := newChannelFixture(t, eng, groups)

	perTable := f.subscribe(userCtx("u-a"), `subscription { invoicesEvents { eventType resourceID groupID } }`)
	bulk := f.subscribe(userCtx("u-a"), `subscription { events(types: ["invoices"]) { eventType resourceID groupID } }`)
	other := f.subscribe(userCtx("u-b"), `subscription { invoicesEvents { eventType resourceID groupID } }`)
	waitSubscribers(t, f.hub, 3)

	fire := func(id, gid string) {
		f.hub.Publish(eventbus.Event{EventType: "invoices.updated", ResourceType: "invoices", ResourceID: id, GroupID: gid, OccurredAt: time.Now()})
	}
	fire("i-foreign", "g2")
	fire("i-nowhere", "")
	fire("i-mine", "g1")
	// Fences, one per group: delivery to a subscriber is in order, so a
	// subscriber whose next delivery after its visible event is its own
	// fence was sent nothing else in between.
	fire("i-fence-g1", "g1")
	fire("i-fence-g2", "g2")

	for name, out := range map[string]chan *graphql.Result{"per-table": perTable, "bulk": bulk} {
		field := map[string]string{"per-table": "invoicesEvents", "bulk": "events"}[name]
		for _, want := range []string{"i-mine", "i-fence-g1"} {
			if ev := expectEvent(t, out, field); ev["resourceID"] != want {
				t.Errorf("%s: delivery = %v, want %s (only the caller's own group's rows)", name, ev, want)
			}
		}
	}
	for _, want := range []string{"i-foreign", "i-fence-g2"} {
		if ev := expectEvent(t, other, "invoicesEvents"); ev["resourceID"] != want {
			t.Errorf("g2 member received %v, want %s", ev, want)
		}
	}
}

// TestBulkSubscription_IsRefusedWhenAnySubjectIsDenied: the bulk field
// runs every table's subscribe gate. One denied table refuses the whole
// subscription, and so does "everything" when any table is denied; the
// anonymous socket — which used to receive every table's metadata through
// this field — gets nothing.
func TestBulkSubscription_IsRefusedWhenAnySubjectIsDenied(t *testing.T) {
	eng := allowRules(func(q permissions.Query) bool {
		return q.UserID == "u-a" && q.ResourceType != "secrets"
	})
	f := newChannelFixture(t, eng, nil)

	if msg := firstError(t, f.subscribe(context.Background(), `subscription { events { eventType } }`)); !strings.Contains(msg, "not authorized to subscribe") {
		t.Errorf("anonymous bulk subscribe: %q, want a permission refusal", msg)
	}
	if msg := firstError(t, f.subscribe(userCtx("u-a"), `subscription { events(types: ["widgets", "secrets"]) { eventType } }`)); !strings.Contains(msg, "not authorized to subscribe Secrets") {
		t.Errorf("bulk subscribe naming a denied table: %q, want 'not authorized to subscribe Secrets'", msg)
	}
	if msg := firstError(t, f.subscribe(userCtx("u-a"), `subscription { events { eventType } }`)); !strings.Contains(msg, "not authorized to subscribe Secrets") {
		t.Errorf("bulk subscribe to everything with one denied table: %q, want 'not authorized to subscribe Secrets'", msg)
	}
	if f.hub.SubscriberCount() != 0 {
		t.Fatalf("refused subscriptions left %d hub subscribers", f.hub.SubscriberCount())
	}

	out := f.subscribe(userCtx("u-a"), `subscription { events(types: ["widgets"]) { eventType resourceID } }`)
	waitSubscribers(t, f.hub, 1)
	f.hub.Publish(eventbus.Event{EventType: "widgets.updated", ResourceType: "widgets", ResourceID: "w1", OccurredAt: time.Now()})
	if ev := expectEvent(t, out, "events"); ev["resourceID"] != "w1" {
		t.Errorf("permitted bulk subscribe delivered %v, want w1", ev)
	}
}

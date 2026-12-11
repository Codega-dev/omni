package engine

import (
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/permissions"
)

// TestChannel_AddressedReachesOwnerOnly pins per-user ephemeral delivery:
// a publish naming a recipient reaches only that user's live subscription.
// Silence is proved by a fence: delivery to one subscriber is in order, so
// A's first delivery being its own addressed event means B's event was
// never sent to A.
func TestChannel_AddressedReachesOwnerOnly(t *testing.T) {
	f := newChannelFixture(t, nil, nil)

	outA := f.subscribe(userCtx("u-a"), `subscription { events(types: ["lobby.room"]) { eventType } }`)
	outB := f.subscribe(userCtx("u-b"), `subscription { events(types: ["lobby.room"]) { eventType } }`)
	waitSubscribers(t, f.hub, 2)

	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "lobby.room", payload: {x: 1}, recipientID: "u-b") }`); msg != "" {
		t.Fatalf("addressed publish refused: %s", msg)
	}
	if ev := expectEvent(t, outB, "events"); ev["eventType"] != "lobby.room" {
		t.Errorf("owner received %v, want lobby.room", ev)
	}

	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "lobby.room", payload: {x: 2}, recipientID: "u-a") }`); msg != "" {
		t.Fatalf("fence publish refused: %s", msg)
	}
	if ev := expectEvent(t, outA, "events"); ev["eventType"] != "lobby.room" {
		t.Fatalf("A received %v before its own fence: another user's event leaked", ev)
	}
}

// TestChannel_UnaddressedReachesAll pins the unchanged path: a publish with
// no recipient reaches every authorized subscriber.
func TestChannel_UnaddressedReachesAll(t *testing.T) {
	f := newChannelFixture(t, nil, nil)

	outA := f.subscribe(userCtx("u-a"), `subscription { events(types: ["lobby.room"]) { eventType } }`)
	outB := f.subscribe(userCtx("u-b"), `subscription { events(types: ["lobby.room"]) { eventType } }`)
	waitSubscribers(t, f.hub, 2)

	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "lobby.room", payload: {x: 1}) }`); msg != "" {
		t.Fatalf("unaddressed publish refused: %s", msg)
	}
	for _, tc := range []struct {
		name string
		out  chan *graphql.Result
	}{{"A", outA}, {"B", outB}} {
		if ev := expectEvent(t, tc.out, "events"); ev["eventType"] != "lobby.room" {
			t.Errorf("%s received %v, want lobby.room", tc.name, ev)
		}
	}
}

// TestChannel_AddressedScopedStillConfinedToGroup pins that addressing
// composes with scoped gating: an addressed event still needs the
// publisher's group and still reaches only subscribers who can see it.
func TestChannel_AddressedScopedStillConfinedToGroup(t *testing.T) {
	eng := allowRules(func(q permissions.Query) bool { return q.ResourceType == "channel:ops.*" })
	groups := groupsByUser(map[string][]string{"u-a": {"g1"}, "u-b": {"g2"}})
	f := newChannelFixture(t, eng, groups)

	outA := f.subscribe(userCtx("u-a"), `subscription { events(types: ["ops.alerts"]) { eventType groupID } }`)
	outB := f.subscribe(userCtx("u-b"), `subscription { events(types: ["ops.alerts"]) { eventType groupID } }`)
	waitSubscribers(t, f.hub, 2)

	// Addressed inside the recipient's own group: delivered.
	if msg := f.publish(t, userCtx("u-b"), `mutation { publish(type: "ops.alerts", payload: {x: 1}, groupID: "g2", recipientID: "u-b") }`); msg != "" {
		t.Fatalf("addressed scoped publish refused: %s", msg)
	}
	if ev := expectEvent(t, outB, "events"); ev["groupID"] != "g2" {
		t.Errorf("owner member received %v, want group g2", ev)
	}

	// Addressed to u-b but placed in g1, which u-b cannot see: dropped for
	// u-b even though u-b is the named recipient. The fence — addressed to
	// u-b in u-b's own group — is u-b's next delivery.
	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "ops.alerts", payload: {x: 2}, groupID: "g1", recipientID: "u-b") }`); msg != "" {
		t.Fatalf("addressed publish into the publisher's own group refused: %s", msg)
	}
	if msg := f.publish(t, userCtx("u-b"), `mutation { publish(type: "ops.alerts", payload: {x: 3}, groupID: "g2", recipientID: "u-b") }`); msg != "" {
		t.Fatalf("fence publish refused: %s", msg)
	}
	if ev := expectEvent(t, outB, "events"); ev["groupID"] != "g2" {
		t.Fatalf("u-b received %v before its own fence: an event outside its groups leaked", ev)
	}

	// And the g1 event did reach its group member when addressed to them.
	if msg := f.publish(t, userCtx("u-a"), `mutation { publish(type: "ops.alerts", payload: {x: 4}, groupID: "g1", recipientID: "u-a") }`); msg != "" {
		t.Fatalf("fence publish refused: %s", msg)
	}
	if ev := expectEvent(t, outA, "events"); ev["groupID"] != "g1" {
		t.Errorf("A received %v, want its fenced group g1", ev)
	}
}

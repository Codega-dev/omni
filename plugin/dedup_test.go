package plugin

import (
	"testing"
	"time"

	"example.com/omni/internal/eventbus"
)

func TestDeduper_FirstSeenIsFalse(t *testing.T) {
	d := NewDeduper()
	ev := eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(1, 0)}
	if d.Seen(ev) {
		t.Error("Seen on a fresh resource should return false")
	}
}

func TestDeduper_RepeatedSameTimestampIsSeen(t *testing.T) {
	d := NewDeduper()
	ev := eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(1, 0)}
	d.Seen(ev)
	if !d.Seen(ev) {
		t.Error("second Seen with the same timestamp should return true")
	}
}

func TestDeduper_LaterEventIsNotSeen(t *testing.T) {
	d := NewDeduper()
	d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(1, 0)})
	later := eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(2, 0)}
	if d.Seen(later) {
		t.Error("a later event for the same resource should not be Seen")
	}
}

func TestDeduper_OlderEventIsSeen(t *testing.T) {
	d := NewDeduper()
	d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(2, 0)})
	older := eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(1, 0)}
	if !older.OccurredAt.Before(time.Unix(2, 0)) {
		t.Fatal("test setup wrong")
	}
	if !d.Seen(older) {
		t.Error("an older event for the same resource should be Seen (dedup)")
	}
}

func TestDeduper_DifferentResourcesIndependent(t *testing.T) {
	d := NewDeduper()
	d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "a", OccurredAt: time.Unix(1, 0)})
	if d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "b", OccurredAt: time.Unix(1, 0)}) {
		t.Error("a different ResourceID should not be considered seen")
	}
	if d.Seen(eventbus.Event{ResourceType: "Other", ResourceID: "a", OccurredAt: time.Unix(1, 0)}) {
		t.Error("a different ResourceType should not collide with the same ResourceID")
	}
}

func TestDeduper_MissingIDIsNotSeen(t *testing.T) {
	d := NewDeduper()
	ev := eventbus.Event{ResourceType: "Tickets", OccurredAt: time.Unix(1, 0)}
	if d.Seen(ev) {
		t.Error("event with empty ResourceID should not be Seen (no key)")
	}
	if d.Seen(ev) {
		t.Error("two calls with empty ResourceID still should not be Seen")
	}
}

func TestDeduper_Forget(t *testing.T) {
	d := NewDeduper()
	ev := eventbus.Event{ResourceType: "Tickets", ResourceID: "abc", OccurredAt: time.Unix(1, 0)}
	d.Seen(ev)
	d.Forget("Tickets", "abc")
	if d.Seen(ev) {
		t.Error("after Forget, the event should be unseen")
	}
}

func TestDeduper_Reset(t *testing.T) {
	d := NewDeduper()
	d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "a", OccurredAt: time.Unix(1, 0)})
	d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "b", OccurredAt: time.Unix(1, 0)})
	d.Reset()
	if d.Seen(eventbus.Event{ResourceType: "Tickets", ResourceID: "a", OccurredAt: time.Unix(1, 0)}) {
		t.Error("after Reset, every resource should be unseen")
	}
}

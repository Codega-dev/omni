package eventbus

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
)

// TestEvent_OwnerIDRoundTrips pins that an addressed ephemeral event's
// recipient survives the JSON wire form Notify/Listen use, the same way
// Payload does. A table event (no OwnerID) stays absent from the wire form
// so existing subscribers see no change.
func TestEvent_OwnerIDRoundTrips(t *testing.T) {
	in := Event{
		EventType:    "chat.room42",
		ResourceType: "chat.room42",
		OwnerID:      "u-b",
		Payload:      json.RawMessage(`{"from":"ada","body":"hi"}`),
	}
	wire, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(wire), `"owner_id":"u-b"`) {
		t.Fatalf("wire form %q missing owner_id", wire)
	}
	var out Event
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.OwnerID != "u-b" {
		t.Errorf("owner_id = %q, want u-b", out.OwnerID)
	}

	bare, _ := json.Marshal(Event{EventType: "persons.created", ResourceType: "persons"})
	if strings.Contains(string(bare), "owner_id") {
		t.Errorf("unaddressed wire form must omit owner_id, got: %s", bare)
	}
}

// TestPublishLocal_PreservesOwnerID pins the addressed publish path: a
// preset OwnerID flows through into the hub delivery while the actor is
// still stamped from the verified identity.
func TestPublishLocal_PreservesOwnerID(t *testing.T) {
	hub := NewHub()
	ch, cancel := hub.Subscribe("chat.room42")
	defer cancel()

	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-a", Kind: "plugin"})
	PublishLocal(ctx, hub, Event{
		EventType:    "chat.room42",
		ResourceType: "chat.room42",
		OwnerID:      "u-b",
	})

	select {
	case e := <-ch:
		if e.OwnerID != "u-b" {
			t.Errorf("owner_id = %q, want u-b", e.OwnerID)
		}
		if e.ActorUserID != "u-a" {
			t.Errorf("actor = %q, want u-a (stamped from ctx)", e.ActorUserID)
		}
	default:
		t.Fatal("subscriber received nothing")
	}
}

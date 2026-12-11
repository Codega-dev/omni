package eventbus

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEvent_PayloadRoundTrips guards the ephemeral-event path: an Event's
// Payload must survive the JSON marshal/unmarshal that Notify (publish) and
// the Listener (receive) perform across pg_notify, so a relayed message
// arrives intact. A table event (nil Payload) stays absent from the wire
// form so existing subscribers see no change.
func TestEvent_PayloadRoundTrips(t *testing.T) {
	in := Event{
		EventType:    "chat.room42",
		ResourceType: "chat.room42",
		Payload:      json.RawMessage(`{"from":"ada","body":"hi"}`),
	}
	wire, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Event
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(out.Payload) != string(in.Payload) {
		t.Errorf("payload = %s, want %s", out.Payload, in.Payload)
	}

	bare, _ := json.Marshal(Event{EventType: "persons.created", ResourceType: "persons"})
	if strings.Contains(string(bare), `"payload"`) {
		t.Errorf("table event wire form must omit payload, got: %s", bare)
	}
}

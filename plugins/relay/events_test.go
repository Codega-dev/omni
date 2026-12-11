package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// Event routing helpers: redelivered events converge on the same
// idempotency key, and the job body carries the event verbatim — relay
// never interprets it.
func TestEventJobMapping(t *testing.T) {
	ev := plugin.Event{
		EventType:    "tickets.updated",
		ResourceType: "tickets",
		ResourceID:   "tick-1",
		OccurredAt:   time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC),
	}
	rule := EventRule{Field: "ticketsEvents", EventTypes: []string{"tickets.updated"}, Handler: "billing.dunning.followup"}

	t.Run("key converges redeliveries", func(t *testing.T) {
		first := eventJobKey(rule, ev)
		again := eventJobKey(rule, ev)
		if first == "" || first != again {
			t.Fatalf("keys %q / %q; redelivery must converge", first, again)
		}
		for _, part := range []string{"tickets", "tick-1", "tickets.updated", "billing.dunning.followup"} {
			if !strings.Contains(first, part) {
				t.Errorf("key %q missing %q", first, part)
			}
		}
	})

	t.Run("explicit prefix namespaces", func(t *testing.T) {
		rule.KeyPrefix = "dunning"
		if key := eventJobKey(rule, ev); !strings.HasPrefix(key, "dunning:") {
			t.Errorf("key %q ignores the prefix", key)
		}
	})

	t.Run("body carries the event verbatim", func(t *testing.T) {
		var decoded map[string]any
		if err := json.Unmarshal(eventJobBody(ev), &decoded); err != nil {
			t.Fatalf("body is not JSON: %v", err)
		}
		if decoded["event_type"] != "tickets.updated" || decoded["resource_id"] != "tick-1" {
			t.Errorf("body = %v; want the event envelope", decoded)
		}
	})
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Event subscriptions, v1 scope: engine table events ONLY (tickets.* and
// other core tables), through the same SDK surface search uses for
// git.changed. Custom/ephemeral event types are v2.
//
// Relay cannot know which ticket changes mean work for which handler —
// that mapping is deployment-specific — so v1 rules are file-declared
// (RELAY_EVENT_RULES, a JSON array). Empty means no subscriptions. Each
// rule names a table-event field, the event types to react to, and the
// handler to enqueue. Redelivered events converge on the same idempotency
// key, so at-least-once delivery never duplicates work.

// EventRule maps one engine table event to one handler enqueue.
type EventRule struct {
	// Field is the subscription field, e.g. "ticketsEvents". The
	// ephemeral bulk field ("events") is rejected: custom/ephemeral
	// event types are v2.
	Field string `json:"field"`
	// EventTypes are the engine event types to react to, e.g.
	// ["tickets.inserted", "tickets.updated"].
	EventTypes []string `json:"event_types"`
	// Handler is enqueued for each matching event.
	Handler string `json:"handler"`
	// KeyPrefix namespaces the derived idempotency key.
	KeyPrefix string `json:"key_prefix,omitempty"`
}

// parseEventRules parses RELAY_EVENT_RULES. Empty input means no
// subscriptions — a relay with nothing to watch watches nothing.
func parseEventRules(raw string) ([]EventRule, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var rules []EventRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, fmt.Errorf("RELAY_EVENT_RULES: malformed JSON: %w", err)
	}
	for i, r := range rules {
		if strings.TrimSpace(r.Field) == "" {
			return nil, fmt.Errorf("RELAY_EVENT_RULES[%d]: field is required", i)
		}
		if r.Field == "events" {
			return nil, fmt.Errorf("RELAY_EVENT_RULES[%d]: ephemeral/custom event types are v2; v1 subscribes to engine table events only", i)
		}
		if len(r.EventTypes) == 0 {
			return nil, fmt.Errorf("RELAY_EVENT_RULES[%d]: event_types must not be empty", i)
		}
		if strings.TrimSpace(r.Handler) == "" {
			return nil, fmt.Errorf("RELAY_EVENT_RULES[%d]: handler is required", i)
		}
	}
	return rules, nil
}

// eventJobKey derives the idempotency key for an event-triggered enqueue:
// the same event redelivered converges on the same key, so the second
// enqueue is a no-op update, never a duplicate.
func eventJobKey(rule EventRule, ev plugin.Event) string {
	prefix := rule.KeyPrefix
	if prefix == "" {
		prefix = "relay-ev-" + rule.Handler
	}
	return fmt.Sprintf("%s:%s:%s:%s", prefix, ev.ResourceType, ev.ResourceID, ev.EventType)
}

// eventJobBody is the payload an event-triggered job carries: the event
// envelope, verbatim. Relay never interprets it — the target owns the
// semantics. (Direction rule: relay moves bytes on behalf of declared
// work; it never reads mailboxes or message content.)
func eventJobBody(ev plugin.Event) json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"event_type":    ev.EventType,
		"resource_type": ev.ResourceType,
		"resource_id":   ev.ResourceID,
		"occurred_at":   ev.OccurredAt,
		"payload":       ev.Payload,
	})
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

// subscribeEventRules registers one subscription per rule field. Handlers
// dedup through the SDK Deduper exactly as other event handlers do, and
// the derived idempotency key makes the enqueue itself convergent.
func subscribeEventRules(p *plugin.Plugin, store Store, rules []EventRule, maxAttempts int) {
	byField := map[string][]EventRule{}
	for _, r := range rules {
		byField[r.Field] = append(byField[r.Field], r)
	}
	for field, rs := range byField {
		field, rs := field, rs
		p.OnEvent(field, nil, func(ctx context.Context, ev plugin.Event) error {
			if p.Dedup.Seen(ev) {
				return nil
			}
			for _, r := range rs {
				matched := false
				for _, t := range r.EventTypes {
					if t == ev.EventType {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
				_, _, err := enqueueWithStore(ctx, store, EnqueueParams{
					Handler:  r.Handler,
					Body:     eventJobBody(ev),
					Key:      eventJobKey(r, ev),
					MaxMoves: maxAttempts,
				}, time.Now().UTC())
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
}

package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/eventbus"
)

// TestSubscription_FilterMatchesEventType drives the per-subscription
// filter end-to-end: two events arrive on the same channel; the
// subscriber asked for one event type; only that event surfaces.
func TestSubscription_FilterMatchesEventType(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte("table Tickets {\n  id uuid pk\n  name text\n}\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(s, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resultCh := graphql.Subscribe(graphql.Params{
		Schema: gqlSchema,
		RequestString: `subscription {
			ticketsEvents(filter: { eventType: ["Tickets.created"] }) {
				eventType resourceID
			}
		}`,
		Context: ctx,
	})
	waitForSubscriber(t, hub)

	// Two events on the same channel — the filter must accept the
	// first and reject the second.
	hub.Publish(eventbus.Event{
		EventType:    "Tickets.updated",
		ResourceType: "Tickets",
		ResourceID:   "skip",
		OccurredAt:   time.Now().UTC(),
	})
	hub.Publish(eventbus.Event{
		EventType:    "Tickets.created",
		ResourceType: "Tickets",
		ResourceID:   "match",
		OccurredAt:   time.Now().UTC(),
	})

	deadline := time.After(2 * time.Second)
	for {
		select {
		case res := <-resultCh:
			if len(res.Errors) > 0 {
				t.Fatalf("errors: %v", res.Errors)
			}
			got, _ := json.Marshal(res.Data)
			want := `{"ticketsEvents":{"eventType":"Tickets.created","resourceID":"match"}}`
			if string(got) != want {
				// If the filter is broken and "skip" leaks through, fail
				// loudly with that data so the diagnostic is useful.
				t.Fatalf("got %s, want %s", got, want)
			}
			return
		case <-deadline:
			t.Fatal("no matching event within 2s — filter may be over-restrictive")
		}
	}
}

// TestSubscription_NoFilterDeliversAll asserts that a subscriber
// without a filter still receives every event for the table.
func TestSubscription_NoFilterDeliversAll(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte("table Tickets {\n  id uuid pk\n}\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(s, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resultCh := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `subscription { ticketsEvents { eventType } }`,
		Context:       ctx,
	})
	waitForSubscriber(t, hub)

	hub.Publish(eventbus.Event{
		EventType:    "Tickets.updated",
		ResourceType: "Tickets",
		ResourceID:   "x",
		OccurredAt:   time.Now().UTC(),
	})
	select {
	case res := <-resultCh:
		got, _ := json.Marshal(res.Data)
		if string(got) != `{"ticketsEvents":{"eventType":"Tickets.updated"}}` {
			t.Fatalf("got %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unfiltered subscriber received no event")
	}
}

// TestEventFilter_MatchesCombines checks AND semantics across multiple
// filter fields. The unit-level coverage lives here so the dispatcher
// is exercised without graphql-go in the path.
func TestEventFilter_MatchesCombines(t *testing.T) {
	f := eventFilter{
		eventType: []string{"created", "updated"},
		groupID:   []string{"g1"},
	}
	cases := []struct {
		name  string
		event eventbus.Event
		want  bool
	}{
		{"exact match", eventbus.Event{EventType: "created", GroupID: "g1"}, true},
		{"alternate eventType", eventbus.Event{EventType: "updated", GroupID: "g1"}, true},
		{"wrong eventType", eventbus.Event{EventType: "deleted", GroupID: "g1"}, false},
		{"wrong group", eventbus.Event{EventType: "created", GroupID: "g2"}, false},
		{"empty group is rejected when filter sets one", eventbus.Event{EventType: "created"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.matches(tc.event); got != tc.want {
				t.Errorf("matches = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestEventFilter_ZeroValueMatchesEverything documents the "no filter
// supplied" path.
func TestEventFilter_ZeroValueMatchesEverything(t *testing.T) {
	var f eventFilter
	if !f.matches(eventbus.Event{EventType: "x"}) {
		t.Error("zero filter should match all events")
	}
}

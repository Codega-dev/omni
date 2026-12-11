package engine

import (
	"context"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// TestPersonal_Subscription_OnlyRecipientReceives pins the per-subscriber
// drop: a two-user hub delivers an insert for B to B's subscriber and
// never to A's.
func TestPersonal_Subscription_OnlyRecipientReceives(t *testing.T) {
	const dsl = `
table Users {
  id uuid pk
}
table Notes {
  id uuid pk
  recipient_id uuid ->Users.id
  @personal(recipient_id)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	src := &stubSource{rows: map[string][]map[string]any{}}
	hooks := NewHooks()
	RegisterPersonalHooks(s, hooks, src)
	gqlSchema, err := BuildGraphQLSchema(s, src, hubAdapter{hub: hub}, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctxA, cancelA := context.WithCancel(auth.WithUser(context.Background(), auth.User{ID: "u-a", Kind: "human"}))
	defer cancelA()
	ctxB, cancelB := context.WithCancel(auth.WithUser(context.Background(), auth.User{ID: "u-b", Kind: "human"}))
	defer cancelB()

	chA := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `subscription { notesEvents { eventType resourceID } }`,
		Context:       ctxA,
	})
	chB := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `subscription { notesEvents { eventType resourceID } }`,
		Context:       ctxB,
	})

	// Let both subscription goroutines register before publishing.
	deadline := time.Now().Add(2 * time.Second)
	for hub.SubscriberCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.SubscriberCount() < 2 {
		t.Fatalf("subscriptions did not register (count=%d)", hub.SubscriberCount())
	}

	hub.Publish(eventbus.Event{
		EventType:    "notes.inserted",
		ResourceType: "notes",
		ResourceID:   "n1",
		OwnerID:      "u-b",
		OccurredAt:   time.Now().UTC(),
	})

	select {
	case res := <-chB:
		if len(res.Errors) > 0 {
			t.Fatalf("B errors: %v", res.Errors)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B did not receive its own insert")
	}

	// Silence is proved by a fence: an event owned by A is visible to A,
	// and delivery to one subscriber is in order, so A's first delivery
	// being the fence means B's row was never sent to A.
	hub.Publish(eventbus.Event{
		EventType:    "notes.inserted",
		ResourceType: "notes",
		ResourceID:   "n-fence",
		OwnerID:      "u-a",
		OccurredAt:   time.Now().UTC(),
	})
	if ev := nextEvent(t, chA, "notesEvents"); ev["resourceID"] != "n-fence" {
		t.Fatalf("A received %v before its own fence: another user's row leaked", ev)
	}
}

// TestPersonal_Subscription_NoOwnerIDRefetches pins the fallback: when
// the event carries no OwnerID, the resolver refetches the row by id
// with the subscriber's context and drops it when the read is foreign.
func TestPersonal_Subscription_NoOwnerIDRefetches(t *testing.T) {
	const dsl = `
table Users {
  id uuid pk
}
table Notes {
  id uuid pk
  recipient_id uuid ->Users.id
  @personal(recipient_id)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	src := &stubSource{rows: map[string][]map[string]any{"Notes": []map[string]any{
		{"id": "n1", "recipient_id": "u-b"},
	}}}
	hooks := NewHooks()
	RegisterPersonalHooks(s, hooks, src)
	gqlSchema, err := BuildGraphQLSchema(s, src, hubAdapter{hub: hub}, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctxA, cancelA := context.WithCancel(auth.WithUser(context.Background(), auth.User{ID: "u-a", Kind: "human"}))
	defer cancelA()
	ctxB, cancelB := context.WithCancel(auth.WithUser(context.Background(), auth.User{ID: "u-b", Kind: "human"}))
	defer cancelB()

	chA := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `subscription { notesEvents { eventType resourceID } }`,
		Context:       ctxA,
	})
	chB := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `subscription { notesEvents { eventType resourceID } }`,
		Context:       ctxB,
	})

	deadline := time.Now().Add(2 * time.Second)
	for hub.SubscriberCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.SubscriberCount() < 2 {
		t.Fatalf("subscriptions did not register (count=%d)", hub.SubscriberCount())
	}

	hub.Publish(eventbus.Event{
		EventType:    "notes.updated",
		ResourceType: "notes",
		ResourceID:   "n1",
		OccurredAt:   time.Now().UTC(),
	})

	select {
	case res := <-chB:
		if len(res.Errors) > 0 {
			t.Fatalf("B errors: %v", res.Errors)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B did not receive its own row via refetch")
	}

	// Silence is proved by a fence: an event owned by A is visible to A,
	// and delivery to one subscriber is in order, so A's first delivery
	// being the fence means B's row was never sent to A.
	hub.Publish(eventbus.Event{
		EventType:    "notes.inserted",
		ResourceType: "notes",
		ResourceID:   "n-fence",
		OwnerID:      "u-a",
		OccurredAt:   time.Now().UTC(),
	})
	if ev := nextEvent(t, chA, "notesEvents"); ev["resourceID"] != "n-fence" {
		t.Fatalf("A received %v before its own fence: another user's row leaked via refetch", ev)
	}
}

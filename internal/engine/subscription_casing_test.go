package engine

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/eventbus"
)

// capturingSource records the last event its EventPublisher hook received,
// for asserting on what maybePublishEvent actually emits.
type capturingSource struct {
	stubSource
	last eventbus.Event
}

func (s *capturingSource) Publish(ctx context.Context, e eventbus.Event) error {
	s.last = e
	return nil
}

// TestMaybePublishEvent_CanonicalUUID guards the resource-id encoding: pgx
// returns uuid columns as [16]byte, and fmt.Sprint on that yields "[3 61 …]"
// — which a subscriber then passes to bugsByID, where Postgres rejects it as
// invalid uuid syntax. maybePublishEvent must serialize through the UUID
// scalar so the id is the canonical 36-char string.
func TestMaybePublishEvent_CanonicalUUID(t *testing.T) {
	id := uuid.New()
	gid := uuid.New()
	src := &capturingSource{}
	maybePublishEvent(context.Background(), src, ir.TableDef{Name: "Bugs"}, "updated",
		map[string]any{"id": [16]byte(id), "group_id": [16]byte(gid)})

	if src.last.ResourceID != id.String() {
		t.Errorf("ResourceID = %q, want canonical %q", src.last.ResourceID, id.String())
	}
	if src.last.GroupID != gid.String() {
		t.Errorf("GroupID = %q, want canonical %q", src.last.GroupID, gid.String())
	}
	if src.last.EventType != "bugs.updated" || src.last.ResourceType != "bugs" {
		t.Errorf("event type/resource mismatch: %+v", src.last)
	}
}

// hubPublishingSource is a stubSource whose EventPublisher hook forwards
// to a real eventbus.Hub — mirroring the production NOTIFY→LISTEN→hub.Publish
// hop (the payload is carried verbatim). Using the real Hub is the point:
// the fake sources elsewhere (fanSource) route by the table name the engine
// subscribed with, so they never exercise the Hub's resource-type match and
// can't see a publish/subscribe casing split.
type hubPublishingSource struct {
	stubSource
	hub *eventbus.Hub
}

func (s *hubPublishingSource) Publish(ctx context.Context, e eventbus.Event) error {
	_ = ctx
	s.hub.Publish(e)
	return nil
}

// TestTicketMutationDeliversToBulkSubscriber drives a real updateBugs
// mutation through the resolver and asserts the resulting event reaches a
// live `events(types:["bugs"])` subscriber via the real Hub.
//
// Regression guard for the resource-type casing split: maybePublishEvent
// lowercases the resource type ("Bugs" → "bugs"), while the subscribe path
// registers the verbatim table name ("Bugs"). The Hub matched by exact
// string equality, so every ticket event was silently dropped between
// publish and the mci plugin's BugFixer. The event is published through the
// mutation path (not hand-injected), so the lowercase transform runs — the
// masked seam the older subscription_test.go bypassed.
func TestTicketMutationDeliversToBulkSubscriber(t *testing.T) {
	const dsl = `
table Tickets {
  id        uuid  pk default(gen_random_uuid())
  kind      text      filter sort default('ticket')
  path      ltree     filter sort
  parent_id uuid  ?   ->Tickets.id  filter
  title     text      filter sort
}

ticket Bugs {
  note text ?  filter
}
`
	schemaIR := parseSchema(t, dsl)

	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{
		"Bugs": {{"id": "b1", "note": "old"}},
	}

	gqlSchema, err := BuildGraphQLSchema(schemaIR, src, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := graphql.Subscribe(graphql.Params{
		Schema:  gqlSchema,
		Context: ctx,
		RequestString: `subscription { events(types: ["bugs"]) {
			eventType resourceType resourceID
		} }`,
	})

	// The bulk subscription opens exactly one Hub channel (the Bugs table);
	// wait for it to register before publishing so we don't race the drop.
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `mutation { updateBugs(id: "b1", input: {note: "new"}) { id note } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("updateBugs mutation errors: %v", res.Errors)
	}

	select {
	case msg := <-out:
		events, _ := msg.Data.(map[string]any)["events"].(map[string]any)
		if events == nil {
			t.Fatalf("subscription payload missing events: %+v", msg.Data)
		}
		if et, _ := events["eventType"].(string); et != "bugs.updated" {
			t.Errorf("eventType = %q, want bugs.updated", et)
		}
		if rt, _ := events["resourceType"].(string); rt != "bugs" {
			t.Errorf("resourceType = %q, want bugs", rt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bugs.updated never reached the events subscriber — " +
			"publish/subscribe resource-type casing mismatch")
	}
}

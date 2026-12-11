package engine

import (
	"context"
	"testing"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/eventbus"
	"github.com/graphql-go/graphql"
)

// fanoutTestDSL is a Tickets anchor plus one ticket block: the minimal
// shape where direct anchor writes must fan out to the kind channel
// (state–function binding Q6). The anchor carries parent/path so the
// expanded Bugs def qualifies as a flat kind.
const fanoutTestDSL = `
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

func fanoutTestSchema(t *testing.T) (ir.Schema, *recordingEventSource, *Hooks) {
	t.Helper()
	s := parseSchema(t, fanoutTestDSL)
	out, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	rec := &recordingEventSource{}
	h := NewHooks()
	RegisterBuiltinHooks(out, rec, h)
	return out, rec, h
}

// TestAnchorFanout_TypedKind: the hook adds the kind channel only. A
// direct anchor update on a bugs row emits bugs.updated (the kind view
// bound handlers subscribe to) from this hook; tickets.updated (the
// anchor view) is the generic update resolver's, so the hook must not
// repeat it (TestAnchorFanout_ResolverLevel proves both arrive once).
func TestAnchorFanout_TypedKind(t *testing.T) {
	out, rec, h := fanoutTestSchema(t)
	row := map[string]any{"id": "b1", "kind": "bugs", "title": "old"}
	if err := h.RunAfterUpdate(context.Background(), out.Tables["Tickets"], row); err != nil {
		t.Fatalf("RunAfterUpdate: %v", err)
	}
	if len(rec.events) != 1 {
		t.Fatalf("expected 1 event, got %d: %+v", len(rec.events), rec.events)
	}
	kind := rec.events[0]
	if kind.EventType != "bugs.updated" || kind.ResourceType != "bugs" || kind.ResourceID != "b1" {
		t.Errorf("kind event = %+v, want bugs.updated for bugs/b1", kind)
	}
}

// TestAnchorFanout_UnknownKind fires nothing from the hook: a kind with
// no flat def has no kind subscribers to notify, and the anchor channel
// is the resolver's.
func TestAnchorFanout_UnknownKind(t *testing.T) {
	out, rec, h := fanoutTestSchema(t)
	row := map[string]any{"id": "x1", "kind": "nope", "title": "old"}
	if err := h.RunAfterUpdate(context.Background(), out.Tables["Tickets"], row); err != nil {
		t.Fatalf("RunAfterUpdate: %v", err)
	}
	if len(rec.events) != 0 {
		t.Fatalf("expected no events from the hook, got %d: %+v", len(rec.events), rec.events)
	}
}

// TestAnchorFanout_EmptyKind fires nothing: a kindless row addresses no channel.
func TestAnchorFanout_EmptyKind(t *testing.T) {
	out, rec, h := fanoutTestSchema(t)
	row := map[string]any{"id": "x1", "title": "old"}
	if err := h.RunAfterUpdate(context.Background(), out.Tables["Tickets"], row); err != nil {
		t.Fatalf("RunAfterUpdate: %v", err)
	}
	if len(rec.events) != 0 {
		t.Fatalf("expected 0 events, got %d: %+v", len(rec.events), rec.events)
	}
}

// TestAnchorFanout_ResolverLevel proves the generic updateTickets mutation
// path (not a hand-invoked hook) emits both channels end to end.
func TestAnchorFanout_ResolverLevel(t *testing.T) {
	schemaIR := parseSchema(t, fanoutTestDSL)
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{
		"Tickets": {{"id": "b1", "kind": "bugs", "title": "old"}},
	}

	// Hooks register against the ticket-expanded schema (as
	// engine.buildSchema does); the builder expands itself.
	expanded, _, err := ExpandTicketKinds(schemaIR)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	h := NewHooks()
	RegisterBuiltinHooks(expanded, src, h)

	gqlSchema, err := BuildGraphQLSchema(schemaIR, src, hubAdapter{hub}, h)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := graphql.Subscribe(graphql.Params{
		Schema:  gqlSchema,
		Context: ctx,
		RequestString: `subscription { events(types: ["tickets", "bugs"]) {
			eventType resourceType resourceID
		} }`,
	})
	// Two subjects (tickets + bugs) open two hub channels; wait for both
	// before publishing so we don't race the drop.
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 2 })

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `mutation { updateTickets(id: "b1", input: {title: "new"}) { id title } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("updateTickets mutation errors: %+v", res.Errors)
	}

	seen := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(seen) < 2 {
		select {
		case msg := <-out:
			events, _ := msg.Data.(map[string]any)["events"].(map[string]any)
			if events == nil {
				t.Fatalf("subscription payload missing events: %+v", msg.Data)
			}
			et, _ := events["eventType"].(string)
			seen[et] = true
		case <-deadline:
			t.Fatalf("only saw %v, want tickets.updated + bugs.updated", seen)
		}
	}
	if !seen["tickets.updated"] || !seen["bugs.updated"] {
		t.Errorf("saw %v, want tickets.updated + bugs.updated", seen)
	}
}

// typedWriteEventsDSL adds a state column to the fanout shape so the
// typed update below is a state change, the write a bound runner reacts to.
const typedWriteEventsDSL = `
table Tickets {
  id        uuid  pk default(gen_random_uuid())
  kind      text      filter sort default('ticket')
  path      ltree     filter sort
  parent_id uuid  ?   ->Tickets.id  filter
  title     text      filter sort
  state_id  uuid  ?   filter
}

ticket Bugs {
  note text ?  filter
}
`

// TestTypedWrite_PublishesKindAndAnchorEvents pins which events a typed
// create<Kind> and a state-changing update<Kind> publish: the kind's
// event and the anchor's, once each. A subscriber on ticketsEvents (the
// bound-state runner) must see a ticket created or moved through its
// typed mutation, as docs/kb/subscriptions-and-events.md says.
func TestTypedWrite_PublishesKindAndAnchorEvents(t *testing.T) {
	schemaIR := parseSchema(t, typedWriteEventsDSL)
	expanded, _, err := ExpandTicketKinds(schemaIR)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	src := &recordingEventSource{}
	src.rows = map[string][]map[string]any{}
	h := NewHooks()
	RegisterBuiltinHooks(expanded, src, h)
	gqlSchema, err := BuildGraphQLSchema(schemaIR, src, nil, h)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	types := func() map[string]int {
		got := map[string]int{}
		for _, e := range src.events {
			got[e.EventType]++
		}
		return got
	}
	want := func(op string, got map[string]int, wantTypes ...string) {
		t.Helper()
		if len(got) != len(wantTypes) {
			t.Errorf("%s published %v, want exactly %v once each", op, got, wantTypes)
		}
		for _, et := range wantTypes {
			if got[et] != 1 {
				t.Errorf("%s published %s %d times, want 1 (all: %v)", op, et, got[et], got)
			}
		}
	}

	ctx := context.Background()
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `mutation { createBugs(input: {title: "t", note: "n", stateId: "11111111-1111-4111-8111-111111111111"}) { id } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("createBugs errors: %+v", res.Errors)
	}
	want("createBugs", types(), "bugs.inserted", "tickets.inserted")
	id, _ := res.Data.(map[string]any)["createBugs"].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("createBugs returned no id: %+v", res.Data)
	}
	for _, e := range src.events {
		if e.ResourceID != id {
			t.Errorf("%s resourceID = %q, want %q", e.EventType, e.ResourceID, id)
		}
	}

	src.events = nil
	res = graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `mutation { updateBugs(id: "` + id + `", input: {stateId: "22222222-2222-4222-8222-222222222222"}) { id } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("updateBugs errors: %+v", res.Errors)
	}
	want("updateBugs (state change)", types(), "bugs.updated", "tickets.updated")
	for _, e := range src.events {
		if e.ResourceID != id {
			t.Errorf("%s resourceID = %q, want %q", e.EventType, e.ResourceID, id)
		}
		if e.EventType == "tickets.updated" && e.ResourceType != "tickets" {
			t.Errorf("anchor event resourceType = %q, want tickets", e.ResourceType)
		}
	}
}

package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/eventbus"
)

// fanSource is a fake EventSource that lets the test fire events
// addressed to a specific resource type, and tracks which tables
// the engine subscribed to.
type fanSource struct {
	mu       sync.Mutex
	channels map[string]chan eventbus.Event
	closed   bool
}

func newFanSource() *fanSource {
	return &fanSource{channels: map[string]chan eventbus.Event{}}
}

func (f *fanSource) Subscribe(resourceType string) (<-chan eventbus.Event, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan eventbus.Event, 4)
	f.channels[resourceType] = ch
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c, ok := f.channels[resourceType]; ok {
			close(c)
			delete(f.channels, resourceType)
		}
	}
}

// Publish satisfies EventSource; it routes to the channel a subscriber
// opened for e.ResourceType, exactly like fire.
func (f *fanSource) Publish(e eventbus.Event) { f.fire(e.ResourceType, e) }

func (f *fanSource) fire(resourceType string, e eventbus.Event) bool {
	f.mu.Lock()
	ch, ok := f.channels[resourceType]
	f.mu.Unlock()
	if !ok {
		return false
	}
	ch <- e
	return true
}

func (f *fanSource) subscriberCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.channels)
}

// TestSchema_BulkSubscription_FiltersByType confirms `events(types:
// ["chunks"])` only opens a channel against the chunks table — not
// against tickets, even though both are in the schema.
func TestSchema_BulkSubscription_FiltersByType(t *testing.T) {
	s := parseSchema(t, `
table Chunks {
  id uuid pk
}
table Tickets {
  id uuid pk
}
`)
	src := &stubSource{}
	es := newFanSource()
	gqlSchema, err := BuildGraphQLSchema(s, src, es, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	tablesForTypes := newSchemaBuilder(s, src, es, nil).tablesForTypes([]string{"chunks"})
	if len(tablesForTypes) != 1 || tablesForTypes[0] != "Chunks" {
		t.Errorf("tablesForTypes(chunks) = %v, want [Chunks]", tablesForTypes)
	}
	tablesForAll := newSchemaBuilder(s, src, es, nil).tablesForTypes(nil)
	if len(tablesForAll) != 2 {
		t.Errorf("tablesForTypes(nil) = %v, want both", tablesForAll)
	}
	_ = gqlSchema
}

// TestSchema_BulkSubscription_DeliversAcrossTables verifies that a
// single events(types:[a,b]) subscription receives events fired
// against both tables.
func TestSchema_BulkSubscription_DeliversAcrossTables(t *testing.T) {
	s := parseSchema(t, `
table Chunks {
  id uuid pk
}
table Tickets {
  id uuid pk
}
`)
	src := &stubSource{}
	es := newFanSource()
	gqlSchema, err := BuildGraphQLSchema(s, src, es, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := graphql.Subscribe(graphql.Params{
		Schema:  gqlSchema,
		Context: ctx,
		RequestString: `subscription { events(types: ["chunks", "tickets"]) {
			eventType resourceType
		} }`,
	})

	// Give the merge goroutines time to register.
	waitUntil(t, time.Second, func() bool { return es.subscriberCount() == 2 })

	es.fire("Chunks", eventbus.Event{EventType: "chunks.inserted", ResourceType: "chunks"})
	es.fire("Tickets", eventbus.Event{EventType: "tickets.updated", ResourceType: "tickets"})

	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case msg := <-out:
			data, _ := msg.Data.(map[string]any)["events"].(map[string]any)
			if data != nil {
				if et, _ := data["eventType"].(string); et != "" {
					got[et] = true
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscription didn't deliver event %d (got: %v)", i, got)
		}
	}
	if !got["chunks.inserted"] || !got["tickets.updated"] {
		t.Errorf("missing events: %v", got)
	}
}

func waitUntil(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("waitUntil timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestBulkSubscription_EndsWhenOneTableIsDropped: the hub drops a
// subscriber that falls behind by closing that one channel. A bulk
// subscription fans several such channels together; losing one must end
// the whole stream — so the client is sent `complete` and resyncs —
// rather than leave it hearing the other tables and believing it is
// current.
func TestBulkSubscription_EndsWhenOneTableIsDropped(t *testing.T) {
	s := parseSchema(t, "table Alpha {\n  id uuid pk\n}\ntable Beta {\n  id uuid pk\n}\n")
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(s, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub: hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := graphql.Subscribe(graphql.Params{Schema: gqlSchema, Context: ctx,
		RequestString: `subscription { events { resourceID } }`})
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 2 })

	// Nobody reads `out`, so Alpha's buffer fills and the hub drops it.
	for i := 0; i < 200; i++ {
		hub.Publish(eventbus.Event{EventType: "alpha.updated", ResourceType: "alpha", ResourceID: "a"})
	}
	// Alpha is gone; Beta stays registered until the stream is read to
	// its end, as the WebSocket writer does in production.
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() <= 1 })

	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-out:
			if !ok {
				waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 0 })
				return // the stream ended and released every table: the client will be told
			}
		case <-deadline:
			t.Fatal("the bulk subscription kept running after one of its tables was dropped")
		}
	}
}

package engine

import (
	"context"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// TestPublish_EphemeralRoundTrip is the money test for ephemeral pub/sub:
// the built-in `publish` mutation emits an event with no table mutation, and
// a live events(types:["chat.room42"]) subscriber receives it — carrying its
// data in `payload`. It runs against the real Hub (via hubAdapter) so the
// routing-by-ResourceType is genuinely exercised, and proves isolation (a
// publish to another type never reaches this subscriber).
func TestPublish_EphemeralRoundTrip(t *testing.T) {
	// Both channels are declared open: any authenticated caller may use
	// them (an undeclared channel is refused, see channels_test.go).
	s := parseSchema(t, `table Persons {
  id uuid pk
}
channel chat.* {
  access open
}
channel other.* {
  access open
}`)
	src := &stubSource{}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(s, src, hubAdapter{hub: hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	caller := auth.WithUser(context.Background(), auth.User{ID: "u-ada", Kind: "human"})
	ctx, cancel := context.WithCancel(caller)
	defer cancel()
	out := graphql.Subscribe(graphql.Params{
		Schema:  gqlSchema,
		Context: ctx,
		RequestString: `subscription { events(types: ["chat.room42"]) {
			eventType resourceType payload
		} }`,
	})
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })

	pub := func(req string) {
		t.Helper()
		res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: caller, RequestString: req})
		if len(res.Errors) > 0 {
			t.Fatalf("publish: %v", res.Errors)
		}
		if ok, _ := res.Data.(map[string]any)["publish"].(bool); !ok {
			t.Fatalf("publish returned %v, want true", res.Data)
		}
	}

	// An unrelated type must not reach the chat subscriber.
	pub(`mutation { publish(type: "other.thing", payload: {x: 1}) }`)
	pub(`mutation { publish(type: "chat.room42", payload: {from: "ada", body: "hi"}) }`)

	select {
	case msg := <-out:
		ev, _ := msg.Data.(map[string]any)["events"].(map[string]any)
		if ev == nil {
			t.Fatalf("no event delivered: data=%+v errs=%v", msg.Data, msg.Errors)
		}
		if et, _ := ev["eventType"].(string); et != "chat.room42" {
			t.Fatalf("eventType = %q, want chat.room42 (isolation broken?)", et)
		}
		pl, _ := ev["payload"].(map[string]any)
		if pl["from"] != "ada" || pl["body"] != "hi" {
			t.Errorf("payload = %v, want {from:ada, body:hi}", pl)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ephemeral subscriber didn't receive the published event")
	}
}

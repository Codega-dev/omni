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

// TestCommentEvents_InsertPublishesCommentAndNotification drives a real
// createTicketComments through the resolver and reads the events off two
// live subscriptions: the generic path publishes ticketcomments.inserted,
// and the mention fan-out publishes notifications.inserted for the notice
// it inserted outside the resolvers. No new mechanism: plain tables
// already publish through maybePublishEvent.
const (
	gP  = "00000000-0000-0000-0000-00000000000a"
	tk1 = "00000000-0000-0000-0000-00000000000b"
	uAu = "00000000-0000-0000-0000-00000000000c"
)

func TestCommentEvents_InsertPublishesCommentAndNotification(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{
		"Tickets":     {{"id": tk1, "group_id": gP, "title": "Broken login"}},
		"Users":       {{"id": uidA, "kind": "human", "disabled": false, "name": "Ann"}},
		"Memberships": {{"id": "m1", "user_id": uidA, "group_id": gP}},
	}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, hubAdapter{hub: hub}, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctx, cancel := context.WithCancel(humanCtx())
	defer cancel()
	// The notice is @personal: only its recipient's subscription sees it.
	annCtx := auth.WithUser(ctx, auth.User{ID: uidA, Kind: "human"})
	subscribe := func(c context.Context, field string) <-chan *graphql.Result {
		return graphql.Subscribe(graphql.Params{Schema: gqlSchema, Context: c,
			RequestString: `subscription { ` + field + ` { eventType resourceType resourceID } }`})
	}
	comments := subscribe(ctx, "ticketCommentsEvents")
	notes := subscribe(annCtx, "notificationsEvents")
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 2 })

	res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: ctx, RequestString: `mutation {
		createTicketComments(input: {groupId: "` + gP + `", ticketId: "` + tk1 + `", authorId: "` + uAu + `", body: "cc [@Ann](user:` + uidA + `)"}) { id audience audienceGroupId }
	}`})
	if len(res.Errors) > 0 {
		t.Fatalf("create: %v", res.Errors)
	}

	next := func(ch <-chan *graphql.Result, field string) map[string]any {
		t.Helper()
		select {
		case msg := <-ch:
			ev, _ := msg.Data.(map[string]any)[field].(map[string]any)
			if ev == nil {
				t.Fatalf("no event in %+v (errors %v)", msg.Data, msg.Errors)
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("no %s delivered", field)
			return nil
		}
	}
	if ev := next(comments, "ticketCommentsEvents"); ev["eventType"] != "ticketcomments.inserted" {
		t.Errorf("comment event = %v, want ticketcomments.inserted", ev)
	}
	if ev := next(notes, "notificationsEvents"); ev["eventType"] != "notifications.inserted" || ev["resourceType"] != "notifications" {
		t.Errorf("notification event = %v, want notifications.inserted", ev)
	}
}

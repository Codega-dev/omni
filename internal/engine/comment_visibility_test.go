package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// visFixture builds the shipped schema over a stub source holding one
// group-audience comment for group A (child of P) and one external
// comment, with four callers: an A member, a P (ancestor) member, a
// member of A's sibling B, and the comment's author.
type visFixture struct {
	schema graphql.Schema
	hub    *eventbus.Hub
	src    *stubSource
}

var visUsers = map[string][]string{
	// every set carries g-shared so the @scoped event gate passes and the
	// audience filter is what these tests exercise.
	"u-aud":    {"g-a", "g-shared"},
	"u-anc":    {"g-p", "g-a", "g-b", "g-shared"},
	"u-sib":    {"g-b", "g-shared"},
	"u-author": {"g-shared"},
}

func newVisFixture(t *testing.T) *visFixture {
	t.Helper()
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"TicketComments": {
			{"id": "c-g", "ticket_id": "t-1", "group_id": "g-shared", "audience": "group", "audience_group_id": "g-a", "author_id": "u-author", "body": "staff only"},
			{"id": "c-e", "ticket_id": "t-1", "group_id": "g-shared", "audience": "external", "author_id": "u-author", "body": "to customer"},
		},
		"TicketAttachments": {
			{"id": "a-1", "ticket_id": "t-1", "group_id": "g-shared", "comment_id": "c-g", "kind": "other"},
		},
	}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		v := visUsers[u.ID]
		return GroupSet{Direct: v, Visible: v}, nil
	}
	hooks := NewHooks()
	RegisterCommentVisibility(s, hooks, resolver)
	hub := eventbus.NewHub()
	gs, err := BuildGraphQLSchemaWithGroups(s, src, hubAdapter{hub: hub}, hooks, resolver, nil, nil)
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return &visFixture{schema: gs, hub: hub, src: src}
}

func visCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func (f *visFixture) do(user, q string) string {
	res := graphql.Do(graphql.Params{Schema: f.schema, RequestString: q, Context: visCtx(user)})
	b, _ := json.Marshal(res)
	return string(b)
}

func TestCommentVisibility_ListByIDAndRelation(t *testing.T) {
	f := newVisFixture(t)
	cases := []struct {
		user     string
		seeStaff bool
	}{
		{"u-aud", true}, {"u-anc", true}, {"u-author", true}, {"u-sib", false},
	}
	for _, c := range cases {
		list := f.do(c.user, `{ ticketComments { id } }`)
		byID := f.do(c.user, `{ ticketCommentsByID(id: "c-g") { id } }`)
		rel := f.do(c.user, `{ ticketAttachments { id comment { id body } } }`)
		for name, out := range map[string]string{"list": list, "byID": byID, "relation": rel} {
			if got := strings.Contains(out, "c-g"); got != c.seeStaff {
				t.Errorf("%s as %s: sees group comment = %v, want %v\n%s", name, c.user, got, c.seeStaff, out)
			}
			if !c.seeStaff && strings.Contains(out, "staff only") {
				t.Errorf("%s as %s leaked the body: %s", name, c.user, out)
			}
		}
		// The external comment is visible to every ticket reader.
		if ext := f.do(c.user, `{ ticketComments { id } }`); !strings.Contains(ext, "c-e") {
			t.Errorf("list as %s lost the external comment: %s", c.user, ext)
		}
		if ext := f.do(c.user, `{ ticketCommentsByID(id: "c-e") { id } }`); !strings.Contains(ext, "c-e") {
			t.Errorf("byID as %s lost the external comment: %s", c.user, ext)
		}
	}
}

func TestCommentVisibility_Subscription(t *testing.T) {
	f := newVisFixture(t)
	type sub struct {
		ch     <-chan *graphql.Result
		cancel context.CancelFunc
	}
	subs := map[string]sub{}
	for _, u := range []string{"u-aud", "u-anc", "u-sib", "u-author"} {
		ctx, cancel := context.WithCancel(visCtx(u))
		defer cancel()
		subs[u] = sub{graphql.Subscribe(graphql.Params{Schema: f.schema, Context: ctx,
			RequestString: `subscription { ticketCommentsEvents { eventType resourceID } }`}), cancel}
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.hub.SubscriberCount() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.hub.SubscriberCount() < 4 {
		t.Fatalf("subscriptions did not register: %d", f.hub.SubscriberCount())
	}
	f.hub.Publish(eventbus.Event{EventType: "ticketcomments.inserted", ResourceType: "ticketcomments", ResourceID: "c-g", GroupID: "g-shared", OccurredAt: time.Now().UTC()})

	for _, u := range []string{"u-aud", "u-anc", "u-author"} {
		select {
		case res := <-subs[u].ch:
			if len(res.Errors) > 0 {
				t.Fatalf("%s errors: %v", u, res.Errors)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not receive the group comment event", u)
		}
	}

	// The external comment's event reaches the sibling too. It is also the
	// fence for the group comment above: delivery to one subscriber is in
	// order, so if the sibling's first delivery is c-e, c-g was filtered.
	f.hub.Publish(eventbus.Event{EventType: "ticketcomments.inserted", ResourceType: "ticketcomments", ResourceID: "c-e", GroupID: "g-shared", OccurredAt: time.Now().UTC()})
	if ev := nextEvent(t, subs["u-sib"].ch, "ticketCommentsEvents"); ev["resourceID"] != "c-e" {
		t.Fatalf("sibling-group member received %v first, want only the external comment c-e (c-g leaked)", ev)
	}
}

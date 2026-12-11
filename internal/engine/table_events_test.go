package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// These tests pin the shape of the event a table mutation publishes — the
// contract every subscriber (garnish's reload, the plugin SDK's Deduper,
// the search plugin's FileAcls handler, relay's idempotency keys) reads.
//
// They exist because plain tables once published nothing from their
// resolvers and left it to the audit trail, whose event said
// "<table>.inserted" for every action and carried the TRAIL row's id, so
// a consumer refetching by resource id found nothing and an update looked
// like an insert.

// TestTableEvents_EveryActionCarriesItsNameAndRowID drives create, update
// and delete through the generic resolvers on a plain table and reads the
// events off a live subscription: the eventType names the real action and
// resourceID is the mutated row, with group_id carried even on delete.
func TestTableEvents_EveryActionCarriesItsNameAndRowID(t *testing.T) {
	s := parseSchema(t, `
table Groups {
  id uuid pk
}
table Widgets {
  id       uuid pk
  name     text
  group_id uuid ? ->Groups.id
}
`)
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{"Widgets": {}}
	gqlSchema, err := BuildGraphQLSchema(s, src, hubAdapter{hub: hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := graphql.Subscribe(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `subscription { widgetsEvents { eventType resourceType resourceID groupID } }`,
	})
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })

	do := func(q string) {
		t.Helper()
		res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: ctx, RequestString: q})
		if len(res.Errors) > 0 {
			t.Fatalf("%s: %v", q, res.Errors)
		}
	}
	next := func() map[string]any {
		t.Helper()
		select {
		case msg := <-out:
			ev, _ := msg.Data.(map[string]any)["widgetsEvents"].(map[string]any)
			if ev == nil {
				t.Fatalf("no event in %+v (errors %v)", msg.Data, msg.Errors)
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("no event delivered")
			return nil
		}
	}

	const gid = "3f0e6d2a-1b4c-4d5e-8f70-9a1b2c3d4e5f"
	do(`mutation { createWidgets(input: {name: "a", groupId: "` + gid + `"}) { id } }`)
	ev := next()
	if ev["eventType"] != "widgets.inserted" || ev["resourceID"] != "new-1" || ev["groupID"] != gid {
		t.Errorf("create event = %v, want widgets.inserted for new-1 in %s", ev, gid)
	}

	do(`mutation { updateWidgets(id: "new-1", input: {name: "b"}) { id } }`)
	ev = next()
	if ev["eventType"] != "widgets.updated" || ev["resourceID"] != "new-1" || ev["groupID"] != gid {
		t.Errorf("update event = %v, want widgets.updated for new-1 in %s", ev, gid)
	}

	do(`mutation { deleteWidgets(id: "new-1") }`)
	ev = next()
	if ev["eventType"] != "widgets.deleted" || ev["resourceID"] != "new-1" || ev["groupID"] != gid {
		t.Errorf("delete event = %v, want widgets.deleted for new-1 still carrying group %s", ev, gid)
	}
}

// TestTableEvents_ExactlyOneEventPerMutation counts publishes rather than
// deliveries, across the table kinds that used to publish for themselves
// on top of the trail: a plain table and a @personal table each emit one
// event per create / update / delete, no more.
func TestTableEvents_ExactlyOneEventPerMutation(t *testing.T) {
	s := parseSchema(t, `
table Users {
  id uuid pk
}
table Plain {
  id   uuid pk
  name text
}
table Notes {
  id           uuid pk
  recipient_id uuid ? ->Users.id
  body         text ?
  @personal(recipient_id)
}
`)
	rec := &recordingEventSource{}
	rec.rows = map[string][]map[string]any{}
	hooks := NewHooks()
	RegisterPersonalHooks(s, hooks, rec)
	gqlSchema, err := BuildGraphQLSchema(s, rec, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "4c1d6e2f-7a8b-4c9d-9e0f-1a2b3c4d5e6f", Kind: "human"})
	do := func(q string) {
		t.Helper()
		res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: ctx, RequestString: q})
		if len(res.Errors) > 0 {
			t.Fatalf("%s: %v", q, res.Errors)
		}
	}
	expect := func(q, want string) {
		t.Helper()
		before := len(rec.events)
		do(q)
		got := rec.events[before:]
		if len(got) != 1 {
			t.Fatalf("%s: published %d events %+v, want exactly one %s", q, len(got), got, want)
		}
		if got[0].EventType != want {
			t.Errorf("%s: event = %+v, want %s", q, got[0], want)
		}
	}

	expect(`mutation { createPlain(input: {name: "x"}) { id } }`, "plain.inserted")
	expect(`mutation { updatePlain(id: "new-1", input: {name: "y"}) { id } }`, "plain.updated")
	expect(`mutation { deletePlain(id: "new-1") }`, "plain.deleted")

	expect(`mutation { createNotes(input: {body: "hi"}) { id } }`, "notes.inserted")
	if e := rec.events[len(rec.events)-1]; e.OwnerID == "" {
		t.Errorf("personal insert event carries no OwnerID: %+v", e)
	}
	expect(`mutation { updateNotes(id: "new-1", input: {body: "yo"}) { id } }`, "notes.updated")
	expect(`mutation { deleteNotes(id: "new-1") }`, "notes.deleted")
	if e := rec.events[len(rec.events)-1]; e.OwnerID == "" {
		t.Errorf("personal delete event lost its OwnerID: %+v", e)
	}
	// A series' single event is pinned by TestSeriesMutationAutoPublishes.
}

// TestAuditTrail_AnnouncesItsOwnRowNotTheTable: the trail's pg_notify names
// the auditevents table and carries the trail row's id. It must not speak
// for the mutated table — the resolver already did, with the right action
// and row — and a denial must not wake the refused table's subscribers.
func TestAuditTrail_AnnouncesItsOwnRowNotTheTable(t *testing.T) {
	s := auditTestSchema(t)
	src := &stubSource{rows: map[string][]map[string]any{
		"Widgets": {{"id": "w1", "name": "old"}},
	}}
	db := &recordingAuditDB{}
	rec := newTestRecorder(db)
	h := NewHooks()
	RegisterAuditHooks(s, src, h, rec)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})

	wid := s.Tables["Widgets"]
	if err := h.RunBeforeUpdate(ctx, wid, "w1", map[string]any{"name": "new"}); err != nil {
		t.Fatalf("before_update: %v", err)
	}
	if err := h.RunAfterUpdate(ctx, wid, map[string]any{"id": "w1", "name": "new"}); err != nil {
		t.Fatalf("after_update: %v", err)
	}
	ev := db.publishedEvents(t)
	if len(ev) != 1 {
		t.Fatalf("trail published %d events, want 1: %+v", len(ev), ev)
	}
	if ev[0].ResourceType != "auditevents" || ev[0].EventType != "auditevents.inserted" {
		t.Errorf("trail event = %+v, want auditevents.inserted", ev[0])
	}
	if ev[0].ResourceID != "audit-1" {
		t.Errorf("trail event resource id = %q, want the trail row's id audit-1", ev[0].ResourceID)
	}
	if ev[0].ActorUserID != "u1" {
		t.Errorf("trail event actor = %q, want u1", ev[0].ActorUserID)
	}

	// A denial on Widgets is a trail row too, never a widgets.* event.
	deny := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) { return nil, nil })
	ph := NewHooks()
	RegisterPermissionHooks(ph, deny, rec, nil, nil, ir.Schema{})
	if err := ph.RunBeforeCreate(context.Background(), wid, map[string]any{"name": "x"}); err == nil {
		t.Fatal("expected a denial")
	}
	ev = db.publishedEvents(t)
	if len(ev) != 2 {
		t.Fatalf("trail published %d events after a denial, want 2: %+v", len(ev), ev)
	}
	if strings.HasPrefix(ev[1].EventType, "widgets.") || ev[1].ResourceType != "auditevents" {
		t.Errorf("denial event = %+v, must not address the refused table", ev[1])
	}
}

// publishedEvents decodes every pg_notify payload the recorder issued, in
// order, so a test can read the event the trail actually put on the bus.
func (r *recordingAuditDB) publishedEvents(t *testing.T) []eventbus.Event {
	t.Helper()
	var out []eventbus.Event
	for i, s := range r.stmts {
		if !strings.Contains(s, "pg_notify") {
			continue
		}
		payload, _ := r.args[i][1].(string)
		var e eventbus.Event
		if err := json.Unmarshal([]byte(payload), &e); err != nil {
			t.Fatalf("pg_notify payload %q: %v", payload, err)
		}
		out = append(out, e)
	}
	return out
}

//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// commentLiveDSL is the slice of the core schema the audience filter and
// the comment hooks touch, migrated onto a real Postgres.
const commentLiveDSL = `
table Groups {
  id    uuid pk default(gen_random_uuid())
  name  text
  path  ltree  unique
}
table Users {
  id       uuid pk default(gen_random_uuid())
  email    text unique
  kind     enum(human, plugin) default('human')
  disabled bool default(false)
}
table Tickets {
  id        uuid pk default(gen_random_uuid())
  group_id  uuid ->Groups.id
  title     text
}
table TicketComments {
  id                 uuid pk default(gen_random_uuid())
  group_id           uuid ->Groups.id
  ticket_id          uuid ->Tickets.id
  audience           enum(group, external) default('group') filter
  audience_group_id  uuid ? ->Groups.id filter
  author_id          uuid ? ->Users.id filter
  author_name        text ?
  author_address     text ?
  body               text
}
table TicketAttachments {
  id          uuid pk default(gen_random_uuid())
  group_id    uuid ->Groups.id
  ticket_id   uuid ->Tickets.id
  comment_id  uuid ? ->TicketComments.id
  name        text ?
}
`

const (
	liveGP, liveGA, liveGB = "00000000-0000-0000-0000-0000000000a0", "00000000-0000-0000-0000-0000000000a1", "00000000-0000-0000-0000-0000000000a2"
	liveUAud, liveUAnc     = "00000000-0000-0000-0000-0000000000b1", "00000000-0000-0000-0000-0000000000b2"
	liveUSib, liveUAuth    = "00000000-0000-0000-0000-0000000000b3", "00000000-0000-0000-0000-0000000000b4"
	liveUPlugin            = "00000000-0000-0000-0000-0000000000b5"
	liveTk                 = "00000000-0000-0000-0000-0000000000c1"
	liveCGrp, liveCExt     = "00000000-0000-0000-0000-0000000000d1", "00000000-0000-0000-0000-0000000000d2"
	liveAttGrp, liveAttExt = "00000000-0000-0000-0000-0000000000e1", "00000000-0000-0000-0000-0000000000e2"
)

// commentLive is the shared live fixture: a ticket in group P with child
// groups A and B, a note scoped to A, an external comment, and an
// attachment on each.
type commentLive struct {
	h      *harness
	hub    *eventbus.Hub
	schema graphql.Schema
	run    func(user, q string) string
}

func newCommentLive(t *testing.T) *commentLive {
	t.Helper()
	h := newHarness(t, commentLiveDSL)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO groups (id, name, path) VALUES ($1,'p','p'), ($2,'a','p.a'), ($3,'b','p.b')`, liveGP, liveGA, liveGB)
	for i, u := range []string{liveUAud, liveUAnc, liveUSib, liveUAuth} {
		exec(`INSERT INTO users (id, email) VALUES ($1, $2)`, u, string(rune('a'+i))+"@x")
	}
	exec(`INSERT INTO users (id, email, kind) VALUES ($1, $2, 'plugin')`, liveUPlugin, "p@x")
	exec(`INSERT INTO tickets (id, group_id, title) VALUES ($1, $2, 't')`, liveTk, liveGP)
	exec(`INSERT INTO ticketcomments (id, group_id, ticket_id, audience, audience_group_id, author_id, body) VALUES ($1,$2,$3,'group',$4,$5,'staff only')`, liveCGrp, liveGP, liveTk, liveGA, liveUAuth)
	exec(`INSERT INTO ticketcomments (id, group_id, ticket_id, audience, author_id, body) VALUES ($1,$2,$3,'external',$4,'to customer')`, liveCExt, liveGP, liveTk, liveUAuth)
	exec(`INSERT INTO ticketattachments (id, group_id, ticket_id, comment_id, name) VALUES ($1,$2,$3,$4,'on note'), ($5,$2,$3,$6,'on external')`, liveAttGrp, liveGP, liveTk, liveCGrp, liveAttExt, liveCExt)

	sets := map[string][]string{liveUAud: {liveGA}, liveUAnc: {liveGP, liveGA, liveGB}, liveUSib: {liveGB}, liveUAuth: {}, liveUPlugin: {liveGP}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		return GroupSet{Direct: sets[u.ID], Visible: sets[u.ID]}, nil
	}
	s, err := parser.Parse("test.dsl", []byte(commentLiveDSL))
	if err != nil {
		t.Fatal(err)
	}
	hub := eventbus.NewHub()
	eng, err := New(Config{IR: s, Pool: h.pool, Hub: hub, Groups: resolver})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	run := func(user, q string) string {
		res := graphql.Do(graphql.Params{Schema: eng.Schema(), RequestString: q,
			Context: auth.WithUser(ctx, auth.User{ID: user, Kind: "human"})})
		b, _ := json.Marshal(res)
		return string(b)
	}
	return &commentLive{h: h, hub: hub, schema: eng.Schema(), run: run}
}

func TestCommentVisibility_LiveDatabase(t *testing.T) {
	l := newCommentLive(t)
	run := l.run
	for _, c := range []struct {
		user string
		see  bool
	}{{liveUAud, true}, {liveUAnc, true}, {liveUAuth, true}, {liveUSib, false}} {
		list := run(c.user, `{ ticketComments { id } }`)
		byID := run(c.user, `{ ticketCommentsByID(id: "`+liveCGrp+`") { id } }`)
		filtered := run(c.user, `{ ticketComments(filter: { ticketId: { _eq: "`+liveTk+`" } }) { id } }`)
		for name, out := range map[string]string{"list": list, "byID": byID, "filtered list": filtered} {
			if got := strings.Contains(out, liveCGrp); got != c.see {
				t.Errorf("%s as %s: sees group comment = %v, want %v\n%s", name, c.user, got, c.see, out)
			}
		}
		if !strings.Contains(list, liveCExt) {
			t.Errorf("list as %s lost the external comment: %s", c.user, list)
		}
	}
}

// TestCommentVisibility_PluginOutsidePartyComment: a plugin-kind caller
// inserts an outside party's external comment (no authorId, an
// authorAddress) through the live engine; the stored row keeps
// author_id null and a member who can read the ticket sees it.
func TestCommentVisibility_PluginOutsidePartyComment(t *testing.T) {
	l := newCommentLive(t)
	ctx := auth.WithUser(context.Background(), auth.User{ID: liveUPlugin, Kind: "plugin"})
	q := `mutation { createTicketComments(input: {groupId: "` + liveGP + `", ticketId: "` + liveTk + `", audience: external, body: "customer reply", authorName: "Ada Lovelace", authorAddress: "ada@client.test"}) { id } }`
	res := graphql.Do(graphql.Params{Schema: l.schema, RequestString: q, Context: ctx})
	if len(res.Errors) > 0 {
		t.Fatalf("plugin outside-party create had errors: %v\n%s", res.Errors, mustJSON(res))
	}
	var parsed struct {
		Data struct {
			CreateTicketComments struct{ ID string }
		}
	}
	if err := json.Unmarshal([]byte(mustJSON(res)), &parsed); err != nil {
		t.Fatalf("response parse: %v: %s", err, mustJSON(res))
	}
	createdID := parsed.Data.CreateTicketComments.ID
	if createdID == "" {
		t.Fatalf("plugin outside-party create returned no id: %s", mustJSON(res))
	}

	var authorID, authorAddr *string
	var audience string
	if err := l.h.pool.QueryRow(context.Background(),
		`SELECT author_id::text, author_address, audience::text FROM ticketcomments WHERE id = $1`, createdID).
		Scan(&authorID, &authorAddr, &audience); err != nil {
		t.Fatalf("read stored plugin-filed comment %s: %v", createdID, err)
	}
	if authorID != nil {
		t.Fatalf("stored author_id = %q, want null", *authorID)
	}
	if authorAddr == nil || *authorAddr != "ada@client.test" {
		t.Fatalf("stored author_address = %v, want ada@client.test", authorAddr)
	}
	if audience != "external" {
		t.Fatalf("stored audience = %q, want external", audience)
	}

	list := l.run(liveUSib, `{ ticketComments { id } }`)
	if !strings.Contains(list, createdID) {
		t.Fatalf("liveUSib does not see plugin-filed external comment %s: %s", createdID, list)
	}
}

// TestCommentVisibility_LiveRelationHop: a relation hop onto a comment
// (list and by-id) hides the note from the sibling-group member and shows
// it to the note's group member, an ancestor-group member and the author.
// The engine emits relations forward only (fkOutField), so there is no
// tickets { comments } field; a comment is reached by relation only from
// a row holding a foreign key to it, here the attachment on the ticket.
func TestCommentVisibility_LiveRelationHop(t *testing.T) {
	l := newCommentLive(t)
	for _, c := range []struct {
		user string
		see  bool
	}{{liveUAud, true}, {liveUAnc, true}, {liveUAuth, true}, {liveUSib, false}} {
		traversal := l.run(c.user, `{ ticketAttachments { id comment { id body } } }`)
		byID := l.run(c.user, `{ ticketAttachmentsByID(id: "`+liveAttGrp+`") { id comment { id body } } }`)
		for name, out := range map[string]string{"traversal": traversal, "by-id hop": byID} {
			if got := strings.Contains(out, liveCGrp); got != c.see {
				t.Errorf("%s as %s: sees group comment = %v, want %v\n%s", name, c.user, got, c.see, out)
			}
			if !c.see && strings.Contains(out, "staff only") {
				t.Errorf("%s as %s leaked the body: %s", name, c.user, out)
			}
		}
		ext := l.run(c.user, `{ ticketAttachmentsByID(id: "`+liveAttExt+`") { id comment { id } } }`)
		if !strings.Contains(ext, liveCExt) {
			t.Errorf("by-id hop as %s lost the external comment: %s", c.user, ext)
		}
		if !strings.Contains(traversal, liveCExt) {
			t.Errorf("traversal as %s lost the external comment: %s", c.user, traversal)
		}
	}
}

// TestCommentVisibility_LiveSubscription: comments inserted through the
// engine reach subscribers over Postgres NOTIFY. The sibling-group
// member's subscription receives the external comment's insert and not
// the note's; the note's group member, an ancestor-group member and the
// author receive both.
func TestCommentVisibility_LiveSubscription(t *testing.T) {
	l := newCommentLive(t)
	listenLive(t, l)
	users := []string{liveUAud, liveUAnc, liveUSib, liveUAuth}
	chans := map[string]<-chan *graphql.Result{}
	for _, u := range users {
		ctx, cancel := context.WithCancel(auth.WithUser(context.Background(), auth.User{ID: u, Kind: "human"}))
		defer cancel()
		chans[u] = graphql.Subscribe(graphql.Params{Schema: l.schema, Context: ctx,
			RequestString: `subscription { ticketCommentsEvents { eventType resourceID } }`})
	}
	deadline := time.Now().Add(2 * time.Second)
	for l.hub.SubscriberCount() < len(users) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if l.hub.SubscriberCount() < len(users) {
		t.Fatalf("subscriptions did not register: %d", l.hub.SubscriberCount())
	}
	// Each comment is inserted through the engine's create mutation, so
	// the event is the one the mutation's pg_notify carries back through
	// the listener, as in production.
	insert := func(fields string) string {
		t.Helper()
		out := l.run(liveUAuth, `mutation { createTicketComments(input: {groupId: "`+liveGP+`", ticketId: "`+liveTk+`", authorId: "`+liveUAuth+`", `+fields+`}) { id } }`)
		var res struct {
			Data struct {
				CreateTicketComments struct{ ID string }
			}
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil || res.Data.CreateTicketComments.ID == "" {
			t.Fatalf("insert %s: %s", fields, out)
		}
		return res.Data.CreateTicketComments.ID
	}
	next := func(u string) (string, bool) {
		select {
		case res := <-chans[u]:
			return mustJSON(res), true
		case <-time.After(500 * time.Millisecond):
			return "", false
		}
	}
	note := insert(`audience: group, audienceGroupId: "` + liveGA + `", body: "new staff note"`)
	for _, u := range []string{liveUAud, liveUAnc, liveUAuth} {
		out, ok := next(u)
		if !ok || !strings.Contains(out, note) || !strings.Contains(out, "ticketcomments.inserted") {
			t.Errorf("%s did not receive the note's insert: %q", u, out)
		}
	}
	if out, ok := next(liveUSib); ok {
		t.Errorf("sibling-group member received the note's insert: %s", out)
	}
	ext := insert(`audience: external, body: "new customer reply"`)
	for _, u := range users {
		out, ok := next(u)
		if !ok || !strings.Contains(out, ext) || !strings.Contains(out, "ticketcomments.inserted") {
			t.Errorf("%s did not receive the external insert: %q", u, out)
		}
	}
}

// listenLive runs the production LISTEN relay (eventbus.Listener) into the
// fixture's hub on a connection taken from the pool, and returns once a
// probe NOTIFY has made the round trip, so the relay is listening.
func listenLive(t *testing.T, l *commentLive) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	listener := eventbus.NewListener(l.hub, func(ctx context.Context) (eventbus.NotifyConn, error) {
		c, err := l.h.pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		return c.Hijack(), nil
	}, slog.New(slog.DiscardHandler))
	go func() { defer close(done); listener.Run(ctx) }()
	probe, unsub := l.hub.Subscribe("probe")
	defer unsub()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := eventbus.Notify(ctx, l.h.pool, eventbus.Event{EventType: "probe.ping", ResourceType: "probe"}); err != nil {
			t.Fatalf("probe notify: %v", err)
		}
		select {
		case <-probe:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("LISTEN relay did not start")
}

// TestCommentAudience_BackfilledAtBoot: engine.New converges a legacy
// comment (audience defaulted, no audience group) onto its ticket's group,
// and a second boot changes nothing.
func TestCommentAudience_BackfilledAtBoot(t *testing.T) {
	h := newHarness(t, commentLiveDSL)
	ctx := context.Background()
	const (
		g  = "00000000-0000-0000-0000-0000000000a0"
		tk = "00000000-0000-0000-0000-0000000000c1"
		c  = "00000000-0000-0000-0000-0000000000d1"
	)
	for _, q := range []string{
		`INSERT INTO groups (id, name, path) VALUES ('` + g + `', 'p', 'p')`,
		`INSERT INTO tickets (id, group_id, title) VALUES ('` + tk + `', '` + g + `', 't')`,
		`INSERT INTO ticketcomments (id, group_id, ticket_id, body) VALUES ('` + c + `', '` + g + `', '` + tk + `', 'legacy')`,
	} {
		if _, err := h.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s, err := parser.Parse("test.dsl", []byte(commentLiveDSL))
	if err != nil {
		t.Fatal(err)
	}
	for boot := 1; boot <= 2; boot++ {
		if _, err := New(Config{IR: s, Pool: h.pool, Hub: eventbus.NewHub()}); err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
		var audience, group string
		if err := h.pool.QueryRow(ctx, `SELECT audience, audience_group_id::text FROM ticketcomments WHERE id = $1`, c).Scan(&audience, &group); err != nil {
			t.Fatalf("boot %d read: %v", boot, err)
		}
		if audience != "group" || group != g {
			t.Fatalf("boot %d: audience=%q group=%q, want group/%s", boot, audience, group, g)
		}
	}
}

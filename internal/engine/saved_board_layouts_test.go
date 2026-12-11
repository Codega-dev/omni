package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/migration"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// Board layouts reuse the saved-filter tree, users and group sets: the
// author sits in acme.sales and globex, so sfUSales shares a group with
// them, sfUSupport and sfUGlobex do not, and sfUAcme, sfURoot and the
// curator sit above them.
const (
	blMine  = "00000000-0000-0000-0000-00000000e001"
	blSales = "00000000-0000-0000-0000-00000000e002"

	blScope = "pages.Board/Board1"
)

// blFixture is the shipped schema over a stub source holding one layout
// of the author's and one of the acme.sales member's, with the hooks
// registered as engine.New does.
type blFixture struct {
	*sfFixture
}

func newBLFixture(t *testing.T) *blFixture {
	t.Helper()
	s := sfSchema(t)
	src := &stubSource{rows: map[string][]map[string]any{
		"Groups": {
			{"id": sfRoot, "name": "root", "path": "root"},
			{"id": sfAcme, "name": "acme", "path": "root.acme"},
			{"id": sfSales, "name": "sales", "path": "root.acme.sales"},
			{"id": sfSupport, "name": "support", "path": "root.acme.support"},
			{"id": sfGlobex, "name": "globex", "path": "root.globex"},
		},
		"SavedBoardLayouts": {
			{"id": blMine, "owner_user_id": sfUAuthor, "scope_key": blScope, "layout": "lanes-author"},
			{"id": blSales, "owner_user_id": sfUSales, "scope_key": blScope, "layout": "lanes-sales"},
		},
	}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		return sfSets[u.ID], nil
	}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterSavedFilterHooks(s, hooks, src, resolver, sfPerms())
	RegisterPersonalHooks(s, hooks, src)
	hub := eventbus.NewHub()
	gs, err := BuildGraphQLSchemaWithGroups(s, src, hubAdapter{hub: hub}, hooks, resolver, nil, nil)
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return &blFixture{&sfFixture{schema: gs, hub: hub, src: src}}
}

// The others: a member of the author's own group, members of other
// groups, members of groups above (the curator among them), and a
// person in no group. None of them may see the author's layout.
var blOthers = []string{sfUSales, sfUSupport, sfUGlobex, sfUAcme, sfURoot, sfUCurator, sfUNone}

func TestSavedBoardLayouts_OnlyTheOwnerSees(t *testing.T) {
	f := newBLFixture(t)
	for _, user := range append([]string{sfUAuthor}, blOthers...) {
		want := user == sfUAuthor
		lists := map[string]string{
			"list": f.do(user, `{ savedBoardLayouts { id layout } }`),
			// The contract's list.
			"scoped list": f.do(user, `{ savedBoardLayouts(filter: {scopeKey: {_eq: "`+blScope+`"}}) { id layout } }`),
			// A filter naming the author's id changes nothing.
			"owner filter": f.do(user, `{ savedBoardLayouts(filter: {ownerUserId: {_eq: "`+sfUAuthor+`"}}) { id layout } }`),
			"byID":         f.do(user, `{ savedBoardLayoutsByID(id: "`+blMine+`") { id layout } }`),
		}
		for name, out := range lists {
			if got := strings.Contains(out, blMine); got != want {
				t.Errorf("%s as %s: sees the author's layout = %v, want %v\n%s", name, user, got, want, out)
			}
		}
		if !want && !strings.Contains(lists["byID"], "savedboardlayouts: not found") {
			t.Errorf("byID as %s: want not found, got %s", user, lists["byID"])
		}
		// A list returns the caller's rows and nothing else.
		if user != sfUSales && strings.Contains(lists["list"], blSales) {
			t.Errorf("as %s the acme.sales member's layout was listed: %s", user, lists["list"])
		}
	}
	if out := f.do(sfUSales, `{ savedBoardLayouts { id } }`); !strings.Contains(out, blSales) {
		t.Errorf("the acme.sales member does not see their own layout: %s", out)
	}
	if b, _ := json.Marshal(f.run(context.Background(), `{ savedBoardLayouts { id } }`)); strings.Contains(string(b), "0000") {
		t.Errorf("a caller with no identity listed layouts: %s", b)
	}
	b, _ := json.Marshal(f.run(context.Background(), `{ savedBoardLayoutsAggregate { aggregate { count } } }`))
	if !strings.Contains(string(b), `"count":0`) {
		t.Errorf("a caller with no identity counted layouts: %s", b)
	}
}

func TestSavedBoardLayouts_Create(t *testing.T) {
	f := newBLFixture(t)
	create := func(ctx context.Context, input string) string {
		return sfErr(f.run(ctx, `mutation { createSavedBoardLayouts(input: {`+input+`}) { id } }`))
	}
	base := `scopeKey: "pages.Board/Board2", layout: "lanes"`

	if e := create(sfCtx(sfUAuthor), base); e != "" {
		t.Fatalf("author create: %s", e)
	}
	rows := f.src.rows["SavedBoardLayouts"]
	if got := rows[len(rows)-1]["owner_user_id"]; got != sfUAuthor {
		t.Errorf("owner_user_id = %v, want the caller from the token", got)
	}
	// An owner in the input other than the caller is refused, as for
	// saved filters; naming oneself is the same as naming nobody.
	if e := create(sfCtx(sfUAuthor), base+`, ownerUserId: "`+sfUSales+`"`); !strings.Contains(e, "owner_user_id belongs to another user") {
		t.Errorf("a create naming another owner: %q", e)
	}
	if e := create(sfCtx(sfUAuthor), `scopeKey: "pages.Board/Board3", layout: "l", ownerUserId: "`+sfUAuthor+`"`); e != "" {
		t.Errorf("a create naming the caller as owner was refused: %s", e)
	}
	// No user identity is refused.
	if e := create(context.Background(), base); e == "" {
		t.Error("a caller with no identity created a layout")
	}
	if e := create(auth.WithUser(context.Background(), auth.User{Kind: "human"}), base); e == "" {
		t.Error("a caller with an empty user id created a layout")
	}
	// A layout has no group to share into.
	if e := create(sfCtx(sfUAuthor), base+`, sharedGroupId: "`+sfSales+`"`); e == "" {
		t.Error("createSavedBoardLayouts accepted a sharedGroupId")
	}
}

func TestSavedBoardLayouts_UpdateAndDelete(t *testing.T) {
	update := func(f *blFixture, user, id, input string) string {
		return f.mutate(user, `mutation { updateSavedBoardLayouts(id: "`+id+`", input: {`+input+`}) { id } }`)
	}
	del := func(f *blFixture, user, id string) string {
		return f.mutate(user, `mutation { deleteSavedBoardLayouts(id: "`+id+`") }`)
	}
	notFound := "savedboardlayouts: not found"

	t.Run("the owner changes the layout and deletes it", func(t *testing.T) {
		f := newBLFixture(t)
		if e := update(f, sfUAuthor, blMine, `layout: "lanes-2"`); e != "" {
			t.Fatalf("owner update: %s", e)
		}
		if got := f.row("SavedBoardLayouts", blMine)["layout"]; got != "lanes-2" {
			t.Errorf("layout = %v after update", got)
		}
		if e := del(f, sfUAuthor, blMine); e != "" {
			t.Fatalf("owner delete: %s", e)
		}
		if f.row("SavedBoardLayouts", blMine) != nil {
			t.Error("owner delete did not land")
		}
	})

	t.Run("nobody else, same group or another, updates or deletes it", func(t *testing.T) {
		f := newBLFixture(t)
		for _, user := range blOthers {
			if e := update(f, user, blMine, `layout: "x"`); e != notFound {
				t.Errorf("update as %s: %q, want not found", user, e)
			}
			if e := del(f, user, blMine); e != notFound {
				t.Errorf("delete as %s: %q, want not found", user, e)
			}
		}
		if e := sfErr(f.run(context.Background(), `mutation { updateSavedBoardLayouts(id: "`+blMine+`", input: {layout: "x"}) { id } }`)); e != notFound {
			t.Errorf("update with no identity: %q, want not found", e)
		}
		if e := sfErr(f.run(context.Background(), `mutation { deleteSavedBoardLayouts(id: "`+blMine+`") }`)); e != notFound {
			t.Errorf("delete with no identity: %q, want not found", e)
		}
		if got := f.row("SavedBoardLayouts", blMine)["layout"]; got != "lanes-author" {
			t.Errorf("the author's layout changed: %v", got)
		}
	})

	t.Run("the owner never changes", func(t *testing.T) {
		f := newBLFixture(t)
		if e := update(f, sfUAuthor, blMine, `ownerUserId: "`+sfUSales+`"`); !strings.Contains(e, "savedboardlayouts: a private layout's owner never changes") {
			t.Errorf("owner hand-on: %q", e)
		}
		if e := update(f, sfUAuthor, blMine, `ownerUserId: "`+sfUAuthor+`", layout: "same owner"`); e != "" {
			t.Errorf("resending the stored owner: %s", e)
		}
		if got := f.row("SavedBoardLayouts", blMine)["owner_user_id"]; got != sfUAuthor {
			t.Errorf("owner_user_id = %v", got)
		}
	})
}

func TestSavedBoardLayouts_SubscriptionReachesOnlyOwner(t *testing.T) {
	f := newBLFixture(t)
	users := []string{sfUAuthor, sfUSales, sfUAcme}
	subs := map[string]<-chan *graphql.Result{}
	for _, u := range users {
		ctx, cancel := context.WithCancel(sfCtx(u))
		defer cancel()
		subs[u] = graphql.Subscribe(graphql.Params{Schema: f.schema, Context: ctx,
			RequestString: `subscription { savedBoardLayoutsEvents { eventType resourceID } }`})
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.hub.SubscriberCount() < len(users) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.hub.SubscriberCount() < len(users) {
		t.Fatalf("subscriptions did not register: %d", f.hub.SubscriberCount())
	}
	now := time.Now().UTC()
	fences := 0
	for _, event := range []eventbus.Event{
		{EventType: "savedboardlayouts.updated", ResourceType: "savedboardlayouts", ResourceID: blMine, OccurredAt: now},
		// A delete is placed by the owner the event carries.
		{EventType: "savedboardlayouts.deleted", ResourceType: "savedboardlayouts", ResourceID: "00000000-0000-0000-0000-00000000e0ff", OwnerID: sfUAuthor, OccurredAt: now},
	} {
		f.hub.Publish(event)
		if ev := nextEvent(t, subs[sfUAuthor], "savedBoardLayoutsEvents"); ev["resourceID"] != event.ResourceID {
			t.Fatalf("the owner got resourceID %v, want %s %s", ev["resourceID"], event.EventType, event.ResourceID)
		}
		// Silence is proved by a fence, not a timer: a delete owned by u
		// is visible to u alone, and delivery to one subscriber is in
		// order, so u's next delivery being its fence means the event
		// above was filtered for u.
		for _, u := range users[1:] {
			fences++
			fence := eventbus.Event{EventType: "savedboardlayouts.deleted", ResourceType: "savedboardlayouts",
				ResourceID: fmt.Sprintf("00000000-0000-0000-0000-%012d", fences), OwnerID: u, OccurredAt: now}
			f.hub.Publish(fence)
			if ev := nextEvent(t, subs[u], "savedBoardLayoutsEvents"); ev["resourceID"] != fence.ResourceID {
				t.Fatalf("%s received %s (resourceID %v) before its fence", u, event.EventType, ev["resourceID"])
			}
		}
	}
}

func TestSavedBoardLayouts_EventPlacement(t *testing.T) {
	td := sfSchema(t).Tables["SavedBoardLayouts"]
	owner, group, ok := savedFilterEventPlacement(td, map[string]any{"owner_user_id": sfUAuthor})
	if !ok || owner != sfUAuthor || group != "" {
		t.Errorf("placement = %q %q %v, want the owner and no group", owner, group, ok)
	}
}

// TestSavedBoardLayouts_DatabaseRefuses: the one-per-person-per-board
// and length rules are Postgres constraints, so the shipped schema's
// desired DDL carries the unique index on (owner_user_id, scope_key) and
// the 16384-character check. saved_board_layouts_integration_test.go
// proves the refusals on a live database.
func TestSavedBoardLayouts_DatabaseRefuses(t *testing.T) {
	tbl := migration.BuildDesired(sfSchema(t)).FindTable("savedboardlayouts")
	if tbl == nil {
		t.Fatal("no savedboardlayouts table in the desired schema")
	}
	unique := false
	for _, ix := range tbl.Indexes {
		if ix.Unique && len(ix.Columns) == 2 && ix.Columns[0].Name == "owner_user_id" && ix.Columns[1].Name == "scope_key" {
			unique = true
		}
	}
	if !unique {
		t.Errorf("no unique index on (owner_user_id, scope_key): %+v", tbl.Indexes)
	}
	check := false
	for _, c := range tbl.Checks {
		if strings.Contains(c.Expr, "length(layout)") && strings.Contains(c.Expr, "16384") {
			check = true
		}
	}
	if !check {
		t.Errorf("no length check on layout: %+v", tbl.Checks)
	}
}

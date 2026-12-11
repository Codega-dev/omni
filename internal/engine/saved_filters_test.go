package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// The saved-filter tree: root above acme and globex, acme above its two
// teams. Paths are what a curator grant is resolved against.
const (
	sfRoot    = "00000000-0000-0000-0000-00000000a000"
	sfAcme    = "00000000-0000-0000-0000-00000000a100"
	sfSales   = "00000000-0000-0000-0000-00000000a110"
	sfSupport = "00000000-0000-0000-0000-00000000a120"
	sfGlobex  = "00000000-0000-0000-0000-00000000a200"
)

// One user per standing. sfAuthor sits in acme.sales and globex; the
// curator sits in acme and holds write on sharedfilters there.
const (
	sfURoot    = "00000000-0000-0000-0000-00000000b001"
	sfUAcme    = "00000000-0000-0000-0000-00000000b002"
	sfUSales   = "00000000-0000-0000-0000-00000000b003"
	sfUSupport = "00000000-0000-0000-0000-00000000b004"
	sfUGlobex  = "00000000-0000-0000-0000-00000000b005"
	sfUAuthor  = "00000000-0000-0000-0000-00000000b006"
	sfUCurator = "00000000-0000-0000-0000-00000000b007"
	sfUNone    = "00000000-0000-0000-0000-00000000b008"
)

// The filters: a private one, one shared at acme, one shared at the
// acme.sales leaf, one in another scope shared at acme, and a private
// one the curator owns.
const (
	sfPrivate    = "00000000-0000-0000-0000-00000000c001"
	sfAtAcme     = "00000000-0000-0000-0000-00000000c002"
	sfAtSales    = "00000000-0000-0000-0000-00000000c003"
	sfOtherScope = "00000000-0000-0000-0000-00000000c004"
	sfCurPrivate = "00000000-0000-0000-0000-00000000c005"

	sfDefAuthor = "00000000-0000-0000-0000-00000000d001"
	sfDefAcme   = "00000000-0000-0000-0000-00000000d002"

	sfScope = "pages.Tickets/Tree1"
)

// sfSets is each user's resolved GroupSet, as groupResolver would
// return it for the tree above.
var sfSets = map[string]GroupSet{
	sfURoot:    {Direct: []string{sfRoot}, Visible: []string{sfRoot, sfAcme, sfSales, sfSupport, sfGlobex}, Ancestors: []string{}},
	sfUAcme:    {Direct: []string{sfAcme}, Visible: []string{sfAcme, sfSales, sfSupport}, Ancestors: []string{sfRoot}},
	sfUSales:   {Direct: []string{sfSales}, Visible: []string{sfSales}, Ancestors: []string{sfAcme, sfRoot}},
	sfUSupport: {Direct: []string{sfSupport}, Visible: []string{sfSupport}, Ancestors: []string{sfAcme, sfRoot}},
	sfUGlobex:  {Direct: []string{sfGlobex}, Visible: []string{sfGlobex}, Ancestors: []string{sfRoot}},
	sfUAuthor:  {Direct: []string{sfSales, sfGlobex}, Visible: []string{sfSales, sfGlobex}, Ancestors: []string{sfAcme, sfRoot}},
	sfUCurator: {Direct: []string{sfAcme}, Visible: []string{sfAcme, sfSales, sfSupport}, Ancestors: []string{sfRoot}},
	sfUNone:    {Direct: []string{}, Visible: []string{}, Ancestors: []string{}},
}

var sfSchema = func() func(t *testing.T) ir.Schema {
	var s ir.Schema
	var err error
	parsed := false
	return func(t *testing.T) ir.Schema {
		t.Helper()
		if !parsed {
			s, err = parser.ParseDir("../../schema")
			parsed = true
		}
		if err != nil {
			t.Fatalf("ParseDir: %v", err)
		}
		return s
	}
}()

// sfFixture is the shipped schema over a stub source holding the tree,
// the users, the filters and two default pointers, with the saved-filter
// hooks, the owner stamp and @personal registered as engine.New does,
// and the two root fields mounted.
type sfFixture struct {
	schema graphql.Schema
	hub    *eventbus.Hub
	src    *stubSource
	hooks  *Hooks
}

// sfPerms is the curator grant: write on sharedfilters held by the
// curator in acme reaches acme and everything beneath it.
func sfPerms() *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if q.UserID == sfUCurator && q.ResourceType == SharedFiltersResource && q.Action == permissions.ActionWrite &&
			(q.TargetPath == "root.acme" || strings.HasPrefix(q.TargetPath, "root.acme.")) {
			return []permissions.Rule{{Effect: permissions.EffectAllow, Depth: 2}}, nil
		}
		return nil, nil
	})
}

// sfPublishingSource is the fixture's stub source with an EventPublisher
// hook that forwards mutation events to the real Hub, mirroring the
// production NOTIFY→LISTEN→hub hop so real mutations reach live
// subscriptions.
type sfPublishingSource struct {
	*stubSource
	hub *eventbus.Hub
}

func (s *sfPublishingSource) Publish(ctx context.Context, e eventbus.Event) error {
	s.hub.Publish(e)
	return nil
}

func newSFFixture(t *testing.T) *sfFixture {
	t.Helper()
	s := sfSchema(t)
	filter := func(id, owner string, shared any, scope, name string) map[string]any {
		return map[string]any{"id": id, "owner_user_id": owner, "shared_group_id": shared, "scope_key": scope, "name": name, "query": "q-" + name}
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Groups": {
			{"id": sfRoot, "name": "root", "path": "root"},
			{"id": sfAcme, "name": "acme", "path": "root.acme"},
			{"id": sfSales, "name": "sales", "path": "root.acme.sales"},
			{"id": sfSupport, "name": "support", "path": "root.acme.support"},
			{"id": sfGlobex, "name": "globex", "path": "root.globex"},
		},
		"Users": {
			{"id": sfUAuthor, "name": "Ada Author", "kind": "human"},
			{"id": sfUNone, "kind": "human"},
		},
		"SavedTreeFilters": {
			filter(sfPrivate, sfUAuthor, nil, sfScope, "mine"),
			filter(sfAtAcme, sfUAcme, sfAcme, sfScope, "acme open"),
			filter(sfAtSales, sfUAuthor, sfSales, sfScope, "sales open"),
			filter(sfOtherScope, sfUAcme, sfAcme, "pages.Other/Tree1", "elsewhere"),
			filter(sfCurPrivate, sfUCurator, nil, sfScope, "curator's own"),
		},
		"SavedTreeFilterDefaults": {
			{"id": sfDefAuthor, "user_id": sfUAuthor, "scope_key": sfScope, "filter_id": sfAtSales},
			{"id": sfDefAcme, "user_id": sfUAcme, "scope_key": sfScope, "filter_id": sfAtAcme},
		},
	}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		return sfSets[u.ID], nil
	}
	perms := sfPerms()
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterSavedFilterHooks(s, hooks, src, resolver, perms)
	RegisterPersonalHooks(s, hooks, src)
	hub := eventbus.NewHub()
	extra := graphql.Fields{
		"viewer":                ViewerField(src, s.Tables["Users"]),
		"savedTreeFilterAccess": SavedTreeFilterAccessField(src, s.Tables["Groups"], resolver, perms),
	}
	psrc := &sfPublishingSource{stubSource: src, hub: hub}
	gs, err := BuildGraphQLSchemaWithGroups(s, psrc, hubAdapter{hub: hub}, hooks, resolver, nil, extra)
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return &sfFixture{schema: gs, hub: hub, src: src, hooks: hooks}
}

func sfCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func (f *sfFixture) run(ctx context.Context, q string) *graphql.Result {
	return graphql.Do(graphql.Params{Schema: f.schema, RequestString: q, Context: ctx})
}

func (f *sfFixture) do(user, q string) string {
	b, _ := json.Marshal(f.run(sfCtx(user), q))
	return string(b)
}

// mutate runs q as user and returns its first error message ("" when
// the mutation succeeded).
func (f *sfFixture) mutate(user, q string) string {
	return sfErr(f.run(sfCtx(user), q))
}

func sfErr(res *graphql.Result) string {
	if len(res.Errors) == 0 {
		return ""
	}
	return res.Errors[0].Message
}

// row returns the stored row of table with id, nil when absent.
func (f *sfFixture) row(table, id string) map[string]any {
	for _, r := range f.src.rows[table] {
		if fmt.Sprint(r["id"]) == id {
			return r
		}
	}
	return nil
}

// sfSeers is who sees each filter: its author, and for a shared one the
// members of the group, of a group beneath it, and of a group above it.
var sfSeers = map[string]map[string]bool{
	sfPrivate: {sfUAuthor: true},
	// shared at acme: acme's members, both teams' members (from below),
	// root's member (from above); never globex.
	sfAtAcme: {sfUAcme: true, sfUSales: true, sfUSupport: true, sfURoot: true, sfUAuthor: true, sfUCurator: true},
	// shared at the acme.sales leaf: the leaf, acme and root; never the
	// sibling acme.support.
	sfAtSales: {sfUSales: true, sfUAcme: true, sfURoot: true, sfUAuthor: true, sfUCurator: true},
}

var sfAllUsers = []string{sfURoot, sfUAcme, sfUSales, sfUSupport, sfUGlobex, sfUAuthor, sfUCurator, sfUNone}

func TestSavedFilters_VisibilityMatrix(t *testing.T) {
	f := newSFFixture(t)
	for _, user := range sfAllUsers {
		list := f.do(user, `{ savedTreeFilters { id } }`)
		// The contract's list: the caller's own filter argument and order
		// are kept, the visibility rule is ANDed onto them.
		scoped := f.do(user, `{ savedTreeFilters(filter: {scopeKey: {_eq: "`+sfScope+`"}}, orderBy: [{field: NAME, direction: ASC}]) { id name query ownerUserId sharedGroupId } }`)
		if strings.Contains(scoped, sfOtherScope) {
			t.Errorf("as %s the scope filter was dropped: %s", user, scoped)
		}
		for filterID, seers := range sfSeers {
			want := seers[user]
			byID := f.do(user, `{ savedTreeFiltersByID(id: "`+filterID+`") { id name } }`)
			for name, out := range map[string]string{"list": list, "scoped list": scoped, "byID": byID} {
				if got := strings.Contains(out, filterID); got != want {
					t.Errorf("%s as %s: sees %s = %v, want %v\n%s", name, user, filterID, got, want, out)
				}
			}
			if !want && !strings.Contains(byID, "savedtreefilters: not found") {
				t.Errorf("byID of hidden %s as %s: want not found, got %s", filterID, user, byID)
			}
		}
	}
}

func TestSavedFilters_AggregateAndNoIdentity(t *testing.T) {
	f := newSFFixture(t)
	count := func(ctx context.Context) string {
		b, _ := json.Marshal(f.run(ctx, `{ savedTreeFiltersAggregate { aggregate { count } } }`))
		return string(b)
	}
	// The globex member sees no filter in the fixture; the author sees
	// their two plus the two shared at acme, above their groups.
	if got := count(sfCtx(sfUGlobex)); !strings.Contains(got, `"count":0`) {
		t.Errorf("globex aggregate: %s", got)
	}
	if got := count(sfCtx(sfUAuthor)); !strings.Contains(got, `"count":4`) {
		t.Errorf("author aggregate: %s", got)
	}
	// No user identity, no rows.
	res := f.run(context.Background(), `{ savedTreeFilters { id } }`)
	if b, _ := json.Marshal(res.Data); strings.Contains(string(b), "0000") {
		t.Errorf("unauthenticated caller listed filters: %s", b)
	}
	if got := count(context.Background()); !strings.Contains(got, `"count":0`) {
		t.Errorf("unauthenticated aggregate: %s", got)
	}
	// A plugin caller is unrestricted, as for @personal.
	plugin := auth.WithUser(context.Background(), auth.User{ID: sfUNone, Kind: "plugin"})
	if b, _ := json.Marshal(f.run(plugin, `{ savedTreeFiltersByID(id: "`+sfPrivate+`") { id } }`)); !strings.Contains(string(b), sfPrivate) {
		t.Errorf("plugin caller cannot read a private filter: %s", b)
	}
}

func TestSavedFilters_Create(t *testing.T) {
	f := newSFFixture(t)
	create := func(user, input string) string {
		return f.mutate(user, `mutation { createSavedTreeFilters(input: {`+input+`}) { id ownerUserId sharedGroupId } }`)
	}
	base := `scopeKey: "` + sfScope + `", query: "eJz"`

	if e := create(sfUAuthor, base+`, name: "fresh"`); e != "" {
		t.Fatalf("author create: %s", e)
	}
	created := f.src.rows["SavedTreeFilters"][len(f.src.rows["SavedTreeFilters"])-1]
	if created["owner_user_id"] != sfUAuthor {
		t.Errorf("owner_user_id = %v, want the caller", created["owner_user_id"])
	}
	if created["shared_group_id"] != nil {
		t.Errorf("a create without sharedGroupId is shared with %v", created["shared_group_id"])
	}

	if e := create(sfUAuthor, base+`, name: "forged", ownerUserId: "`+sfUAcme+`"`); e == "" {
		t.Error("a create naming another owner was allowed")
	}
	if e := create(sfUAuthor, base+`, name: "self", ownerUserId: "`+sfUAuthor+`"`); e != "" {
		t.Errorf("a create naming the caller as owner was refused: %s", e)
	}

	// Sharing into a group in Visible is open.
	if e := create(sfUAuthor, base+`, name: "for sales", sharedGroupId: "`+sfSales+`"`); e != "" {
		t.Errorf("author share into own group: %s", e)
	}
	if e := create(sfUAcme, base+`, name: "for the team", sharedGroupId: "`+sfSales+`"`); e != "" {
		t.Errorf("acme member share into a team beneath acme: %s", e)
	}
	// A group above the caller's own is not in Visible, and the refusal
	// reads the same as for a group that does not exist.
	above := create(sfUSales, base+`, name: "up", sharedGroupId: "`+sfAcme+`"`)
	if above == "" {
		t.Fatal("acme.sales member shared at acme")
	}
	foreign := create(sfUSales, base+`, name: "over", sharedGroupId: "`+sfGlobex+`"`)
	missing := create(sfUSales, base+`, name: "nowhere", sharedGroupId: "00000000-0000-0000-0000-00000000ffff"`)
	if foreign != above || missing != above {
		t.Errorf("share refusals differ, revealing existence: %q / %q / %q", above, foreign, missing)
	}

	// No user identity cannot create.
	if e := sfErr(f.run(context.Background(), `mutation { createSavedTreeFilters(input: {`+base+`, name: "anon"}) { id } }`)); e == "" {
		t.Error("an unauthenticated caller created a filter")
	}
}

func TestSavedFilters_UpdateAndDelete(t *testing.T) {
	update := func(f *sfFixture, user, id, input string) string {
		return f.mutate(user, `mutation { updateSavedTreeFilters(id: "`+id+`", input: {`+input+`}) { id } }`)
	}
	del := func(f *sfFixture, user, id string) string {
		return f.mutate(user, `mutation { deleteSavedTreeFilters(id: "`+id+`") }`)
	}
	notFound := "savedtreefilters: not found"

	t.Run("the author changes and deletes a private filter", func(t *testing.T) {
		f := newSFFixture(t)
		if e := update(f, sfUAuthor, sfPrivate, `name: "renamed"`); e != "" {
			t.Fatalf("author update: %s", e)
		}
		if f.row("SavedTreeFilters", sfPrivate)["name"] != "renamed" {
			t.Error("author update did not land")
		}
		if e := del(f, sfUAuthor, sfPrivate); e != "" {
			t.Fatalf("author delete: %s", e)
		}
	})

	t.Run("nobody else touches a private filter, curators included", func(t *testing.T) {
		f := newSFFixture(t)
		for _, user := range []string{sfUAcme, sfUSales, sfURoot, sfUCurator, sfUNone} {
			if e := update(f, user, sfPrivate, `name: "x"`); e != notFound {
				t.Errorf("update as %s: %q, want not found", user, e)
			}
			if e := del(f, user, sfPrivate); e != notFound {
				t.Errorf("delete as %s: %q, want not found", user, e)
			}
		}
		if f.row("SavedTreeFilters", sfPrivate)["name"] != "mine" {
			t.Error("a private filter changed")
		}
	})

	t.Run("a shared filter: author and curator yes, another member no", func(t *testing.T) {
		f := newSFFixture(t)
		if e := update(f, sfUAuthor, sfAtSales, `query: "q2"`); e != "" {
			t.Errorf("author update of shared: %s", e)
		}
		if e := update(f, sfUCurator, sfAtSales, `name: "curated"`); e != "" {
			t.Errorf("curator update of shared: %s", e)
		}
		// Another member of the group sees it but may not change it, and
		// is told why.
		e := update(f, sfUSales, sfAtSales, `name: "mine now"`)
		if !strings.Contains(e, "only the author or a curator of root.acme.sales may change a shared filter") {
			t.Errorf("member update of shared: %q", e)
		}
		if e := del(f, sfUSales, sfAtSales); !strings.Contains(e, "only the author or a curator") {
			t.Errorf("member delete of shared: %q", e)
		}
		// A caller who cannot see it gets not found.
		if e := update(f, sfUSupport, sfAtSales, `name: "x"`); e != notFound {
			t.Errorf("sibling update: %q, want not found", e)
		}
		if e := del(f, sfUGlobex, sfAtSales); e != notFound {
			t.Errorf("other tenant delete: %q, want not found", e)
		}
		if e := del(f, sfUCurator, sfAtSales); e != "" {
			t.Errorf("curator delete of shared: %s", e)
		}
		if f.row("SavedTreeFilters", sfAtSales) != nil {
			t.Error("curator delete did not land")
		}
	})

	t.Run("a curator may unshare but not move", func(t *testing.T) {
		f := newSFFixture(t)
		if e := update(f, sfUCurator, sfAtSales, `sharedGroupId: "`+sfSupport+`"`); !strings.Contains(e, "may only unshare") {
			t.Errorf("curator move: %q", e)
		}
		if e := update(f, sfUCurator, sfAtSales, `sharedGroupId: "`+sfSales+`"`); e != "" {
			t.Errorf("curator resend of the stored group: %s", e)
		}
		if e := update(f, sfUCurator, sfAtSales, `sharedGroupId: "`+SavedFilterNoGroup+`"`); e != "" {
			t.Fatalf("curator unshare: %s", e)
		}
		r := f.row("SavedTreeFilters", sfAtSales)
		if r["shared_group_id"] != nil || r["owner_user_id"] != sfUAuthor {
			t.Errorf("after unshare: %v, want private to its author", r)
		}
		// Now private: the curator no longer sees it, the author does.
		if out := f.do(sfUCurator, `{ savedTreeFiltersByID(id: "`+sfAtSales+`") { id } }`); !strings.Contains(out, notFound) {
			t.Errorf("curator still reads the unshared filter: %s", out)
		}
		if out := f.do(sfUAuthor, `{ savedTreeFiltersByID(id: "`+sfAtSales+`") { id } }`); !strings.Contains(out, sfAtSales) {
			t.Errorf("author lost the unshared filter: %s", out)
		}
	})

	t.Run("the author shares, moves within Visible, and unshares", func(t *testing.T) {
		f := newSFFixture(t)
		if e := update(f, sfUAuthor, sfPrivate, `sharedGroupId: "`+sfSales+`"`); e != "" {
			t.Fatalf("author share: %s", e)
		}
		if e := update(f, sfUAuthor, sfPrivate, `sharedGroupId: "`+sfGlobex+`"`); e != "" {
			t.Fatalf("author move within Visible: %s", e)
		}
		if f.row("SavedTreeFilters", sfPrivate)["shared_group_id"] != sfGlobex {
			t.Error("move did not land")
		}
		// acme is above the author's groups, not in Visible.
		if e := update(f, sfUAuthor, sfPrivate, `sharedGroupId: "`+sfAcme+`"`); !strings.Contains(e, "shared only into a group you belong to") {
			t.Errorf("author move outside Visible: %q", e)
		}
		if e := update(f, sfUAuthor, sfPrivate, `sharedGroupId: "`+SavedFilterNoGroup+`"`); e != "" {
			t.Fatalf("author unshare: %s", e)
		}
		if f.row("SavedTreeFilters", sfPrivate)["shared_group_id"] != nil {
			t.Error("unshare did not land")
		}
	})

	t.Run("only a curator changes the owner, and only on a shared row", func(t *testing.T) {
		f := newSFFixture(t)
		if e := update(f, sfUAuthor, sfAtSales, `ownerUserId: "`+sfUSales+`"`); !strings.Contains(e, "only a curator of root.acme.sales may hand a shared filter to a new owner") {
			t.Errorf("author hand-on: %q", e)
		}
		if e := update(f, sfUAuthor, sfPrivate, `ownerUserId: "`+sfUSales+`"`); !strings.Contains(e, "owner never changes") {
			t.Errorf("author hand-on of private: %q", e)
		}
		if e := update(f, sfUCurator, sfCurPrivate, `ownerUserId: "`+sfUSales+`"`); !strings.Contains(e, "owner never changes") {
			t.Errorf("curator hand-on of own private filter: %q", e)
		}
		// Unsharing and changing the owner in one update would let a curator
		// take an author's filter private to someone else.
		if e := update(f, sfUCurator, sfAtSales, `ownerUserId: "`+sfUCurator+`", sharedGroupId: "`+SavedFilterNoGroup+`"`); !strings.Contains(e, "owner never changes") {
			t.Errorf("curator unshare-and-take: %q", e)
		}
		if f.row("SavedTreeFilters", sfAtSales)["owner_user_id"] != sfUAuthor {
			t.Fatal("unshare-and-take changed the owner")
		}
		if e := update(f, sfUCurator, sfAtSales, `ownerUserId: "`+sfUSales+`"`); e != "" {
			t.Fatalf("curator hand-on: %s", e)
		}
		if f.row("SavedTreeFilters", sfAtSales)["owner_user_id"] != sfUSales {
			t.Error("hand-on did not land")
		}
	})

	t.Run("resending unchanged values is not a change", func(t *testing.T) {
		f := newSFFixture(t)
		all := func(name, query, owner, shared string) string {
			return `name: "` + name + `", query: "` + query + `", scopeKey: "` + sfScope + `", ownerUserId: "` + owner + `", sharedGroupId: ` + shared
		}
		if e := update(f, sfUAuthor, sfAtSales, all("sales open", "q-sales open", sfUAuthor, `"`+sfSales+`"`)); e != "" {
			t.Errorf("author resend on shared: %s", e)
		}
		if e := update(f, sfUAuthor, sfPrivate, all("mine", "q-mine", sfUAuthor, `"`+SavedFilterNoGroup+`"`)); e != "" {
			t.Errorf("author resend on private: %s", e)
		}
		// Upper-case ids are the same ids.
		if e := update(f, sfUAuthor, sfAtSales, `ownerUserId: "`+strings.ToUpper(sfUAuthor)+`"`); e != "" {
			t.Errorf("author resend of owner in upper case: %s", e)
		}
	})

	t.Run("no identity changes nothing; a plugin is unrestricted", func(t *testing.T) {
		f := newSFFixture(t)
		if e := sfErr(f.run(context.Background(), `mutation { deleteSavedTreeFilters(id: "`+sfAtSales+`") }`)); e == "" {
			t.Error("an unauthenticated caller deleted a filter")
		}
		plugin := auth.WithUser(context.Background(), auth.User{ID: sfUNone, Kind: "plugin"})
		if e := sfErr(f.run(plugin, `mutation { updateSavedTreeFilters(id: "`+sfPrivate+`", input: {name: "by plugin"}) { id } }`)); e != "" {
			t.Errorf("plugin update: %s", e)
		}
	})
}

func sfRewriteRow(f *sfFixture, id string, mutate func(map[string]any)) {
	for _, r := range f.src.rows["SavedTreeFilters"] {
		if r["id"] == id {
			mutate(r)
			return
		}
	}
}

func sfLogHasUpdateMatching(f *sfFixture) bool {
	for _, entry := range f.src.log {
		if entry == "update-matching SavedTreeFilters" {
			return true
		}
	}
	return false
}

func TestSavedFilters_UpdateLosesRaceToUnshare(t *testing.T) {
	f := newSFFixture(t)
	f.hooks.BeforeUpdate("SavedTreeFilters", func(ctx context.Context, td ir.TableDef, id any, input map[string]any) error {
		sfRewriteRow(f, sfAtSales, func(r map[string]any) { r["shared_group_id"] = nil })
		return nil
	})
	errMsg := f.mutate(sfUCurator, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {name: "curated"}) { id } }`)
	if errMsg != "savedtreefilters: not found" {
		t.Fatalf("error = %q, want exactly savedtreefilters: not found", errMsg)
	}
	if got := f.row("SavedTreeFilters", sfAtSales)["name"]; got != "sales open" {
		t.Errorf("stored name = %v, want sales open (nothing written)", got)
	}
	if sfLogHasUpdateMatching(f) {
		t.Errorf("stub log has update-matching SavedTreeFilters, want no guarded write: %v", f.src.log)
	}
}

func TestSavedFilters_UpdateLosesRaceToMove(t *testing.T) {
	f := newSFFixture(t)
	f.hooks.BeforeUpdate("SavedTreeFilters", func(ctx context.Context, td ir.TableDef, id any, input map[string]any) error {
		sfRewriteRow(f, sfAtSales, func(r map[string]any) { r["shared_group_id"] = sfGlobex })
		return nil
	})
	errMsg := f.mutate(sfUCurator, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {name: "curated"}) { id } }`)
	if errMsg != "savedtreefilters: not found" {
		t.Fatalf("error = %q, want exactly savedtreefilters: not found", errMsg)
	}
	if got := f.row("SavedTreeFilters", sfAtSales)["name"]; got != "sales open" {
		t.Errorf("stored name = %v, want sales open (nothing written)", got)
	}
	if sfLogHasUpdateMatching(f) {
		t.Errorf("stub log has update-matching SavedTreeFilters, want no guarded write: %v", f.src.log)
	}
}

func TestSavedFilters_UpdateLosesRaceToHandOn(t *testing.T) {
	f := newSFFixture(t)
	f.hooks.BeforeUpdate("SavedTreeFilters", func(ctx context.Context, td ir.TableDef, id any, input map[string]any) error {
		sfRewriteRow(f, sfAtSales, func(r map[string]any) { r["owner_user_id"] = sfUAcme })
		return nil
	})
	errMsg := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {name: "renamed"}) { id } }`)
	want := "savedtreefilters: only the author or a curator of root.acme.sales may change a shared filter"
	if errMsg != want {
		t.Fatalf("error = %q, want exactly %q", errMsg, want)
	}
	if got := f.row("SavedTreeFilters", sfAtSales)["name"]; got != "sales open" {
		t.Errorf("stored name = %v, want sales open (nothing written)", got)
	}
	if sfLogHasUpdateMatching(f) {
		t.Errorf("stub log has update-matching SavedTreeFilters, want no guarded write: %v", f.src.log)
	}
}

func TestSavedFilters_UpdateRetriesWhenStillAllowed(t *testing.T) {
	f := newSFFixture(t)
	f.hooks.BeforeUpdate("SavedTreeFilters", func(ctx context.Context, td ir.TableDef, id any, input map[string]any) error {
		sfRewriteRow(f, sfAtSales, func(r map[string]any) { r["shared_group_id"] = sfAcme })
		return nil
	})
	if errMsg := f.mutate(sfUCurator, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {name: "curated"}) { id } }`); errMsg != "" {
		t.Fatalf("curator update: %s", errMsg)
	}
	row := f.row("SavedTreeFilters", sfAtSales)
	if row["name"] != "curated" {
		t.Errorf("name = %v, want curated", row["name"])
	}
	if savedFilterID(row["shared_group_id"]) != sfAcme {
		t.Errorf("shared_group_id = %v, want %s", row["shared_group_id"], sfAcme)
	}
}

func TestSavedFilters_SubscriptionReachesPriorViewers(t *testing.T) {
	users := []string{sfUAuthor, sfUAcme, sfUSales, sfUSupport, sfUGlobex}
	subscribeAll := func(t *testing.T, f *sfFixture) (map[string]<-chan *graphql.Result, context.CancelFunc) {
		t.Helper()
		subs := map[string]<-chan *graphql.Result{}
		var cancels []context.CancelFunc
		for _, u := range users {
			cctx, ccancel := context.WithCancel(sfCtx(u))
			cancels = append(cancels, ccancel)
			subs[u] = graphql.Subscribe(graphql.Params{Schema: f.schema, Context: cctx,
				RequestString: `subscription { savedTreeFiltersEvents { eventType resourceID groupID } }`})
		}
		cancel := func() {
			for _, c := range cancels {
				c()
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for f.hub.SubscriberCount() < len(users) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if f.hub.SubscriberCount() < len(users) {
			cancel()
			t.Fatalf("subscriptions did not register: %d", f.hub.SubscriberCount())
		}
		return subs, cancel
	}
	receive := func(t *testing.T, ch <-chan *graphql.Result) map[string]any {
		t.Helper()
		select {
		case res := <-ch:
			if len(res.Errors) > 0 {
				t.Fatalf("subscription errors: %v", res.Errors)
			}
			ev, _ := res.Data.(map[string]any)["savedTreeFiltersEvents"].(map[string]any)
			if ev == nil {
				t.Fatalf("no event delivered: data=%+v errs=%v", res.Data, res.Errors)
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for event")
			return nil
		}
	}
	// expectNone proves user u was sent nothing so far by fencing: a delete
	// u owns is visible to u alone, and delivery to one subscriber is in
	// order, so u's next delivery being the fence means nothing came first.
	fenceSeq := 0
	expectNone := func(t *testing.T, f *sfFixture, subs map[string]<-chan *graphql.Result, u string) {
		t.Helper()
		fenceSeq++
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", fenceSeq)
		f.hub.Publish(eventbus.Event{EventType: "savedtreefilters.deleted", ResourceType: "savedtreefilters",
			ResourceID: id, OwnerID: u, OccurredAt: time.Now().UTC()})
		if ev := receive(t, subs[u]); ev["resourceID"] != id {
			t.Fatalf("%s received an unexpected event %v before its fence", u, ev)
		}
	}

	t.Run("unshare reaches prior viewers", func(t *testing.T) {
		f := newSFFixture(t)
		subs, cancel := subscribeAll(t, f)
		defer cancel()
		if errMsg := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {sharedGroupId: "`+SavedFilterNoGroup+`"}) { id } }`); errMsg != "" {
			t.Fatalf("unshare: %s", errMsg)
		}
		for _, u := range []string{sfUAuthor, sfUAcme, sfUSales} {
			ev := receive(t, subs[u])
			if ev["eventType"] != "savedtreefilters.updated" {
				t.Errorf("%s eventType = %v, want savedtreefilters.updated", u, ev["eventType"])
			}
		}
		expectNone(t, f, subs, sfUSupport)
		expectNone(t, f, subs, sfUGlobex)
	})

	t.Run("move reaches prior and new viewers with their own group", func(t *testing.T) {
		f := newSFFixture(t)
		subs, cancel := subscribeAll(t, f)
		defer cancel()
		if errMsg := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {sharedGroupId: "`+sfGlobex+`"}) { id } }`); errMsg != "" {
			t.Fatalf("move: %s", errMsg)
		}
		got := map[string]map[string]any{}
		for _, u := range []string{sfUAuthor, sfUSales, sfUAcme, sfUGlobex} {
			got[u] = receive(t, subs[u])
		}
		expectNone(t, f, subs, sfUSupport)
		if got[sfUSales]["groupID"] != sfSales {
			t.Errorf("prior viewer groupID = %v, want %s (the group they already knew), not %s", got[sfUSales]["groupID"], sfSales, sfGlobex)
		}
		if got[sfUGlobex]["groupID"] != sfGlobex {
			t.Errorf("new viewer groupID = %v, want %s", got[sfUGlobex]["groupID"], sfGlobex)
		}
	})

	t.Run("rename without placement change carries no prior", func(t *testing.T) {
		f := newSFFixture(t)
		rawCh, rawCancel := f.hub.Subscribe("savedtreefilters")
		defer rawCancel()
		subs, cancel := subscribeAll(t, f)
		defer cancel()
		if errMsg := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {name: "renamed"}) { id } }`); errMsg != "" {
			t.Fatalf("rename: %s", errMsg)
		}
		for _, u := range []string{sfUAuthor, sfUAcme, sfUSales} {
			receive(t, subs[u])
		}
		expectNone(t, f, subs, sfUSupport)
		expectNone(t, f, subs, sfUGlobex)
		select {
		case e := <-rawCh:
			if e.PrevOwnerID != "" || e.PrevGroupID != "" {
				t.Errorf("rename event Prev* = %q %q, want empty", e.PrevOwnerID, e.PrevGroupID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no raw event for the rename")
		}
	})
}

func TestSavedFilters_PriorViewHonoursGroupFilter(t *testing.T) {
	f := newSFFixture(t)
	ctx, cancel := context.WithCancel(sfCtx(sfUSales))
	defer cancel()
	sub := graphql.Subscribe(graphql.Params{Schema: f.schema, Context: ctx,
		RequestString: `subscription { savedTreeFiltersEvents(filter: {groupID: ["` + sfSales + `"]}) { eventType resourceID groupID } }`})
	deadline := time.Now().Add(2 * time.Second)
	for f.hub.SubscriberCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.hub.SubscriberCount() < 1 {
		t.Fatal("subscription did not register")
	}
	if errMsg := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtSales+`", input: {sharedGroupId: "`+SavedFilterNoGroup+`"}) { id } }`); errMsg != "" {
		t.Fatalf("unshare: %s", errMsg)
	}
	select {
	case res := <-sub:
		if len(res.Errors) > 0 {
			t.Fatalf("subscription errors: %v", res.Errors)
		}
		ev, _ := res.Data.(map[string]any)["savedTreeFiltersEvents"].(map[string]any)
		if ev == nil {
			t.Fatalf("no event delivered: %+v", res.Data)
		}
		if ev["groupID"] != sfSales {
			t.Errorf("groupID = %v, want prior group %s", ev["groupID"], sfSales)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("group-filtered subscriber missed the unshare event")
	}
}

func TestSavedFilters_PriorViewNotExposed(t *testing.T) {
	if _, ok := eventObjectType.Fields()["prevOwnerID"]; ok {
		t.Error("Event type exposes prevOwnerID")
	}
	if _, ok := eventObjectType.Fields()["prev_owner_id"]; ok {
		t.Error("Event type exposes prev_owner_id")
	}
	if _, ok := eventObjectType.Fields()["prevGroupID"]; ok {
		t.Error("Event type exposes prevGroupID")
	}
	if _, ok := eventObjectType.Fields()["prev_group_id"]; ok {
		t.Error("Event type exposes prev_group_id")
	}
	if _, ok := savedFilterPriorView(eventbus.Event{EventType: "savedtreefilters.deleted", ResourceType: "savedtreefilters", ResourceID: sfAtSales, PrevOwnerID: sfUAuthor}); ok {
		t.Error("prior view for a .deleted event")
	}
	if _, ok := savedFilterPriorView(eventbus.Event{EventType: "savedviews.updated", ResourceType: "savedviews", ResourceID: "x", PrevOwnerID: sfUAuthor}); ok {
		t.Error("prior view for another table's event")
	}
	if _, ok := savedFilterPriorView(eventbus.Event{EventType: "savedtreefilters.updated", ResourceType: "savedtreefilters", ResourceID: sfAtSales}); ok {
		t.Error("prior view for an event with no PrevOwnerID")
	}
}

func TestSavedFilters_SubscriptionPrivateReachesOnlyAuthor(t *testing.T) {
	f := newSFFixture(t)
	users := []string{sfUAuthor, sfUAcme, sfURoot, sfUSales}
	subs := map[string]<-chan *graphql.Result{}
	for _, u := range users {
		ctx, cancel := context.WithCancel(sfCtx(u))
		defer cancel()
		subs[u] = graphql.Subscribe(graphql.Params{Schema: f.schema, Context: ctx,
			RequestString: `subscription { savedTreeFiltersEvents { eventType resourceID } }`})
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.hub.SubscriberCount() < len(users) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.hub.SubscriberCount() < len(users) {
		t.Fatalf("subscriptions did not register: %d", f.hub.SubscriberCount())
	}
	fences := 0
	expect := func(event eventbus.Event, want map[string]bool) {
		t.Helper()
		f.hub.Publish(event)
		for _, u := range users {
			if want[u] {
				ev := nextEvent(t, subs[u], "savedTreeFiltersEvents")
				if ev["resourceID"] != event.ResourceID {
					t.Fatalf("%s got resourceID %v, want %s %s", u, ev["resourceID"], event.EventType, event.ResourceID)
				}
			}
		}
		// Silence is proved by a fence, not a timer: a delete owned by u
		// is visible to u alone, and delivery to one subscriber is in
		// order, so if u's next delivery is its fence the event above was
		// filtered for u.
		for _, u := range users {
			if want[u] {
				continue
			}
			fences++
			fence := eventbus.Event{EventType: "savedtreefilters.deleted", ResourceType: "savedtreefilters",
				ResourceID: fmt.Sprintf("00000000-0000-0000-0000-%012d", fences), OwnerID: u, OccurredAt: event.OccurredAt}
			f.hub.Publish(fence)
			ev := nextEvent(t, subs[u], "savedTreeFiltersEvents")
			if ev["resourceID"] != fence.ResourceID {
				t.Fatalf("%s received %s %s (resourceID %v) before its fence", u, event.EventType, event.ResourceID, ev["resourceID"])
			}
		}
	}
	now := time.Now().UTC()
	// A private row's event reaches only its author.
	expect(eventbus.Event{EventType: "savedtreefilters.updated", ResourceType: "savedtreefilters", ResourceID: sfPrivate, OccurredAt: now},
		map[string]bool{sfUAuthor: true})
	// A row shared at acme.sales reaches the leaf, acme and root.
	expect(eventbus.Event{EventType: "savedtreefilters.updated", ResourceType: "savedtreefilters", ResourceID: sfAtSales, OccurredAt: now},
		map[string]bool{sfUAuthor: true, sfUAcme: true, sfURoot: true, sfUSales: true})
	// A delete is placed by the author and shared group the event
	// carries once the row is gone: private, so the author alone.
	expect(eventbus.Event{EventType: "savedtreefilters.deleted", ResourceType: "savedtreefilters", ResourceID: "00000000-0000-0000-0000-00000000c0ff", OwnerID: sfUAuthor, OccurredAt: now},
		map[string]bool{sfUAuthor: true})
}

func TestSavedFilters_EventPlacement(t *testing.T) {
	td := sfSchema(t).Tables["SavedTreeFilters"]
	owner, group, ok := savedFilterEventPlacement(td, map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": sfSales})
	if !ok || owner != sfUAuthor || group != sfSales {
		t.Errorf("placement = %q %q %v", owner, group, ok)
	}
	if _, _, ok := savedFilterEventPlacement(sfSchema(t).Tables["SavedViews"], map[string]any{}); ok {
		t.Error("another table's events were re-placed")
	}
}

func TestSavedFilterDefaults_PersonalPointer(t *testing.T) {
	s := sfSchema(t)
	td := s.Tables["SavedTreeFilterDefaults"]
	if td.Directives.Personal != "user_id" {
		t.Fatalf("SavedTreeFilterDefaults is @personal(%q), want user_id", td.Directives.Personal)
	}
	if fk := td.FieldsByName["filter_id"].References; fk != nil {
		t.Errorf("filter_id references %s.%s; the pointer must have no foreign key", fk.Table, fk.Field)
	}
	unique := false
	for _, cols := range td.Directives.CompositeUniques {
		if strings.Join(cols, ",") == "user_id,scope_key" {
			unique = true
		}
	}
	if !unique {
		t.Errorf("no @unique(user_id, scope_key): %v", td.Directives.CompositeUniques)
	}

	f := newSFFixture(t)
	// Each person lists only their own pointer.
	if out := f.do(sfUAcme, `{ savedTreeFilterDefaults(filter: {scopeKey: {_eq: "`+sfScope+`"}}) { id filterId } }`); !strings.Contains(out, sfDefAcme) || strings.Contains(out, sfDefAuthor) {
		t.Errorf("acme member's defaults: %s", out)
	}
	// Create needs no userId: the caller is stamped.
	if e := f.mutate(sfUSales, `mutation { createSavedTreeFilterDefaults(input: {scopeKey: "`+sfScope+`", filterId: "`+sfAtAcme+`"}) { id } }`); e != "" {
		t.Fatalf("create default: %s", e)
	}
	created := f.src.rows["SavedTreeFilterDefaults"][len(f.src.rows["SavedTreeFilterDefaults"])-1]
	if created["user_id"] != sfUSales {
		t.Errorf("user_id = %v, want the caller", created["user_id"])
	}
	if e := f.mutate(sfUSales, `mutation { createSavedTreeFilterDefaults(input: {scopeKey: "x", filterId: "`+sfAtAcme+`", userId: "`+sfUAcme+`"}) { id } }`); e == "" {
		t.Error("created a pointer for another person")
	}
	// Another person's pointer is neither changed nor deleted.
	if e := f.mutate(sfUAcme, `mutation { updateSavedTreeFilterDefaults(id: "`+sfDefAuthor+`", input: {filterId: "`+sfAtAcme+`"}) { id } }`); e == "" {
		t.Error("updated another person's pointer")
	}
	if e := f.mutate(sfUAcme, `mutation { deleteSavedTreeFilterDefaults(id: "`+sfDefAuthor+`") }`); e == "" {
		t.Error("deleted another person's pointer")
	}
	if e := f.mutate(sfUAuthor, `mutation { updateSavedTreeFilterDefaults(id: "`+sfDefAuthor+`", input: {filterId: "`+sfAtAcme+`"}) { id filterId } }`); e != "" {
		t.Errorf("update own pointer: %s", e)
	}
	// Deleting the filter a pointer names succeeds, and the pointer stays.
	if e := f.mutate(sfUAcme, `mutation { deleteSavedTreeFilters(id: "`+sfAtAcme+`") }`); e != "" {
		t.Fatalf("delete a filter someone points at: %s", e)
	}
	if out := f.do(sfUAuthor, `{ savedTreeFilterDefaults { id filterId } }`); !strings.Contains(out, sfAtAcme) {
		t.Errorf("the pointer did not survive its filter's deletion: %s", out)
	}
	if e := f.mutate(sfUAuthor, `mutation { deleteSavedTreeFilterDefaults(id: "`+sfDefAuthor+`") }`); e != "" {
		t.Errorf("delete own pointer: %s", e)
	}
}

func TestSavedFilters_Viewer(t *testing.T) {
	f := newSFFixture(t)
	got := f.do(sfUAuthor, `{ viewer { id kind name } }`)
	if !strings.Contains(got, `"viewer":{"id":"`+sfUAuthor+`","kind":"human","name":"Ada Author"}`) {
		t.Errorf("viewer as author: %s", got)
	}
	if got := f.do(sfUNone, `{ viewer { id kind name } }`); !strings.Contains(got, `"name":null`) || !strings.Contains(got, sfUNone) {
		t.Errorf("viewer with no display name: %s", got)
	}
	for name, ctx := range map[string]context.Context{"unauthenticated": context.Background()} {
		b, _ := json.Marshal(f.run(ctx, `{ viewer { id kind name } }`))
		if !strings.Contains(string(b), `"viewer":null`) || strings.Contains(string(b), "errors") {
			t.Errorf("viewer for %s: %s", name, b)
		}
	}
}

func TestSavedFilters_AccessReport(t *testing.T) {
	f := newSFFixture(t)
	type entry struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		CanShare  bool   `json:"canShare"`
		CanCurate bool   `json:"canCurate"`
	}
	access := func(ctx context.Context) []entry {
		t.Helper()
		res := f.run(ctx, `{ savedTreeFilterAccess { groups { id name canShare canCurate } } }`)
		if len(res.Errors) > 0 {
			t.Fatalf("savedTreeFilterAccess: %v", res.Errors)
		}
		var out struct {
			SavedTreeFilterAccess struct {
				Groups []entry `json:"groups"`
			} `json:"savedTreeFilterAccess"`
		}
		b, _ := json.Marshal(res.Data)
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out.SavedTreeFilterAccess.Groups
	}
	check := func(who string, got, want []entry) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s:\n got  %v\n want %v", who, got, want)
		}
	}
	// A plain member of the acme.sales leaf: sees filters shared at the
	// leaf and above it, shares only into the leaf, curates nothing.
	check("plain member", access(sfCtx(sfUSales)), []entry{
		{sfRoot, "root", false, false},
		{sfAcme, "acme", false, false},
		{sfSales, "sales", true, false},
	})
	// A member of acme holding write on sharedfilters at acme: curator
	// of acme and of both teams, not of root above it.
	check("curator", access(sfCtx(sfUCurator)), []entry{
		{sfRoot, "root", false, false},
		{sfAcme, "acme", true, true},
		{sfSales, "sales", true, true},
		{sfSupport, "support", true, true},
	})
	check("no memberships", access(sfCtx(sfUNone)), []entry{})
	check("no identity", access(context.Background()), []entry{})
}

// TestSavedFilters_ReportMatchesEnforcement: for every user and group the
// access report's two flags agree with what the write hooks do, because
// both call SavedFilterCanShare and SavedFilterIsCurator.
func TestSavedFilters_ReportMatchesEnforcement(t *testing.T) {
	perms := sfPerms()
	paths := map[string]string{sfRoot: "root", sfAcme: "root.acme", sfSales: "root.acme.sales", sfSupport: "root.acme.support", sfGlobex: "root.globex"}
	for _, user := range sfAllUsers {
		for gid, path := range paths {
			ctx := sfCtx(user)
			share := SavedFilterCanShare(ctx, sfSets[user], gid)
			if share != contains(sfSets[user].Visible, gid) {
				t.Errorf("%s share into %s = %v", user, path, share)
			}
			curate, err := SavedFilterIsCurator(ctx, perms, path)
			if err != nil {
				t.Fatal(err)
			}
			wantCurate := user == sfUCurator && path != "root" && path != "root.globex"
			if curate != wantCurate {
				t.Errorf("%s curates %s = %v, want %v", user, path, curate, wantCurate)
			}
		}
	}
	// Without a permission engine nobody is a curator.
	if c, _ := SavedFilterIsCurator(sfCtx(sfUCurator), nil, "root.acme"); c {
		t.Error("a curator without a permission engine")
	}
}

// TestSavedFilters_RolePermissionsAcceptSharedFilters: the curator grant
// is an ordinary rule row; nothing that validates RolePermissions refuses
// the sharedfilters resource, and it needs no new action. A human curator
// with a grant passes the hooks; the check is the permission engine's.
func TestSavedFilters_RolePermissionsAcceptSharedFilters(t *testing.T) {
	s := sfSchema(t)
	allowAll := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
	hooks := NewHooks()
	RegisterPermissionHooks(hooks, allowAll, nil, nil, nil, s)
	curator := auth.WithUser(context.Background(), auth.User{ID: sfUCurator, Kind: "human"})
	in := map[string]any{"group_role_id": sfAcme, "resource": SharedFiltersResource, "action": "write", "effect": "allow"}
	if err := hooks.RunBeforeCreate(curator, s.Tables["RolePermissions"], in); err != nil {
		t.Errorf("RolePermissions refused write on sharedfilters: %v", err)
	}
	if !permissions.IsValidAction("write") {
		t.Error("write is not a valid action")
	}
}

func TestUpdateMatching_StubHonorsCondition(t *testing.T) {
	s := sfSchema(t)
	td := s.Tables["SavedTreeFilters"]
	src := &stubSource{rows: map[string][]map[string]any{
		"SavedTreeFilters": {
			{"id": sfAtSales, "owner_user_id": sfUAuthor, "shared_group_id": sfSales, "name": "sales open"},
			{"id": sfPrivate, "owner_user_id": sfUAuthor, "shared_group_id": nil, "name": "mine"},
		},
	}}
	// A matching condition writes.
	row, err := src.UpdateMatching(context.Background(), td, sfAtSales,
		map[string]any{"name": "renamed"}, []string{"id", "name"},
		map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": sfSales})
	if err != nil || row == nil {
		t.Fatalf("matching write: row=%v err=%v", row, err)
	}
	if row["name"] != "renamed" {
		t.Errorf("name = %v, want renamed", row["name"])
	}
	// A mismatched condition writes nothing and returns a nil row.
	row, err = src.UpdateMatching(context.Background(), td, sfAtSales,
		map[string]any{"name": "lost"}, []string{"id", "name"},
		map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": sfGlobex})
	if err != nil || row != nil {
		t.Fatalf("mismatched write: row=%v err=%v, want nil row", row, err)
	}
	for _, r := range src.rows["SavedTreeFilters"] {
		if r["id"] == sfAtSales && r["name"] != "renamed" {
			t.Errorf("mismatched write changed the stored name to %v", r["name"])
		}
	}
	// A null stored value matches a nil match value.
	row, err = src.UpdateMatching(context.Background(), td, sfPrivate,
		map[string]any{"name": "renamed-private"}, []string{"id", "name"},
		map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": nil})
	if err != nil || row == nil {
		t.Fatalf("null match write: row=%v err=%v", row, err)
	}
	if row["name"] != "renamed-private" {
		t.Errorf("name = %v, want renamed-private", row["name"])
	}
}

func TestSavedFilters_AccessReportNeedsNoGroupsRead(t *testing.T) {
	f := newSFFixture(t)
	refuse := func(ctx context.Context, td ir.TableDef, opt *ListOptions) error {
		return fmt.Errorf("groups: read refused")
	}
	f.hooks.BeforeList("Groups", refuse)
	f.hooks.AfterRead("Groups", func(ctx context.Context, td ir.TableDef, row map[string]any) error {
		return fmt.Errorf("groups: read refused")
	})
	res := f.run(sfCtx(sfUSales), `{ savedTreeFilterAccess { groups { id name } } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("savedTreeFilterAccess: %v", res.Errors)
	}
	var out struct {
		SavedTreeFilterAccess struct {
			Groups []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"groups"`
		} `json:"savedTreeFilterAccess"`
	}
	b, _ := json.Marshal(res.Data)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, g := range out.SavedTreeFilterAccess.Groups {
		got[g.ID] = g.Name
	}
	want := map[string]string{sfRoot: "root", sfAcme: "acme", sfSales: "sales"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("groups = %v, want exactly %v", got, want)
	}
}

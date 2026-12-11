//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

// savedFilterLiveDSL is the slice of the core schema the saved-filter
// rules touch, migrated onto a real Postgres.
const savedFilterLiveDSL = `
table Groups {
  id    uuid pk default(gen_random_uuid())
  name  text
  path  ltree  unique
}
table Users {
  id       uuid pk default(gen_random_uuid())
  email    text unique
  name     text ?
  kind     enum(human, plugin) default('human')
  disabled bool default(false)
}
table SavedTreeFilters {
  id              uuid pk default(gen_random_uuid())
  owner_user_id   uuid ->Users.id filter
  shared_group_id uuid ? ->Groups.id filter
  scope_key       text filter
  name            text sort
  query           text check(length(query) <= 16384)
  @unique(owner_user_id, scope_key, name)
}
table SavedTreeFilterDefaults {
  id         uuid pk default(gen_random_uuid())
  user_id    uuid ->Users.id filter
  scope_key  text filter
  filter_id  uuid
  @unique(user_id, scope_key)
  @personal(user_id)
}
`

func TestSavedFilters_LiveDatabase(t *testing.T) {
	h := newHarness(t, savedFilterLiveDSL)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO groups (id, name, path) VALUES ($1,'root','root'), ($2,'acme','root.acme'), ($3,'sales','root.acme.sales'), ($4,'support','root.acme.support'), ($5,'globex','root.globex')`,
		sfRoot, sfAcme, sfSales, sfSupport, sfGlobex)
	for i, u := range []string{sfURoot, sfUAcme, sfUSales, sfUSupport, sfUGlobex, sfUAuthor} {
		exec(`INSERT INTO users (id, email) VALUES ($1, $2)`, u, string(rune('a'+i))+"@x")
	}
	exec(`INSERT INTO savedtreefilters (id, owner_user_id, shared_group_id, scope_key, name, query) VALUES ($1,$2,NULL,$3,'mine','q'), ($4,$2,$5,$3,'acme open','q')`,
		sfPrivate, sfUAuthor, sfScope, sfAtAcme, sfAcme)

	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		return sfSets[u.ID], nil
	}
	s, err := parser.Parse("test.dsl", []byte(savedFilterLiveDSL))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{IR: s, Pool: h.pool, Groups: resolver})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	run := func(user, q string) string {
		res := graphql.Do(graphql.Params{Schema: eng.Schema(), RequestString: q,
			Context: auth.WithUser(ctx, auth.User{ID: user, Kind: "human"})})
		b, _ := json.Marshal(res)
		return string(b)
	}

	for _, c := range []struct {
		user                  string
		seePrivate, seeShared bool
	}{
		{sfUAuthor, true, true},
		{sfUAcme, false, true},
		{sfUSales, false, true},
		{sfUSupport, false, true},
		{sfURoot, false, true},
		{sfUGlobex, false, false},
	} {
		list := run(c.user, `{ savedTreeFilters { id } }`)
		filtered := run(c.user, `{ savedTreeFilters(filter: {scopeKey: {_eq: "`+sfScope+`"}}, orderBy: [{field: NAME, direction: ASC}]) { id name query ownerUserId sharedGroupId } }`)
		for name, out := range map[string]string{"list": list, "filtered list": filtered} {
			if got := strings.Contains(out, sfPrivate); got != c.seePrivate {
				t.Errorf("%s as %s: sees private = %v, want %v\n%s", name, c.user, got, c.seePrivate, out)
			}
			if got := strings.Contains(out, sfAtAcme); got != c.seeShared {
				t.Errorf("%s as %s: sees shared = %v, want %v\n%s", name, c.user, got, c.seeShared, out)
			}
		}
		if got := strings.Contains(run(c.user, `{ savedTreeFiltersByID(id: "`+sfPrivate+`") { id } }`), sfPrivate); got != c.seePrivate {
			t.Errorf("byID private as %s = %v", c.user, got)
		}
	}

	// Unshare writes NULL, never the nil UUID into the foreign key.
	if out := run(sfUAuthor, `mutation { updateSavedTreeFilters(id: "`+sfAtAcme+`", input: {sharedGroupId: "`+SavedFilterNoGroup+`"}) { id sharedGroupId } }`); strings.Contains(out, "errors") {
		t.Fatalf("unshare: %s", out)
	}
	var isNull bool
	if err := h.pool.QueryRow(ctx, `SELECT shared_group_id IS NULL FROM savedtreefilters WHERE id = $1`, sfAtAcme).Scan(&isNull); err != nil || !isNull {
		t.Errorf("after unshare shared_group_id IS NULL = %v (%v)", isNull, err)
	}
	if out := run(sfUAcme, `{ savedTreeFiltersByID(id: "`+sfAtAcme+`") { id } }`); strings.Contains(out, sfAtAcme) {
		t.Errorf("an unshared filter still reaches acme: %s", out)
	}

	// The default pointer: one per person and scope, and it survives the
	// deletion of the filter it names.
	if out := run(sfUAuthor, `mutation { createSavedTreeFilterDefaults(input: {scopeKey: "`+sfScope+`", filterId: "`+sfPrivate+`"}) { id } }`); strings.Contains(out, "errors") {
		t.Fatalf("create default: %s", out)
	}
	if out := run(sfUAuthor, `mutation { createSavedTreeFilterDefaults(input: {scopeKey: "`+sfScope+`", filterId: "`+sfAtAcme+`"}) { id } }`); !strings.Contains(out, "errors") {
		t.Errorf("a second pointer for the same scope was accepted: %s", out)
	}
	if out := run(sfUAuthor, `mutation { deleteSavedTreeFilters(id: "`+sfPrivate+`") }`); strings.Contains(out, "errors") {
		t.Fatalf("delete a filter someone points at: %s", out)
	}
	if out := run(sfUAuthor, `{ savedTreeFilterDefaults { filterId } }`); !strings.Contains(out, sfPrivate) {
		t.Errorf("the pointer did not survive its filter's deletion: %s", out)
	}
	if out := run(sfUAcme, `{ savedTreeFilterDefaults { filterId } }`); strings.Contains(out, sfPrivate) {
		t.Errorf("another person listed the author's pointer: %s", out)
	}

	// UpdateMatching is null-safe: a row with NULL shared_group_id is
	// written when matched with nil and matches no row when matched
	// with a group id.
	src := NewPgxSource(h.pool)
	td := s.Tables["SavedTreeFilters"]
	const liveMatchID = "00000000-0000-0000-0000-00000000c0f0"
	exec(`INSERT INTO savedtreefilters (id, owner_user_id, shared_group_id, scope_key, name, query) VALUES ($1,$2,NULL,$3,'live-match','q')`,
		liveMatchID, sfUAuthor, sfScope)
	matched, err := src.UpdateMatching(ctx, td, liveMatchID,
		map[string]any{"name": "live-renamed"}, []string{"id", "name"},
		map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": nil})
	if err != nil || matched == nil {
		t.Fatalf("UpdateMatching with nil on NULL shared_group_id: row=%v err=%v", matched, err)
	}
	missed, err := src.UpdateMatching(ctx, td, liveMatchID,
		map[string]any{"name": "live-lost"}, []string{"id", "name"},
		map[string]any{"owner_user_id": sfUAuthor, "shared_group_id": sfAcme})
	if err != nil || missed != nil {
		t.Fatalf("UpdateMatching with a group id on a private row: row=%v err=%v, want nil row", missed, err)
	}
}

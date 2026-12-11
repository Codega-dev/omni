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

// boardLayoutLiveDSL is the slice of the core schema the board-layout
// rules touch, migrated onto a real Postgres.
const boardLayoutLiveDSL = `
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
table SavedBoardLayouts {
  id            uuid pk default(gen_random_uuid())
  owner_user_id uuid ->Users.id filter
  scope_key     text filter
  layout        text check(length(layout) <= 16384)
  @unique(owner_user_id, scope_key)
}
`

func TestSavedBoardLayouts_LiveDatabase(t *testing.T) {
	h := newHarness(t, boardLayoutLiveDSL)
	ctx := context.Background()
	for i, u := range []string{sfUAuthor, sfUSales, sfUGlobex} {
		if _, err := h.pool.Exec(ctx, `INSERT INTO users (id, email) VALUES ($1, $2)`, u, string(rune('a'+i))+"@x"); err != nil {
			t.Fatal(err)
		}
	}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		return sfSets[u.ID], nil
	}
	s, err := parser.Parse("test.dsl", []byte(boardLayoutLiveDSL))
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

	out := run(sfUAuthor, `mutation { createSavedBoardLayouts(input: {scopeKey: "`+blScope+`", layout: "lanes"}) { id ownerUserId } }`)
	if strings.Contains(out, "errors") || !strings.Contains(out, sfUAuthor) {
		t.Fatalf("create: %s", out)
	}
	var created struct {
		Data struct {
			CreateSavedBoardLayouts struct{ ID string } `json:"createSavedBoardLayouts"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &created)
	id := created.Data.CreateSavedBoardLayouts.ID

	// One per person and board.
	if out := run(sfUAuthor, `mutation { createSavedBoardLayouts(input: {scopeKey: "`+blScope+`", layout: "again"}) { id } }`); !strings.Contains(out, "errors") {
		t.Errorf("a second layout for the same board was accepted: %s", out)
	}
	// Another person may have their own layout of the same board.
	if out := run(sfUSales, `mutation { createSavedBoardLayouts(input: {scopeKey: "`+blScope+`", layout: "theirs"}) { id } }`); strings.Contains(out, "errors") {
		t.Errorf("another person's layout of the same board: %s", out)
	}
	// The length bound.
	long := strings.Repeat("x", 16385)
	if out := run(sfUAuthor, `mutation { updateSavedBoardLayouts(id: "`+id+`", input: {layout: "`+long+`"}) { id } }`); !strings.Contains(out, "errors") {
		t.Error("an over-long layout was accepted on update")
	}
	if out := run(sfUAuthor, `mutation { createSavedBoardLayouts(input: {scopeKey: "pages.Board/Board2", layout: "`+long+`"}) { id } }`); !strings.Contains(out, "errors") {
		t.Error("an over-long layout was accepted on create")
	}
	if out := run(sfUAuthor, `mutation { updateSavedBoardLayouts(id: "`+id+`", input: {layout: "`+strings.Repeat("x", 16384)+`"}) { id } }`); strings.Contains(out, "errors") {
		t.Errorf("a layout at the bound was refused: %.300s", out)
	}

	for _, user := range []string{sfUSales, sfUGlobex} {
		if out := run(user, `{ savedBoardLayouts(filter: {scopeKey: {_eq: "`+blScope+`"}}) { id layout } }`); strings.Contains(out, id) {
			t.Errorf("%s listed the author's layout: %s", user, out)
		}
		if out := run(user, `{ savedBoardLayoutsByID(id: "`+id+`") { id } }`); !strings.Contains(out, "savedboardlayouts: not found") {
			t.Errorf("%s read the author's layout: %s", user, out)
		}
		if out := run(user, `mutation { deleteSavedBoardLayouts(id: "`+id+`") }`); !strings.Contains(out, "savedboardlayouts: not found") {
			t.Errorf("%s deleted the author's layout: %s", user, out)
		}
	}
	if out := run(sfUAuthor, `{ savedBoardLayouts { id } }`); !strings.Contains(out, id) || strings.Count(out, `"id"`) != 1 {
		t.Errorf("the author's list: %s", out)
	}
}

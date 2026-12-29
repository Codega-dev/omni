package main

import (
	"context"
	"errors"
	"testing"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni/plugin"
)

// A repo with a read grant is seen by whoever holds the grant for its group, and by
// nobody for being a member of a group. One without is as it was.
func TestSeer(t *testing.T) {
	asked := map[string]int{}
	s := &server{mayInvoke: func(_ context.Context, handler, group string) (bool, error) {
		asked[handler+" "+group]++
		if group == "broken" {
			return false, errors.New("no answer")
		}
		return group == "above", nil
	}}
	member := plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "human", GroupIDs: []string{"own"}})
	grant := func(group string) db.Repo {
		return db.Repo{AllowedGroups: []string{"own"}, ReadHandler: "wiki.page", ReadGroup: group}
	}
	sees := s.seer(member)
	for _, c := range []struct {
		why  string
		repo db.Repo
		want bool
	}{
		{"public", db.Repo{}, true},
		{"their group", db.Repo{AllowedGroups: []string{"own"}}, true},
		{"another group", db.Repo{AllowedGroups: []string{"other"}}, false},
		{"a grant held above", grant("above"), true},
		{"the same again", grant("above"), true},
		{"a member without the grant", grant("own"), false},
		{"omni does not say", grant("broken"), false},
	} {
		if got := sees(c.repo); got != c.want {
			t.Errorf("%s: %v", c.why, got)
		}
	}
	if asked["wiki.page above"] != 1 {
		t.Errorf("asked %d times about one grant in one request", asked["wiki.page above"])
	}
	if (&server{}).seer(member)(grant("above")) {
		t.Error("a server that cannot ask shows the repo")
	}
}

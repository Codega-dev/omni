package engine

import (
	"context"
	"errors"
	"testing"
)

func TestMemoGroupsResolvesOncePerQuery(t *testing.T) {
	calls := 0
	var fail error
	resolve := memoGroups(func(context.Context) (GroupSet, error) {
		calls++
		return GroupSet{Visible: []string{"g"}}, fail
	})
	ask := func(ctx context.Context, n int) int {
		calls = 0
		for i := 0; i < n; i++ {
			resolve(ctx)
		}
		return calls
	}
	ctx := context.Background()
	if got := ask(withGroupMemo(ctx, "{ tickets { id } }"), 5); got != 1 {
		t.Errorf("a query resolved %d times, want 1", got)
	}
	if got := ask(withGroupMemo(ctx, "mutation { createMemberships { id } }"), 5); got != 5 {
		t.Errorf("a mutation resolved %d times, want 5: it may change memberships and read them back", got)
	}
	if got := ask(ctx, 5); got != 5 {
		t.Errorf("without a memo resolved %d times, want 5", got)
	}
	q := withGroupMemo(ctx, "{ tickets { id } }")
	fail = errors.New("down")
	ask(q, 1)
	fail = nil
	if got := ask(q, 2); got != 1 {
		t.Errorf("after an error resolved %d times, want 1: an error must not be remembered", got)
	}
}

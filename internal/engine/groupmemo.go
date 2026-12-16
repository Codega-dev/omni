package engine

import (
	"context"
	"strings"
	"sync"
)

// groupMemo holds the caller's GroupSet for one query. Scope enforcement asks
// for it once per returned row, and each answer is a database query, so
// without this a list of a thousand rows costs a thousand lookups of the same
// memberships.
type groupMemo struct {
	mu   sync.Mutex
	done bool
	set  GroupSet
}

type groupMemoKey struct{}

// withGroupMemo gives ctx a memo for the duration of one read-only document. A
// document that mentions a mutation gets none: it may change memberships and
// then read, and must see the change. (The test is on the text, so a query
// that merely contains the word only loses the speed-up.) Subscriptions do not
// come through here, so a long-lived connection never holds an old answer.
func withGroupMemo(ctx context.Context, query string) context.Context {
	if strings.Contains(query, "mutation") {
		return ctx
	}
	return context.WithValue(ctx, groupMemoKey{}, &groupMemo{})
}

// memoGroups wraps a resolver to use the memo in ctx when there is one. Errors
// are not remembered.
func memoGroups(resolve GroupResolver) GroupResolver {
	if resolve == nil {
		return nil
	}
	return func(ctx context.Context) (GroupSet, error) {
		m, _ := ctx.Value(groupMemoKey{}).(*groupMemo)
		if m == nil {
			return resolve(ctx)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.done {
			return m.set, nil
		}
		set, err := resolve(ctx)
		if err != nil {
			return GroupSet{}, err
		}
		m.set, m.done = set, true
		return set, nil
	}
}

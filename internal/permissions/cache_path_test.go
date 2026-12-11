package permissions

import (
	"context"
	"testing"
)

// The resolver filters rules by target path, so the cache must not hand a
// decision made for one group to a request about another. A grant inside
// system.acme must not leak to system.other once that triple is cached.
func TestAuthorizeCachesPerTargetPath(t *testing.T) {
	e := New(func(_ context.Context, q Query) ([]Rule, error) {
		if q.TargetPath == "system.acme" {
			return []Rule{{Effect: EffectAllow}}, nil
		}
		return nil, nil
	})
	req := Request{UserID: "u1", ResourceType: "memberships", Action: "write"}
	for i := 0; i < 2; i++ { // the second round is served from the cache
		req.TargetPath = "system.acme"
		if ok, _ := e.Authorize(context.Background(), req); !ok {
			t.Fatalf("round %d: write inside system.acme denied", i)
		}
		req.TargetPath = "system.other"
		if ok, _ := e.Authorize(context.Background(), req); ok {
			t.Fatalf("round %d: the system.acme grant leaked to system.other", i)
		}
	}
}

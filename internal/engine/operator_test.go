package engine

import (
	"context"
	"testing"

	"example.com/omni/internal/auth"
)

// operatorCtx is the shared test identity for what the removed
// all-powerful caller stood in for: a human user holding system_admin
// in the root system group. There is no bypass behind it — every hook
// checks it through the permission engine like anyone else, so a test
// that needs the operator admitted pairs it with an engine granting
// the action, and a test pinning a refusal pairs it with one that does
// not. Reuse this; do not build a second operator fixture.
func operatorCtx() context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: "u-operator", Kind: "human"})
}

// TestOperatorIsAnOrdinaryHuman pins the removal: the operator identity
// carries a user id and no bypass flag, so hooks cannot tell it apart
// from any other human except through grants.
func TestOperatorIsAnOrdinaryHuman(t *testing.T) {
	u, ok := auth.UserFromContext(operatorCtx())
	if !ok {
		t.Fatal("operator context carries no user")
	}
	if u.ID == "" || u.Kind != "human" {
		t.Fatalf("operator = %+v, want an identified human", u)
	}
}

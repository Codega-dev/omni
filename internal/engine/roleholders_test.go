package engine

import (
	"context"
	"reflect"
	"testing"
)

// TestBuiltinOption_RoleHolders pins the step-1 wiring: no function is
// wired by default (the move hook then holds no named role), and
// WithRoleHolders carries the function RegisterBuiltinHooks hands the
// ticket-move hook.
func TestBuiltinOption_RoleHolders(t *testing.T) {
	var o builtinOptions
	if o.roleHolders != nil {
		t.Fatal("default roleHolders != nil: unwired unit tests must hold no named role")
	}
	want := []string{"approver"}
	WithRoleHolders(func(ctx context.Context, userID string, names []string, groupPath string) ([]string, error) {
		if userID != "u1" || groupPath != "system.acme" || !reflect.DeepEqual(names, []string{"approver"}) {
			t.Errorf("roleHolders called with userID=%q names=%v groupPath=%q", userID, names, groupPath)
		}
		return want, nil
	})(&o)
	if o.roleHolders == nil {
		t.Fatal("WithRoleHolders did not wire the function")
	}
	held, err := o.roleHolders(context.Background(), "u1", []string{"approver"}, "system.acme")
	if err != nil {
		t.Fatalf("roleHolders: %v", err)
	}
	if !reflect.DeepEqual(held, want) {
		t.Errorf("held = %v, want %v", held, want)
	}
}

//go:build integration

package main

import (
	"context"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

func TestGroupResolverBound(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	resolve := groupResolver(pool)

	has := func(s []string, v string) bool {
		for _, g := range s {
			if g == v {
				return true
			}
		}
		return false
	}

	// Membership inside the bound keeps its subtree.
	set, err := resolve(auth.WithUser(ctx, auth.User{ID: azManager, Kind: "human", GroupBound: "system.acme"}))
	if err != nil {
		t.Fatal(err)
	}
	if !has(set.Visible, azAcme) {
		t.Errorf("visible missing acme: %v", set.Visible)
	}
	if !has(set.Direct, azAcme) {
		t.Errorf("direct missing acme: %v", set.Direct)
	}

	// Membership above the bound yields Direct = bound's group, Visible = bound's subtree.
	var aboveUser string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('above@example.com','human') RETURNING id::text`).Scan(&aboveUser); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, aboveUser, azRoot, azAdminRole); err != nil {
		t.Fatal(err)
	}
	set2, err := resolve(auth.WithUser(ctx, auth.User{ID: aboveUser, Kind: "human", GroupBound: "system.acme"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(set2.Direct) != 1 || set2.Direct[0] != azAcme {
		t.Errorf("above-bound Direct = %v, want [%s]", set2.Direct, azAcme)
	}
	if !has(set2.Visible, azAcme) || !has(set2.Visible, azTeam) {
		t.Errorf("above-bound Visible = %v, want acme subtree", set2.Visible)
	}

	// Sibling tree dropped.
	set3, err := resolve(auth.WithUser(ctx, auth.User{ID: azManager, Kind: "human", GroupBound: "system.other"}))
	if err != nil {
		t.Fatal(err)
	}
	// manager's acme membership is outside bound; possibly empty
	if has(set3.Visible, azAcme) {
		t.Errorf("sibling visible should not include acme: %v", set3.Visible)
	}

	// Nothing inside bound -> empty non-nil sets.
	set4, err := resolve(auth.WithUser(ctx, auth.User{ID: azManager, Kind: "human", GroupBound: "toporg"}))
	if err != nil {
		t.Fatal(err)
	}
	if set4.Visible == nil || set4.Direct == nil || set4.Ancestors == nil {
		t.Errorf("sets must be non-nil: %+v", set4)
	}
	if len(set4.Visible) != 0 || len(set4.Direct) != 0 {
		t.Errorf("expected empty sets, got %+v", set4)
	}

	// Unbound caller unchanged.
	set5, err := resolve(auth.WithUser(ctx, auth.User{ID: azManager, Kind: "human"}))
	if err != nil {
		t.Fatal(err)
	}
	if !has(set5.Visible, azAcme) {
		t.Errorf("unbound visible missing acme: %v", set5.Visible)
	}

	// Plugin caller never bound.
	set6, err := resolve(auth.WithUser(ctx, auth.User{ID: azAuthID, Kind: "plugin", GroupBound: "system.acme"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(set6.Visible) < 3 {
		t.Errorf("plugin caller should see all groups: %v", set6.Visible)
	}
	_ = engine.GroupSet{}
}

package main

import (
	"context"
	"testing"

	"example.com/omni/internal/permissions"
)

// An unauthenticated permission check must resolve to no rules (default
// deny) without querying Postgres: user ID "" is not a valid uuid and the
// membership lookup fails with SQLSTATE 22P02 instead of denying cleanly.
func TestResolvePermissionsEmptyUserDeniesWithoutDB(t *testing.T) {
	resolve := resolvePermissions(nil)
	rules, err := resolve(context.Background(), permissions.Query{
		UserID:       "",
		ResourceType: "ticketcomments",
		Action:       "subscribe",
	})
	if err != nil {
		t.Fatalf("empty userID: %v", err)
	}
	if len(rules) != 0 {
		t.Fatalf("empty userID rules = %v, want none", rules)
	}
}

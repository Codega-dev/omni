//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

// TestConversationsPersonalGroupIsolation pins the scoped shape of the
// Conversations kind: a person files a chat ticket in their personal
// group, reads it back, and a member of a sibling sub-group of the same
// org — holding read on conversations — cannot see it. The read grant
// proves the isolation is the @scoped filter, not a missing permission.
func TestConversationsPersonalGroupIsolation(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	// The Conversations workflow is converged at boot in production; the
	// test converges it here so the create can resolve its entry state.
	if err := engine.ConvergeConversationsWorkflow(ctx, irSchema, engine.NewPgxSource(pool)); err != nil {
		t.Fatal(err)
	}

	var acmeID, salesID, supportID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('sales','user','system.acme.sales') RETURNING id::text`).Scan(&salesID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('support','user','system.acme.support') RETURNING id::text`).Scan(&supportID); err != nil {
		t.Fatal(err)
	}

	var ownerID, supportUserID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('owner@example.com','Owner','human') RETURNING id::text`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('support@example.com','Support','human') RETURNING id::text`).Scan(&supportUserID); err != nil {
		t.Fatal(err)
	}

	var salesRoleID, supportRoleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'salesrole') RETURNING id::text`, salesID).Scan(&salesRoleID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'supportrole') RETURNING id::text`, supportID).Scan(&supportRoleID); err != nil {
		t.Fatal(err)
	}
	// sales read+write conversations; support read conversations.
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'conversations','read','allow'),($1::uuid,'conversations','write','allow')`, salesRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'conversations','read','allow')`, supportRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, ownerID, salesID, salesRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, supportUserID, supportID, supportRoleID); err != nil {
		t.Fatal(err)
	}

	// owner creates a personal group under sales via their sales membership
	ownerCtx := auth.WithUser(ctx, auth.User{ID: ownerID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, salesID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensurePersonalGroup: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])

	// owner files a chat in the personal group, naming no state: the
	// converged idle state (is_initial) is the entry.
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: fmt.Sprintf(`mutation { createConversations(input: {groupId: "%s", title: "secret chat"}) { id title } }`, personalID)})
	if len(res.Errors) > 0 {
		t.Fatalf("createConversations: %v", res.Errors)
	}
	chatID := ""
	if m, ok := res.Data.(map[string]any)["createConversations"].(map[string]any); ok {
		chatID = fmt.Sprint(m["id"])
	}
	if chatID == "" {
		t.Fatalf("createConversations returned no id: %v", res.Data)
	}

	// owner reads it back
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: `{ conversations { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("owner read: %v", res.Errors)
	}
	b, _ := json.Marshal(res.Data)
	if !strings.Contains(string(b), chatID) || !strings.Contains(string(b), "secret chat") {
		t.Errorf("owner did not read the chat: %s", b)
	}

	// a sibling sub-group member with read on conversations cannot see it
	supportCtx := auth.WithUser(ctx, auth.User{ID: supportUserID, Kind: "human"})
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: supportCtx, RequestString: `{ conversations { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("support read: %v", res.Errors)
	}
	b, _ = json.Marshal(res.Data)
	if strings.Contains(string(b), chatID) || strings.Contains(string(b), "secret chat") {
		t.Errorf("support read a personal-group chat: %s", b)
	}
}
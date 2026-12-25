//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// End-to-end hidden-vs-missing through the real server wiring (Epic
// 1187.2): real writeScope, real permission hooks, real group
// resolver. An A-only caller gets the same answer for update and
// delete of a hidden B row as for a missing id, and the B row is
// unchanged.

const hiddenMissingDSL = `
table Groups {
  id   uuid pk
  name text
  kind text
  path ltree ?
}

table Invoices {
  id       uuid pk
  group_id uuid ? ->Groups.id
  amount   int
  @scoped
}
`

func TestHiddenVsMissing_EndToEnd(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()

	// Groups and an A-only caller with write on invoices only in A.
	var (
		gA, gB       string
		aRole, bRole string
		userID       string
	)
	ins := func(q string, args ...any) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		return id
	}
	gA = ins(`INSERT INTO groups(name, kind, path) VALUES ('a','user','system.a') RETURNING id::text`)
	gB = ins(`INSERT INTO groups(name, kind, path) VALUES ('b','user','system.b') RETURNING id::text`)
	aRole = ins(`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'a-role') RETURNING id::text`, gA)
	bRole = ins(`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'b-role') RETURNING id::text`, gB)
	_ = bRole
	if _, err := pool.Exec(ctx,
		`INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'invoices','write','allow'),($1::uuid,'invoices','delete','allow')`,
		aRole); err != nil {
		t.Fatalf("seed grants: %v", err)
	}
	userID = ins(`INSERT INTO users(email, kind) VALUES ('a-only@example.com','human') RETURNING id::text`)
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, gA, aRole); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	hiddenID := ins(`INSERT INTO invoices(group_id, number) VALUES ($1::uuid,'hidden') RETURNING id::text`, gB)

	s, err := parser.Parse("t.dsl", []byte(hiddenMissingDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	eng, err := engine.New(engine.Config{
		IR:          s,
		Pool:        pool,
		Groups:      groupResolver(pool),
		Permissions: permissions.New(resolvePermissions(pool)),
		WriteScope:  writeScope{db: pool},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	do := func(q string) *graphql.Result {
		t.Helper()
		return graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: q})
	}
	errText := func(r *graphql.Result) string {
		if len(r.Errors) == 0 {
			return ""
		}
		return r.Errors[0].Message
	}
	same := func(hidden, missing *graphql.Result) {
		t.Helper()
		if errText(hidden) != errText(missing) {
			t.Fatalf("hidden error %q != missing error %q", errText(hidden), errText(missing))
		}
		hb, _ := json.Marshal(hidden.Data)
		mb, _ := json.Marshal(missing.Data)
		if string(hb) != string(mb) {
			t.Fatalf("hidden data %s != missing data %s", hb, mb)
		}
	}

	same(
		do(fmt.Sprintf(`mutation { updateInvoices(id: %q, input: { amount: 99 }) { id amount } }`, hiddenID)),
		do(`mutation { updateInvoices(id: "00000000-0000-0000-0000-000000000099", input: { amount: 99 }) { id amount } }`),
	)
	same(
		do(fmt.Sprintf(`mutation { deleteInvoices(id: %q) }`, hiddenID)),
		do(`mutation { deleteInvoices(id: "00000000-0000-0000-0000-000000000099") }`),
	)

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM invoices WHERE id = $1::uuid`, hiddenID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("hidden B row changed: count=%d err=%v", n, err)
	}
}
